package consistency

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func setupIndexedProject(t *testing.T, files map[string]string) (string, *index.Store) {
	t.Helper()
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	for rel, content := range files {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	store, err := index.Open(stateDir, root)
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	t.Cleanup(func() {
		_, _ = store.DB().Exec(`PRAGMA journal_mode=DELETE`)
		_ = store.Close()
		for range 30 {
			if err := os.RemoveAll(stateDir); err == nil {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
	})
	if _, err := store.Sync(context.Background(), root, true); err != nil {
		t.Fatalf("sync index: %v", err)
	}
	return root, store
}

func filterRule(findings []Finding, rule string) []Finding {
	var out []Finding
	for _, f := range findings {
		if f.Rule == rule {
			out = append(out, f)
		}
	}
	return out
}

func assertTwoProofs(t *testing.T, f Finding) {
	t.Helper()
	if f.EvidenceA.Path == "" || f.EvidenceA.LineStart < 1 || f.EvidenceA.LineEnd < f.EvidenceA.LineStart {
		t.Fatalf("invalid EvidenceA: %+v", f.EvidenceA)
	}
	if f.EvidenceB.Path == "" || f.EvidenceB.LineStart < 1 || f.EvidenceB.LineEnd < f.EvidenceB.LineStart {
		t.Fatalf("invalid EvidenceB: %+v", f.EvidenceB)
	}
}

func TestRule1_NumericUnit(t *testing.T) {
	t.Run("product_rows_have_distinct_identities", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"catalog.md": "| Marka | Ürün | Güç |\n| --- | --- | --- |\n| Acme | Alpha | 10 W |\n| Acme | Beta | 20 W |\n| Acme | Alpha | 12 W |\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		got := filterRule(rep.Findings, "numeric_unit")
		if !rep.StrictExitNonZero || len(got) != 1 || got[0].Severity != "error" ||
			got[0].EvidenceA.LineStart != 3 || got[0].EvidenceB.LineStart != 5 {
			t.Fatalf("want only the conflict for Alpha, got %+v", got)
		}
	})

	t.Run("ambiguous_rows_warn_but_matching_scope_conflicts", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"limits.md": `| Service | Timeout | Scope |
| --- | --- | --- |
| worker | 1 s | |
| worker | 2 s | |
| worker | 3 s | prod |
| worker | 4 s | production |
`,
		})
		rep, err := Check(context.Background(), store, CheckOpts{Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		got := filterRule(rep.Findings, "numeric_unit")
		if !rep.StrictExitNonZero || len(got) != 2 || got[0].Severity != "warning" ||
			got[0].Scope != "" || got[1].Severity != "error" || got[1].Scope != "prod" {
			t.Fatalf("want an unscoped warning and one prod error, got %+v", got)
		}
	})

	t.Run("tables_in_sibling_folders_warn_without_a_scope", func(t *testing.T) {
		table := func(part, scope string) string {
			return "| Part | Package | Scope |\n| --- | --- | --- |\n| C1 | " + part + " | " + scope + " |\n"
		}
		for _, tc := range []struct {
			name, a, b, scope, want string
		}{
			{"sibling boards", "board_a/bom.md", "board_b/bom.md", "", "warning"},
			{"explicit scope", "board_a/bom.md", "board_b/bom.md", "prod", "error"},
			{"parent document", "README.md", "docs/bom.md", "", "error"},
			{"same folder", "docs/a.md", "docs/b.md", "", "error"},
			{"folder name suggests an environment", "boards/pcb_production/bom.md", "draft/led_production/bom.md", "", "warning"},
			{"same production folder", "pcb_production/a.md", "pcb_production/b.md", "", "error"},
		} {
			_, store := setupIndexedProject(t, map[string]string{tc.a: table("1206", tc.scope), tc.b: table("1210", tc.scope)})
			rep, err := Check(context.Background(), store, CheckOpts{Strict: true})
			if err != nil {
				t.Fatal(err)
			}
			got := filterRule(rep.Findings, "numeric_unit")
			if len(got) != 1 || got[0].Severity != tc.want || rep.StrictExitNonZero != (tc.want == "error") {
				t.Fatalf("%s: want one %s, got %+v", tc.name, tc.want, got)
			}
		}
	})

	// A table in an unrelated folder must not downgrade or hide a conflict
	// between two documents that belong together, whatever the file order.
	t.Run("sibling_folder_does_not_hide_a_conflict", func(t *testing.T) {
		table := func(part string) string {
			return "| Part | Package |\n| --- | --- |\n| C1 | " + part + " |\n"
		}
		for _, other := range []struct{ path, value string }{
			{"a/bom.md", "1206"}, {"a/bom.md", "1210"}, {"a/bom.md", "0805"}, {"z/bom.md", "1206"}, {"z/bom.md", "1210"},
		} {
			for _, pair := range [][2]string{{"docs/a.md", "docs/b.md"}, {"docs/a.md", "docs/sub/b.md"}} {
				_, store := setupIndexedProject(t, map[string]string{
					pair[0]: table("1206"), pair[1]: table("1210"), other.path: table(other.value),
				})
				for _, changed := range [][]string{nil, {pair[0]}, {pair[1]}} {
					rep, err := Check(context.Background(), store, CheckOpts{Strict: true, ChangedPaths: changed})
					if err != nil {
						t.Fatal(err)
					}
					errorsFound := 0
					for _, f := range filterRule(rep.Findings, "numeric_unit") {
						if f.Severity == "error" {
							errorsFound++
							if f.EvidenceA.Path == other.path || f.EvidenceB.Path == other.path {
								t.Errorf("sibling folder reported as an error: %+v", f)
							}
						}
					}
					if errorsFound != 1 || !rep.StrictExitNonZero {
						t.Errorf("other=%v pair=%v changed=%v: want one error, got %+v", other, pair, changed, rep.Findings)
					}
				}
			}
		}
	})

	t.Run("matching_measurement_alone_does_not_identify_a_product", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"designs.md": "| Part | Modules | Power |\n| --- | --- | --- |\n| Driver | 2 | 48 W |\n| Driver | 4 | 48 W |\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		got := filterRule(rep.Findings, "numeric_unit")
		if rep.StrictExitNonZero || len(got) != 1 || got[0].Severity != "warning" || got[0].Key != "Driver.Modules" {
			t.Fatalf("want one non-blocking difference in module counts, got %+v", got)
		}
	})

	t.Run("repeated_scenario_after_a_different_first_row", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"catalog.md": `| Brand | Model | Modules | Power |
| --- | --- | --- | --- |
| Acme | Alpha | 2 | 48 W |
| Acme | Alpha | 4 | 96 W |
| Acme | Alpha | 4 | 100 W |
`,
		})
		rep, err := Check(context.Background(), store, CheckOpts{Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		got := filterRule(rep.Findings, "numeric_unit")
		errors := 0
		for _, f := range got {
			if f.Severity == "error" {
				errors++
				if f.Key != "Acme.Power" || f.EvidenceA.LineStart != 4 || f.EvidenceB.LineStart != 5 {
					t.Fatalf("only the four-module rows conflict, got %+v", f)
				}
			}
		}
		if !rep.StrictExitNonZero || errors != 1 {
			t.Fatalf("want one error for the repeated configuration, got %+v", got)
		}
	})

	t.Run("later_shared_row_conflicts_with_changed_service", func(t *testing.T) {
		const changed = "services/worker/limits.yaml"
		_, store := setupIndexedProject(t, map[string]string{
			"shared.md": "| Service | Timeout |\n| --- | --- |\n| worker | 1 s |\n| worker | 2 s |\n",
			changed:     "worker:\n  timeout: 1000 ms\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{Strict: true, ChangedPaths: []string{changed}})
		if err != nil {
			t.Fatal(err)
		}
		got := filterRule(rep.Findings, "numeric_unit")
		if !rep.StrictExitNonZero || len(got) != 1 || got[0].Severity != "error" ||
			got[0].EvidenceA.Path != "shared.md" || got[0].EvidenceA.LineStart != 4 || got[0].EvidenceB.Path != changed {
			t.Fatalf("want a cross-file error against the second shared row, got %+v", got)
		}
	})

	t.Run("product_aliases_preserve_cross_document_conflicts", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"catalog.md": "| Brand | Product | Power |\n| --- | --- | --- |\n| Acme | Alpha | 10 W |\n| Acme | Beta | 20 W |\n",
			"spec.md":    "| Brand | Power | Ürün |\n| --- | --- | --- |\n| Acme | 22 W | Beta |\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatal(err)
		}
		got := filterRule(rep.Findings, "numeric_unit")
		if len(got) != 1 || got[0].EvidenceA.LineStart != 4 || got[0].EvidenceB.Path != "spec.md" {
			t.Fatalf("want the cross-document conflict for Beta, got %+v", got)
		}
	})

	t.Run("equivalent_units_zero_findings", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"config/prod.yaml": "worker:\n  timeout: 1 s\n",
			"docs/spec.md":     "| Service | Timeout | Scope |\n| --- | --- | --- |\n| worker | 1000 ms | prod |\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if got := filterRule(rep.Findings, "numeric_unit"); len(got) != 0 {
			t.Fatalf("expected 0 findings for 1 s vs 1000 ms, got %+v", got)
		}
	})

	t.Run("different_scopes_never_conflict", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"config/test.yaml": "worker:\n  timeout: 1 s\n",
			"config/prod.yaml": "worker:\n  timeout: 30 s\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if got := filterRule(rep.Findings, "numeric_unit"); len(got) != 0 {
			t.Fatalf("expected 0 findings across test vs prod scopes, got %+v", got)
		}
	})

	t.Run("same_scope_contradiction_emits_finding_with_two_proofs", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"config/prod.yaml": "worker:\n  timeout: 1 s\n",
			"docs/spec.md":     "| Service | Timeout | Scope |\n| --- | --- | --- |\n| worker | 30 s | prod |\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{Strict: true})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		got := filterRule(rep.Findings, "numeric_unit")
		if len(got) != 1 {
			t.Fatalf("expected 1 numeric_unit finding, got %d: %+v", len(got), got)
		}
		assertTwoProofs(t, got[0])
		if !rep.StrictExitNonZero {
			t.Fatalf("expected StrictExitNonZero=true")
		}
	})

	t.Run("prose_only_numbers_ignored", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"config/prod.yaml": "worker:\n  timeout: 30 s\n",
			"docs/notes.md":    "# Notes\n\nIn general a worker timeout of 5 s feels fast in prose.\n",
		})
		// Explicitly insert a prose claim into SQLite to verify Rule 1 SQL excludes source_kind='prose'.
		_, err := store.DB().Exec(`INSERT INTO claims(file_path, entity, attribute, scope, value_raw, unit_raw, source_kind, line_start, line_end, file_sha) VALUES ('docs/notes.md', 'worker', 'timeout', 'prod', '5', 's', 'prose', 3, 3, 'abc')`)
		if err != nil {
			t.Fatalf("insert prose claim: %v", err)
		}
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if got := filterRule(rep.Findings, "numeric_unit"); len(got) != 0 {
			t.Fatalf("expected 0 findings for prose-only claims, got %+v", got)
		}
	})

	t.Run("superseded_record_ignored", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"config/prod.yaml":    "worker:\n  timeout: 30 s\n",
			"brain/memory/old.md": "---\nid: worker-old\nstatus: superseded\nsuperseded_by: worker-new\nscope: prod\n---\n| Service | Timeout | Scope |\n| --- | --- | --- |\n| worker | 1 s | prod |\n",
			"brain/memory/new.md": "---\nid: worker-new\nstatus: active\nscope: prod\n---\nUpdated timeout.\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if got := filterRule(rep.Findings, "numeric_unit"); len(got) != 0 {
			t.Fatalf("expected 0 findings for superseded record, got %+v", got)
		}
	})

	t.Run("turkish_identifier_folding_detects_conflict", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"config/prod.yaml": "motor:\n  sıcaklık: 80 C\n",
			"docs/spec.md":     "| Unit | sicaklik | Scope |\n| --- | --- | --- |\n| motor | 95 C | prod |\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		got := filterRule(rep.Findings, "numeric_unit")
		if len(got) != 1 {
			t.Fatalf("expected 1 finding for folded Turkish identifier, got %d: %+v", len(got), got)
		}
		assertTwoProofs(t, got[0])
	})

	t.Run("array_metadata_and_same_file_code_vars_ignored_real_conflict_kept", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"kb/mod01.yaml": "meta:\n  konu_no: 1\n  surum: 2\n  toplam_kaynak: 12\nkaynaklar:\n  - yil: 2021\n  - yil: 2024\n",
			"kb/mod02.yaml": "meta:\n  konu_no: 2\n  surum: 3\n  toplam_kaynak: 18\nkaynaklar:\n  - yil: 2019\n  - yil: 2025\n",
			"web/app_3d.js": "function a() { const sz = 10; const S = 1; return sz + S; }\nfunction b() { const sz = 24; const S = 2; return sz + S; }\n",
			"cfg/a.yaml":    "inverter:\n  power: 58.5 kW\n",
			"cfg/b.yaml":    "inverter:\n  power: 52.65 kW\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		got := filterRule(rep.Findings, "numeric_unit")
		if len(got) != 1 {
			t.Fatalf("expected exactly 1 real numeric_unit finding (inverter.power), got %d: %+v", len(got), got)
		}
		if got[0].Key != "inverter.power" {
			t.Fatalf("expected finding key inverter.power, got %q (%+v)", got[0].Key, got[0])
		}
		assertTwoProofs(t, got[0])
	})
}

