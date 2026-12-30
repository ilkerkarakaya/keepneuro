package adapter

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/memory"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func TestInitSuggestsArchiveDirsWithoutFalsePositives(t *testing.T) {
	base := testutil.TempDir(t)
	repo := filepath.Join(base, "repo")
	t.Setenv("KEEPNEURO_STATE_DIR", filepath.Join(base, "state"))

	// Archive / old-version / backup candidates (multilingual)
	for _, dir := range []string{
		"99_Onceki_Surumler_Arsivi",
		"archive",
		"eski-yedek",
		"legacy_v1",
		// Legitimate code directories that must NEVER false-match ("old", "prev", "hist")
		"gold",
		"folder",
		"scaffold",
		"preview",
		"src",
	} {
		p := filepath.Join(repo, dir)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "note.md"), []byte("# "+dir+"\n\ncontent\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	rep, err := Init(context.Background(), repo, InitOpts{Harnesses: []string{"none"}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	gotSet := map[string]bool{}
	for _, s := range rep.SuggestedIgnores {
		gotSet[s] = true
	}
	for _, want := range []string{"/99_Onceki_Surumler_Arsivi/", "/archive/", "/eski-yedek/", "/legacy_v1/"} {
		if !gotSet[want] {
			t.Fatalf("expected SuggestedIgnores to contain %q, got %v", want, rep.SuggestedIgnores)
		}
	}
	for _, unwanted := range []string{"/gold/", "/folder/", "/scaffold/", "/preview/", "/src/", "gold/", "folder/"} {
		if gotSet[unwanted] {
			t.Fatalf("unexpected false-positive archive suggestion %q in %v", unwanted, rep.SuggestedIgnores)
		}
	}

	ignoreRaw, err := os.ReadFile(filepath.Join(repo, ".brain", ".brain-ignore"))
	if err != nil {
		t.Fatalf("read .brain-ignore: %v", err)
	}
	ignoreStr := string(ignoreRaw)
	if !strings.Contains(ignoreStr, ".obsidian/\n") {
		t.Fatalf("expected .obsidian/ in default .brain-ignore, got:\n%s", ignoreStr)
	}
	if !strings.Contains(ignoreStr, "# /99_Onceki_Surumler_Arsivi/\n") {
		t.Fatalf("expected root-anchored commented archive suggestion in .brain-ignore, got:\n%s", ignoreStr)
	}

	// Uncomment /99_Onceki_Surumler_Arsivi/ and verify re-init no longer suggests it.
	updated := strings.Replace(ignoreStr, "# /99_Onceki_Surumler_Arsivi/", "/99_Onceki_Surumler_Arsivi/", 1)
	if err := os.WriteFile(filepath.Join(repo, ".brain", ".brain-ignore"), []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
	rep2, err := Init(context.Background(), repo, InitOpts{Harnesses: []string{"none"}})
	if err != nil {
		t.Fatalf("re-Init: %v", err)
	}
	for _, s := range rep2.SuggestedIgnores {
		if s == "/99_Onceki_Surumler_Arsivi/" {
			t.Fatalf("expected already-ignored dir to disappear from SuggestedIgnores, got %v", rep2.SuggestedIgnores)
		}
	}
}

func TestSetupObsidianGeneratesGraphConfigAndHubExcludedFromIndex(t *testing.T) {
	base := testutil.TempDir(t)
	repo := filepath.Join(base, "repo")
	stateDir := filepath.Join(base, "state")
	t.Setenv("KEEPNEURO_STATE_DIR", stateDir)

	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs", "finance.md"), []byte("# Finance Spec\n\nBudget is 19.00M.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	initRep, err := Init(context.Background(), repo, InitOpts{Harnesses: []string{"none"}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	// Create 2 wiki pages citing docs/finance.md AND an ignored folder secret_archive/old.md,
	// plus 1 ignored private wiki page, a user-authored .brain/index.md (must remain indexed!),
	// plus 1 decision + 1 solved + 1 rule.
	wikiDir := filepath.Join(repo, ".brain", "wiki")
	w1 := "---\ntitle: Finance Summary\nkind: wiki\nevidence:\n  - path: docs/finance.md\n  - path: secret_archive/old.md\n---\n# Finance Summary\n"
	w2 := "---\ntitle: CapEx Breakdown\nkind: wiki\nevidence:\n  - path: docs/finance.md\n  - path: secret_archive/old.md\n---\n# CapEx Breakdown\n"
	wIgnored := "---\ntitle: Private Draft\nkind: wiki\n---\nSecret.\n"
	if err := os.WriteFile(filepath.Join(wikiDir, "finance.md"), []byte(w1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wikiDir, "capex.md"), []byte(w2), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wikiDir, "private.md"), []byte(wIgnored), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".brain", "index.md"), []byte("# User Authored Catalog\n\nCustom user notes.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ignorePath := filepath.Join(repo, ".brain", ".brain-ignore")
	origIgn, _ := os.ReadFile(ignorePath)
	if err := os.WriteFile(ignorePath, append(origIgn, []byte("\n.brain/wiki/private.md\n/secret_archive/\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := memory.WriteRecord(repo, schema.MemoryRecordV2{
		Kind: "decision", Title: "No Leasing Policy", Evidence: []schema.EvidenceV2{{Path: "docs/finance.md"}},
	}, "Never use leasing."); err != nil {
		t.Fatalf("WriteRecord decision: %v", err)
	}
	if _, err := memory.WriteRecord(repo, schema.MemoryRecordV2{
		Kind: "solved", Title: "Fix ICC Header",
	}, "Convert PNG to JPEG via Pillow."); err != nil {
		t.Fatalf("WriteRecord solved: %v", err)
	}
	if _, err := memory.WriteRecord(repo, schema.MemoryRecordV2{
		Kind: "rule", Title: "Rainwater Mandatory",
	}, "Always include rainwater harvesting."); err != nil {
		t.Fatalf("WriteRecord rule: %v", err)
	}

	// Init automatically sets up .brain/.obsidian/ and .brain/_kn_map.md out of the box!
	if _, err := os.Stat(filepath.Join(repo, ".brain", ".obsidian", "graph.json")); err != nil {
		t.Fatalf("expected Init to auto-create .brain/.obsidian/graph.json: %v", err)
	}

	// Dry-run reports counts and preserves existing .obsidian files while planning _kn_map.md refresh.
	dryRep, err := SetupObsidian(repo, ObsidianOpts{DryRun: true})
	if err != nil {
		t.Fatalf("SetupObsidian dry-run: %v", err)
	}
	if dryRep.WikiPages != 2 || dryRep.DecisionCount != 1 || dryRep.SolvedCount != 1 || !dryRep.HasRules || dryRep.SharedClusters < 1 {
		t.Fatalf("unexpected dry-run counts: %+v", dryRep)
	}

	// Real run refreshes _kn_map.md with new wiki/memory notes and preserves existing 4 .obsidian files.
	rep, err := SetupObsidian(repo, ObsidianOpts{})
	if err != nil {
		t.Fatalf("SetupObsidian: %v", err)
	}
	if len(rep.Written) != 1 || rep.Written[0] != ".brain/_kn_map.md" || len(rep.Preserved) != 4 {
		t.Fatalf("expected 1 refreshed map + 4 preserved obsidian files, got written=%v preserved=%v", rep.Written, rep.Preserved)
	}

	// Validate graph.json & core-plugins.json are valid JSON with graph enabled and color groups.
	graphRaw, err := os.ReadFile(filepath.Join(repo, ".brain", ".obsidian", "graph.json"))
	if err != nil {
		t.Fatal(err)
	}
	var graphObj map[string]any
	if err := json.Unmarshal(graphRaw, &graphObj); err != nil {
		t.Fatalf("invalid graph.json: %v", err)
	}
	if graphObj["showOrphans"] != true {
		t.Fatalf("expected showOrphans=true, got %v", graphObj["showOrphans"])
	}
	pluginsRaw, err := os.ReadFile(filepath.Join(repo, ".brain", ".obsidian", "core-plugins.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pluginsObj map[string]bool
	if err := json.Unmarshal(pluginsRaw, &pluginsObj); err != nil || !pluginsObj["graph"] {
		t.Fatalf("expected graph=true in core-plugins.json, got %v (err=%v)", pluginsObj, err)
	}

	// Validate .brain/_kn_map.md links wiki + memory + clusters and excludes ignored notes & evidence dirs.
	idxRaw, err := os.ReadFile(filepath.Join(repo, ".brain", "_kn_map.md"))
	if err != nil {
		t.Fatal(err)
	}
	idxStr := string(idxRaw)
	for _, want := range []string{
		obsidianIndexMarker,
		"[[wiki/finance|Finance Summary]]",
		"[[wiki/capex|CapEx Breakdown]]",
		"[[memory/decisions/",
		"[[memory/solved/",
		"[[memory/rules|Project Rules]]",
		"## Shared-Source Clusters",
		"`docs/`",
	} {
		if !strings.Contains(idxStr, want) {
			t.Fatalf("expected .brain/_kn_map.md to contain %q, got:\n%s", want, idxStr)
		}
	}
	if strings.Contains(idxStr, "private") || strings.Contains(idxStr, "Private Draft") {
		t.Fatalf("ignored wiki note leaked into .brain/_kn_map.md:\n%s", idxStr)
	}
	if strings.Contains(idxStr, "secret_archive") {
		t.Fatalf("ignored evidence folder leaked into .brain/_kn_map.md:\n%s", idxStr)
	}

	// Idempotent re-run preserves user-edited graph.json and refreshes managed _kn_map.md.
	customGraph := []byte("{\"custom\": true}\n")
	if err := os.WriteFile(filepath.Join(repo, ".brain", ".obsidian", "graph.json"), customGraph, 0o644); err != nil {
		t.Fatal(err)
	}
	rep2, err := SetupObsidian(repo, ObsidianOpts{})
	if err != nil {
		t.Fatalf("second SetupObsidian: %v", err)
	}
	afterGraph, _ := os.ReadFile(filepath.Join(repo, ".brain", ".obsidian", "graph.json"))
	if string(afterGraph) != string(customGraph) {
		t.Fatalf("expected existing graph.json to be preserved without --force, got %s", string(afterGraph))
	}
	if len(rep2.Preserved) != 4 || len(rep2.Written) != 1 || rep2.Written[0] != ".brain/_kn_map.md" {
		t.Fatalf("unexpected second run report: written=%v preserved=%v", rep2.Written, rep2.Preserved)
	}

	// Preserve non-KeepNeuro user-authored .brain/_kn_map.md unless --force.
	customIdx := []byte("# My Custom Vault Map\n")
	if err := os.WriteFile(filepath.Join(repo, ".brain", "_kn_map.md"), customIdx, 0o644); err != nil {
		t.Fatal(err)
	}
	rep3, err := SetupObsidian(repo, ObsidianOpts{})
	if err != nil {
		t.Fatalf("third SetupObsidian: %v", err)
	}
	gotCustom, _ := os.ReadFile(filepath.Join(repo, ".brain", "_kn_map.md"))
	if string(gotCustom) != string(customIdx) {
		t.Fatalf("expected user-authored _kn_map.md to be preserved without --force")
	}
	if len(rep3.Warnings) == 0 {
		t.Fatalf("expected warning when preserving user-authored _kn_map.md")
	}

	// Verify .brain/.obsidian/ and .brain/_kn_map.md are hard-excluded, while user-authored .brain/index.md IS NOT excluded!
	m, err := workspace.NewIgnoreMatcher(repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{".brain/.obsidian/graph.json", ".brain/.obsidian/core-plugins.json", ".brain/_kn_map.md"} {
		if !m.Match(p, false) {
			t.Fatalf("expected IgnoreMatcher to hard-exclude %q", p)
		}
	}
	if m.Match(".brain/index.md", false) {
		t.Fatalf("user-authored .brain/index.md must NOT be excluded by default")
	}
	st, err := index.Open(initRep.StateDir, initRep.ProjectRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := st.Sync(context.Background(), initRep.ProjectRoot, true); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	var obsIndexed int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM files WHERE path LIKE '%.obsidian%' OR path = '.brain/_kn_map.md'`).Scan(&obsIndexed); err != nil {
		t.Fatal(err)
	}
	if obsIndexed != 0 {
		t.Fatalf("expected 0 indexed obsidian/map files, got %d", obsIndexed)
	}
	var userIdxCount int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM files WHERE path = '.brain/index.md'`).Scan(&userIdxCount); err != nil {
		t.Fatal(err)
	}
	if userIdxCount != 1 {
		t.Fatalf("expected user-authored .brain/index.md to remain indexed, got %d", userIdxCount)
	}
}

func TestSetupObsidianRejectsSymlinkTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privilege on standard Windows accounts")
	}
	base := testutil.TempDir(t)
	repo := filepath.Join(base, "repo")
	t.Setenv("KEEPNEURO_STATE_DIR", filepath.Join(base, "state"))
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(context.Background(), repo, InitOpts{Harnesses: []string{"none"}}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	decoy := filepath.Join(repo, "decoy.md")
	if err := os.WriteFile(decoy, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Remove auto-created obsidian files so we verify symlink rejection leaves zero partial writes.
	_ = os.RemoveAll(filepath.Join(repo, ".brain", ".obsidian"))
	_ = os.Remove(filepath.Join(repo, ".brain", "_kn_map.md"))
	if err := os.Symlink(decoy, filepath.Join(repo, ".brain", "_kn_map.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := SetupObsidian(repo, ObsidianOpts{Force: true}); err == nil {
		t.Fatal("expected SetupObsidian to reject symlinked .brain/_kn_map.md even targeting inside root")
	}
	// Pre-validation must leave zero partial writes when _kn_map.md fails.
	if _, err := os.Stat(filepath.Join(repo, ".brain", ".obsidian", "graph.json")); !os.IsNotExist(err) {
		t.Fatal("failed SetupObsidian must not leave partial .obsidian/graph.json writes behind")
	}
}
