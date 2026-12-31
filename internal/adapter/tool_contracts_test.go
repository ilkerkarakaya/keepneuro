package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

// These are synthetic hook inputs, not recordings. The temporary project root
// is supplied separately so the fixtures contain no machine-specific paths.
func syntheticHooks(t *testing.T, harness string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "hooks", harness+".synthetic.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixtures map[string]json.RawMessage
	if err := json.Unmarshal(data, &fixtures); err != nil {
		t.Fatal(err)
	}
	out := make(map[string]string)
	for name, raw := range fixtures {
		out[name] = string(raw)
	}
	return out
}

func replayToolHook(t *testing.T, root, harness, event, payload string) {
	t.Helper()
	if !json.Valid([]byte(payload)) {
		t.Fatalf("invalid %s fixture: %s", harness, payload)
	}
	var out bytes.Buffer
	if err := HandleHook(context.Background(), harness, event, root, strings.NewReader(payload), &out); err != nil {
		t.Fatal(err)
	}
	// A failure may recall a known fix. Every other tool event stays silent.
	if out.Len() != 0 && event != "PostToolUseFailure" {
		t.Errorf("unexpected %s %s output: %q", harness, event, out.String())
	}
}

func drainToolEvents(t *testing.T, stateDir string) []schema.EventV2 {
	t.Helper()
	events, err := DrainPendingEvents(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func TestCodexPatchCommandOnlyQueuesValidatedPaths(t *testing.T) {
	root, stateDir, _ := setupTestProject(t, true)
	fixtures := syntheticHooks(t, "codex")
	for _, payload := range []string{
		fixtures["patch"],
		`{"session_id":"s","tool_name":"apply_patch","tool_input":{"command":"*** Begin Patch\r\n*** Update File: internal/auth/token.go\r\n*** Move to: internal/auth/new.go\r\n*** Delete File: ../outside.go\r\n*** Delete File: internal/auth/old.go\r\n*** End Patch"},"exit_code":0}`,
	} {
		replayToolHook(t, root, "codex", "PostToolUse", payload)
		evs := drainToolEvents(t, stateDir)
		if len(evs) != 1 || strings.Join(evs[0].ChangedPaths, ",") != "internal/auth/token.go,internal/auth/new.go,internal/auth/old.go" ||
			evs[0].Command != "" || evs[0].TestID != "" || evs[0].TestStatus != "" || evs[0].ErrorSummary != "" {
			t.Errorf("want one path-only edit, got %+v", evs)
		}
	}
	for _, tool := range []string{"Bash", "Write", "patch", "read_file", "mcp__other__apply_patch"} {
		payload := strings.Replace(fixtures["patch"], `"apply_patch"`, mustJSON(t, tool), 1)
		replayToolHook(t, root, "codex", "PostToolUse", payload)
		if evs := drainToolEvents(t, stateDir); len(evs) != 0 {
			t.Errorf("%s interpreted a patch as an edit or test: %+v", tool, evs)
		}
	}
	for _, input := range []string{
		`{"command":"echo ignored\n*** Update File: x.go"}`,
		`{"command":"*** Begin Patch\n*** Add File: x.go"}`,
		`{"command":"*** Begin Patch\n*** Delete File: ../outside.go\n*** End Patch"}`,
	} {
		replayToolHook(t, root, "codex", "PostToolUse", `{"session_id":"s","tool_name":"apply_patch","tool_input":`+input+`}`)
		if evs := drainToolEvents(t, stateDir); len(evs) != 0 {
			t.Errorf("invalid patch %s queued %+v", input, evs)
		}
	}
}

func TestClaudeFailureEditPass(t *testing.T) {
	fixtures := syntheticHooks(t, "claude")
	for _, shell := range []string{"Bash", "PowerShell"} {
		t.Run(shell, func(t *testing.T) {
			root, stateDir, _ := setupTestProject(t, true)
			send := func(event, payload string) {
				t.Helper()
				replayToolHook(t, root, "claude", event, strings.Replace(payload, `"Bash"`, mustJSON(t, shell), 1))
			}
			syncAndCheck := func(want int) {
				t.Helper()
				report, err := SyncWorkspace(context.Background(), root, false, nil)
				if err != nil || len(report.MemoryWritten) != want ||
					(want == 1 && !strings.Contains(report.MemoryWritten[0], "/memory/solved/")) {
					t.Fatalf("want %d solved records, got %v, err=%v", want, report.MemoryWritten, err)
				}
			}
			send("PostToolUseFailure", fixtures["failure"])
			send("PostToolUse", fixtures["edit"])
			send("PostToolUse", strings.Replace(fixtures["pass"], "synthetic-claude", "other", 1))
			send("PostToolUse", strings.Replace(fixtures["pass"], "TestRefresh", "TestOther", 1))
			send("PostToolUse", strings.Replace(fixtures["pass"], `"interrupted": false`, `"interrupted": true`, 1))
			syncAndCheck(0)
			send("PostToolUse", fixtures["pass"])
			syncAndCheck(1)
			if evs := drainToolEvents(t, stateDir); len(evs) != 0 {
				t.Fatalf("resolved chain left events: %+v", evs)
			}
			// The next occurrence recalls the captured fix and adds no duplicate.
			var recalled bytes.Buffer
			failure := strings.Replace(fixtures["failure"], `"Bash"`, mustJSON(t, shell), 1)
			if err := HandleHook(context.Background(), "claude", "PostToolUseFailure", root, strings.NewReader(failure), &recalled); err != nil ||
				!strings.Contains(recalled.String(), "memory/solved/") {
				t.Fatalf("known fix was not recalled: %q, err=%v", recalled.String(), err)
			}
			send("PostToolUse", fixtures["edit"])
			send("PostToolUse", fixtures["pass"])
			syncAndCheck(0)
		})
	}
}

// Capture needs a direct test command. Recalling a known fix does not.
func TestFailureRecallCoversAnyCommand(t *testing.T) {
	for _, cmd := range []string{"go run ./cmd/ledger", "npm run build", "cd src && go test ./...", "make lint | tail"} {
		root, stateDir, _ := setupTestProject(t, true)
		const failure = "Exit code 1: SQLITE_BUSY_SNAPSHOT in TestAuthWorkerRace"
		for harness, tc := range map[string]struct{ event, payload string }{
			"claude": {"PostToolUseFailure", `{"session_id":"c","tool_name":"Bash","tool_input":{"command":` + mustJSON(t, cmd) + `},"error":` + mustJSON(t, failure) + `}`},
			"codex":  {"PostToolUse", `{"session_id":"x","tool_name":"Bash","tool_input":{"command":` + mustJSON(t, cmd) + `},"tool_response":` + mustJSON(t, "Command failed with "+failure) + `}`},
		} {
			var out bytes.Buffer
			if err := HandleHook(context.Background(), harness, tc.event, root, strings.NewReader(tc.payload), &out); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), "memory/solved/") {
				t.Errorf("%s: no known fix for %q: %q", harness, cmd, out.String())
			}
			if evs := drainToolEvents(t, stateDir); len(evs) != 0 {
				t.Errorf("%s: %q opened a test chain: %+v", harness, cmd, evs)
			}
		}
	}
}