func TestRule2_SymbolRef(t *testing.T) {

	t.Run("missing_symbol_and_file_flagged", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"internal/auth/login.go": "package auth\n\nfunc VerifySession() bool { return true }\n",
			"brain/memory/m1.md":     "---\nid: mem-1\nstatus: active\n---\nFixed in `auth.OldVerify` and `internal/auth/deleted.go`.\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		got := filterRule(rep.Findings, "symbol_ref")
		if len(got) != 2 {
			t.Fatalf("expected 2 symbol_ref findings, got %d: %+v", len(got), got)
		}
		for _, f := range got {
			assertTwoProofs(t, f)
		}
	})

	t.Run("existing_symbol_and_file_zero_findings", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"internal/auth/login.go":  "package auth\n\nfunc VerifySession() bool { return true }\n",
			"internal/index/sync.go":  "package index\n\nfunc Sync() {}\n",
			"internal/index/store.go": "package index\n\nfunc Open() {}\n",
			"brain/memory/m1.md": "---\nid: mem-1\nstatus: active\nfix_ref:\n  - internal/auth/login.go\n---\n" +
				"Uses `auth.VerifySession` in `internal/auth/login.go`, `sync.Mutex`, `store.sqlite3`, `config.yaml`, `foo.go`, `app.py`, and `fmt.Sprintf`.\n\n" +
				"````markdown\n```\nInside nested fence: `internal/nonexistent/file.go` and `auth.DeletedInFence`\n```\n````\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if got := filterRule(rep.Findings, "symbol_ref"); len(got) != 0 {
			t.Fatalf("expected 0 symbol_ref findings, got %+v", got)
		}
	})

	t.Run("non_go_module_stem_checked", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"scripts/helpers.mjs": "export function formatDate() { return '' }\n",
			"brain/memory/m2.md":  "---\nid: mem-2\nstatus: active\n---\nCalls `helpers.formatDate` and `helpers.removedFn`.\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		got := filterRule(rep.Findings, "symbol_ref")
		if len(got) != 1 || got[0].Key != "helpers.removedFn" {
			t.Fatalf("expected 1 finding for helpers.removedFn, got %+v", got)
		}
	})
}

