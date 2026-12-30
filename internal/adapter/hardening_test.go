package adapter

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func TestEvidenceGuardQueryUsesAnchorIndexWithoutFilesTableScan(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 300; i++ {
		rel := fmt.Sprintf("src/f_%03d.go", i)
		body := fmt.Sprintf("package src\nconst V%03d = %d\n", i, i)
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(rel)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err := index.Open(stateDir, root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Sync(context.Background(), root, false); err != nil {
		t.Fatal(err)
	}

	rows, err := st.DB().Query(`
		EXPLAIN QUERY PLAN
		SELECT DISTINCT f.path, f.kind, f.record_id, f.evidence_hashes, f.sha256
		FROM file_anchors fa
		JOIN files f ON f.path = fa.file_path
		WHERE fa.kind = 'path'
		  AND fa.key IN ('src/f_001.go')
		  AND f.derived = 1
		  AND f.evidence_hashes != ''
		  AND lower(f.record_status) NOT IN ('superseded', 'deprecated')
		ORDER BY CASE WHEN lower(f.kind) = 'solved' OR lower(f.path) LIKE '.brain/memory/solved/%' THEN 0 ELSE 1 END ASC, f.path ASC`)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()

	var planLines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		planLines = append(planLines, detail)
	}
	joined := strings.ToUpper(strings.Join(planLines, "\n"))
	if !strings.Contains(joined, "SEARCH FA") {
		t.Fatalf("expected indexed SEARCH on file_anchors alias fa, got plan:\n%s", joined)
	}
	if strings.Contains(joined, "SCAN F") || strings.Contains(joined, "SCAN FILES") {
		t.Fatalf("evidence_guard query must not full-scan files table, got plan:\n%s", joined)
	}
}

func TestEvidenceGuardCRLFNoFalseDriftAndUnreadableSilent(t *testing.T) {
	root := testutil.TempDir(t)
	stateBase := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

	srcRel := "src/gateway.go"
	srcAbs := filepath.Join(root, filepath.FromSlash(srcRel))
	if err := os.MkdirAll(filepath.Dir(srcAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	lfBody := "package gw\nconst WindowHours = 24\n"
	crlfBody := "package gw\r\nconst WindowHours = 24\r\n"
	if err := os.WriteFile(srcAbs, []byte(crlfBody), 0o644); err != nil {
		t.Fatal(err)
	}
	lfSHA, _, _ := workspace.HashEvidenceBytes(srcRel, []byte(lfBody))

	rep, err := Init(context.Background(), root, InitOpts{Harnesses: []string{"claude"}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	memAbs := filepath.Join(root, ".brain", "memory", "solved", "sol-gw.md")
	memBody := fmt.Sprintf("---\nid: sol-gw\nkind: solved\nstatus: active\ntitle: Gateway Fix\nevidence_paths:\n  - %s\nevidence_hashes:\n  %s: %s\n---\n# Gateway Fix\n\nKeep 24h window.\n", srcRel, srcRel, lfSHA)
	if err := os.WriteFile(memAbs, []byte(memBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncWorkspace(context.Background(), root, false, nil); err != nil {
		t.Fatalf("SyncWorkspace: %v", err)
	}

	h := hookCtx{canonRoot: rep.ProjectRoot, stateDir: rep.StateDir, cfg: schema.DefaultConfig()}
	// CRLF checkout matching canonical LF pin must NOT trigger false drift.
	if notice := checkEditedEvidenceGuard(context.Background(), h, "sess-crlf", []string{srcRel}); notice != "" {
		t.Fatalf("CRLF file matching canonical LF pin must emit empty notice, got %q", notice)
	}
	// Missing/unreadable file must emit empty notice (never treat unreadable as drift).
	if err := os.Remove(srcAbs); err != nil {
		t.Fatal(err)
	}
	if notice := checkEditedEvidenceGuard(context.Background(), h, "sess-missing", []string{srcRel}); notice != "" {
		t.Fatalf("unreadable/missing file must emit empty notice, got %q", notice)
	}
}

func TestDeinitDryRunCreatesNoStateDirAndLegacyMCPWarningOnInit(t *testing.T) {
	t.Run("dry_run_deinit_untrusted_creates_nothing", func(t *testing.T) {
		root := testutil.TempDir(t)
		stateBase := testutil.TempDir(t)
		t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

		rep, err := Deinit(root, false)
		if err != nil {
			t.Fatalf("Deinit dry-run: %v", err)
		}
		if _, err := os.Stat(rep.StateDir); !os.IsNotExist(err) {
			t.Fatalf("dry-run Deinit must not create stateDir %s (stat err=%v)", rep.StateDir, err)
		}
		entries, _ := os.ReadDir(stateBase)
		if len(entries) != 0 {
			t.Fatalf("dry-run Deinit must not create lock or project directories under stateBase, found %d entries", len(entries))
		}
	})

	t.Run("hooks_only_reinit_warns_on_legacy_mcp_and_deinit_cleans_only_known_corrupt", func(t *testing.T) {
		root := testutil.TempDir(t)
		stateBase := testutil.TempDir(t)
		t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

		// First initialize WITH MCP (simulating v2.3.1 setup).
		rep1, err := Init(context.Background(), root, InitOpts{Harnesses: []string{"claude"}, WithMCP: true})
		if err != nil {
			t.Fatalf("Init --with-mcp: %v", err)
		}
		// Re-run default hooks-only Init (simulating v2.4.1 upgrade).
		rep2, err := Init(context.Background(), root, InitOpts{Harnesses: []string{"claude"}})
		if err != nil {
			t.Fatalf("re-Init hooks-only: %v", err)
		}
		foundWarn := false
		for _, w := range rep2.Warnings {
			if strings.Contains(w, "legacy KeepNeuro MCP entry remains in .mcp.json") {
				foundWarn = true
				break
			}
		}
		if !foundWarn {
			t.Fatalf("expected legacy MCP migration warning, got warnings=%v", rep2.Warnings)
		}

		// Plant one known SQLite quarantine file and one unknown user file inside stateDir.
		knownCorrupt := filepath.Join(rep1.StateDir, "index.sqlite3.corrupt-12345")
		unknownCustom := filepath.Join(rep1.StateDir, "custom.corrupt-user.txt")
		if err := os.WriteFile(knownCorrupt, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(unknownCustom, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Deinit(root, true); err != nil {
			t.Fatalf("Deinit --apply: %v", err)
		}
		if _, err := os.Stat(knownCorrupt); !os.IsNotExist(err) {
			t.Fatalf("expected known quarantine file removed by Deinit --apply")
		}
		if _, err := os.Stat(unknownCustom); err != nil {
			t.Fatalf("unknown user file must be preserved by Deinit --apply: %v", err)
		}
	})
}