func TestClaudeShellMatchers(t *testing.T) {
	home, _ := setupHermeticGlobalEnv(t)
	check := func(path string) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Hooks map[string][]struct{ Matcher string }
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		for event, want := range map[string]string{
			"PostToolUse":        "Edit|Write|MultiEdit|NotebookEdit|Bash|PowerShell",
			"PostToolUseFailure": "Bash|PowerShell",
		} {
			groups := doc.Hooks[event]
			if len(groups) != 1 || groups[0].Matcher != want {
				t.Errorf("%s %s matchers: got %v, want %s", path, event, groups, want)
			}
		}
	}
	opts := InitOpts{Harnesses: []string{"claude"}, BinaryPath: fakeProgram(t, filepath.Join(home, "bin", "kn"))}
	root := testutil.TempDir(t)
	if _, err := Init(context.Background(), root, opts); err != nil {
		t.Fatal(err)
	}
	check(filepath.Join(root, ".claude", "settings.local.json"))
	opts.GlobalHooks = true
	if _, err := Init(context.Background(), testutil.TempDir(t), opts); err != nil {
		t.Fatal(err)
	}
	check(filepath.Join(home, ".claude", "settings.json"))
	check(filepath.Join("..", "..", "hooks", "hooks.json"))
}

func TestAntigravitySyntheticToolEvents(t *testing.T) {
	root, stateDir, _ := setupTestProject(t, true)
	fixtures := syntheticHooks(t, "antigravity")
	for _, name := range []string{"shell", "failure", "edit"} {
		replayToolHook(t, root, "antigravity", "PostToolUse", fixtures[name])
	}
	evs := drainToolEvents(t, stateDir)
	if len(evs) != 2 || evs[0].TestStatus != "fail" || evs[0].ExitCode != 1 || evs[0].TestID != "go test ./..." ||
		strings.Join(evs[1].ChangedPaths, ",") != "internal/auth/token.go" || evs[1].TestStatus != "" {
		t.Fatalf("want failure and edit only, got %+v", evs)
	}
}

