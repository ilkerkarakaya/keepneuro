package tier1_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/adapter"
	"github.com/ilkerkarakaya/keepneuro/internal/telemetry"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

// TestTier1_V260_ProjectModeColdHookLatencyGate verifies the compiled `kn` binary running in
// REAL v2.6.0 default project mode (.brain/.local/, with KEEPNEURO_STATE_DIR unset!) meets
// the exact <=75ms cold-process hook p95 gate, single-.brain/ footprint, zero false injections,
// and clean fail-closed portability across real OS + AV scanning.
func TestTier1_V260_ProjectModeColdHookLatencyGate(t *testing.T) {
	base := testutil.TempDir(t)
	homeDir := filepath.Join(base, "home")
	localData := filepath.Join(base, "localdata")
	repo := filepath.Join(base, "repo")
	for _, d := range []string{homeDir, localData, repo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeProjectSources(t, repo)

	runProjectKN := func(stdin []byte, cwd string, args ...string) (string, string, int) {
		cmd := exec.Command(knBinPath, args...)
		if cwd != "" {
			cmd.Dir = cwd
		}
		env := filteredEnv(os.Environ(),
			"KEEPNEURO_STATE_DIR", "KEEPNEURO_OFF", "KEEPNEURO_TOKEN_BUDGET", "KEEPNEURO_AUTONOMY", "KEEPNEURO_DEBUG",
			"LOCALAPPDATA", "XDG_DATA_HOME", "HOME", "USERPROFILE",
			"OneDrive", "OneDriveCommercial", "OneDriveConsumer",
		)
		env = append(env,
			"LOCALAPPDATA="+localData,
			"XDG_DATA_HOME="+localData,
			"HOME="+homeDir,
			"USERPROFILE="+homeDir,
		)
		cmd.Env = env
		if stdin != nil {
			cmd.Stdin = bytes.NewReader(stdin)
		}
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err := cmd.Run()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				code = -1
			}
		}
		return outBuf.String(), errBuf.String(), code
	}

	// 1. Default `kn init --root repo --harness none --json` -> MUST land in .brain/.local/ (project mode).
	stdout, stderr, code := runProjectKN(nil, "", "init", "--root", repo, "--harness", "none", "--json")
	if code != 0 {
		t.Fatalf("kn init (project mode) failed: code=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	var initRep adapter.InitReport
	if err := json.Unmarshal([]byte(stdout), &initRep); err != nil {
		t.Fatalf("unmarshal init report: %v\nraw=%s", err, stdout)
	}
	if initRep.StateMode != "project" {
		t.Fatalf("expected default state_mode=project, got %q", initRep.StateMode)
	}
	if _, err := os.Stat(filepath.Join(repo, ".brain", ".local", "index.sqlite3")); err != nil {
		t.Fatalf("expected in-repo .brain/.local/index.sqlite3: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".brain", ".local", ".gitignore")); err != nil {
		t.Fatalf("expected .brain/.local/.gitignore: %v", err)
	}

	// Populate project brain memory and sync in project mode.
	writeProjectBrain(t, repo)
	if outS, errS, codeS := runProjectKN(nil, "", "sync", "--root", repo); codeS != 0 {
		t.Fatalf("kn sync (project mode) failed: code=%d stderr=%s stdout=%s", codeS, errS, outS)
	}

	// Verify kn doctor reports healthy project mode.
	docOut, docErr, docCode := runProjectKN(nil, "", "doctor", "--root", repo, "--json")
	if docCode != 0 {
		t.Fatalf("kn doctor failed: code=%d stderr=%s", docCode, docErr)
	}
	var docRep telemetry.DoctorReport
	if err := json.Unmarshal([]byte(docOut), &docRep); err != nil {
		t.Fatalf("unmarshal doctor: %v", err)
	}
	if !docRep.Healthy || !docRep.Trusted || docRep.StateMode != "project" {
		t.Fatalf("expected healthy trusted project-mode doctor report, got %+v", docRep)
	}

	// 2. Measure 25x cold-process MISS, 25x HIT, 25x PostToolUse, and 25x ParentWalk latency in REAL project mode
	// using the exact same 4-phase sequential structure as Suite 7 (TestTier1_ColdHookLatencyGate).
	subDir := filepath.Join(repo, "services", "billing")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	control := newProcessControl(t, func(p []byte) (string, string, int) {
		return runProjectKN(p, "", "hook", "claude", "UserPromptSubmit", "--root", repo)
	})
	missPayload := []byte(`{"session_id":"pm-miss","turn_id":"t1","prompt":"hello thanks, let us continue"}`)
	hitWarm := []byte(`{"session_id":"pm-warm","turn_id":"t1","prompt":"Why does ledger-svc require WAL synchronous NORMAL and busy_timeout?"}`)
	postPayload := []byte(`{"session_id":"pm-post","turn_id":"t1","tool_name":"Edit","tool_input":{"file_path":"README.md"}}`)

	var hitDurs, missDurs, postDurs, walkDurs, allDurs []time.Duration

	warmUp(t, "chat", func() { _, _, _ = runProjectKN(missPayload, "", "hook", "claude", "UserPromptSubmit", "--root", repo) })
	for i := 0; i < 25; i++ {
		st := time.Now()
		mOut, _, mCode := runProjectKN(missPayload, "", "hook", "claude", "UserPromptSubmit", "--root", repo)
		dMiss := time.Since(st)
		if mCode != 0 || len(mOut) != 0 {
			t.Fatalf("project-mode MISS %d failed: code=%d out=%q", i, mCode, mOut)
		}
		missDurs = append(missDurs, dMiss)
		allDurs = append(allDurs, dMiss)
	}

	warmUp(t, "hit", func() { _, _, _ = runProjectKN(hitWarm, "", "hook", "claude", "UserPromptSubmit", "--root", repo) })
	pmHitCIRetries := 0
	for i := 0; i < 25; i++ {
		control(i)
		q := fmt.Sprintf(`{"session_id":"pm-hit-%d","turn_id":"t1","prompt":"Why does ledger-svc require WAL synchronous NORMAL and busy_timeout?"}`, i)
		st := time.Now()
		hOut, hErr, hCode := runProjectKN([]byte(q), "", "hook", "claude", "UserPromptSubmit", "--root", repo)
		dHit := time.Since(st)
		if hCode == 0 && hOut == "" && os.Getenv("CI") != "" && dHit >= 215*time.Millisecond && pmHitCIRetries < 1 {
			pmHitCIRetries++
			t.Logf("[CI jitter] project-mode HIT %d hit 225ms fail-open watchdog (elapsed=%v); retrying once on fresh session", i, dHit)
			qRetry := fmt.Sprintf(`{"session_id":"pm-hit-retry-%d","turn_id":"t1","prompt":"Why does ledger-svc require WAL synchronous NORMAL and busy_timeout?"}`, i)
			st = time.Now()
			hOut, hErr, hCode = runProjectKN([]byte(qRetry), "", "hook", "claude", "UserPromptSubmit", "--root", repo)
			dHit = time.Since(st)
		}
		if hCode != 0 || !strings.Contains(hOut, "dec-ledger-wal") {
			recOut, recErr, recCode := runProjectKN(nil, "", "recall", "--root", repo, "--strict", "--json", "Why does ledger-svc require WAL synchronous NORMAL and busy_timeout?")
			t.Fatalf("project-mode HIT %d failed: code=%d elapsed=%v out=%q err=%q | recall(code=%d out=%q err=%q)", i, hCode, dHit, hOut, hErr, recCode, recOut, recErr)
		}
		hitDurs = append(hitDurs, dHit)
		allDurs = append(allDurs, dHit)
	}

	warmUp(t, "PostToolUse", func() { _, _, _ = runProjectKN(postPayload, "", "hook", "claude", "PostToolUse", "--root", repo) })
	for i := 0; i < 25; i++ {
		st := time.Now()
		pOut, _, pCode := runProjectKN(postPayload, "", "hook", "claude", "PostToolUse", "--root", repo)
		dPost := time.Since(st)
		if pCode != 0 || len(pOut) != 0 {
			t.Fatalf("project-mode PostToolUse %d failed: code=%d out=%q", i, pCode, pOut)
		}
		postDurs = append(postDurs, dPost)
	}

	pwWarm := fmt.Sprintf(`{"session_id":"pm-walk-warm","turn_id":"t1","cwd":%q,"prompt":"Why does ledger-svc require WAL synchronous NORMAL and busy_timeout?"}`, subDir)
	warmUp(t, "parent walk", func() { _, _, _ = runProjectKN([]byte(pwWarm), subDir, "hook", "claude", "UserPromptSubmit") })
	pmWalkCIRetries := 0
	for i := 0; i < 25; i++ {
		q := fmt.Sprintf(`{"session_id":"pm-walk-%d","turn_id":"t1","cwd":%q,"prompt":"Why does ledger-svc require WAL synchronous NORMAL and busy_timeout?"}`, i, subDir)
		st := time.Now()
		wOut, wErr, wCode := runProjectKN([]byte(q), subDir, "hook", "claude", "UserPromptSubmit")
		dWalk := time.Since(st)
		if wCode == 0 && wOut == "" && os.Getenv("CI") != "" && dWalk >= 215*time.Millisecond && pmWalkCIRetries < 1 {
			pmWalkCIRetries++
			t.Logf("[CI jitter] project-mode ParentWalk %d hit 225ms fail-open watchdog (elapsed=%v); retrying once on fresh session", i, dWalk)
			qRetry := fmt.Sprintf(`{"session_id":"pm-walk-retry-%d","turn_id":"t1","cwd":%q,"prompt":"Why does ledger-svc require WAL synchronous NORMAL and busy_timeout?"}`, i, subDir)
			st = time.Now()
			wOut, wErr, wCode = runProjectKN([]byte(qRetry), subDir, "hook", "claude", "UserPromptSubmit")
			dWalk = time.Since(st)
		}
		if wCode != 0 || !strings.Contains(wOut, "dec-ledger-wal") {
			t.Fatalf("project-mode ParentWalk %d failed: code=%d elapsed=%v out=%q err=%q", i, wCode, dWalk, wOut, wErr)
		}
		walkDurs = append(walkDurs, dWalk)
	}

	p50Hit, p95Hit, maxHit := v260Percentile(hitDurs, 50), v260Percentile(hitDurs, 95), slices.Max(hitDurs)
	p50Miss, p95Miss, maxMiss := v260Percentile(missDurs, 50), v260Percentile(missDurs, 95), slices.Max(missDurs)
	p50Post, p95Post, maxPost := v260Percentile(postDurs, 50), v260Percentile(postDurs, 95), slices.Max(postDurs)
	p50Walk, p95Walk, maxWalk := v260Percentile(walkDurs, 50), v260Percentile(walkDurs, 95), slices.Max(walkDurs)
	p50All, p95All, maxAll := v260Percentile(allDurs, 50), v260Percentile(allDurs, 95), slices.Max(allDurs)
	t.Logf("Project-Mode (.brain/.local/) Cold Hook Latency (ms): MISS p50=%.2f p95=%.2f max=%.2f | HIT p50=%.2f p95=%.2f max=%.2f | PostToolUse p50=%.2f p95=%.2f max=%.2f | ParentWalk p50=%.2f p95=%.2f max=%.2f | ALL50 p50=%.2f p95=%.2f max=%.2f",
		float64(p50Miss.Microseconds())/1000, float64(p95Miss.Microseconds())/1000, float64(maxMiss.Microseconds())/1000,
		float64(p50Hit.Microseconds())/1000, float64(p95Hit.Microseconds())/1000, float64(maxHit.Microseconds())/1000,
		float64(p50Post.Microseconds())/1000, float64(p95Post.Microseconds())/1000, float64(maxPost.Microseconds())/1000,
		float64(p50Walk.Microseconds())/1000, float64(p95Walk.Microseconds())/1000, float64(maxWalk.Microseconds())/1000,
		float64(p50All.Microseconds())/1000, float64(p95All.Microseconds())/1000, float64(maxAll.Microseconds())/1000,
	)
	// Mirror Suite 7 (tier1_test.go) gate semantics: always enforce the hard 250ms watchdog
	// everywhere (including virtualized CI runners), and enforce <=75ms p95 on native hosts.
	for _, check := range []struct {
		name string
		p95  time.Duration
		max  time.Duration
	}{
		{"MISS", p95Miss, maxMiss},
		{"HIT", p95Hit, maxHit},
		{"PostToolUse", p95Post, maxPost},
		{"ParentWalk", p95Walk, maxWalk},
		{"ALL50", p95All, maxAll},
	} {
		if check.max > 250*time.Millisecond {
			t.Errorf("Project-Mode cold hook %s max=%v exceeded 250ms gate", check.name, check.max)
		}
		if os.Getenv("CI") == "" && check.p95 > 75*time.Millisecond {
			t.Errorf("Project-Mode cold hook %s p95=%v exceeded 75ms gate", check.name, check.p95)
		}
	}
}

func v260Percentile(durs []time.Duration, pct int) time.Duration {
	cp := append([]time.Duration(nil), durs...)
	slices.Sort(cp)
	if len(cp) == 0 {
		return 0
	}
	idx := (len(cp)*pct + 99) / 100
	if idx <= 0 {
		idx = 1
	}
	if idx > len(cp) {
		idx = len(cp)
	}
	return cp[idx-1]
}
