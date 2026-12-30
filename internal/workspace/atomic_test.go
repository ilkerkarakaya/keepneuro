package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestWriteFileAtomic(t *testing.T) {
	dir := testutil.TempDir(t)
	target := filepath.Join(dir, "nested", "data.json")

	// Create new file (with nested dir creation)
	if err := WriteFileAtomic(target, []byte("first-version"), 0o600); err != nil {
		t.Fatalf("WriteFileAtomic create: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "first-version" {
		t.Fatalf("after create: got %q, err=%v", got, err)
	}

	// Overwrite existing file
	if err := WriteFileAtomic(target, []byte("second-version"), 0o600); err != nil {
		t.Fatalf("WriteFileAtomic overwrite: %v", err)
	}
	got, err = os.ReadFile(target)
	if err != nil || string(got) != "second-version" {
		t.Fatalf("after overwrite: got %q, err=%v", got, err)
	}

	// Overwrite existing read-only file cleanly (important on Windows)
	if err := os.Chmod(target, 0o444); err != nil {
		t.Fatalf("chmod read-only: %v", err)
	}
	if err := WriteFileAtomic(target, []byte("third-version"), 0o600); err != nil {
		t.Fatalf("WriteFileAtomic over read-only: %v", err)
	}
	got, err = os.ReadFile(target)
	if err != nil || string(got) != "third-version" {
		t.Fatalf("after read-only overwrite: got %q, err=%v", got, err)
	}

	// Preserves existing file when write/sync fails and cleans up temp file
	origWriteSync := atomicWriteAndSyncFn
	atomicWriteAndSyncFn = func(f *os.File, data []byte) error {
		return errors.New("simulated disk failure")
	}
	t.Cleanup(func() { atomicWriteAndSyncFn = origWriteSync })

	if err := WriteFileAtomic(target, []byte("corrupted-partial"), 0o600); err == nil {
		t.Fatal("expected error from simulated write failure")
	}
	got, err = os.ReadFile(target)
	if err != nil || string(got) != "third-version" {
		t.Fatalf("existing file must be preserved on error: got %q, err=%v", got, err)
	}

	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "data.json" {
		t.Fatalf("expected no leftover temp files, got %d entries", len(entries))
	}
}

func TestAcquireLockMutualExclusion(t *testing.T) {
	lockPath := filepath.Join(testutil.TempDir(t), "state.lock")

	const workers = 8
	var (
		wg        sync.WaitGroup
		inFlight  int32
		overlaps  int32
		completed int32
	)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := AcquireLock(lockPath, 5*time.Second)
			if err != nil {
				t.Errorf("AcquireLock failed: %v", err)
				return
			}
			if cur := atomic.AddInt32(&inFlight, 1); cur != 1 {
				atomic.AddInt32(&overlaps, 1)
			}
			time.Sleep(5 * time.Millisecond)
			atomic.AddInt32(&inFlight, -1)
			atomic.AddInt32(&completed, 1)

			// Calling release twice must be idempotent
			release()
			release()
		}()
	}

	wg.Wait()

	if overlaps != 0 {
		t.Fatalf("detected %d lock overlaps across %d concurrent goroutines", overlaps, workers)
	}
	if completed != workers {
		t.Fatalf("completed %d workers, want %d", completed, workers)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected lock file to be cleaned up, stat err=%v", err)
	}
}

func TestAcquireLockTimeout(t *testing.T) {
	lockPath := filepath.Join(testutil.TempDir(t), "busy.lock")

	release, err := AcquireLock(lockPath, time.Second)
	if err != nil {
		t.Fatalf("initial AcquireLock: %v", err)
	}
	defer release()

	_, err = AcquireLock(lockPath, 60*time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout error while lock is held")
	}
	if !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("expected ErrLockTimeout, got %v", err)
	}
}

