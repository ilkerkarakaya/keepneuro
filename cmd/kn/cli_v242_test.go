package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/consistency"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestCLIV242VersionIDEMCPAndBatchIngest(t *testing.T) {
	base := testutil.TempDir(t)
	stateDir := filepath.Join(base, "state")
	repo := filepath.Join(base, "repo")
	docsDir := filepath.Join(repo, "docs")
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateDir)

	// 1. kn version reports canonical schema.AppVersion.
	var out, errBuf bytes.Buffer
	if code := run([]string{"version"}, nil, &out, &errBuf); code != 0 || strings.TrimSpace(out.String()) != "kn "+schema.AppVersion {
		t.Fatalf("unexpected version output: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// 2. kn deinit --global-hooks --root . must fail with exit code 2.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"deinit", "--global-hooks", "--root", repo}, nil, &out, &errBuf); code != 2 {
		t.Fatalf("expected exit 2 combining --global-hooks and --root, got code=%d err=%q", code, errBuf.String())
	}

	// 3. kn init --harness none --ide cursor,vscode,windsurf
	aBytes := []byte("# Alpha\nAlpha timeout is 33 seconds.\n")
	bBytes := []byte("# Beta\nBeta retry cap is 5 attempts.\n")
	_ = os.WriteFile(filepath.Join(docsDir, "a.md"), aBytes, 0o644)
	_ = os.WriteFile(filepath.Join(docsDir, "b.md"), bBytes, 0o644)

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"init", "--root", repo, "--harness", "none", "--ide", "cursor,vscode,windsurf"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("kn init --ide failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "mcp_config.json") {
		t.Fatalf("expected Windsurf snippet in init stdout, got:\n%s", out.String())
	}

	// 4. Directory prepare + batch apply + recall verification.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"ingest", "docs", "--prepare", "--max-tokens", "4000", "--root", repo}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("kn ingest docs --prepare failed: code=%d err=%q", code, errBuf.String())
	}
	var batchPkg consistency.IngestBatchPackage
	if err := json.Unmarshal(out.Bytes(), &batchPkg); err != nil {
		t.Fatalf("parse batch ingest package: %v\nraw:\n%s", err, out.String())
	}
	if len(batchPkg.Sources) != 2 {
		t.Fatalf("expected 2 sources in docs/, got %d", len(batchPkg.Sources))
	}

	sumA := sha256.Sum256(aBytes)
	sumB := sha256.Sum256(bBytes)
	applyPayload := consistency.IngestBatchApplyPayload{
		SchemaVersion: schema.SchemaVersion,
		Items: []consistency.IngestApplyPayload{
			{
				TargetRelPath: ".brain/wiki/alpha.md",
				Title:         "Alpha Timeout",
				Kind:          "wiki",
				Body:          "Alpha timeout is 33 seconds.",
				Evidence: []schema.EvidenceV2{{
					Path: "docs/a.md", LineStart: 1, LineEnd: 2, SHA256: hex.EncodeToString(sumA[:]), Excerpt: "33 seconds",
				}},
			},
			{
				TargetRelPath: ".brain/wiki/beta.md",
				Title:         "Beta Retries",
				Kind:          "wiki",
				Body:          "Beta retry cap is 5 attempts.",
				Evidence: []schema.EvidenceV2{{
					Path: "docs/b.md", LineStart: 1, LineEnd: 2, SHA256: hex.EncodeToString(sumB[:]), Excerpt: "5 attempts",
				}},
			},
		},
	}
	applyFile := filepath.Join(base, "batch-apply.json")
	rawApply, _ := json.Marshal(applyPayload)
	if err := os.WriteFile(applyFile, rawApply, 0o644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"ingest", "--apply", applyFile, "--root", repo}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("kn ingest --apply batch failed: code=%d err=%q", code, errBuf.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 applied target paths, got %v", lines)
	}

	// 5. Reject mutually exclusive --prepare --apply.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"ingest", "docs", "--prepare", "--apply", applyFile, "--root", repo}, nil, &out, &errBuf); code != 2 {
		t.Fatalf("expected exit 2 on mutually exclusive --prepare + --apply, got %d", code)
	}
}

