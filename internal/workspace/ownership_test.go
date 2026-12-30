package workspace

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestCheckBrainOwnership(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, root string)
		want  BrainOwnership
	}{
		{
			name:  "missing brain dir",
			setup: func(t *testing.T, root string) {},
			want:  OwnershipMissing,
		},
		{
			name: "empty .brain dir",
			setup: func(t *testing.T, root string) {
				mustMkdir(t, filepath.Join(root, ".brain"))
			},
			want: OwnershipEmpty,
		},
		{
			name: ".brain dir with only OS junk files",
			setup: func(t *testing.T, root string) {
				b := filepath.Join(root, ".brain")
				mustMkdir(t, b)
				mustWrite(t, filepath.Join(b, ".DS_Store"), "junk")
				mustWrite(t, filepath.Join(b, "Thumbs.db"), "junk")
				mustWrite(t, filepath.Join(b, "desktop.ini"), "junk")
			},
			want: OwnershipEmpty,
		},
		{
			name: "foreign .brain dir with unrelated file",
			setup: func(t *testing.T, root string) {
				b := filepath.Join(root, ".brain")
				mustMkdir(t, b)
				mustWrite(t, filepath.Join(b, "notes.txt"), "personal notes")
			},
			want: OwnershipForeign,
		},
		{
			name: ".brain is a regular file",
			setup: func(t *testing.T, root string) {
				mustWrite(t, filepath.Join(root, ".brain"), "not a directory")
			},
			want: OwnershipForeign,
		},
		{
			name: "foreign indented schema_version in .brain/config.yaml",
			setup: func(t *testing.T, root string) {
				b := filepath.Join(root, ".brain")
				mustMkdir(t, b)
				mustWrite(t, filepath.Join(b, "config.yaml"), "model:\n  schema_version: 2\n  name: custom\n")
			},
			want: OwnershipForeign,
		},
		{
			name: "foreign top-level schema_version 2 with foreign keys only",
			setup: func(t *testing.T, root string) {
				b := filepath.Join(root, ".brain")
				mustMkdir(t, b)
				mustWrite(t, filepath.Join(b, "config.yaml"), "schema_version: 2\nmodel: custom-llm\ndatabase: pg\n")
			},
			want: OwnershipForeign,
		},
		{
			name: "oversized foreign .brain/config.yaml capped at 64 KiB",
			setup: func(t *testing.T, root string) {
				b := filepath.Join(root, ".brain")
				mustMkdir(t, b)
				big := make([]byte, maxOwnershipReadBytes+1024)
				for i := range big {
					big[i] = 'a'
				}
				mustWrite(t, filepath.Join(b, "config.yaml"), "schema_version: 2\npad: "+string(big)+"\n")
			},
			want: OwnershipForeign,
		},
		{
			name: "foreign non-KeepNeuro brain/ dir does not block fresh .brain/",
			setup: func(t *testing.T, root string) {
				b := filepath.Join(root, "brain")
				mustMkdir(t, filepath.Join(b, "wiki"))
				mustWrite(t, filepath.Join(b, "status.md"), "# Project status\n")
				mustWrite(t, filepath.Join(b, "wiki", "decisions.md"), "# User decisions\n")
			},
			want: OwnershipMissing,
		},
		{
			name: "keepneuro v2 .brain/config.yaml",
			setup: func(t *testing.T, root string) {
				b := filepath.Join(root, ".brain")
				mustMkdir(t, b)
				mustWrite(t, filepath.Join(b, "config.yaml"), "schema_version: 2\nautonomy: auto\n")
			},
			want: OwnershipKeepNeuroV2,
		},
		{
			name: "legacy verified keepneuro v2 brain/config.yaml remains supported",
			setup: func(t *testing.T, root string) {
				b := filepath.Join(root, "brain")
				mustMkdir(t, b)
				mustWrite(t, filepath.Join(b, "config.yaml"), "schema_version: 2\nautonomy: auto\n")
			},
			want: OwnershipKeepNeuroV2,
		},
		{
			name: "keepneuro v2 takes precedence over v1 artifacts",
			setup: func(t *testing.T, root string) {
				b := filepath.Join(root, "brain")
				mustMkdir(t, filepath.Join(b, "wiki"))
				mustWrite(t, filepath.Join(b, "config.yaml"), "schema_version: 2\n")
				mustWrite(t, filepath.Join(b, "wiki", "log.md"), "# Log\n")
			},
			want: OwnershipKeepNeuroV2,
		},
		{
			name: "keepneuro v1 sources.index.json",
			setup: func(t *testing.T, root string) {
				b := filepath.Join(root, "brain")
				mustMkdir(t, b)
				mustWrite(t, filepath.Join(b, "sources.index.json"), "{}")
			},
			want: OwnershipKeepNeuroV1,
		},
		{
			name: "keepneuro v1 wiki log",
			setup: func(t *testing.T, root string) {
				mustMkdir(t, filepath.Join(root, "brain", "wiki"))
				mustWrite(t, filepath.Join(root, "brain", "wiki", "log.md"), "# Activity Log\n")
			},
			want: OwnershipKeepNeuroV1,
		},
		{
			name: "keepneuro v1 cache dispatch plan",
			setup: func(t *testing.T, root string) {
				mustMkdir(t, filepath.Join(root, "brain", ".cache"))
				mustWrite(t, filepath.Join(root, "brain", ".cache", "dispatch-plan.json"), "{}")
			},
			want: OwnershipKeepNeuroV1,
		},
		{
			name: "keepneuro v1 memory index",
			setup: func(t *testing.T, root string) {
				mustMkdir(t, filepath.Join(root, "brain", "memory"))
				mustWrite(t, filepath.Join(root, "brain", "memory", "MEMORY.md"), "# Project Memory\n\n- [[overview]]\n")
			},
			want: OwnershipKeepNeuroV1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := testutil.TempDir(t)
			tc.setup(t, root)

			got, err := CheckBrainOwnership(root)
			if err != nil {
				t.Fatalf("CheckBrainOwnership error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("CheckBrainOwnership = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCheckBrainOwnershipRejectsEscapingSymlink(t *testing.T) {
	root := testutil.TempDir(t)
	outside := testutil.TempDir(t)
	mustWrite(t, filepath.Join(outside, "config.yaml"), "schema_version: 2\n")

	link := filepath.Join(root, "brain")
	if err := os.Symlink(outside, link); err != nil {
		if runtime.GOOS != "windows" {
			t.Skipf("symlink creation not permitted in this environment: %v", err)
		}
		if out, jerr := exec.Command("cmd", "/c", "mklink", "/J", link, outside).CombinedOutput(); jerr != nil {
			t.Skipf("symlink (%v) and junction (%v: %s) not permitted", err, jerr, string(out))
		}
	}

	if got, err := CheckBrainOwnership(root); err == nil {
		t.Fatalf("expected error for escaping brain symlink, got %q", got)
	}
}

func TestCheckBrainOwnershipRejectsDualManagedDirs(t *testing.T) {
	root := testutil.TempDir(t)
	mustMkdir(t, filepath.Join(root, ".brain"))
	mustWrite(t, filepath.Join(root, ".brain", "config.yaml"), "schema_version: 2\nautonomy: auto\n")
	mustMkdir(t, filepath.Join(root, "brain"))
	mustWrite(t, filepath.Join(root, "brain", "config.yaml"), "schema_version: 2\nautonomy: auto\n")

	if got, err := CheckBrainOwnership(root); err == nil {
		t.Fatalf("expected ErrAmbiguousBrainDir for dual managed .brain/ and brain/, got %q", got)
	}
	if dir, own, err := ResolveActiveBrainDir(root); err == nil {
		t.Fatalf("expected error from ResolveActiveBrainDir for dual managed dirs, got dir=%q own=%q", dir, own)
	}
}

func TestOwnershipLedgerRoundtrip(t *testing.T) {
	stateDir := testutil.TempDir(t)

	// Fresh stateDir returns empty ledger
	ledger, err := LoadOwnership(stateDir)
	if err != nil {
		t.Fatalf("LoadOwnership empty: %v", err)
	}
	if ledger.SchemaVersion != 2 || len(ledger.Entries) != 0 {
		t.Fatalf("unexpected initial ledger: %+v", ledger)
	}

	// RecordOwnership
	if err := RecordOwnership(stateDir, "CLAUDE.md", "sha256:abc123"); err != nil {
		t.Fatalf("RecordOwnership: %v", err)
	}

	// RecordOwnershipEntry with block marker
	if err := RecordOwnershipEntry(stateDir, OwnershipEntry{
		Path:        "AGENTS.md",
		PreHash:     "sha256:def456",
		ManagedBy:   "keepneuro-init",
		BlockMarker: "keepneuro:pointer",
	}); err != nil {
		t.Fatalf("RecordOwnershipEntry: %v", err)
	}

	ledger, err = LoadOwnership(stateDir)
	if err != nil {
		t.Fatalf("LoadOwnership after record: %v", err)
	}
	if len(ledger.Entries) != 2 {
		t.Fatalf("got %d entries, want 2", len(ledger.Entries))
	}
	e1, ok := ledger.Entries["CLAUDE.md"]
	if !ok || e1.PreHash != "sha256:abc123" || e1.UpdatedAt == "" {
		t.Fatalf("unexpected CLAUDE.md entry: %+v", e1)
	}
	e2, ok := ledger.Entries["AGENTS.md"]
	if !ok || e2.BlockMarker != "keepneuro:pointer" || e2.ManagedBy != "keepneuro-init" {
		t.Fatalf("unexpected AGENTS.md entry: %+v", e2)
	}

	// RemoveOwnership
	if err := RemoveOwnership(stateDir, "CLAUDE.md"); err != nil {
		t.Fatalf("RemoveOwnership: %v", err)
	}
	ledger, err = LoadOwnership(stateDir)
	if err != nil {
		t.Fatalf("LoadOwnership after remove: %v", err)
	}
	if _, exists := ledger.Entries["CLAUDE.md"]; exists {
		t.Fatal("expected CLAUDE.md to be removed")
	}
	if _, exists := ledger.Entries["AGENTS.md"]; !exists {
		t.Fatal("expected AGENTS.md to remain")
	}
}

func TestRecordOwnershipConcurrentNoLostUpdates(t *testing.T) {
	stateDir := testutil.TempDir(t)
	const workers = 12
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			path := fmt.Sprintf("file-%02d.md", id)
			if err := RecordOwnership(stateDir, path, fmt.Sprintf("sha-%02d", id)); err != nil {
				errCh <- err
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent RecordOwnership failed: %v", err)
	}
	ledger, err := LoadOwnership(stateDir)
	if err != nil {
		t.Fatalf("LoadOwnership: %v", err)
	}
	if len(ledger.Entries) != workers {
		t.Fatalf("expected %d entries with zero lost updates, got %d", workers, len(ledger.Entries))
	}
	for i := 0; i < workers; i++ {
		key := fmt.Sprintf("file-%02d.md", i)
		if _, ok := ledger.Entries[key]; !ok {
			t.Errorf("lost concurrent ownership entry %q", key)
		}
	}
}

func mustMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatalf("mkdir %q: %v", p, err)
	}
}

func mustWrite(t *testing.T, p, content string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %q: %v", p, err)
	}
}
