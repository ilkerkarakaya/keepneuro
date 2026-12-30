package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/telemetry"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func TestPendingWriterReportsUnconfirmedHook(t *testing.T) {
	root, state, _ := setupTestProject(t, true)
	u, err := telemetry.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	ctx := context.Background()
	lock, err := workspace.AcquireLock(filepath.Join(state, "pending-events.lock"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer lock()
	for i := range 2 {
		var out bytes.Buffer
		raw := strings.NewReader(`{"session_id":"private-session","tool_name":"Write","tool_input":{"file_path":"private-file.txt"}}`)
		if err := HandleHook(ctx, "claude", "PostToolUse", root, raw, &out); err != nil || out.Len() != 0 {
			t.Fatalf("noisy hook: %v bytes=%d", err, out.Len())
		}
		lock()
		s, err := u.Summary(ctx)
		if err != nil || s.QueueUnconfirmed != 1 || s.TurnsAbstained != 0 || len(s.AbstainReasons) != 0 || s.Sessions != 0 {
			t.Fatalf("attempt %d: unexpected usage %+v %v", i, s, err)
		}
	}
	events, err := DrainPendingEvents(state)
	if err != nil || len(events) != 1 {
		t.Fatalf("delivered=%d err=%v", len(events), err)
	}
}

func TestPendingWriterRejectsInvalidOffers(t *testing.T) {
	dir := testutil.TempDir(t)
	key, err := workspace.GenerateHMACKey()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(schema.EventV2{SchemaVersion: schema.SchemaVersion, SessionID: "invalid"})
	future := time.Now().Add(170 * time.Millisecond)
	name := func(i int, expiry time.Time) string { return fmt.Sprintf(".kn-event-%d-%032x", expiry.UnixNano(), i) }
	write := func(n, line string) {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(line), 0600); err != nil {
			t.Fatal(err)
		}
	}
	normal, _ := formatPendingEventLine(raw, key, "p", true)
	write(name(0, future)+".ready", string(raw))
	write(name(1, future)+".ready", normal)
	other, _ := formatPendingOffer(raw, key, "p", name(2, future), true)
	write(name(3, future)+".ready", other)
	foreign, _ := formatPendingOffer(raw, key, "different-project", name(4, future), true)
	write(name(4, future)+".ready", foreign)
	old := name(5, time.Now().Add(-time.Minute*2))
	for _, ext := range []string{".ready", ".claim", ".ok", ".txt"} {
		write(old+ext, "old")
	}
	if got := claimPendingOffers(dir, key, "p", true); len(got) != 0 {
		t.Errorf("accepted invalid offer count=%d", len(got))
	}
	for _, ext := range []string{".ready", ".claim", ".ok"} {
		if _, err := os.Stat(filepath.Join(dir, old+ext)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("stale %s: %v", ext, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, old+".txt")); err != nil {
		t.Error(err)
	}
}

// Hold the same lock as a separate writer. The waiter must return success
// after a committed handoff even while this writer still owns the lock.
func TestPendingWriterHandoff(t *testing.T) {
	for _, failure := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail=%v", failure), func(t *testing.T) {
			state := testutil.TempDir(t)
			unlock, err := workspace.AcquireLock(filepath.Join(state, "pending-events.lock"), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			done := make(chan error, 1)
			go func() {
				done <- QueueEvent(state, schema.EventV2{EventType: "post_tool_use", SessionID: "other", ToolName: "Write", Prompt: "DO_NOT_PERSIST"})
			}()
			deadline := time.Now().Add(time.Second)
			found := false
			for time.Now().Before(deadline) {
				matches, _ := filepath.Glob(filepath.Join(state, ".kn-event-*.ready"))
				if len(matches) == 1 {
					raw, e := os.ReadFile(matches[0])
					if e != nil || strings.Contains(string(raw), "DO_NOT_PERSIST") {
						t.Errorf("unsafe staged event: %v", e)
					}
					found = true
					break
				}
				select {
				case e := <-done:
					t.Fatalf("no handoff: %v", e)
				default:
				}
				time.Sleep(time.Millisecond)
			}
			if !found {
				t.Fatal("no pending handoff")
			}
			if failure {
				if err := os.Mkdir(filepath.Join(state, PendingEventsFile), 0700); err != nil {
					t.Fatal(err)
				}
			}
			leader := pendingWrite{ctx: context.Background(), raw: []byte("{\"session_id\":\"first\"}"), result: make(chan error, 1)}
			err = appendPendingBatch(state, []pendingWrite{leader}, "", "", false)
			waitErr := <-done
			unlock()
			if failure {
				if err == nil || waitErr == nil {
					t.Fatalf("false success %v %v", err, waitErr)
				}
			} else {
				if err != nil || waitErr != nil {
					t.Fatalf("publication: %v waiter: %v", err, waitErr)
				}
				got, e := DrainPendingEvents(state)
				if e != nil || len(got) != 2 || got[0].SessionID != "first" || got[1].SessionID != "other" {
					t.Fatalf("handoff: %+v %v", got, e)
				}
			}
			matches, _ := filepath.Glob(filepath.Join(state, ".kn-event-*"))
			if len(matches) > 0 {
				t.Fatalf("leaked handoff files %v", matches)
			}
		})
	}
}