func TestRule3_ConfigEnv(t *testing.T) {

	t.Run("renamed_env_key_flagged", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			".env.example": "API_TIMEOUT_OLD=30s\n",
			"src/main.go":  "package main\n\nimport \"os\"\n\nfunc run() string { return os.Getenv(\"API_TIMEOUT_NEW\") }\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		got := filterRule(rep.Findings, "config_env")
		if len(got) != 1 {
			t.Fatalf("expected 1 config_env finding, got %d: %+v", len(got), got)
		}
		assertTwoProofs(t, got[0])
		if got[0].EvidenceA.Path != ".env.example" || got[0].EvidenceB.Path != "src/main.go" {
			t.Fatalf("unexpected evidence paths: A=%+v B=%+v", got[0].EvidenceA, got[0].EvidenceB)
		}
	})

	t.Run("matching_env_key_zero_findings", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			".env.example": "API_TIMEOUT=30s\n",
			"src/main.go":  "package main\n\nimport \"os\"\n\nfunc run() string { return os.Getenv(\"API_TIMEOUT\") }\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if got := filterRule(rep.Findings, "config_env"); len(got) != 0 {
			t.Fatalf("expected 0 config_env findings, got %+v", got)
		}
	})

	t.Run("no_env_file_in_project_zero_findings", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"src/main.go": "package main\n\nimport \"os\"\n\nfunc run() string { return os.Getenv(\"CUSTOM_FLAG\") }\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if got := filterRule(rep.Findings, "config_env"); len(got) != 0 {
			t.Fatalf("expected 0 findings when project has no .env file, got %+v", got)
		}
	})

	t.Run("ambient_env_and_test_files_ignored", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			".env.example":    "APP_PORT=8080\n",
			"src/main.go":     "package main\n\nimport \"os\"\n\nfunc run() string { return os.Getenv(\"http_proxy\") + os.Getenv(\"GITHUB_ACTIONS\") + os.Getenv(\"APP_PORT\") }\n",
			"src/app_test.go": "package main\n\nimport \"os\"\n\nfunc helper() string { return os.Getenv(\"TEST_ONLY_SECRET_FLAG\") }\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if got := filterRule(rep.Findings, "config_env"); len(got) != 0 {
			t.Fatalf("expected 0 findings for ambient env & test files, got %+v", got)
		}
	})
}

