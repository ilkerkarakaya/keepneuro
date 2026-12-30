package workspace

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	mathrand "math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ErrLockTimeout is returned when AcquireLock cannot obtain the lock before timeout.
var ErrLockTimeout = errors.New("lock acquisition timed out")

// ErrLockLost is returned when a lock holder detects its lock was reclaimed by another writer.
var ErrLockLost = errors.New("lock ownership lost")

// FileLock represents an acquired exclusive lock file with ownership verification.
type FileLock struct {
	path  string
	token string
	once  sync.Once
}

// StillOwned reports whether the lock file still exists and belongs to this handle.
func (l *FileLock) StillOwned() bool {
	if l == nil {
		return false
	}
	owned, err := lockOwnedBy(l.path, l.token)
	return err == nil && owned
}

// Touch refreshes the lock file mtime as a liveness heartbeat during long-running operations,
// only if this handle still owns the lock.
func (l *FileLock) Touch() bool {
	if !l.StillOwned() {
		return false
	}
	now := time.Now()
	return os.Chtimes(l.path, now, now) == nil
}

// Release removes the lock file if and only if this handle still owns it. Idempotent.
func (l *FileLock) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() { removeOwnedLock(l.path, l.token) })
}

// StaleLockAge is the threshold after which an abandoned lock file is reclaimed.
var StaleLockAge = 10 * time.Minute

// deadPIDLockGrace is the minimum age before a lock owned by a provably exited PID is reclaimed.
const deadPIDLockGrace = 2 * time.Second

var atomicWriteAndSyncFn = func(f *os.File, data []byte) error {
	if _, err := f.Write(data); err != nil {
		return err
	}
	return f.Sync()
}

// WriteFileAtomic writes data to path via a temp file in the same directory,
// syncing before atomic rename so existing contents are preserved on failure.
func WriteFileAtomic(path string, data []byte, perm fs.FileMode) error {
	return writeFileAtomic(path, data, perm, true)
}

// WriteFileAtomicNoSync performs an atomic same-directory temp-file rename without fsync.
// Intended for high-frequency ephemeral queues (e.g. pending-events.jsonl) where avoiding
// per-edit NTFS fsync latency preserves the <=75ms hook budget while still preventing torn writes.
func WriteFileAtomicNoSync(path string, data []byte, perm fs.FileMode) error {
	return writeFileAtomic(path, data, perm, false)
}

// WriteFileAtomicIfMatch performs an atomic temp-file write+fsync and invokes preRenameCheck
// immediately BEFORE the final rename (after all disk I/O and fsync have completed) so callers
// can re-verify an expected target digest without holding the check across fsync latency.
func WriteFileAtomicIfMatch(path string, data []byte, perm fs.FileMode, preRenameCheck func() error) error {
	return writeFileAtomicChecked(path, data, perm, true, preRenameCheck)
}

func writeFileAtomic(path string, data []byte, perm fs.FileMode, syncFile bool) error {
	return writeFileAtomicChecked(path, data, perm, syncFile, nil)
}

func writeFileAtomicChecked(path string, data []byte, perm fs.FileMode, syncFile bool, preRenameCheck func() error) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("target path must not be empty")
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".kn-tmp-*")
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(dir, 0700); mkErr != nil {
			return fmt.Errorf("create parent dir: %w", mkErr)
		}
		tmp, err = os.CreateTemp(dir, ".kn-tmp-*")
	}
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName, cleanup := tmp.Name(), true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if syncFile {
		if err := atomicWriteAndSyncFn(tmp, data); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("write temp file: %w", err)
		}
	} else {
		if _, err := tmp.Write(data); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("write temp file: %w", err)
		}
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	// A newly created Windows temp file already has its writable bit set.
	// Keep explicit permissions for durable files and POSIX umasks.
	if syncFile || runtime.GOOS != "windows" || perm != 0600 {
		if err := os.Chmod(tmpName, perm); err != nil {
			return fmt.Errorf("chmod temp file: %w", err)
		}
	}
	if preRenameCheck != nil {
		if err := preRenameCheck(); err != nil {
			return err
		}
	}
	if err := renameWithRetry(tmpName, path); err != nil {
		return fmt.Errorf("atomic rename: %w", err)
	}
	cleanup = false
	return nil
}