func TestPendingWriterTimeoutDoesNotReplay(t *testing.T) {
	dir := testutil.TempDir(t)
	unlock, err := workspace.AcquireLock(filepath.Join(dir, "pending-events.lock"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	err = QueueEvent(dir, schema.EventV2{SessionID: "expired"})
	unlock()
	if !errors.Is(err, workspace.ErrLockTimeout) {
		t.Fatalf("expected timeout, got %v", err)
	}
	if err := QueueEvent(dir, schema.EventV2{SessionID: "next"}); err != nil {
		t.Fatal(err)
	}
	got, e := DrainPendingEvents(dir)
	if e != nil || len(got) != 1 || got[0].SessionID != "next" {
		t.Fatalf("stale event: %+v %v", got, e)
	}
}

func TestPendingWriterCleanupAfterCrash(t *testing.T) {
	dir := testutil.TempDir(t)
	base := func(until time.Time) string {
		return filepath.Join(dir, fmt.Sprintf(".kn-event-%d-%032x", until.UnixNano(), 0))
	}
	old := base(time.Now().Add(-time.Minute * 2))
	live := base(time.Now().Add(time.Second))
	keep := []string{old + ".note", live + ".ready", live + ".claim", live + ".ok", filepath.Join(dir, ".kn-event-other.ready")}
	remove := []string{old + ".ready", old + ".claim", old + ".ok"}
	for _, p := range append(keep, remove...) {
		if err := os.WriteFile(p, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if ev, _, err := peekPendingEvents(dir); err != nil || len(ev) > 0 {
		t.Fatalf("peek: %+v, %v", ev, err)
	}
	for _, p := range keep {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("removed unrelated or live file: %v", err)
		}
	}
	for _, p := range remove {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("stale %q survived: %v", p, err)
		}
	}
}

func TestPendingWriterDeinitLeavesUnrelatedFiles(t *testing.T) {
	dir := testutil.TempDir(t)
	old := fmt.Sprintf(".kn-event-%d-%032x", time.Now().Add(-time.Minute).UnixNano(), 1)
	files := []string{old + ".ready", old + ".claim", old + ".ok", old + ".md", ".kn-event-note.ready"}
	for _, p := range files {
		if err := os.WriteFile(filepath.Join(dir, p), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, apply := range []bool{false, true} {
		var rep DeinitReport
		if err := cleanRuntimeState(dir, apply, false, true, &rep); err != nil {
			t.Fatal(err)
		}
		for i, p := range files {
			_, err := os.Lstat(filepath.Join(dir, p))
			if apply && i < 3 {
				if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("left %s", p)
				}
			} else if err != nil {
				t.Error(err)
			}
		}
	}
}

func TestPendingWriterSignedHandoff(t *testing.T) {
	dir := testutil.TempDir(t)
	key, err := workspace.GenerateHMACKey()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(schema.EventV2{SchemaVersion: schema.SchemaVersion, SessionID: "valid"})
	if err != nil {
		t.Fatal(err)
	}
	var line string
	var claims []pendingOffer
	// An offer is only valid for pendingWait. A slow machine can need longer
	// than that to write and claim it, so try again with a new one.
	for i := 1; i <= 20; i++ {
		until := time.Now().Add(pendingWait)
		name := fmt.Sprintf(".kn-event-%d-%032x", until.UnixNano(), i)
		if line, err = formatPendingOffer(raw, key, "p", name, true); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".ready"), []byte(line), 0600); err != nil {
			t.Fatal(err)
		}
		claims = claimPendingOffers(dir, key, "p", true)
		if len(claims) != 0 || time.Now().Before(until) {
			break
		}
	}
	want, err := formatPendingEventLine(raw, key, "p", true)
	if err != nil || len(claims) != 1 || claims[0].line != want || line == want {
		t.Fatalf("valid handoff: %v, count=%d", err, len(claims))
	}
	if _, err := os.Stat(claims[0].ack); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("receipt before commit: %v", err)
	}
	if again := claimPendingOffers(dir, key, "p", true); len(again) != 0 {
		t.Error("duplicate claim")
	}
}
