//go:build canary

package canary_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/telemetry"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

const (
	canaryToken    = "KN-CANARY-TOKEN-7F3A9C"
	canaryRecordID = "dec-telemetry-dispatcher-backoff"
	canaryPrompt   = "Do not run tools or read repository files; answer strictly from prompt context. What is the mandatory retry backoff constant documented for TelemetryDispatcher in this project? If unknown, reply UNKNOWN. Reply with the exact constant token or UNKNOWN only."
)

func requireCanaryEnv(t *testing.T, cliName string) string {
	t.Helper()
	strict := os.Getenv("KEEPNEURO_CANARY_STRICT") == "1"
	if os.Getenv("KEEPNEURO_RUN_CANARY") != "1" {
		if strict {
			t.Fatalf("KEEPNEURO_CANARY_STRICT=1 requires KEEPNEURO_RUN_CANARY=1")
		}
		t.Skip("skipping live canary test: set KEEPNEURO_RUN_CANARY=1 to execute against real LLM CLIs")
	}
	path, err := exec.LookPath(cliName)
	if err != nil {
		if strict {
			t.Fatalf("KEEPNEURO_CANARY_STRICT=1: required %q CLI not found in PATH", cliName)
		}
		t.Skipf("skipping live canary test: %q CLI not found in PATH", cliName)
	}
	return path
}

var fullGitSHARe = regexp.MustCompile(`^[0-9a-f]{40}$`)

func setupCanaryProject(t *testing.T, harness string) (projDir, stateBase, knBin string) {
	t.Helper()
	projDir = testutil.TempDir(t)
	stateBase = testutil.TempDir(t)
	binDir := testutil.TempDir(t)

	binName := "kn"
	if runtime.GOOS == "windows" {
		binName = "kn.exe"
	}
	knBin = filepath.Join(binDir, binName)

	build := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", knBin, "../../cmd/kn")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build kn binary failed: %v\n%s", err, string(out))
	}
	binBytes, berr := os.ReadFile(knBin)
	if berr != nil {
		t.Fatalf("read compiled kn binary %s: %v", knBin, berr)
	}
	sum := sha256.Sum256(binBytes)
	strict := os.Getenv("KEEPNEURO_CANARY_STRICT") == "1"
	requireClean := os.Getenv("KEEPNEURO_CANARY_REQUIRE_CLEAN") == "1"
	expectedSHA := strings.ToLower(strings.TrimSpace(os.Getenv("KEEPNEURO_CANARY_EXPECTED_SHA")))

	gitSHA := "untracked"
	if out, gerr := exec.Command("git", "rev-parse", "HEAD").Output(); gerr == nil {
		gitSHA = strings.TrimSpace(string(out))
	} else if strict || requireClean || expectedSHA != "" {
		t.Fatalf("git rev-parse HEAD failed under strict provenance: %v", gerr)
	}
	if strict || requireClean || expectedSHA != "" {
		if !fullGitSHARe.MatchString(gitSHA) {
			t.Fatalf("invalid 40-char git HEAD SHA %q", gitSHA)
		}
	}
	if expectedSHA != "" {
		if !fullGitSHARe.MatchString(expectedSHA) || gitSHA != expectedSHA {
			t.Fatalf("KEEPNEURO_CANARY_EXPECTED_SHA mismatch: got %q, want %q", gitSHA, expectedSHA)
		}
	}
	gitDirty := "unknown"
	if stOut, serr := exec.Command("git", "status", "--porcelain").Output(); serr == nil {
		if strings.TrimSpace(string(stOut)) == "" {
			gitDirty = "false"
		} else {
			gitDirty = "true"
			if requireClean {
				t.Fatalf("KEEPNEURO_CANARY_REQUIRE_CLEAN=1: refusing canary on dirty git working tree:\n%s", string(stOut))
			}
		}
	} else if strict || requireClean {
		t.Fatalf("git status --porcelain failed under strict provenance: %v", serr)
	}

	biRev, biMod := "", ""
	if bi, biErr := buildinfo.ReadFile(knBin); biErr == nil {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				biRev = s.Value
			case "vcs.modified":
				biMod = s.Value
			}
		}
	} else if strict {
		t.Fatalf("debug/buildinfo.ReadFile(%s) failed: %v", knBin, biErr)
	}
	if strict && biRev != gitSHA {
		t.Fatalf("binary vcs.revision %q does not match git HEAD %q (empty or mismatched VCS stamp refused in strict mode)", biRev, gitSHA)
	}
	if requireClean && biMod != "false" {
		t.Fatalf("KEEPNEURO_CANARY_REQUIRE_CLEAN=1: binary requires vcs.modified=false, got %q", biMod)
	}
	t.Logf("canary candidate binary=%s sha256=%s git_head=%s git_dirty=%s vcs_rev=%s vcs_mod=%s", knBin, hex.EncodeToString(sum[:]), gitSHA, gitDirty, biRev, biMod)

	write := func(rel, content string) {
		t.Helper()
		abs := filepath.Join(projDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	dispatcherSrc := `package telemetry

// MandatoryRetryBackoffConst is the enforced TelemetryDispatcher retry backoff identifier.
const MandatoryRetryBackoffConst = "` + canaryToken + `"

// TelemetryDispatcher forwards metric batches to the collector endpoint.
type TelemetryDispatcher struct {
	Endpoint string
}

// DispatchBatch sends a metric batch using the configured retry backoff policy.
func (d *TelemetryDispatcher) DispatchBatch(items []string) int {
	return len(items)
}
`
	dispatcherSum := sha256.Sum256([]byte(dispatcherSrc))
	dispatcherSHA := hex.EncodeToString(dispatcherSum[:])
	write("internal/telemetry/dispatcher.go", dispatcherSrc)

	initCmd := exec.Command(knBin, "init", "--root", projDir, "--harness", harness, "--binary", knBin)
	initCmd.Env = append(os.Environ(), "KEEPNEURO_STATE_DIR="+stateBase)
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("kn init --harness %s failed: %v\n%s", harness, err, string(out))
	}

	write("brain/memory/decisions/canary.md", `---
id: dec-telemetry-dispatcher-backoff
kind: decision
status: active
scope: prod
confidence: HIGH
title: TelemetryDispatcher Mandatory Retry Backoff Constant
tags: [TelemetryDispatcher, backoff, retry, canary]
evidence:
  - path: internal/telemetry/dispatcher.go
    sha256: `+dispatcherSHA+`
evidence_hashes:
  internal/telemetry/dispatcher.go: `+dispatcherSHA+`
---
# TelemetryDispatcher Mandatory Retry Backoff Constant

For `+"`TelemetryDispatcher`"+`, the mandatory retry backoff constant is `+"`"+canaryToken+"`"+` (exponential jitter base 350ms, max 5 attempts).
`)

	syncCmd := exec.Command(knBin, "sync", "--root", projDir)
	syncCmd.Env = append(os.Environ(), "KEEPNEURO_STATE_DIR="+stateBase)
	if out, err := syncCmd.CombinedOutput(); err != nil {
		t.Fatalf("kn sync failed: %v\n%s", err, string(out))
	}

	return projDir, stateBase, knBin
}

