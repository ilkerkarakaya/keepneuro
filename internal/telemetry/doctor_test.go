package telemetry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func TestRunDoctorUntrustedAndNoIndex(t *testing.T) {
	ctx := context.Background()
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)

	rep, err := RunDoctor(ctx, root, stateDir)
	if err != nil {
		t.Fatalf("RunDoctor: %v", err)
	}
	if rep.Trusted {
		t.Fatalf("expected Trusted=false")
	}
	if rep.IndexPresent {
		t.Fatalf("expected IndexPresent=false")
	}
	if rep.BrainOwnership != string(workspace.OwnershipMissing) {
		t.Fatalf("BrainOwnership = %q, want %q", rep.BrainOwnership, workspace.OwnershipMissing)
	}
	if rep.Healthy {
		t.Fatalf("expected Healthy=false")
	}
	if len(rep.Issues) < 2 {
		t.Fatalf("expected at least 2 issues, got %v", rep.Issues)
	}

	// Verify RunDoctor did not create any files in root or stateDir.
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Fatalf("RunDoctor mutated project root: %v", entries)
	}
	if entries, _ := os.ReadDir(stateDir); len(entries) != 0 {
		t.Fatalf("RunDoctor mutated stateDir: %v", entries)
	}
}

func TestRunDoctorTrustedWithIndexUsageAndAutoMemories(t *testing.T) {
	ctx := context.Background()
	rawRoot := testutil.TempDir(t)
	root, err := workspace.ResolveRoot(rawRoot)
	if err != nil {
		t.Fatalf("ResolveRoot: %v", err)
	}
	stateDir := testutil.TempDir(t)

	mustWriteFile(t, filepath.Join(root, "brain", "config.yaml"), "schema_version: 2\n")
	mustWriteFile(t, filepath.Join(root, "brain", "memory", "episodes", "auto-old.md"), `---
schema_version: 2
id: ep-1
kind: episode
title: SQLite WAL checkpoint recovery
status: active
autonomy: auto
tags: [sqlite, wal]
created_at: 2026-01-01T10:00:00Z
updated_at: 2026-01-01T10:00:00Z
---
Body one.
`)
	mustWriteFile(t, filepath.Join(root, "brain", "memory", "episodes", "auto-new.md"), `---
schema_version: 2
id: ep-2
kind: episode
title: Windows path normalization edge case
status: active
autonomy: auto
tags: [windows, paths]
created_at: 2026-02-01T12:00:00Z
updated_at: 2026-02-02T12:00:00Z
---
Body two.
`)
	mustWriteFile(t, filepath.Join(root, "brain", "memory", "decisions", "manual.md"), `---
schema_version: 2
id: dec-1
kind: decision
title: Pure Go build constraint
status: active
autonomy: manual
tags: [go, build]
created_at: 2026-03-01T12:00:00Z
updated_at: 2026-03-01T12:00:00Z
---
Body three.
`)

	if err := workspace.WriteTrust(stateDir, root); err != nil {
		t.Fatalf("WriteTrust: %v", err)
	}
	idxStore, err := index.Open(stateDir, root)
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	_ = idxStore.Close()

	usageStore, err := Open(stateDir)
	if err != nil {
		t.Fatalf("usage.Open: %v", err)
	}
	if _, err := usageStore.ReserveAndRecord(ctx, "s1", "t1", []DeliveredItem{
		{RecordID: "ep-1", RecordSHA: "abc123", Tokens: 110},
	}, 600); err != nil {
		t.Fatalf("ReserveAndRecord: %v", err)
	}
	if err := usageStore.RecordAbstain(ctx, "s1", "t2"); err != nil {
		t.Fatalf("RecordAbstain: %v", err)
	}
	if err := usageStore.MarkApplied(ctx, "s1", []string{"ep-1"}); err != nil {
		t.Fatalf("MarkApplied: %v", err)
	}
	_ = usageStore.Close()

	rep, err := RunDoctor(ctx, root, stateDir)
	if err != nil {
		t.Fatalf("RunDoctor: %v", err)
	}
	if !rep.Trusted || !rep.IndexPresent || !rep.Healthy {
		t.Fatalf("expected healthy trusted report, got %+v", rep)
	}
	if rep.ProjectID != workspace.ProjectID(root) {
		t.Fatalf("ProjectID = %q, want %q", rep.ProjectID, workspace.ProjectID(root))
	}
	if rep.BrainOwnership != string(workspace.OwnershipKeepNeuroV2) {
		t.Fatalf("BrainOwnership = %q, want keepneuro_v2", rep.BrainOwnership)
	}
	if rep.AutoMemoryCount != 2 {
		t.Fatalf("AutoMemoryCount = %d, want 2", rep.AutoMemoryCount)
	}
	if rep.LatestAutoMemory != "brain/memory/episodes/auto-new.md" {
		t.Fatalf("LatestAutoMemory = %q, want brain/memory/episodes/auto-new.md", rep.LatestAutoMemory)
	}
	if len(rep.SimilarityWarnings) != 0 {
		t.Fatalf("expected no similarity warnings, got %v", rep.SimilarityWarnings)
	}
	if rep.Usage.Sessions != 1 || rep.Usage.TotalTokens != 110 || rep.Usage.TurnsInjected != 1 ||
		rep.Usage.TurnsAbstained != 1 || rep.Usage.UniqueDelivered != 1 || rep.Usage.AppliedCount != 1 {
		t.Fatalf("unexpected Usage summary: %+v", rep.Usage)
	}
}

