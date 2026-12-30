package telemetry

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestUsageOpenNoSuchTableRepairsWithoutQuarantine(t *testing.T) {
	stateDir := testutil.TempDir(t)
	dbPath := filepath.Join(stateDir, "usage.sqlite3")

	// Create a valid empty SQLite file lacking tables (simulating concurrent/interrupted first init).
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`CREATE TABLE dummy_partial (id INTEGER)`); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	_ = rawDB.Close()

	u, err := Open(stateDir)
	if err != nil {
		t.Fatalf("Open on table-less valid SQLite DB failed: %v", err)
	}
	defer u.Close()

	if _, err := u.RemainingBudget(context.Background(), "s1", 900); err != nil {
		t.Fatalf("RemainingBudget after repair: %v", err)
	}
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".corrupt-") {
			t.Fatalf("valid table-less usage DB must be repaired idempotently, not quarantined: %s", e.Name())
		}
	}
}

func TestUsageOpenConcurrentFirstInitProducesZeroQuarantine(t *testing.T) {
	stateDir := testutil.TempDir(t)
	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			u, err := Open(stateDir)
			if err != nil {
				errs <- err
				return
			}
			_ = u.Close()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Open failed: %v", err)
	}
	entries, _ := os.ReadDir(stateDir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".corrupt-") {
			t.Fatalf("unexpected quarantine during concurrent first Open: %s", e.Name())
		}
	}
}