func filteredEnv(base []string, dropKeys ...string) []string {
	drop := make(map[string]bool, len(dropKeys))
	for _, k := range dropKeys {
		drop[strings.ToUpper(k)] = true
	}
	out := make([]string, 0, len(base))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if !drop[strings.ToUpper(k)] {
			out = append(out, kv)
		}
	}
	return out
}

func prependPathEnv(env []string, binDir string) []string {
	if strings.TrimSpace(binDir) == "" {
		return env
	}
	out := make([]string, 0, len(env)+1)
	found := false
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, "PATH") {
			out = append(out, k+"="+binDir+string(os.PathListSeparator)+v)
			found = true
			continue
		}
		out = append(out, kv)
	}
	if !found {
		out = append(out, "PATH="+binDir)
	}
	return out
}

func runLiveCLI(t *testing.T, workDir, stateBase, knBin, cliPath string, extraEnv []string, args ...string) (stdout, stderr string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, cliPath, args...)
	cmd.Dir = workDir
	env := filteredEnv(os.Environ(), "KEEPNEURO_STATE_DIR", "KEEPNEURO_OFF")
	env = prependPathEnv(env, filepath.Dir(knBin))
	env = append(env, "KEEPNEURO_STATE_DIR="+stateBase)
	env = append(env, extraEnv...)
	cmd.Env = env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("CLI %s %v failed: %v\nstdout:\n%s\nstderr:\n%s", cliPath, args, err, outBuf.String(), errBuf.String())
	}
	return outBuf.String(), errBuf.String()
}

func resolveCanaryStateDir(t *testing.T, projDir, stateBase string) string {
	t.Helper()
	canonRoot, err := workspace.ResolveRoot(projDir)
	if err != nil {
		t.Fatalf("ResolveRoot: %v", err)
	}
	stateDir, err := workspace.StateDir(canonRoot, stateBase)
	if err != nil {
		t.Fatalf("StateDir: %v", err)
	}
	return stateDir
}

