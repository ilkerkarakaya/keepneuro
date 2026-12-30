package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestEmptyLockIsReclaimed(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		age        time.Duration
		reclaim    bool
	}{
		{"empty", "", 3 * time.Second, true},
		{"truncated", `{"pid":12,"host":`, 3 * time.Second, true},
		{"recent", "", 500 * time.Millisecond, false},
		{"recentPartial", `{"pid":`, 500 * time.Millisecond, false},
		{"foreign", `{"pid":4194303,"host":"unrelated-machine","created_at":"2020-01-01T00:00:00Z"}`, 3 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(testutil.TempDir(t), "pending-events.lock")
			if err := os.WriteFile(p, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			ts := time.Now().Add(-tc.age)
			if err := os.Chtimes(p, ts, ts); err != nil {
				t.Fatal(err)
			}
			lock, err := AcquireManagedLock(p, 0)
			if err == nil {
				defer lock.Release()
			}
			if tc.reclaim {
				if err != nil || !lock.StillOwned() {
					t.Fatalf("orphan not recovered: %v", err)
				}
			} else if !errors.Is(err, ErrLockTimeout) {
				t.Fatalf("stole protected lock: %v", err)
			}
		})
	}
}

// A creator that resumes late must not free the path while another process is
// still deciding about it. That process would then remove a third one's lock.
func TestLateCreatorWaitsForReclaim(t *testing.T) {
	p := filepath.Join(testutil.TempDir(t), "x.lock")
	if !waitForReclaim(p) {
		t.Fatal("nothing to wait for")
	}
	if err := os.WriteFile(p+".reclaim", nil, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan bool, 1)
	go func() { done <- waitForReclaim(p) }()
	select {
	case <-done:
		t.Fatal("did not wait for the running reclamation")
	case <-time.After(50 * time.Millisecond):
	}
	if err := os.Remove(p + ".reclaim"); err != nil {
		t.Fatal(err)
	}
	if !<-done {
		t.Fatal("reclamation ended but was not noticed")
	}
}