func TestRunDoctorSimilarityWarningsReadOnly(t *testing.T) {
	ctx := context.Background()
	rawRoot := testutil.TempDir(t)
	root, err := workspace.ResolveRoot(rawRoot)
	if err != nil {
		t.Fatalf("ResolveRoot: %v", err)
	}
	stateDir := testutil.TempDir(t)

	mustWriteFile(t, filepath.Join(root, "brain", "config.yaml"), "schema_version: 2\n")
	f1 := filepath.Join(root, "brain", "memory", "episodes", "a.md")
	f2 := filepath.Join(root, "brain", "memory", "episodes", "b.md")
	f3 := filepath.Join(root, "brain", "memory", "episodes", "superseded.md")
	mustWriteFile(t, f1, `---
schema_version: 2
id: ep-a
kind: episode
title: SQLite busy timeout lock recovery
status: active
autonomy: auto
tags: [sqlite, lock, timeout]
updated_at: 2026-02-01T00:00:00Z
---
Active A.
`)
	mustWriteFile(t, f2, `---
schema_version: 2
id: ep-b
kind: episode
title: SQLite busy timeout lock handling
status: active
autonomy: auto
tags: [sqlite, lock, timeout]
updated_at: 2026-02-02T00:00:00Z
---
Active B.
`)
	mustWriteFile(t, f3, `---
schema_version: 2
id: ep-c
kind: episode
title: SQLite busy timeout lock recovery
status: superseded
autonomy: auto
tags: [sqlite, lock, timeout]
updated_at: 2026-01-01T00:00:00Z
---
Old superseded.
`)

	if err := workspace.WriteTrust(stateDir, root); err != nil {
		t.Fatalf("WriteTrust: %v", err)
	}
	idxStore, err := index.Open(stateDir, root)
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	_ = idxStore.Close()

	before := map[string]string{
		f1: fileSHA(t, f1),
		f2: fileSHA(t, f2),
		f3: fileSHA(t, f3),
	}

	rep, err := RunDoctor(ctx, root, stateDir)
	if err != nil {
		t.Fatalf("RunDoctor: %v", err)
	}
	if len(rep.SimilarityWarnings) != 1 {
		t.Fatalf("expected 1 similarity warning, got %v", rep.SimilarityWarnings)
	}
	w := rep.SimilarityWarnings[0]
	if !strings.Contains(w, "brain/memory/episodes/a.md") || !strings.Contains(w, "brain/memory/episodes/b.md") {
		t.Fatalf("warning %q missing expected active paths", w)
	}
	if strings.Contains(w, "superseded.md") {
		t.Fatalf("superseded record should not be warned: %q", w)
	}
	for p, wantHash := range before {
		if gotHash := fileSHA(t, p); gotHash != wantHash {
			t.Fatalf("RunDoctor modified %s", p)
		}
	}
}

func TestRunDoctorForeignBrain(t *testing.T) {
	ctx := context.Background()
	rawRoot := testutil.TempDir(t)
	root, err := workspace.ResolveRoot(rawRoot)
	if err != nil {
		t.Fatalf("ResolveRoot: %v", err)
	}
	stateDir := testutil.TempDir(t)

	mustWriteFile(t, filepath.Join(root, ".brain", "notes.txt"), "not keepneuro\n")
	if err := workspace.WriteTrust(stateDir, root); err != nil {
		t.Fatalf("WriteTrust: %v", err)
	}
	idxStore, err := index.Open(stateDir, root)
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	_ = idxStore.Close()

	rep, err := RunDoctor(ctx, root, stateDir)
	if err != nil {
		t.Fatalf("RunDoctor: %v", err)
	}
	if rep.BrainOwnership != string(workspace.OwnershipForeign) {
		t.Fatalf("BrainOwnership = %q, want foreign", rep.BrainOwnership)
	}
	if rep.Healthy {
		t.Fatalf("expected Healthy=false for foreign brain")
	}
}