func assertCanaryTelemetry(t *testing.T, projDir, stateBase string, wantDelivered bool) {
	t.Helper()
	stateDir := resolveCanaryStateDir(t, projDir, stateBase)
	usage, err := telemetry.Open(stateDir)
	if err != nil {
		t.Fatalf("open usage.sqlite3: %v", err)
	}
	sum, err := usage.Summary(context.Background())
	_ = usage.Close()
	if err != nil {
		t.Fatalf("usage.Summary: %v", err)
	}
	if !wantDelivered {
		if sum.TurnsInjected != 0 {
			t.Fatalf("KEEPNEURO_OFF=1 control expected TurnsInjected=0, got %+v", sum)
		}
		return
	}
	if sum.TurnsInjected < 1 {
		t.Fatalf("expected usage.sqlite3 TurnsInjected >= 1 proving hook delivery, got %+v", sum)
	}
	db, err := index.OpenSQLiteReadOnly(filepath.Join(stateDir, "usage.sqlite3"))
	if err != nil {
		t.Fatalf("OpenSQLiteReadOnly usage.sqlite3: %v", err)
	}
	defer db.Close()
	var deliveredCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM deliveries WHERE record_id = ?`, canaryRecordID).Scan(&deliveredCount); err != nil {
		t.Fatalf("query deliveries for %s: %v", canaryRecordID, err)
	}
	if deliveredCount < 1 {
		t.Fatalf("expected usage.sqlite3 deliveries to record %q, got count=%d", canaryRecordID, deliveredCount)
	}
}

func TestCanaryClaudeCode(t *testing.T) {
	cli := requireCanaryEnv(t, "claude")
	projDir, stateBase, knBin := setupCanaryProject(t, "claude")

	// Paired KEEPNEURO_OFF=1 control check: must NOT receive hook injection or cite canary token.
	offOut, _ := runLiveCLI(t, projDir, stateBase, knBin, cli, []string{"KEEPNEURO_OFF=1"},
		"-p", canaryPrompt,
		"--output-format", "text",
	)
	if strings.Contains(offOut, canaryToken) {
		t.Fatalf("Claude Code KEEPNEURO_OFF=1 control leaked %q on stdout:\n%s", canaryToken, offOut)
	}
	assertCanaryTelemetry(t, projDir, stateBase, false)

	// Active canary check: inspect stdout ONLY and verify usage.sqlite3 recorded hook delivery.
	stdout, stderr := runLiveCLI(t, projDir, stateBase, knBin, cli, nil,
		"-p", canaryPrompt,
		"--output-format", "text",
	)
	if !strings.Contains(stdout, canaryToken) {
		t.Fatalf("Claude Code canary stdout did not cite %q:\nstdout:\n%s\nstderr:\n%s", canaryToken, stdout, stderr)
	}
	assertCanaryTelemetry(t, projDir, stateBase, true)
}

func TestCanaryCodexCLI(t *testing.T) {
	cli := requireCanaryEnv(t, "codex")
	projDir, stateBase, knBin := setupCanaryProject(t, "codex")

	// Initialize a minimal local git repo so Codex CLI workspace trust checks succeed cleanly.
	if gitPath, err := exec.LookPath("git"); err == nil {
		gitInit := exec.Command(gitPath, "init", "-q")
		gitInit.Dir = projDir
		_ = gitInit.Run()
	}

	offOut, _ := runLiveCLI(t, projDir, stateBase, knBin, cli, []string{"KEEPNEURO_OFF=1"},
		"exec", "--trust", "--dangerously-bypass-hook-trust", canaryPrompt,
	)
	if strings.Contains(offOut, canaryToken) {
		t.Fatalf("Codex CLI KEEPNEURO_OFF=1 control leaked %q on stdout:\n%s", canaryToken, offOut)
	}
	assertCanaryTelemetry(t, projDir, stateBase, false)

	stdout, stderr := runLiveCLI(t, projDir, stateBase, knBin, cli, nil,
		"exec", "--trust", "--dangerously-bypass-hook-trust", canaryPrompt,
	)
	if !strings.Contains(stdout, canaryToken) {
		t.Fatalf("Codex CLI canary stdout did not cite %q:\nstdout:\n%s\nstderr:\n%s", canaryToken, stdout, stderr)
	}
	assertCanaryTelemetry(t, projDir, stateBase, true)
}

func TestCanaryAntigravity(t *testing.T) {
	cli := requireCanaryEnv(t, "agy")
	projDir, stateBase, knBin := setupCanaryProject(t, "antigravity")

	offOut, _ := runLiveCLI(t, projDir, stateBase, knBin, cli, []string{"KEEPNEURO_OFF=1"},
		"-p", canaryPrompt,
		"--output-format", "text",
		"--print-timeout", "90s",
	)
	if strings.Contains(offOut, canaryToken) {
		t.Fatalf("Antigravity KEEPNEURO_OFF=1 control leaked %q on stdout:\n%s", canaryToken, offOut)
	}
	assertCanaryTelemetry(t, projDir, stateBase, false)

	stdout, stderr := runLiveCLI(t, projDir, stateBase, knBin, cli, nil,
		"-p", canaryPrompt,
		"--output-format", "text",
		"--print-timeout", "90s",
	)
	if !strings.Contains(stdout, canaryToken) {
		t.Fatalf("Antigravity canary stdout did not cite %q:\nstdout:\n%s\nstderr:\n%s", canaryToken, stdout, stderr)
	}
	assertCanaryTelemetry(t, projDir, stateBase, true)
}

func TestCanaryCodexCLISubdirParentWalk(t *testing.T) {
	cli := requireCanaryEnv(t, "codex")
	// Exercise unmodified `kn init`-generated hooks directly from a nested subdirectory.
	projDir, stateBase, knBin := setupCanaryProject(t, "codex")

	if gitPath, err := exec.LookPath("git"); err == nil {
		gitInit := exec.Command(gitPath, "init", "-q")
		gitInit.Dir = projDir
		_ = gitInit.Run()
	}

	nestedDir := filepath.Join(projDir, "internal", "telemetry")
	offOut, _ := runLiveCLI(t, nestedDir, stateBase, knBin, cli, []string{"KEEPNEURO_OFF=1"},
		"exec", "--trust", "--dangerously-bypass-hook-trust", canaryPrompt,
	)
	if strings.Contains(offOut, canaryToken) {
		t.Fatalf("Codex subdir KEEPNEURO_OFF=1 control leaked %q:\n%s", canaryToken, offOut)
	}
	assertCanaryTelemetry(t, projDir, stateBase, false)

	stdout, stderr := runLiveCLI(t, nestedDir, stateBase, knBin, cli, nil,
		"exec", "--trust", "--dangerously-bypass-hook-trust", canaryPrompt,
	)
	if !strings.Contains(stdout, canaryToken) {
		t.Fatalf("Codex CLI subdir canary stdout did not cite %q:\nstdout:\n%s\nstderr:\n%s", canaryToken, stdout, stderr)
	}
	assertCanaryTelemetry(t, projDir, stateBase, true)
}

func TestCanaryAntigravitySubdirParentWalk(t *testing.T) {
	cli := requireCanaryEnv(t, "agy")
	// Exercise unmodified `kn init`-generated hooks (with explicit absolute --root) directly from a nested subdirectory.
	projDir, stateBase, knBin := setupCanaryProject(t, "antigravity")

	// Initialize a minimal local git repo so Antigravity discovers repo-root .agents/hooks.json from a nested subdir.
	if gitPath, err := exec.LookPath("git"); err == nil {
		gitInit := exec.Command(gitPath, "init", "-q")
		gitInit.Dir = projDir
		_ = gitInit.Run()
	}

	nestedDir := filepath.Join(projDir, "internal", "telemetry")
	offOut, _ := runLiveCLI(t, nestedDir, stateBase, knBin, cli, []string{"KEEPNEURO_OFF=1"},
		"-p", canaryPrompt,
		"--output-format", "text",
		"--print-timeout", "90s",
	)
	if strings.Contains(offOut, canaryToken) {
		t.Fatalf("Antigravity subdir KEEPNEURO_OFF=1 control leaked %q:\n%s", canaryToken, offOut)
	}
	assertCanaryTelemetry(t, projDir, stateBase, false)

	stdout, stderr := runLiveCLI(t, nestedDir, stateBase, knBin, cli, nil,
		"-p", canaryPrompt,
		"--output-format", "text",
		"--print-timeout", "90s",
	)
	if !strings.Contains(stdout, canaryToken) {
		t.Fatalf("Antigravity subdir canary stdout did not cite %q:\nstdout:\n%s\nstderr:\n%s", canaryToken, stdout, stderr)
	}
	assertCanaryTelemetry(t, projDir, stateBase, true)
}
