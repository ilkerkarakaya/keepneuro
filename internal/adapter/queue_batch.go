package adapter

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

const (
	offerPrefix         = ".kn-event-"
	maxOfferBytes       = 64 << 10
	maxOffers           = 32
	pendingWait         = 200 * time.Millisecond
	pendingOfferDomain  = "pending-offer-v1/"
	pendingCleanupGrace = time.Second
)

type pendingOffer struct {
	base, ack, line string
	until           time.Time
}

func formatPendingOffer(raw []byte, key, id, name string, signed bool) (string, error) {
	return encodePendingLine(raw, key, id, pendingOfferDomain+name, signed)
}

// Offers are short-lived rendezvous files, never a second queue. Bind both
// the offer and the receipt to this unique name in untrusted project state.
func pendingReceipt(dir, name, key, id string, signed bool) (string, error) {
	receipt := name
	if signed {
		mac, err := workspace.ComputeHMAC(key, "pending-receipt-v1", id, []byte(name))
		if err != nil {
			return "", err
		}
		receipt = name[:len(name)-32] + mac[:32]
	}
	return filepath.Join(dir, receipt+".ok"), nil
}

func acquirePendingWriter(dir string, req pendingWrite, until time.Time, key, id string, signed bool) (func(), bool, error) {
	lock := filepath.Join(dir, "pending-events.lock")
	unlock, err := workspace.AcquireLock(lock, 0)
	if err == nil {
		return unlock, false, nil
	}
	fallback := func() (func(), bool, error) {
		if err := req.ctx.Err(); err != nil {
			return nil, false, err
		}
		if time.Until(until) <= 0 {
			return nil, false, workspace.ErrLockTimeout
		}
		u, e := workspace.AcquireLock(lock, time.Until(until))
		return u, false, e
	}
	if !errors.Is(err, workspace.ErrLockTimeout) || len(req.raw) > maxOfferBytes || req.ctx.Err() != nil {
		return fallback()
	}
	if err := checkPendingState(dir); err != nil {
		return nil, false, err
	}
	if time.Until(until) <= 0 {
		return nil, false, workspace.ErrLockTimeout
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return fallback()
	}
	name := offerPrefix + strconv.FormatInt(until.UnixNano(), 10) + "-" + hex.EncodeToString(nonce[:])
	receipt, err := pendingReceipt(dir, name, key, id, signed)
	if err != nil {
		return nil, false, err
	}
	// The ordinary queue parser cannot accept a staged signature.
	line, err := formatPendingOffer(req.raw, key, id, name, signed)
	if err != nil {
		return nil, false, err
	}
	base := filepath.Join(dir, name)
	if len(line) > maxOfferBytes || workspace.WriteFileAtomicNoSync(base+".ready", []byte(line), 0600) != nil {
		return fallback()
	}
	defer func() {
		_ = os.Remove(base + ".ready")
		_ = os.Remove(base + ".claim")
		_ = os.Remove(receipt)
	}()
	for {
		if fi, err := os.Lstat(receipt); err == nil && fi.Mode().IsRegular() {
			if unlock != nil {
				unlock()
			}
			return nil, true, nil
		}
		if unlock != nil {
			// Winning the lock lets us withdraw an unclaimed offer. A missing
			// offer without a receipt has an unknown outcome. Never replay it.
			if err := os.Remove(base + ".ready"); err != nil {
				unlock()
				return nil, false, errors.New("pending event publication unconfirmed")
			}
			return unlock, false, nil
		}
		if err := req.ctx.Err(); err != nil {
			return nil, false, err
		}
		left := time.Until(until)
		if left <= 0 {
			return nil, false, workspace.ErrLockTimeout
		}
		// A waiter with a receipt does not need the lock. Avoid queuing up
		// exclusive creates while the publisher is writing the other receipts.
		if _, statErr := os.Lstat(lock); errors.Is(statErr, os.ErrNotExist) {
			unlock, err = workspace.AcquireLock(lock, 0)
			if err == nil {
				continue
			}
			if !errors.Is(err, workspace.ErrLockTimeout) && !errors.Is(err, os.ErrPermission) {
				return nil, false, err
			}
		}
		select {
		case <-req.ctx.Done():
			return nil, false, req.ctx.Err()
		case <-time.After(min(left, 5*time.Millisecond)):
		}
	}
}