func renameWithRetry(src, dst string) error {
	attempts := 1
	if runtime.GOOS == "windows" {
		attempts = 5
	}
	var lastErr error
	for i := 0; i < attempts; i++ {
		if lastErr = os.Rename(src, dst); lastErr == nil {
			return nil
		}
		if runtime.GOOS == "windows" && errors.Is(lastErr, os.ErrPermission) {
			if lfi, lerr := os.Lstat(dst); lerr == nil && lfi.Mode()&os.ModeSymlink == 0 && lfi.Mode().IsRegular() {
				_ = os.Chmod(dst, 0o600)
			}
		}
		if i+1 < attempts {
			time.Sleep(time.Duration(i+1) * 10 * time.Millisecond)
		}
	}
	return lastErr
}

type lockMeta struct {
	PID       int    `json:"pid"`
	Host      string `json:"host,omitempty"`
	Token     string `json:"token"`
	CreatedAt string `json:"created_at"`
}

func currentLockHost() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(h)
}

// AcquireManagedLock creates an exclusive cross-platform lock file at lockPath
// and returns a FileLock supporting StillOwned checks prior to commit.
func AcquireManagedLock(lockPath string, timeout time.Duration) (*FileLock, error) {
	return acquireManagedLockWithAge(lockPath, timeout, StaleLockAge)
}

// AcquireLock creates an exclusive cross-platform lock file at lockPath,
// retrying with jitter until timeout and reclaiming stale locks older than StaleLockAge.
func AcquireLock(lockPath string, timeout time.Duration) (func(), error) {
	fl, err := AcquireManagedLock(lockPath, timeout)
	if err != nil {
		return nil, err
	}
	return fl.Release, nil
}

func acquireLockWithAge(lockPath string, timeout, staleAge time.Duration) (func(), error) {
	fl, err := acquireManagedLockWithAge(lockPath, timeout, staleAge)
	if err != nil {
		return nil, err
	}
	return fl.Release, nil
}

func acquireManagedLockWithAge(lockPath string, timeout, staleAge time.Duration) (*FileLock, error) {
	if strings.TrimSpace(lockPath) == "" {
		return nil, errors.New("lock path must not be empty")
	}
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, fmt.Errorf("create lock parent dir: %w", err)
	}

	token := randomHex(16)
	// Prepare the metadata before creating an externally visible lock. A hook
	// killed during hostname lookup or serialization leaves no empty file.
	host := currentLockHost()
	deadline := time.Now().Add(timeout)
	for {
		started := time.Now()
		payload, _ := json.Marshal(lockMeta{PID: os.Getpid(), Host: host, Token: token, CreatedAt: started.UTC().Format(time.RFC3339Nano)})
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, werr := f.Write(payload)
			if err := errors.Join(werr, f.Close()); err != nil {
				// A paused creator must not delete a replacement lock.
				removeOwnedLock(lockPath, token)
				return nil, fmt.Errorf("write lock metadata: %w", err)
			}
			lock := &FileLock{path: lockPath, token: token}
			if time.Since(started) >= deadPIDLockGrace {
				// A contender may have seen the incomplete lock and started
				// reclamation while this process was suspended. Freeing the path
				// now would let that contender remove the lock of a third process,
				// so wait for its decision and only then check who owns the path.
				if !waitForReclaim(lockPath) || !lock.StillOwned() {
					lock.Release()
					return nil, ErrLockLost
				}
			}
			return lock, nil
		}
		if !errors.Is(err, os.ErrExist) {
			if runtime.GOOS == "windows" && errors.Is(err, os.ErrPermission) && time.Until(deadline) > 0 {
				time.Sleep(5 * time.Millisecond)
				continue
			}
			return nil, fmt.Errorf("open lock file %q: %w", lockPath, err)
		}

		if isLockStale(lockPath, staleAge) && reclaimStaleLock(lockPath, staleAge) {
			continue
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("acquire lock %q: %w", lockPath, ErrLockTimeout)
		}
		time.Sleep(min(time.Duration(5+mathrand.IntN(11))*time.Millisecond, remaining))
	}
}

