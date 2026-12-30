package adapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/telemetry"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func TestDoctorDetectsMissingSignedJournal(t *testing.T) {
	isolateMachineStateBase(t)
	root := testutil.TempDir(t)
	seedV260Repo(t, root)
	ctx := context.Background()
	opts := InitOpts{Harnesses: []string{"none"}}
	rep, err := Init(ctx, root, opts)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(rep.StateDir) != ".local" {
		t.Fatalf("expected project state, got %q", rep.StateDir)
	}
	queue := func(session, rule string) {
		t.Helper()
		if err := QueueEvent(rep.StateDir, schema.EventV2{EventType: "user_rule_candidate", Harness: "claude", SessionID: session, MessageRole: "user", RuleText: rule}); err != nil {
			t.Fatal(err)
		}
	}
	queue("one", "Rule: In this repo always run go vet before commit.")
	if r, err := SyncWorkspace(ctx, root, false, nil); err != nil || len(r.MemoryWritten) != 1 {
		t.Fatalf("first sync %v %v", r, err)
	}
	if err := os.Rename(rep.StateDir, filepath.Join(testutil.TempDir(t), "saved-state")); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncWorkspace(ctx, root, false, nil); err != nil {
		t.Fatalf("index recovery: %v", err)
	}
	queue("two", "Rule: In this repo always run gofmt before commit.")
	if _, err := SyncWorkspace(ctx, root, false, nil); err == nil {
		t.Fatal("processed with missing journal")
	}
	check, err := telemetry.RunDoctor(ctx, root, rep.StateDir)
	if err != nil || check.Healthy || !strings.Contains(strings.Join(check.Issues, " "), "journal unavailable") {
		t.Fatalf("doctor %v %v", check.Issues, err)
	}
	if _, err := Init(ctx, root, opts); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{1, 0} {
		r, err := SyncWorkspace(ctx, root, false, nil)
		if err != nil || len(r.MemoryWritten) != want {
			t.Fatalf("want %d after repair, got %+v %v", want, r, err)
		}
	}
}

