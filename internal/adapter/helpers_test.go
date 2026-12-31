package adapter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

// Shorter call forms used only by the tests of this package.

// DrainPendingEvents reads and clears queued events from <stateDir>/pending-events.jsonl.
func DrainPendingEvents(stateDir string) ([]schema.EventV2, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, errors.New("stateDir must not be empty")
	}
	unlock, err := workspace.AcquireLock(filepath.Join(stateDir, "pending-events.lock"), 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer unlock()
	qPath := filepath.Join(stateDir, PendingEventsFile)
	lines, rerr := readNonEmptyLinesStrict(qPath)
	if rerr != nil {
		return nil, fmt.Errorf("read pending queue: %w", rerr)
	}
	if len(lines) == 0 {
		_ = os.Remove(qPath)
		return nil, nil
	}
	events, _, _, _, perr := parseEventLinesAuthenticated(stateDir, lines)
	if perr != nil {
		return nil, perr
	}
	_ = os.Remove(qPath)
	return events, nil
}

// HandleHook runs a harness hook under a hard 250ms watchdog, failing open (nil, empty stdout)
// on any error, panic, untrusted repo, cfg.Off, timeout, blocked stdin, or busy lock.
// Buffer ownership is isolated inside the worker goroutine and delivery commits are coordinated
// with hookGate so timeouts never record phantom deliveries in usage.sqlite3.
func HandleHook(ctx context.Context, harness, event, projectRoot string, stdin io.Reader, stdout io.Writer) error {
	return HandleHookWithRegistration(ctx, harness, event, projectRoot, "", stdin, stdout)
}

// InstallGlobalHooks registers user-level KeepNeuro hooks for the requested harnesses with
// symlink checks, atomic writes, exact pre-edit backups, and global ownership tracking.
func InstallGlobalHooks(harnesses []string, explicitBin string) (installed []string, modifiedPaths []string, warnings []string, err error) {
	installed, modifiedPaths, warnings, commitFn, rollbackFn, err := InstallGlobalHooksTransactional(harnesses, explicitBin)
	if err != nil {
		return installed, modifiedPaths, warnings, err
	}
	if cerr := commitFn(); cerr != nil {
		_ = rollbackFn()
		return nil, nil, warnings, cerr
	}
	return installed, modifiedPaths, warnings, nil
}

// SyncWorkspace updates the Layer 0 index; when full or no explicit paths are provided,
// it runs Layer 1 autonomy + index sync FIRST and commits queue removal only after both succeed.
func SyncWorkspace(ctx context.Context, projectRoot string, full bool, paths []string) (SyncReport, error) {
	return SyncWorkspaceWithOpts(ctx, projectRoot, SyncOpts{Full: full, Paths: paths})
}

// allowHookRegistration enforces single-source hook dispatch per harness BEFORE opening SQLite or queuing events.
func allowHookRegistration(stateDir, canonRoot, harness, reg string) bool {
	return allowHookRegistrationContext(context.Background(), stateDir, canonRoot, harness, reg)
}

func readJSONCObject(abs string) (map[string]any, error) {
	raw, err := os.ReadFile(abs)
	if errors.Is(err, os.ErrNotExist) || len(strings.TrimSpace(string(raw))) == 0 {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	return parseJSONCBytes(raw)
}

// fakeProgram creates a file that stands in for an installed program.
func fakeProgram(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("program"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}