func TestClaudeRejectsAmbiguousCompletion(t *testing.T) {
	for _, result := range []string{
		`"Exit code 0"`, `{}`, `{"status":"success"}`, `{"exit_code":"0"}`,
		`{"interrupted":false}`,
		`{"stdout":"ok","stderr":"","interrupted":false,"isImage":true}`,
		`{"stdout":"ok","stderr":"","interrupted":"false","isImage":false}`,
		`{"stdout":"ok","stderr":"","interrupted":false,"isImage":null}`,
		`{"stdout":null,"stderr":"","interrupted":false,"isImage":false}`,
		`{"stdout":"ok","stderr":"error","interrupted":false,"isImage":false}`,
		`{"stdout":"ok","stderr":"","interrupted":false,"isImage":false,"timeout":100}`,
		`{"stdout":"ok","stderr":"","interrupted":false,"isImage":false,"exitCode":1}`,
		`{"stdout":"FAIL","stderr":"","interrupted":false,"isImage":false}`,
		`{"exit_code":0,"stdout":"Exit code 0\nExit code 1"}`,
		`{"exit_code":0,"exitCode":1}`,
		`{"exit_code":0,"is_error":null}`,
		`{"exit_code":0,"interrupted":true,"interrupted":false}`,
		`{"exit_code":0,"timed_out":true}`,
		`{"exit_code":0,"backgroundTaskId":null}`,
		`{"exit_code":0,"runInBackground":"false"}`,
		`{"exit_code":0,"success":false}`,
	} {
		if isClaudeBashResponseCleanPass(json.RawMessage(result), false) {
			t.Errorf("accepted ambiguous completion: %s", result)
		}
	}
}

func TestToolResultRejectsUnverifiedSignals(t *testing.T) {
	root, stateDir, _ := setupTestProject(t, true)
	const claude = `{"session_id":"c","tool_name":"Bash","tool_input":{"command":"go test ./..."}`
	const codex = `{"session_id":"x","tool_name":"Bash","tool_input":{"command":"go test ./..."}`
	const agy = `{"conversationId":"a","toolName":"run_command","toolInput":{"CommandLine":"go test ./..."}`
	for _, tc := range []struct{ harness, event, payload string }{
		{"codex", "PostToolUse", syntheticHooks(t, "codex")["shell"]},
		{"codex", "PostToolUse", codex + `,"tool_response":{"stdout":"Exit status 0"}}`},
		{"codex", "PostToolUse", codex + `,"tool_response":"Example: exit code 1"}`},
		{"codex", "PostToolUse", codex + `,"exit_code":0,"tool_response":{"exit_code":1}}`},
		{"codex", "PostToolUse", codex + `,"exit_code":0,"tool_response":"failed"}`},
		{"codex", "PostToolUse", codex + `,"tool_response":{"exit_code":0,"interrupted":true}}`},
		{"codex", "PostToolUse", codex + `,"exit_code":0,"error":"failure"}`},
		{"codex", "PostToolUse", `{"session_id":"x","tool_name":"read_file","tool_input":{"command":"go test ./..."},"exit_code":0}`},
		{"codex", "PostToolUse", `{"session_id":"x","tool_name":"apply_patch","tool_input":{"command":"*** Begin Patch\n*** Delete File: a.go\n*** End Patch"},"error":"failed"}`},
		{"claude", "PostToolUse", claude + `,"exit_code":null,"tool_response":{"exit_code":0}}`},
		{"claude", "PostToolUse", claude + `,"exit_code":0,"is_interrupt":null}`},
		{"claude", "PostToolUse", claude + `,"exit_code":0,"tool_response":{"exit_code":2}}`},
		{"claude", "PostToolUse", claude + `,"exit_code":0,"timedOut":true}`},
		{"claude", "PostToolUse", `{"session_id":"c","tool_name":"Edit","tool_input":{"file_path":"a.go"},"tool_response":"error"}`},
		{"claude", "PostToolUseFailure", claude + `,"error":"Exit code 0"}`},
		{"claude", "PostToolUseFailure", claude + `,"is_interrupt":null,"error":"Exit code 1"}`},
		{"claude", "PostToolUseFailure", claude + `,"error":"Exit code 1\nCommand timed out after 1m"}`},
		{"claude", "PostToolUseFailure", claude + `,"exit_code":0,"error":"Exit code 1"}`},
		{"claude", "PostToolUseFailure", claude + `}`},
		{"claude", "PostToolUseFailure", `{"session_id":"c","tool_name":"Read","tool_input":{"command":"go test ./..."},"error":"Exit code 1"}`},
		{"antigravity", "PostToolUse", agy + `,"error":"failed","exitCode":0}`},
		{"antigravity", "PostToolUse", agy + `,"exitCode":0,"interrupted":true}`},
		{"antigravity", "PostToolUse", agy + `,"error":"exit status 0"}`},
		{"antigravity", "PostToolUse", `{"conversationId":"a","toolCall":{"name":"view_file","args":{"CommandLine":"go test ./..."}},"exitCode":0}`},
		{"antigravity", "PostToolUse", `{"conversationId":"a","toolCall":{"name":"write_to_file","args":{"TargetFile":"a.go"}},"error":"failed"}`},
	} {
		replayToolHook(t, root, tc.harness, tc.event, tc.payload)
		if evs := drainToolEvents(t, stateDir); len(evs) != 0 {
			t.Errorf("%s %s queued %+v for %s", tc.harness, tc.event, evs, tc.payload)
		}
	}
}