func isLockStale(lockPath string, staleAge time.Duration) bool {
	if staleAge <= 0 {
		return false
	}
	fi, err := os.Lstat(lockPath)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 4096 {
		return false
	}
	// Even a confirmed dead owner gets a grace period. Avoid opening a
	// freshly created lock in every contender while its owner releases it.
	if time.Since(fi.ModTime()) < min(staleAge, deadPIDLockGrace) {
		return false
	}
	f, err := os.Open(lockPath)
	if err != nil {
		return false
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(fi, opened) || !opened.Mode().IsRegular() || opened.ModTime() != fi.ModTime() {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || int64(len(data)) != fi.Size() {
		return false
	}
	// Crashes can leave the O_EXCL file empty or partway through a
	// single metadata write. Valid but unfamiliar formats keep the long TTL.
	if !json.Valid(data) {
		return true
	}
	{
		var meta lockMeta
		if json.Unmarshal(data, &meta) == nil && meta.CreatedAt != "" {
			ts, perr := time.Parse(time.RFC3339Nano, meta.CreatedAt)
			if perr != nil {
				ts, perr = time.Parse(time.RFC3339, meta.CreatedAt)
			}
			curHost := currentLockHost()
			differentHost := meta.Host != "" && curHost != "" && !strings.EqualFold(meta.Host, curHost)
			if !differentHost && meta.PID > 0 && meta.PID != os.Getpid() {
				if processAlive(meta.PID) {
					// Never steal an active lock owned by another live process on the same host
					// solely because the lock aged past staleAge.
					return false
				}
				if perr == nil && time.Since(ts) >= deadPIDLockGrace {
					return true
				}
			}
		}
	}
	return time.Since(fi.ModTime()) >= staleAge
}

// AbandonedProjectLocks reports only known lock names. Diagnostics must not
// acquire, remove or refresh any lock, or expose metadata from another owner.
func AbandonedProjectLocks(stateDir, root string) []string {
	var stale []string
	check := func(dir, name string) {
		if isLockStale(filepath.Join(dir, name), StaleLockAge) {
			stale = append(stale, name)
		}
	}
	for _, name := range []string{"pending-events.lock", "queue-process.lock", "memory-auto.lock", "sync.lock", "usage-recover.lock", "memory.lock", "ownership.lock", "ingest.lock"} {
		check(stateDir, name)
	}
	if base, err := StateBaseForStateDir(stateDir); err == nil {
		id := ProjectID(root)
		check(filepath.Join(base, "locks"), "lifecycle-"+id+".lock")
		check(filepath.Join(base, "meta", id), "ingest.lock")
	}
	return stale
}

// reclaimStaleLock serializes stale-lock reclamation behind an exclusive .reclaim
// sidecar lock and re-verifies staleness inside the critical section to eliminate TOCTOU races.
func reclaimStaleLock(lockPath string, staleAge time.Duration) bool {
	reclaimPath := lockPath + ".reclaim"
	rf, err := os.OpenFile(reclaimPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			reclaimStaleAge := min(staleAge, 30*time.Second)
			if reclaimStaleAge > 0 {
				if fi, serr := os.Stat(reclaimPath); serr == nil && time.Since(fi.ModTime()) >= reclaimStaleAge {
					_ = os.Remove(reclaimPath)
				}
			}
		}
		return false
	}
	_ = rf.Close()
	defer removeFileWithRetry(reclaimPath)

	if !isLockStale(lockPath, staleAge) {
		return false
	}
	return removeFileWithRetry(lockPath)
}

// waitForReclaim reports whether no reclamation is in progress. A reclaimer
// holds the sidecar only while it checks and removes one file.
func waitForReclaim(lockPath string) bool {
	for deadline := time.Now().Add(time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Lstat(lockPath + ".reclaim"); errors.Is(err, os.ErrNotExist) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

func removeFileWithRetry(p string) bool {
	for i := 0; i < 25; i++ {
		if err := os.Remove(p); err == nil || errors.Is(err, os.ErrNotExist) {
			return true
		}
		time.Sleep(time.Duration(2+i) * time.Millisecond)
	}
	return false
}

func removeOwnedLock(lockPath, token string) {
	for i := 0; i < 25; i++ {
		owned, err := lockOwnedBy(lockPath, token)
		if errors.Is(err, os.ErrNotExist) || (err == nil && !owned) {
			return
		}
		if err == nil && owned {
			if rerr := os.Remove(lockPath); rerr == nil || errors.Is(rerr, os.ErrNotExist) {
				return
			}
		}
		time.Sleep(time.Duration(2+i) * time.Millisecond)
	}
}

func lockOwnedBy(lockPath, token string) (bool, error) {
	data, err := os.ReadFile(lockPath)
	if err != nil {
		return false, err
	}
	var meta lockMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return false, err
	}
	return meta.Token == token, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