func TestStopIndexesShellAndEdit(t *testing.T) {
	root, _, _ := setupTestProject(t, true)
	ctx := context.Background()
	if _, e := SyncWorkspace(ctx, root, false, nil); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(root, "BashFile.md"), []byte("MoonSignalDatabase handles all writes."), 0644); e != nil {
		t.Fatal(e)
	}
	hook := func(event, p string) string {
		var out bytes.Buffer
		if e := HandleHook(ctx, "claude", event, root, strings.NewReader(p), &out); e != nil {
			t.Fatal(e)
		}
		return out.String()
	}
	hook("PostToolUse", `{"session_id":"q","tool_name":"Bash","tool_input":{"command":"generate-docs"}}`)
	hook("PostToolUse", `{"session_id":"q","tool_name":"Edit","tool_input":{"file_path":"internal/auth/token.go"}}`)
	if _, e := SyncWorkspaceWithOpts(ctx, root, SyncOpts{Incremental: true}); e != nil {
		t.Fatal(e)
	}
	if got := hook("UserPromptSubmit", `{"session_id":"r","prompt":"How does MoonSignalDatabase handle writes?"}`); !strings.Contains(got, "BashFile.md") {
		t.Errorf("missing new file: %q", got)
	}
}
func TestClaudePassRequiresCompletion(t *testing.T) {
	for _, raw := range []string{"", "null", `{"stdout":"ok","stderr":"","interrupted":false}`, `{"exit_code":0,"backgroundTaskId":"bg"}`, `{"status":"success","backgroundOutputPath":"tmp"}`} {
		if isClaudeBashResponseCleanPass(json.RawMessage(raw), false) {
			t.Errorf("accepted incomplete result %q", raw)
		}
	}
	if !isClaudeBashResponseCleanPass(nil, true) {
		t.Error("explicit successful top-level exit code rejected")
	}
}
func TestDeinitAfterMove(t *testing.T) {
	base := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", filepath.Join(base, "state"))
	root := filepath.Join(base, "before")
	if err := os.MkdirAll(filepath.Join(root, ".claude"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("Team policy\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".claude", "settings.local.json"), []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"user-tool"}]}]}}`), 0644); err != nil {
		t.Fatal(err)
	}
	initProject := func() {
		t.Helper()
		if _, e := Init(context.Background(), root, InitOpts{Harnesses: []string{"claude"}, ProjectHooks: true, AgentsBridge: true}); e != nil {
			t.Fatal(e)
		}
	}
	initProject()
	dest := filepath.Join(base, "after")
	if err := os.Rename(root, dest); err != nil {
		t.Fatal(err)
	}
	root = dest
	initProject()
	for _, apply := range []bool{false, true} {
		if _, err := Deinit(root, apply); err != nil {
			t.Fatal(err)
		}
		b, e := os.ReadFile(filepath.Join(root, "AGENTS.md"))
		if e != nil {
			t.Fatal(e)
		}
		if apply && string(b) != "Team policy\n" {
			t.Errorf("bridge mismatch: %q", b)
		}
		b, e = os.ReadFile(filepath.Join(root, ".claude", "settings.local.json"))
		if e != nil {
			t.Fatal(e)
		}
		if !bytes.Contains(b, []byte("user-tool")) || bytes.Contains(b, []byte("UserPromptSubmit")) == apply {
			t.Errorf("hook mismatch apply=%v", apply)
		}
	}
}

func TestParallelEventDelivery(t *testing.T) {
	for _, mode := range []string{"external", "project"} {
		t.Run(mode, func(t *testing.T) {
			var root, state string
			if mode == "project" {
				isolateMachineStateBase(t)
				root = testutil.TempDir(t)
				seedV260Repo(t, root)
				rep, err := Init(context.Background(), root, InitOpts{Harnesses: []string{"none"}})
				if err != nil {
					t.Fatal(err)
				}
				state = rep.StateDir
				if filepath.Base(state) != ".local" {
					t.Fatalf("expected signed queue, got %s", state)
				}
			} else {
				root, state, _ = setupTestProject(t, true)
			}
			if _, err := SyncWorkspace(context.Background(), root, false, nil); err != nil {
				t.Fatal(err)
			}
			for _, workers := range []int{1, 4, 8, 16} {
				t.Run(fmt.Sprint(workers), func(t *testing.T) { verifyParallelDelivery(t, root, state, workers) })
			}
		})
	}
}

func verifyParallelDelivery(t *testing.T, root, state string, workers int) {
	const n = 16
	paths := make([]string, n)
	expected := make(map[string]string, n)
	for i := range paths {
		paths[i] = fmt.Sprintf("Doc%02d-%02d.md", workers, i)
		data := []byte(fmt.Sprintf("NewPolicy%02d", i))
		expected[paths[i]] = fmt.Sprintf("%x", sha256.Sum256(data))
		if err := os.WriteFile(filepath.Join(root, paths[i]), data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	unlock, err := workspace.AcquireLock(filepath.Join(state, "pending-events.lock"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// Model temporary contention on the shared writer lock.
	var ready sync.WaitGroup
	ready.Add(n)
	start := make(chan struct{})
	done := make(chan error, n)
	limit := make(chan struct{}, workers)
	for i, path := range paths {
		go func() {
			ready.Done()
			<-start
			limit <- struct{}{}
			defer func() { <-limit }()
			ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
			defer cancel()
			done <- QueueEventContext(ctx, state, schema.EventV2{EventType: "post_tool_use", SessionID: fmt.Sprint(i), ToolName: "Write", ChangedPaths: []string{path}})
		}()
	}
	ready.Wait()
	close(start)
	time.Sleep(65 * time.Millisecond)
	unlock()
	for range n {
		if err := <-done; err != nil {
			t.Errorf("queue: %v", err)
		}
	}
	events, _, err := peekPendingEvents(state)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, ev := range events {
		seen[ev.SessionID] = true
	}
	if len(seen) != n || len(events) != n {
		t.Fatalf("wanted %d unique events, got %d of %d", n, len(seen), len(events))
	}
	rep, err := SyncWorkspaceWithOpts(context.Background(), root, SyncOpts{Incremental: true})
	if err != nil || rep.IndexStats.Indexed != n {
		t.Fatalf("index: %+v, %v", rep.IndexStats, err)
	}
	store, err := index.OpenReadOnly(state, root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if missing, err := store.VerifyIndexedPathHashes(context.Background(), expected); err != nil || len(missing) != 0 {
		t.Fatalf("missing indexed paths %v: %v", missing, err)
	}
}
func TestMemoryLockTimeoutKeepsQueuedEvent(t *testing.T) {
	root, state, _ := setupTestProject(t, true)
	if err := QueueEvent(state, schema.EventV2{SessionID: "replay", EventType: "user_rule_candidate", MessageRole: "user", RuleText: "Rule: In this repo always run gofmt before commit."}); err != nil {
		t.Fatal(err)
	}
	unlock, err := workspace.AcquireLock(filepath.Join(state, "memory-auto.lock"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = SyncWorkspace(context.Background(), root, false, nil)
	unlock()
	if !errors.Is(err, workspace.ErrLockTimeout) {
		t.Fatalf("expected forced contention, got %v", err)
	}
	events, _, err := peekPendingEvents(state)
	if err != nil || len(events) != 1 {
		t.Fatalf("expected one retained event, got %d: %v", len(events), err)
	}
	for _, want := range []int{1, 0} {
		r, err := SyncWorkspace(context.Background(), root, false, nil)
		if err != nil || r.EventsProcessed != want || len(r.MemoryWritten) != want {
			t.Fatalf("replay want %d, got %+v %v", want, r, err)
		}
	}
}

func TestExpiredQueueDeadline(t *testing.T) {
	_, state, _ := setupTestProject(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := QueueEventContext(ctx, state, schema.EventV2{SessionID: "expired", ToolName: "Write"}); err == nil {
		t.Fatal("queued an expired request")
	}
}