func TestAcquireLockStaleReclaim(t *testing.T) {
	lockPath := filepath.Join(testutil.TempDir(t), "stale.lock")

	// Create a stale lock file backdated beyond StaleLockAge
	if err := os.WriteFile(lockPath, []byte(`{"pid":99999,"token":"old","created_at":"2020-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatalf("write stale lock: %v", err)
	}
	oldTime := time.Now().Add(-StaleLockAge - time.Minute)
	if err := os.Chtimes(lockPath, oldTime, oldTime); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	release, err := AcquireLock(lockPath, time.Second)
	if err != nil {
		t.Fatalf("AcquireLock should reclaim stale lock, got: %v", err)
	}
	defer release()

	// Also verify stale holder releasing AFTER reclaim cannot delete new holder's lock
	lockPath2 := filepath.Join(testutil.TempDir(t), "reclaimed.lock")
	oldRelease, err := acquireLockWithAge(lockPath2, time.Second, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}
	past := time.Now().Add(-time.Second)
	if err := os.Chtimes(lockPath2, past, past); err != nil {
		t.Fatalf("Chtimes 2: %v", err)
	}

	newRelease, err := acquireLockWithAge(lockPath2, time.Second, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("acquire 2 reclaim: %v", err)
	}

	// Old holder releases late — must NOT remove new holder's lock file
	oldRelease()
	if _, err := os.Stat(lockPath2); err != nil {
		t.Fatalf("old release removed new holder's lock: %v", err)
	}
	newRelease()
	if _, err := os.Stat(lockPath2); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("new release did not remove lock: %v", err)
	}
}

func TestAcquireLockConcurrentStaleReclaim(t *testing.T) {
	lockPath := filepath.Join(testutil.TempDir(t), "race-stale.lock")
	if err := os.WriteFile(lockPath, []byte(`{"pid":99999,"token":"abandoned","created_at":"2020-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatalf("write stale lock: %v", err)
	}
	oldTime := time.Now().Add(-StaleLockAge - time.Minute)
	if err := os.Chtimes(lockPath, oldTime, oldTime); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	const workers = 8
	var (
		wg        sync.WaitGroup
		inFlight  int32
		overlaps  int32
		completed int32
	)
	start := make(chan struct{})

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			release, err := AcquireLock(lockPath, 5*time.Second)
			if err != nil {
				t.Errorf("AcquireLock during stale reclaim race failed: %v", err)
				return
			}
			if cur := atomic.AddInt32(&inFlight, 1); cur != 1 {
				atomic.AddInt32(&overlaps, 1)
			}
			time.Sleep(5 * time.Millisecond)
			atomic.AddInt32(&inFlight, -1)
			atomic.AddInt32(&completed, 1)
			release()
		}()
	}
	close(start)
	wg.Wait()

	if overlaps != 0 {
		t.Fatalf("detected %d lock overlaps during concurrent stale reclaim", overlaps)
	}
	if completed != workers {
		t.Fatalf("completed %d workers, want %d", completed, workers)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock file left behind: stat err=%v", err)
	}
	if _, err := os.Stat(lockPath + ".reclaim"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reclaim sidecar lock left behind: stat err=%v", err)
	}
}

func TestManagedLockStillOwnedDetectsReclaim(t *testing.T) {
	lockPath := filepath.Join(testutil.TempDir(t), "managed.lock")
	first, err := acquireManagedLockWithAge(lockPath, time.Second, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("acquire first: %v", err)
	}
	if !first.StillOwned() {
		t.Fatal("expected first lock to be StillOwned immediately after acquire")
	}
	past := time.Now().Add(-time.Second)
	if err := os.Chtimes(lockPath, past, past); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	second, err := acquireManagedLockWithAge(lockPath, time.Second, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("acquire second reclaim: %v", err)
	}
	defer second.Release()
	if first.StillOwned() {
		t.Fatal("first lock must report StillOwned()==false after reclamation")
	}
	if !second.StillOwned() {
		t.Fatal("second lock must report StillOwned()==true")
	}
	first.Release()
	if !second.StillOwned() {
		t.Fatal("first.Release() must not disturb second lock")
	}
}

func TestAcquireLockReclaimsDeadPIDLockBeforeStaleAge(t *testing.T) {
	lockPath := filepath.Join(testutil.TempDir(t), "dead-pid.lock")
	// Non-existent PID with CreatedAt only 3s ago (far below 10m StaleLockAge).
	created := time.Now().Add(-3 * time.Second).UTC().Format(time.RFC3339Nano)
	payload := `{"pid":4194303,"token":"orphan","created_at":"` + created + `"}`
	if err := os.WriteFile(lockPath, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-3 * time.Second)
	if err := os.Chtimes(lockPath, past, past); err != nil {
		t.Fatal(err)
	}
	rel, err := AcquireLock(lockPath, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("expected AcquireLock to reclaim dead-PID lock promptly, got: %v", err)
	}
	rel()
}