func offerExpiry(name string) (time.Time, bool) {
	s, ok := strings.CutPrefix(name, offerPrefix)
	if !ok || len(s) != 19+1+32 || s[19] != '-' {
		return time.Time{}, false
	}
	n, err := strconv.ParseInt(s[:19], 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}, false
	}
	if _, err := hex.DecodeString(s[20:]); err != nil {
		return time.Time{}, false
	}
	return time.Unix(0, n), true
}

func pendingOfferInfo(e os.DirEntry) (name, ext string, until time.Time, ok bool) {
	if !strings.HasPrefix(e.Name(), offerPrefix) || !e.Type().IsRegular() {
		return
	}
	ext = filepath.Ext(e.Name())
	if ext != ".ready" && ext != ".claim" && ext != ".ok" {
		return
	}
	name = strings.TrimSuffix(e.Name(), ext)
	until, ok = offerExpiry(name)
	return
}

// A watchdog or process crash can interrupt waiter cleanup. Only sweep
// exact protocol filenames while holding pending-events.lock. A reader
// must never claim a live offer or resurrect an expired one.
func scanPendingOffers(dir string, collect bool) []pendingOffer {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var offers []pendingOffer
	now := time.Now()
	cleaned := 0
	for _, e := range entries {
		name, ext, until, ok := pendingOfferInfo(e)
		if !ok {
			continue
		}
		if now.Sub(until) > pendingCleanupGrace && cleaned < maxOffers {
			_ = os.Remove(filepath.Join(dir, e.Name()))
			cleaned++
			continue
		}
		if !collect || ext != ".ready" || !until.After(now) || until.Sub(now) > pendingWait {
			continue
		}
		offers = append(offers, pendingOffer{base: filepath.Join(dir, name), until: until})
		if len(offers) == maxOffers {
			break
		}
	}
	return offers
}

// Called only with pending-events.lock held. Read independently to bound
// lock time on systems where opening each small file is relatively slow.
func claimPendingOffers(dir, key, id string, signed bool) []pendingOffer {
	offers := scanPendingOffers(dir, true)
	if len(offers) == 0 {
		return nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil
	}
	defer root.Close()
	var wg sync.WaitGroup
	for i := range offers {
		o := &offers[i]
		wg.Go(func() {
			name := filepath.Base(o.base)
			receipt, err := pendingReceipt(dir, name, key, id, signed)
			if err != nil {
				return
			}
			o.ack = receipt
			if _, err := root.Lstat(name + ".claim"); !errors.Is(err, os.ErrNotExist) || root.Rename(name+".ready", name+".claim") != nil {
				return
			}
			_, f, _, err := workspace.OpenNonIgnoredRegularFile(root, dir, name+".claim", maxOfferBytes, nil)
			if err != nil {
				return
			}
			defer f.Close()
			raw, err := io.ReadAll(io.LimitReader(f, maxOfferBytes+1))
			if err != nil || len(raw) > maxOfferBytes || bytes.ContainsAny(raw, "\r\n") {
				return
			}
			if signed {
				var env signedPendingEventLine
				if json.Unmarshal(raw, &env) != nil || env.V != 1 || !workspace.VerifyHMAC(key, pendingOfferDomain+name, id, env.Raw, env.MAC) {
					return
				}
				raw = env.Raw
			}
			var ev schema.EventV2
			if json.Unmarshal(raw, &ev) != nil || ev.SchemaVersion != schema.SchemaVersion || ev.Prompt != "" {
				return
			}
			canonical, err := json.Marshal(ev)
			if err != nil || !bytes.Equal(canonical, raw) {
				return
			}
			o.line, _ = formatPendingEventLine(raw, key, id, signed)
		})
	}
	wg.Wait()
	valid := offers[:0]
	for _, o := range offers {
		if o.line != "" && time.Now().Before(o.until) {
			valid = append(valid, o)
		}
	}
	return valid
}
