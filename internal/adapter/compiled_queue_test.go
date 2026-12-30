package adapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

// This opt-in stress test uses real, separate CLI processes. The in-process
// test alone cannot observe contention between independent hook instances.
func TestCompiledParallelEventDelivery(t *testing.T) {
	mode := os.Getenv("KEEPNEURO_RUN_HOOK_BURST")
	if mode != "1" && mode != "matrix" && mode != "capacity" && mode != "recovery" {
		t.Skip("set KEEPNEURO_RUN_HOOK_BURST=1 for 128 processes, matrix for 512, or capacity for near-full queues")
	}
	bin := filepath.Join(testutil.TempDir(t), "kn.exe")
	build := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", bin, "../../cmd/kn")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	if runtime.GOOS == "windows" {
		// An exited process can leave its executable mapped briefly. Retry
		// removal of this binary only. TempDir still checks final cleanup.
		t.Cleanup(func() {
			for _, delay := range []time.Duration{10, 25, 50, 100, 200} {
				if err := os.Remove(bin); !errors.Is(err, os.ErrPermission) {
					return
				}
				time.Sleep(delay * time.Millisecond)
			}
		})
	}
	workers := []int{16}
	if mode == "matrix" {
		workers = []int{1, 4, 8, 16}
	}
	for _, storage := range []string{"external", "project"} {
		t.Run(storage, func(t *testing.T) {
			isolateMachineStateBase(t)
			for _, name := range []string{"KEEPNEURO_OFF", "KEEPNEURO_AUTONOMY", "KEEPNEURO_DEBUG", "OneDrive", "OneDriveConsumer", "OneDriveCommercial"} {
				t.Setenv(name, "")
			}
			if storage == "external" {
				t.Setenv("KEEPNEURO_STATE_DIR", testutil.TempDir(t))
			}
			root := testutil.TempDir(t)
			r, err := Init(context.Background(), root, InitOpts{Harnesses: []string{"none"}, BinaryPath: bin})
			if err != nil || r.StateMode != storage {
				t.Fatalf("init %s: %v (%s)", storage, err, r.StateMode)
			}
			if _, err := SyncWorkspace(context.Background(), root, false, nil); err != nil {
				t.Fatal(err)
			}
			if mode == "recovery" {
				for _, body := range []string{"", `{"pid":`} {
					lock := filepath.Join(r.StateDir, "pending-events.lock")
					if err := os.WriteFile(lock, []byte(body), 0600); err != nil {
						t.Fatal(err)
					}
					past := time.Now().Add(-3 * time.Second)
					if err := os.Chtimes(lock, past, past); err != nil {
						t.Fatal(err)
					}
					checkCompiledBurst(t, bin, root, r.StateDir, 1, len(body))
				}
				return
			}
			for _, w := range workers {
				for round := range 4 {
					t.Run(fmt.Sprintf("%d-%d", w, round), func(t *testing.T) {
						checkCompiledBurst(t, bin, root, r.StateDir, w, round)
					})
				}
			}
		})
	}
}

func checkCompiledBurst(t *testing.T, bin, root, state string, workers, round int) {
	n := 16
	if os.Getenv("KEEPNEURO_RUN_HOOK_BURST") == "recovery" {
		n = 20
	}
	seeded := 0
	if os.Getenv("KEEPNEURO_RUN_HOOK_BURST") == "capacity" {
		seeded = MaxPendingEvents - n
		secret, id, signed, err := workspace.ProjectHMACKey(state, "")
		if err != nil {
			t.Fatal(err)
		}
		var seed bytes.Buffer
		for i := range seeded {
			raw, err := json.Marshal(schema.EventV2{SchemaVersion: schema.SchemaVersion, SessionID: fmt.Sprintf("prior-%d", i), EventType: "post_tool_use", Harness: "claude", ToolName: "Write", Cwd: root, ChangedPaths: []string{"prior.md"}})
			if err != nil {
				t.Fatal(err)
			}
			line, err := formatPendingEventLine(raw, secret, id, signed)
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&seed, line)
		}
		if err := os.WriteFile(filepath.Join(state, PendingEventsFile), seed.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	expected := make(map[string]string, n)
	sessions := make(map[string]string, n)
	var jobs []*exec.Cmd
	for i := range n {
		session := fmt.Sprintf("write-%d-%d-%d", workers, round, i)
		name := session + ".md"
		data := []byte("Document " + session + "\n")
		if err := os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
			t.Fatal(err)
		}
		expected[name] = fmt.Sprintf("%x", sha256.Sum256(data))
		sessions[session] = name
		c := exec.Command(bin, "hook", "claude", "PostToolUse", "--root", root)
		c.Dir = root
		c.Stdin = bytes.NewBufferString(fmt.Sprintf("{\"session_id\":%q,\"tool_name\":\"Write\",\"tool_input\":{\"file_path\":%q}}", session, name))
		jobs = append(jobs, c)
	}
	var ready, done sync.WaitGroup
	ready.Add(n)
	done.Add(n)
	begin := make(chan struct{})
	slots := make(chan struct{}, workers)
	for _, c := range jobs {
		go func() {
			defer done.Done()
			ready.Done()
			<-begin
			slots <- struct{}{}
			defer func() { <-slots }()
			if out, err := c.CombinedOutput(); err != nil || len(out) != 0 {
				t.Errorf("hook: %v output bytes=%d", err, len(out))
			}
		}()
	}
	ready.Wait()
	start := time.Now()
	close(begin)
	done.Wait()
	duration := time.Since(start)
	if paths, err := filepath.Glob(filepath.Join(state, ".kn-event-*")); err != nil || len(paths) > 0 {
		t.Errorf("handoff files left after processes exited: %d, %v", len(paths), err)
	}
	events, lines, err := peekPendingEvents(state)
	if err != nil {
		t.Fatal(err)
	}
	for i, e := range events {
		if i < seeded {
			if e.SessionID != fmt.Sprintf("prior-%d", i) {
				t.Fatalf("queue prefix changed at %d", i)
			}
			continue
		}
		if len(e.ChangedPaths) != 1 || e.ChangedPaths[0] != sessions[e.SessionID] {
			t.Errorf("unexpected event for %q", e.SessionID)
		}
		delete(sessions, e.SessionID)
	}
	t.Logf("delivered=%d/%d authenticated=%d raw=%d elapsed=%v", n-len(sessions), n, len(events), len(lines), duration)
	if len(sessions) != 0 || len(events) != n+seeded || len(lines) != n+seeded {
		t.Errorf("incomplete or duplicate event set: missing %d", len(sessions))
	}
	ctx := context.Background()
	rep, err := SyncWorkspaceWithOpts(ctx, root, SyncOpts{Incremental: true})
	if err != nil || rep.EventsProcessed != n+seeded {
		t.Errorf("processed=%d: %v", rep.EventsProcessed, err)
	}
	s, err := index.OpenReadOnly(state, root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if bad, err := s.VerifyIndexedPathHashes(ctx, expected); err != nil || len(bad) != 0 {
		t.Errorf("incorrect indexed paths=%d: %v", len(bad), err)
	}
	if _, left, err := peekPendingEvents(state); err != nil || len(left) != 0 {
		t.Fatalf("remaining events=%d: %v", len(left), err)
	}
}