func TestRule4_AnchorDrift(t *testing.T) {

	t.Run("past_eof_anchor_flagged", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"src/app.go":         "package app\n\nconst Timeout = 30\n",
			"brain/wiki/note.md": "Timeout is configured here ^[verified:src/app.go:L50-L60].\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		got := filterRule(rep.Findings, "anchor_drift")
		if len(got) != 1 {
			t.Fatalf("expected 1 anchor_drift finding, got %d: %+v", len(got), got)
		}
		assertTwoProofs(t, got[0])
	})

	t.Run("valid_anchor_matching_token_zero_findings", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"src/app.go":         "package app\n\nconst MaxRetries = 5\n",
			"brain/wiki/note.md": "Retries use `MaxRetries` ^[verified:src/app.go:L1-L3].\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if got := filterRule(rep.Findings, "anchor_drift"); len(got) != 0 {
			t.Fatalf("expected 0 anchor_drift findings, got %+v", got)
		}
	})

	t.Run("drifted_anchor_missing_token_flagged", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"src/app.go":         "package app\n\nconst MaxRetries = 10\n",
			"brain/wiki/note.md": "Retries use `MaxRetries = 5` ^[verified:src/app.go:L1-L3].\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		got := filterRule(rep.Findings, "anchor_drift")
		if len(got) != 1 {
			t.Fatalf("expected 1 drifted anchor finding, got %d: %+v", len(got), got)
		}
		assertTwoProofs(t, got[0])
	})

	t.Run("inline_code_doc_examples_and_multi_anchor_line", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"src/a.go":           "package a\nconst Alpha = 1\n",
			"src/b.go":           "package b\nconst Beta = 2\n",
			"brain/wiki/docs.md": "Syntax example: `^[verified:src/missing.go:L99-L100]` and plain verified:src/missing.go:L99.\nValues `Alpha` ^[verified:src/a.go:L1-L2] and `Beta` ^[verified:src/b.go:L1-L2].\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if got := filterRule(rep.Findings, "anchor_drift"); len(got) != 0 {
			t.Fatalf("expected 0 anchor_drift findings for doc examples and valid multi-anchor line, got %+v", got)
		}
	})

	t.Run("zero_and_inverted_anchor_ranges_flagged", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"src/app.go":        "package app\nconst A = 1\nconst B = 2\n",
			"brain/wiki/bad.md": "Bad zero ^[verified:src/app.go:L0-L2].\nBad inverted ^[verified:src/app.go:L3-L1].\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		got := filterRule(rep.Findings, "anchor_drift")
		if len(got) != 2 {
			t.Fatalf("expected 2 invalid range anchor findings, got %d: %+v", len(got), got)
		}
		for _, f := range got {
			assertTwoProofs(t, f)
		}
	})
}