// Older integrations report a definite failure with status fields only.
func TestStructuredFailureIsStillAFailure(t *testing.T) {
	root, stateDir, _ := setupTestProject(t, true)
	for _, status := range []string{`"exit_code":1,"error":"build failed","status":"failed"`, `"success":false,"exit_code":2`, `"isError":true`} {
		// Unlike replayToolHook, allow a known fix in the output.
		payload := `{"session_id":"x","tool_name":"Bash","tool_input":{"command":"go test ./..."},"tool_response":{` + status + `}}`
		if err := HandleHook(context.Background(), "codex", "PostToolUse", root, strings.NewReader(payload), io.Discard); err != nil {
			t.Fatal(err)
		}
		if evs := drainToolEvents(t, stateDir); len(evs) != 1 || evs[0].TestStatus != "fail" || evs[0].ExitCode == 0 {
			t.Errorf("want one failure for %s, got %+v", status, evs)
		}
	}
	for _, status := range []string{`"exit_code":0,"status":"failed"`, `"exit_code":0,"success":false`, `"exit_code":1,"status":"running"`} {
		replayToolHook(t, root, "codex", "PostToolUse", `{"session_id":"x","tool_name":"Bash","tool_input":{"command":"go test ./..."},"tool_response":{`+status+`}}`)
		if evs := drainToolEvents(t, stateDir); len(evs) != 0 {
			t.Errorf("contradictory or unfinished result %s queued %+v", status, evs)
		}
	}
}

// Flags that select or parallelize tests still run them.
func TestSelectedTestsStillCount(t *testing.T) {
	for _, cmd := range []string{"go test -count=1 -run TestList ./...", "pytest -n 4 tests", "pytest -c ci.ini", "npm test", "ctest -j 8"} {
		if got := foregroundTestCommand(nil, cmd); got != cmd {
			t.Errorf("%q was not recognized as a test run", cmd)
		}
	}
}

func TestShellTestRequiresDirectForegroundCommand(t *testing.T) {
	root, stateDir, _ := setupTestProject(t, true)
	for _, cmd := range []string{
		"go test ./... | tail", "go test || true", "go test; echo done", "go test &",
		"go test && echo ok", "go test\necho ok", "echo go test", "go test $(echo ok)",
		"go test > log", "go test-helper", "go test " + "\x60echo ok\x60",
		"go test -list Test ./...", "go test -c ./x", "go test -v -n ./x", "pytest --collect-only", "npx jest --listTests",
		"cargo test --no-run", "ctest -N", "vitest list", "dotnet test --list-tests", "pytest --version",
	} {
		input := `{"command":` + mustJSON(t, cmd) + `}`
		for _, harness := range []string{"codex", "claude", "antigravity"} {
			payload := `{"session_id":"s","tool_name":"Bash","tool_input":` + input + `,"exit_code":0}`
			if harness == "antigravity" {
				payload = `{"conversationId":"s","toolName":"run_command","toolInput":` + input + `,"exitCode":0}`
			}
			replayToolHook(t, root, harness, "PostToolUse", payload)
			if evs := drainToolEvents(t, stateDir); len(evs) != 0 {
				t.Errorf("%s queued compound or indirect command %q", harness, cmd)
			}
		}
	}
	for _, flag := range []string{`true`, `"false"`, `null`, `0`} {
		input := `{"command":"go test ./...","run_in_background":` + flag + `}`
		for _, shell := range []string{"Bash", "PowerShell"} {
			base := `{"session_id":"s","tool_name":` + mustJSON(t, shell) + `,"tool_input":` + input
			replayToolHook(t, root, "claude", "PostToolUse", base+`,"exit_code":0}`)
			replayToolHook(t, root, "claude", "PostToolUseFailure", base+`,"error":"Exit code 1"}`)
			if evs := drainToolEvents(t, stateDir); len(evs) != 0 {
				t.Errorf("%s accepted run_in_background=%s: %+v", shell, flag, evs)
			}
		}
	}
}
