package adapter

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/telemetry"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestHandleHookRecoversPanicWithoutCrashingOrBlocking(t *testing.T) {
	prev := hookExecuteTestHook
	hookExecuteTestHook = func() { panic("simulated hook panic") }
	defer func() { hookExecuteTestHook = prev }()

	var out bytes.Buffer
	err := HandleHook(context.Background(), "claude", "UserPromptSubmit", testutil.TempDir(t), strings.NewReader(`{"session_id":"s1","prompt":"hello"}`), &out)
	if err != nil {
		t.Fatalf("HandleHook must fail open (nil error) on panic, got: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("HandleHook must emit 0 bytes on panic, got %q", out.String())
	}
}

func TestHandleHookWatchdogTimeoutNeverRecordsPhantomDelivery(t *testing.T) {
	root, stateDir, _ := setupTestProject(t, true)
	prevWatchdog := hookWatchdog
	prevBeforeReserve := hookBeforeReserveTestHook
	hookWatchdog = 60 * time.Millisecond
	hookBeforeReserveTestHook = func() { time.Sleep(85 * time.Millisecond) }
	defer func() {
		hookWatchdog = prevWatchdog
		hookBeforeReserveTestHook = prevBeforeReserve
	}()

	payload := `{"session_id":"phantom-sess","turn_id":"t1","prompt":"Why do we rotate refresh tokens in ValidateSessionToken?"}`
	var out bytes.Buffer
	if err := HandleHook(context.Background(), "claude", "UserPromptSubmit", root, strings.NewReader(payload), &out); err != nil {
		t.Fatalf("HandleHook timeout returned err: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected empty stdout on watchdog timeout, got %q", out.String())
	}
	// Allow worker goroutine to settle after timeout.
	time.Sleep(120 * time.Millisecond)

	// Verify usage.sqlite3 did NOT record a phantom delivery!
	u, err := telemetry.Open(stateDir)
	if err != nil {
		t.Fatalf("telemetry.Open: %v", err)
	}
	defer u.Close()
	deliv, err := u.DeliveredMap(context.Background(), "phantom-sess")
	if err != nil {
		t.Fatalf("DeliveredMap: %v", err)
	}
	if len(deliv) != 0 {
		t.Fatalf("phantom delivery recorded after watchdog timeout: %+v", deliv)
	}
}

func TestHandleHookUntrustedRepoCreatesZeroStateDirectories(t *testing.T) {
	untrustedRoot := testutil.TempDir(t)
	stateBase := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

	var out bytes.Buffer
	if err := HandleHook(context.Background(), "claude", "UserPromptSubmit", untrustedRoot, strings.NewReader(`{"session_id":"u1","prompt":"Why is WAL used?"}`), &out); err != nil {
		t.Fatalf("HandleHook untrusted err: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected 0 bytes on untrusted repo, got %q", out.String())
	}
	projectsDir := filepath.Join(stateBase, "projects")
	if entries, err := os.ReadDir(projectsDir); err == nil && len(entries) > 0 {
		t.Fatalf("untrusted hook created empty project state dir(s): %v", entries)
	}
}

// A hook that ran out of time is over for the assistant. Its leftover work
// must not start a process.
func TestHookStartsNoSyncAfterItsDeadline(t *testing.T) {
	started := 0
	triggerBgSyncTestHook = func(string) { started++ }
	t.Cleanup(func() { triggerBgSyncTestHook = nil })
	late, inTime := &hookGate{timedOut: true}, &hookGate{}
	late.startBgSync("p")
	late.waitBgStart()
	if started != 0 {
		t.Fatal("a sync started after the deadline")
	}
	inTime.startBgSync("p")
	inTime.waitBgStart()
	if started != 1 {
		t.Fatal("no sync started in time")
	}
}