func TestRule5_LifecycleAndChangedPaths(t *testing.T) {

	t.Run("dangling_superseded_by_flagged", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"brain/memory/a.md": "---\nid: rec-a\nstatus: superseded\nsuperseded_by: rec-missing\n---\nOld record.\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		got := filterRule(rep.Findings, "lifecycle")
		if len(got) != 1 {
			t.Fatalf("expected 1 dangling lifecycle finding, got %d: %+v", len(got), got)
		}
		assertTwoProofs(t, got[0])
	})

	t.Run("cyclic_superseded_by_flagged", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"brain/memory/a.md": "---\nid: rec-a\nstatus: superseded\nsuperseded_by: rec-b\n---\nA.\n",
			"brain/memory/b.md": "---\nid: rec-b\nstatus: superseded\nsuperseded_by: rec-a\n---\nB.\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		got := filterRule(rep.Findings, "lifecycle")
		if len(got) != 1 {
			t.Fatalf("expected 1 cyclic lifecycle finding, got %d: %+v", len(got), got)
		}
		assertTwoProofs(t, got[0])
	})

	t.Run("duplicate_active_id_same_scope_flagged", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"brain/memory/a.md": "---\nid: rec-dup\nstatus: active\nscope: prod\n---\nFirst.\n",
			"brain/memory/b.md": "---\nid: rec-dup\nstatus: active\nscope: prod\n---\nSecond.\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		got := filterRule(rep.Findings, "lifecycle")
		if len(got) != 1 {
			t.Fatalf("expected 1 duplicate lifecycle finding, got %d: %+v", len(got), got)
		}
		assertTwoProofs(t, got[0])
	})

	t.Run("valid_chain_zero_findings", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"brain/memory/a.md": "---\nid: rec-a\nstatus: superseded\nsuperseded_by: rec-b\n---\nOld.\n",
			"brain/memory/b.md": "---\nid: rec-b\nstatus: active\n---\nCurrent.\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if got := filterRule(rep.Findings, "lifecycle"); len(got) != 0 {
			t.Fatalf("expected 0 lifecycle findings for valid chain, got %+v", got)
		}
	})

	t.Run("rules_md_kn_rule_blocks_lifecycle", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"brain/memory/old.md": "---\nid: mem-old\nstatus: superseded\nsuperseded_by: rule-active\n---\nSuperseded by rules.md entry.\n",
			"brain/memory/rules.md": "# Rules\n\n" +
				"<!-- kn-rule:start {\"id\":\"rule-active\",\"status\":\"active\",\"scope\":\"prod\"} -->\nRule body.\n<!-- kn-rule:end -->\n" +
				"<!-- kn-rule:start {\"id\":\"rule-dup\",\"status\":\"active\",\"scope\":\"prod\"} -->\nDup 1.\n<!-- kn-rule:end -->\n" +
				"<!-- kn-rule:start {\"id\":\"rule-dup\",\"status\":\"active\",\"scope\":\"prod\"} -->\nDup 2.\n<!-- kn-rule:end -->\n" +
				"<!-- kn-rule:start {\"id\":\"rule-dangling\",\"status\":\"superseded\",\"superseded_by\":\"rule-missing\"} -->\nDangling.\n<!-- kn-rule:end -->\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		got := filterRule(rep.Findings, "lifecycle")
		if len(got) != 2 {
			t.Fatalf("expected 2 lifecycle findings (dup + dangling in rules.md, 0 for valid cross-ref), got %d: %+v", len(got), got)
		}
		for _, f := range got {
			assertTwoProofs(t, f)
		}
	})

	t.Run("changed_paths_filters_findings", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"config/prod.yaml": "worker:\n  timeout: 1 s\n",
			"docs/spec.md":     "| Service | Timeout | Scope |\n| --- | --- | --- |\n| worker | 30 s | prod |\n",
			"docs/other.md":    "# Unrelated\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{ChangedPaths: []string{"docs/other.md"}})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if len(rep.Findings) != 0 {
			t.Fatalf("expected 0 findings when only unrelated path changed, got %+v", rep.Findings)
		}
		repHit, err := Check(context.Background(), store, CheckOpts{ChangedPaths: []string{"config/prod.yaml"}})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if len(repHit.Findings) != 1 {
			t.Fatalf("expected 1 finding when conflicting path changed, got %+v", repHit.Findings)
		}
	})

	t.Run("monorepo_services_isolated_and_strict_ignores_warnings", func(t *testing.T) {
		_, store := setupIndexedProject(t, map[string]string{
			"services/auth/config.yaml":    "worker:\n  timeout: 5 s\n",
			"services/billing/config.yaml": "worker:\n  timeout: 30 s\n",
			"services/auth/main.go":        "package auth\nimport \"os\"\nfunc Env() string { return os.Getenv(\"UNLISTED_OPTIONAL_FLAG\") }\n",
		})
		rep, err := Check(context.Background(), store, CheckOpts{Strict: true})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if got := filterRule(rep.Findings, "numeric_unit"); len(got) != 0 {
			t.Fatalf("different monorepo services must not conflict on numeric_unit, got %+v", got)
		}
		// Only warning-level config_env finding should exist, so StrictExitNonZero must stay false!
		if rep.StrictExitNonZero {
			t.Fatalf("expected StrictExitNonZero=false when only warnings exist, got findings=%+v", rep.Findings)
		}

		// Shared baseline vs second file in a service must still surface under --changed!
		_, store2 := setupIndexedProject(t, map[string]string{
			"config/shared.yaml":  "worker:\n  timeout: 5 s\n",
			"services/svc/a.yaml": "worker:\n  timeout: 10 s\n",
			"services/svc/b.yaml": "worker:\n  timeout: 10 s\n",
		})
		repB, err := Check(context.Background(), store2, CheckOpts{ChangedPaths: []string{"services/svc/b.yaml"}, Strict: true})
		if err != nil {
			t.Fatalf("Check changed b.yaml: %v", err)
		}
		if len(filterRule(repB.Findings, "numeric_unit")) != 1 || !repB.StrictExitNonZero {
			t.Fatalf("expected 1 numeric_unit error when services/svc/b.yaml changed against shared 5s, got %+v", repB)
		}
	})
}
