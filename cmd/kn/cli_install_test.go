package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/adapter"
	"github.com/ilkerkarakaya/keepneuro/internal/consistency"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func TestCLIIngestSchemaAndDefaultPrepareDot(t *testing.T) {
	// 1. kn ingest --schema works even outside an initialized repo and emits valid JSON.
	var out, errBuf bytes.Buffer
	if code := run([]string{"ingest", "--schema"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("kn ingest --schema failed: code=%d err=%q", code, errBuf.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("parse ingest --schema JSON: %v\nraw:\n%s", err, out.String())
	}
	if int(doc["schema_version"].(float64)) != 2 {
		t.Fatalf("expected schema_version=2, got %+v", doc["schema_version"])
	}
	if _, ok := doc["batch_example"]; !ok {
		t.Fatalf("expected batch_example in schema output")
	}
	if _, ok := doc["single_example"]; !ok {
		t.Fatalf("expected single_example in schema output")
	}

	// 2. Mutual exclusion with --prepare / --apply exits 2.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"ingest", "--schema", "--prepare"}, nil, &out, &errBuf); code != 2 {
		t.Fatalf("expected exit 2 for --schema --prepare, got %d", code)
	}

	// 3. Bare `kn ingest` exits 2 with helpful hint mentioning --schema and /kn ingest.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"ingest"}, nil, &out, &errBuf); code != 2 {
		t.Fatalf("expected exit 2 for bare kn ingest, got %d", code)
	}
	if !strings.Contains(errBuf.String(), "--schema") || !strings.Contains(errBuf.String(), "/kn ingest") {
		t.Fatalf("expected helpful usage/hint on bare kn ingest, got %q", errBuf.String())
	}

	// 4. `kn ingest --prepare --root <repo>` without positional path defaults to "." and extracts repo files.
	repo := testutil.TempDir(t)
	state := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", state)
	if err := os.WriteFile(filepath.Join(repo, "spec.md"), []byte("# Spec\nHeartbeat interval is 15s.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"init", "--root", repo, "--harness", "none"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("kn init failed: code=%d err=%q", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"ingest", "--prepare", "--root", repo}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("kn ingest --prepare (default '.') failed: code=%d err=%q", code, errBuf.String())
	}
	var pkg consistency.IngestBatchPackage
	if err := json.Unmarshal(out.Bytes(), &pkg); err != nil {
		t.Fatalf("parse default ingest --prepare package: %v\nraw:\n%s", err, out.String())
	}
	if len(pkg.Sources) != 1 || pkg.Sources[0].SourcePath != "spec.md" {
		t.Fatalf("expected spec.md in default '.' prepare package, got %+v", pkg.Sources)
	}
}

func TestCLIInstallProjectDryRunApplyUninstall(t *testing.T) {
	base := testutil.TempDir(t)
	fakeHome := filepath.Join(base, "home")
	stateBase := filepath.Join(base, "state")
	repo := filepath.Join(base, "repo")
	_ = os.MkdirAll(fakeHome, 0o755)
	_ = os.MkdirAll(repo, 0o755)
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
	restoreWS := workspace.SetUserHomeDirFuncForTest(func() (string, error) { return fakeHome, nil })
	restoreG := adapter.SetGlobalPathsForTest(
		func() (string, error) { return fakeHome, nil },
		func() (string, error) { return stateBase, nil },
		func(string) string { return "" },
	)
	t.Cleanup(func() {
		restoreG()
		restoreWS()
	})

	var out, errBuf bytes.Buffer
	if code := run([]string{"install", "--platform", "agents", "--project", "--root", repo, "--dry-run", "--json"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("kn install --dry-run failed: code=%d err=%q", code, errBuf.String())
	}
	var dryRep adapter.InstallReport
	if err := json.Unmarshal(out.Bytes(), &dryRep); err != nil {
		t.Fatalf("parse dry-run report: %v", err)
	}
	if !dryRep.DryRun || len(dryRep.Planned) != 1 {
		t.Fatalf("expected 1 planned skill in dry-run, got %+v", dryRep)
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"install", "--platform", "agents", "--project", "--root", repo, "--json"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("kn install --project failed: code=%d err=%q", code, errBuf.String())
	}
	skillPath := filepath.Join(repo, ".agents", "skills", "kn", "SKILL.md")
	if _, err := os.Stat(skillPath); err != nil {
		t.Fatalf("expected installed project skill at %s: %v", skillPath, err)
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"install", "--project", "--root", repo, "--uninstall", "--json"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("kn install --uninstall failed: code=%d err=%q", code, errBuf.String())
	}
	if _, err := os.Stat(skillPath); !os.IsNotExist(err) {
		t.Fatalf("expected skill removed after --uninstall")
	}
}