func TestCLIIngestApplyPropagatesSyncFailure(t *testing.T) {
	base := testutil.TempDir(t)
	stateBase := filepath.Join(base, "state")
	repo := filepath.Join(base, "repo")
	docsDir := filepath.Join(repo, "docs")
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

	srcBytes := []byte("# Sync Check\nCache TTL is 90 seconds.\n")
	if err := os.WriteFile(filepath.Join(docsDir, "cache.md"), srcBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	if code := run([]string{"init", "--root", repo, "--harness", "none"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("kn init failed: code=%d err=%s", code, errBuf.String())
	}

	// Sabotage index.sqlite3 by replacing it with a directory so index.Open fails deterministically.
	_, stateDir, _, err := resolveEnv(repo)
	if err != nil {
		t.Fatal(err)
	}
	idxPath := filepath.Join(stateDir, "index.sqlite3")
	_ = os.Remove(idxPath)
	_ = os.Remove(idxPath + "-wal")
	_ = os.Remove(idxPath + "-shm")
	if err := os.MkdirAll(idxPath, 0o700); err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256(srcBytes)
	applyPayload := consistency.IngestBatchApplyPayload{
		SchemaVersion: schema.SchemaVersion,
		Items: []consistency.IngestApplyPayload{{
			TargetRelPath: ".brain/wiki/cache.md",
			Title:         "Cache TTL",
			Kind:          "wiki",
			Body:          "Cache TTL is 90 seconds.",
			Evidence: []schema.EvidenceV2{{
				Path: "docs/cache.md", LineStart: 1, LineEnd: 2, SHA256: hex.EncodeToString(sum[:]), Excerpt: "90 seconds",
			}},
		}},
	}
	applyFile := filepath.Join(base, "sync-fail.json")
	rawApply, _ := json.Marshal(applyPayload)
	if err := os.WriteFile(applyFile, rawApply, 0o644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errBuf.Reset()
	code := run([]string{"ingest", "--apply", applyFile, "--root", repo}, nil, &out, &errBuf)
	if code == 0 {
		t.Fatalf("expected non-zero exit when incremental index sync fails, got code=0 stdout=%q", out.String())
	}
	if !strings.Contains(errBuf.String(), "incremental index sync failed") {
		t.Fatalf("expected stderr to mention incremental index sync failure, got %q", errBuf.String())
	}
}

func TestCLITwoProcessConcurrentIngestApplySerialized(t *testing.T) {
	base := testutil.TempDir(t)
	stateBase := filepath.Join(base, "state")
	repo := filepath.Join(base, "repo")
	docsDir := filepath.Join(repo, "docs")
	binDir := filepath.Join(base, "bin")
	for _, d := range []string{docsDir, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	binName := "kn"
	if runtime.GOOS == "windows" {
		binName = "kn.exe"
	}
	knBin := filepath.Join(binDir, binName)
	build := exec.Command("go", "build", "-o", knBin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build kn binary: %v\n%s", err, string(out))
	}

	srcA := []byte("# Doc A\nAlpha limit is 11.\n")
	srcB := []byte("# Doc B\nBeta limit is 22.\n")
	_ = os.WriteFile(filepath.Join(docsDir, "a.md"), srcA, 0o644)
	_ = os.WriteFile(filepath.Join(docsDir, "b.md"), srcB, 0o644)

	runBin := func(args ...string) (string, error) {
		cmd := exec.Command(knBin, args...)
		cmd.Env = append(os.Environ(), "KEEPNEURO_STATE_DIR="+stateBase)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := runBin("init", "--root", repo, "--harness", "none"); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}

	sumA, sumB := sha256.Sum256(srcA), sha256.Sum256(srcB)
	makePayload := func(file, target, title, srcRel, excerpt string, sum [32]byte) string {
		p := consistency.IngestBatchApplyPayload{
			SchemaVersion: schema.SchemaVersion,
			Items: []consistency.IngestApplyPayload{{
				TargetRelPath: target, Title: title, Kind: "wiki", Body: excerpt,
				Evidence: []schema.EvidenceV2{{Path: srcRel, LineStart: 1, LineEnd: 2, SHA256: hex.EncodeToString(sum[:]), Excerpt: excerpt}},
			}},
		}
		raw, _ := json.Marshal(p)
		abs := filepath.Join(base, file)
		if err := os.WriteFile(abs, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		return abs
	}
	payA := makePayload("a.json", ".brain/wiki/proc-a.md", "Proc A", "docs/a.md", "Alpha limit is 11", sumA)
	payB := makePayload("b.json", ".brain/wiki/proc-b.md", "Proc B", "docs/b.md", "Beta limit is 22", sumB)

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, pay := range []string{payA, payB} {
		pay := pay
		wg.Add(1)
		go func() {
			defer wg.Done()
			if out, err := runBin("ingest", "--apply", pay, "--root", repo); err != nil {
				errs <- os.ErrInvalid
				t.Errorf("concurrent ingest --apply %s failed: %v\n%s", pay, err, out)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for range errs {
		t.FailNow()
	}

	// Both applied targets must exist on disk AND be indexed cleanly in SQLite (recallable).
	for _, want := range []struct{ rel, query string }{
		{".brain/wiki/proc-a.md", "Alpha limit is 11"},
		{".brain/wiki/proc-b.md", "Beta limit is 22"},
	} {
		if _, err := os.Stat(filepath.Join(repo, filepath.FromSlash(want.rel))); err != nil {
			t.Fatalf("missing concurrently applied wiki file %s: %v", want.rel, err)
		}
		if out, err := runBin("recall", want.query, "--root", repo); err != nil || !strings.Contains(out, want.rel) {
			t.Fatalf("expected concurrently applied %s indexed & recallable, err=%v out=%s", want.rel, err, out)
		}
	}
}

func TestCLIRecallAndStatusNeverLeakSecretsOrIgnoredRecords(t *testing.T) {
	repo := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", stateDir)
	t.Setenv("HOME", testutil.TempDir(t))
	t.Setenv("USERPROFILE", os.Getenv("HOME"))

	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs", "arch.md"), []byte("# Arch\nMaxRetries is 5.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	runCLI := func(args ...string) (string, string, int) {
		var outBuf, errBuf bytes.Buffer
		code := run(args, strings.NewReader(""), &outBuf, &errBuf)
		return outBuf.String(), errBuf.String(), code
	}

	if _, errOut, code := runCLI("init", "--root", repo, "--harness", "claude"); code != 0 {
		t.Fatalf("init failed code=%d err=%s", code, errOut)
	}

	// P1-17A & P1-18A: `kn recall --json` must NEVER echo raw secret query or decontextualized password fragments,
	// including on negative budget early returns and queries > 4096 bytes.
	for _, qArgs := range [][]string{
		{"recall", "why did DB_PASSWORD=hUnt3r!9z fail?", "--root", repo, "--json"},
		{"recall", "why did DB_PASSWORD=hUnt3r!9z fail?", "--root", repo, "--budget=-1", "--json"},
		{"recall", strings.Repeat("alpha ", 700) + "DB_PASSWORD=hUnt3r!9z", "--root", repo, "--json"},
	} {
		recOut, recErr, recCode := runCLI(qArgs...)
		if recCode != 0 {
			t.Fatalf("%v failed code=%d err=%s", qArgs, recCode, recErr)
		}
		if strings.Contains(strings.ToLower(recOut), "hunt3r") {
			t.Fatalf("%v leaked secret query/fragment: %s", qArgs, recOut)
		}
		if !strings.Contains(recOut, `"query": "[REDACTED]"`) {
			t.Fatalf("expected redacted query in %v output, got: %s", qArgs, recOut)
		}
	}

	// P1-17C: `kn status` (plain text & JSON) must honor .brain/.brain-ignore AND redact secret titles/IDs.
	secretTok := "ghp_1234567890abcdef1234567890abcdef1234"
	if err := os.MkdirAll(filepath.Join(repo, ".brain", "memory", "decisions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".brain", ".brain-ignore"), []byte(".brain/memory/decisions/ignored.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ignoredMD := "---\nschema_version: 2\nid: dec-ignored-secret\nkind: decision\ntitle: IgnoredPrivateRecordName\nstatus: active\n---\nSecret ignored body.\n"
	leakedMD := "---\nschema_version: 2\nid: dec-" + secretTok + "\nkind: decision\ntitle: Token " + secretTok + "\nstatus: active\n---\nBody.\n"
	if err := os.WriteFile(filepath.Join(repo, ".brain", "memory", "decisions", "ignored.md"), []byte(ignoredMD), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".brain", "memory", "decisions", "leaked.md"), []byte(leakedMD), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"status", "--root", repo},
		{"status", "--root", repo, "--json"},
	} {
		out, errOut, code := runCLI(args...)
		if code != 0 {
			t.Fatalf("%v failed code=%d err=%s", args, code, errOut)
		}
		if strings.Contains(out, "IgnoredPrivateRecordName") || strings.Contains(out, "dec-ignored-secret") {
			t.Fatalf("%v leaked ignored memory record: %s", args, out)
		}
		if strings.Contains(out, secretTok) {
			t.Fatalf("%v leaked raw secret from hand-edited memory record: %s", args, out)
		}
	}

	// Sol P2: CLI flag parse errors must also redact secret material via sanitizingWriter.
	_, flagErrOut, flagCode := runCLI("recall", "--unknown-"+secretTok, "--root", repo)
	if flagCode == 0 {
		t.Fatalf("expected non-zero exit for unknown flag")
	}
	if strings.Contains(flagErrOut, secretTok) {
		t.Fatalf("CLI flag parse error leaked raw secret token to stderr: %s", flagErrOut)
	}
}

func TestCLIDoctorPruneDryRunAndApply(t *testing.T) {
	stateBase := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
	t.Setenv("HOME", testutil.TempDir(t))
	t.Setenv("USERPROFILE", os.Getenv("HOME"))

	runCLI := func(args ...string) (string, string, int) {
		var outBuf, errBuf bytes.Buffer
		code := run(args, strings.NewReader(""), &outBuf, &errBuf)
		return outBuf.String(), errBuf.String(), code
	}

	// Create one live project and one deleted project inside stateBase.
	liveRepo := testutil.TempDir(t)
	deadRepo := filepath.Join(testutil.TempDir(t), "gone-repo")
	if err := os.MkdirAll(deadRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, errOut, code := runCLI("init", "--root", liveRepo, "--harness", "none"); code != 0 {
		t.Fatalf("init liveRepo failed (%d): %s", code, errOut)
	}
	if _, errOut, code := runCLI("init", "--root", deadRepo, "--harness", "none"); code != 0 {
		t.Fatalf("init deadRepo failed (%d): %s", code, errOut)
	}
	if err := os.RemoveAll(deadRepo); err != nil {
		t.Fatal(err)
	}

	// --apply without --prune must fail closed.
	if _, _, code := runCLI("doctor", "--apply"); code == 0 {
		t.Fatalf("expected doctor --apply without --prune to fail")
	}

	// Dry-run works even from an uninitialized cwd and leaves dead state dir untouched.
	outDry, errDry, codeDry := runCLI("doctor", "--prune", "--root", testutil.TempDir(t))
	if codeDry != 0 {
		t.Fatalf("doctor --prune dry-run failed (%d): %s", codeDry, errDry)
	}
	if !strings.Contains(outDry, "active=1") || !strings.Contains(outDry, "orphans=1") || !strings.Contains(outDry, "removed=0") {
		t.Fatalf("unexpected dry-run output: %s", outDry)
	}

	// --prune --apply deletes only the deleted project's state dir and preserves liveRepo.
	outApp, errApp, codeApp := runCLI("doctor", "--prune", "--apply", "--root", testutil.TempDir(t))
	if codeApp != 0 {
		t.Fatalf("doctor --prune --apply failed (%d): %s", codeApp, errApp)
	}
	if !strings.Contains(outApp, "active=1") || !strings.Contains(outApp, "removed=1") {
		t.Fatalf("unexpected apply output: %s", outApp)
	}

	// Live project still reports healthy after pruning.
	outDoc, errDoc, codeDoc := runCLI("doctor", "--root", liveRepo)
	if codeDoc != 0 || !strings.Contains(outDoc, "healthy=true") {
		t.Fatalf("live project unhealthy after prune (code=%d): %s / %s", codeDoc, outDoc, errDoc)
	}
}