func TestRunDoctorCountsAutoRulesInRulesMD(t *testing.T) {
	ctx := context.Background()
	rawRoot := testutil.TempDir(t)
	root, err := workspace.ResolveRoot(rawRoot)
	if err != nil {
		t.Fatalf("ResolveRoot: %v", err)
	}
	stateDir := testutil.TempDir(t)

	mustWriteFile(t, filepath.Join(root, "brain", "config.yaml"), "schema_version: 2\n")
	mustWriteFile(t, filepath.Join(root, "brain", "memory", "episodes", "old.md"), `---
schema_version: 2
id: ep-1
kind: episode
title: Earlier episode
status: active
autonomy: auto
updated_at: 2026-01-01T00:00:00Z
---
Body.
`)
	rulesPath := filepath.Join(root, "brain", "memory", "rules.md")
	mustWriteFile(t, rulesPath, `# Project Rules

<!-- kn-rule:start {"schema_version":2,"id":"rule-a1","kind":"rule","title":"Always run gofmt on telemetry","status":"active","autonomy":"auto","tags":["go","gofmt"],"created_at":"2026-03-01T10:00:00Z","updated_at":"2026-03-01T10:00:00Z"} -->
- Always run gofmt on telemetry
<!-- kn-rule:end -->

<!-- kn-rule:start {"schema_version":2,"id":"rule-a2","kind":"rule","title":"Never store prompts in sqlite","status":"active","autonomy":"auto","tags":["sqlite","privacy"],"created_at":"2026-03-05T12:00:00Z","updated_at":"2026-03-05T12:00:00Z"} -->
- Never store prompts in sqlite
<!-- kn-rule:end -->

<!-- kn-rule:start {"schema_version":2,"id":"rule-m1","kind":"rule","title":"Manual style rule","status":"active","autonomy":"manual","created_at":"2026-04-01T00:00:00Z","updated_at":"2026-04-01T00:00:00Z"} -->
- Manual style rule
<!-- kn-rule:end -->
`)

	if err := workspace.WriteTrust(stateDir, root); err != nil {
		t.Fatalf("WriteTrust: %v", err)
	}
	idxStore, err := index.Open(stateDir, root)
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	_ = idxStore.Close()

	beforeHash := fileSHA(t, rulesPath)
	rep, err := RunDoctor(ctx, root, stateDir)
	if err != nil {
		t.Fatalf("RunDoctor: %v", err)
	}
	if rep.AutoMemoryCount != 3 {
		t.Fatalf("AutoMemoryCount = %d, want 3 (1 episode + 2 auto rules)", rep.AutoMemoryCount)
	}
	if rep.LatestAutoMemory != "brain/memory/rules.md" {
		t.Fatalf("LatestAutoMemory = %q, want brain/memory/rules.md", rep.LatestAutoMemory)
	}
	if gotHash := fileSHA(t, rulesPath); gotHash != beforeHash {
		t.Fatalf("RunDoctor modified rules.md")
	}
}

func TestRunDoctorFiltersNewlyIgnoredRecentDeliveries(t *testing.T) {
	ctx := context.Background()
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	if err := workspace.WriteTrust(stateDir, root); err != nil {
		t.Fatal(err)
	}
	idxStore, err := index.Open(stateDir, root)
	if err != nil {
		t.Fatal(err)
	}
	_ = idxStore.Close()

	us, err := Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = us.ReserveAndRecord(ctx, "s1", "t1", []DeliveredItem{
		{RecordID: "dec-public", RecordSHA: "sha1", Tokens: 40, Path: ".brain/memory/decisions/public.md", LineStart: 1, LineEnd: 5},
		{RecordID: "dec-now-ignored", RecordSHA: "sha2", Tokens: 40, Path: ".brain/memory/decisions/private.md", LineStart: 1, LineEnd: 5},
		// Legacy rows with empty Path: passage-scoped RecordID (including literal '#' in filename) & auto-generated solved- ID
		{RecordID: "private/report.md:L1-L5", RecordSHA: "sha3", Tokens: 40, Path: "", LineStart: 1, LineEnd: 5},
		{RecordID: "docs/report#2.md:L1-L5", RecordSHA: "sha4", Tokens: 40, Path: "", LineStart: 1, LineEnd: 5},
		{RecordID: "solved-secret-bug", RecordSHA: "sha5", Tokens: 40, Path: "", LineStart: 1, LineEnd: 5},
	}, 900)
	_ = us.Close()
	if err != nil {
		t.Fatal(err)
	}
	// Later ignore private.md, private/, docs/report#2.md, and .brain/memory/solved/ via brain/.brain-ignore:
	// RunDoctor MUST drop all four from RecentDeliveries.
	mustWriteFile(t, filepath.Join(root, ".brain", ".brain-ignore"), ".brain/memory/decisions/private.md\nprivate/\ndocs/report#2.md\n.brain/memory/solved/\n")

	rep, err := RunDoctor(ctx, root, stateDir)
	if err != nil {
		t.Fatalf("RunDoctor: %v", err)
	}
	if len(rep.RecentDeliveries) != 1 || rep.RecentDeliveries[0].RecordID != "dec-public" {
		t.Fatalf("expected only non-ignored dec-public in RecentDeliveries, got %+v", rep.RecentDeliveries)
	}
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
}

func fileSHA(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile %s: %v", path, err)
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
