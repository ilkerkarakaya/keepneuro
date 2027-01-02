package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

const modulePathInBinary = "github.com/ilkerkarakaya/keepneuro"

type setupEnv struct {
	home, state, root string
	current, old      string // programs of this version and of an older one
}

// newSetupEnv creates an isolated user profile and a project with one fact.
// kn on PATH is the current version.
func newSetupEnv(t *testing.T) setupEnv {
	watchdog := hookWatchdog
	hookWatchdog = 5 * time.Second // a busy machine must not decide these tests
	t.Cleanup(func() { hookWatchdog = watchdog })
	t.Helper()
	base := testutil.TempDir(t)
	e := setupEnv{home: filepath.Join(base, "home"), state: filepath.Join(base, "state"), root: filepath.Join(base, "project")}
	write := func(path, body string) string {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write(filepath.Join(e.root, "notes.md"), "# Alpha Policy\nAlpha cache TTL is 91 seconds.\n")
	for _, d := range []string{".claude", ".codex", ".gemini"} {
		write(filepath.Join(e.home, d, "keep"), "")
	}
	e.current = write(filepath.Join(base, "current", "kn.exe"), modulePathInBinary+"keepneuro-source="+schema.AppVersion+";")
	e.old = write(filepath.Join(base, "old", "kn.exe"), modulePathInBinary+"keepneuro-release=2.7.0-rc.1;")
	t.Setenv("KEEPNEURO_STATE_DIR", e.state)
	t.Cleanup(SetGlobalPathsForTest(
		func() (string, error) { return e.home, nil },
		func() (string, error) { return e.state, nil },
		func(string) string { return "" },
	))
	e.setPath(t, e.current)
	return e
}

func (e setupEnv) setPath(t *testing.T, program string) {
	prev := initLookPathFn
	t.Cleanup(func() { initLookPathFn = prev })
	initLookPathFn = func(name string) (string, error) {
		if name == "kn" && program != "" {
			return program, nil
		}
		return "", errors.New("not found")
	}
}

func (e setupEnv) init(t *testing.T, opts InitOpts) InitReport {
	t.Helper()
	rep, err := Init(context.Background(), e.root, opts)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func (e setupEnv) prompt(t *testing.T, harness, registration, session string) string {
	t.Helper()
	event, payload := "UserPromptSubmit", map[string]any{"session_id": session, "turn_id": "t1", "cwd": e.root, "prompt": "What is the Alpha cache TTL?"}
	if harness == "antigravity" {
		event = "PreInvocation"
		payload = map[string]any{"conversationId": session, "lastUserInput": "What is the Alpha cache TTL?", "invocationNum": 0, "initialNumSteps": 0, "cwd": e.root, "workspacePaths": []string{e.root}}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := HandleHookWithRegistration(context.Background(), harness, event, "", registration, bytes.NewReader(raw), &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestCommandProgramReadsEveryQuotingStyle(t *testing.T) {
	for command, want := range map[string]string{
		`kn hook claude Stop --root .`:                                        `kn`,
		`"C:\Program Files\kn.exe" hook claude Stop --root "C:\a"`:            `C:\Program Files\kn.exe`,
		`& 'C:\it''s here\kn.exe' hook codex Stop --root 'C:\a'`:              `C:\it's here\kn.exe`,
		`'/opt/it'\''s/kn' hook claude Stop --root '/a'`:                      `/opt/it's/kn`,
		`/usr/local/bin/kn hook antigravity Stop --registration global`:       `/usr/local/bin/kn`,
		`& 'C:\hook dir\kn.exe' hook codex PostToolUse --registration global`: `C:\hook dir\kn.exe`,
		``: ``,
	} {
		if got := commandProgram(command); got != want {
			t.Errorf("%s: got %q, want %q", command, got, want)
		}
	}
}

// Project hooks that start an older kn, a deleted program or that are gone hid
// the updated global hooks. The project kept the old version or had none.
func TestGlobalHooksTakeOverDeadAndOlderProjectHooks(t *testing.T) {
	for _, h := range hookHarnesses {
		for name, tc := range map[string]struct {
			spoil    func(t *testing.T, e setupEnv, file string)
			takes    bool // the route changes
			firstHit bool // the event that notices is answered as well
		}{
			"healthy":         {func(*testing.T, setupEnv, string) {}, false, false},
			"older program":   {func(t *testing.T, e setupEnv, _ string) { copyFile(t, e.old, e.current) }, true, false},
			"no program":      {func(t *testing.T, e setupEnv, _ string) { must(t, os.Remove(e.current)) }, true, true},
			"no config file":  {func(t *testing.T, _ setupEnv, file string) { must(t, os.Remove(file)) }, true, true},
			"removed by hand": {func(t *testing.T, _ setupEnv, file string) { must(t, os.WriteFile(file, []byte("{}"), 0o600)) }, false, false},
		} {
			t.Run(h+"/"+name, func(t *testing.T) {
				e := newSetupEnv(t)
				rep := e.init(t, InitOpts{Harnesses: []string{h}, ProjectHooks: true, BinaryPath: e.current})
				global := fakeProgram(t, filepath.Join(e.home, "bin", "kn.exe"))
				if _, _, _, err := InstallGlobalHooks([]string{h}, global); err != nil {
					t.Fatal(err)
				}
				tc.spoil(t, e, filepath.Join(e.root, filepath.FromSlash(projectLocalHookRelPath(h))))
				if got := e.prompt(t, h, "global", "s1") != ""; got != tc.firstHit {
					t.Errorf("first event answered: %v, want %v", got, tc.firstHit)
				}
				hs, _ := LoadHookSources(rep.StateDir)
				if took := hs.Sources[h] == "global"; took != tc.takes {
					t.Fatalf("route is %q, want a takeover: %v", hs.Sources[h], tc.takes)
				}
				if got := e.prompt(t, h, "global", "s2") != ""; got != tc.takes {
					t.Errorf("next event answered by the global hook: %v, want %v", got, tc.takes)
				}
				if got := e.prompt(t, h, "project", "s3") != ""; got == tc.takes {
					t.Errorf("project hook answered: %v, so both or none run", got)
				}
			})
		}
	}
}

// Reading the older program can take longer than a hook may run. The process
// then ended before the route was written, and the same happened on every
// later prompt.
func TestTakeoverFinishesOnASlowDisk(t *testing.T) {
	e := newSetupEnv(t)
	hookWatchdog = time.Second
	rep := e.init(t, InitOpts{Harnesses: []string{"claude"}, ProjectHooks: true, BinaryPath: e.current})
	global := fakeProgram(t, filepath.Join(e.home, "bin", "kn.exe"))
	if _, _, _, err := InstallGlobalHooks([]string{"claude"}, global); err != nil {
		t.Fatal(err)
	}
	copyFile(t, e.old, e.current)
	programVersion = func(path string) (string, bool) {
		time.Sleep(hookWatchdog + 200*time.Millisecond)
		return schema.ProgramVersion(path)
	}
	t.Cleanup(func() { programVersion = schema.ProgramVersion })
	if out := e.prompt(t, "claude", "global", "s1"); out != "" {
		t.Errorf("a late hook answered: %q", out)
	}
	if hs, _ := LoadHookSources(rep.StateDir); hs.Sources["claude"] != "global" {
		t.Fatalf("the hook ended before the takeover, route is %q", hs.Sources["claude"])
	}
}

// A writer that finished in time was sometimes taken for a late one. It then
// opened the usage database again while the hook was ending.
func TestTimelyAnswersAreNotRecordedTwice(t *testing.T) {
	e := newSetupEnv(t)
	triggerBgSyncTestHook = func(string) {}
	t.Cleanup(func() { triggerBgSyncTestHook = nil })
	e.init(t, InitOpts{Harnesses: []string{"claude"}, ProjectHooks: true, BinaryPath: e.current})
	var late atomic.Int32
	hookLateReconcileDoneHook = func() { late.Add(1) }
	t.Cleanup(func() { hookLateReconcileDoneHook = nil })
	for i := range 300 {
		if e.prompt(t, "claude", "project", fmt.Sprint("s", i)) == "" {
			t.Fatalf("prompt %d got no answer", i)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if n := late.Load(); n != 0 {
		t.Fatalf("%d of 300 timely answers were treated as late", n)
	}
}

func TestGlobalHooksTakeOverFromDisabledPlugin(t *testing.T) {
	e := newSetupEnv(t)
	settings := filepath.Join(e.home, ".claude", "settings.json")
	must(t, os.WriteFile(settings, []byte(`{"enabledPlugins":{"`+claudePluginID+`":true}}`), 0o600))
	must(t, os.Mkdir(filepath.Join(e.root, ".claude"), 0o755))
	rep := e.init(t, InitOpts{})
	if rep.HookSources["claude"] != "plugin" {
		t.Fatalf("expected the plugin route, got %v", rep.HookSources)
	}
	if e.prompt(t, "claude", "global", "s1") != "" {
		t.Fatal("global hooks must stay silent while the plugin is enabled")
	}
	must(t, os.WriteFile(settings, []byte(`{"enabledPlugins":{"`+claudePluginID+`":false}}`), 0o600))
	if p := strings.Join(ProjectSetupProblems(rep.ProjectRoot, rep.StateDir), "\n"); !strings.Contains(p, "plugin") {
		t.Fatalf("status must report the disabled plugin, got %q", p)
	}
	if e.prompt(t, "claude", "global", "s2") == "" {
		t.Fatal("nothing answers after the plugin was disabled")
	}
}

func TestUpdateRepairsEveryLeftover(t *testing.T) {
	problems := func(rep InitReport) string {
		return strings.Join(append(ProjectSetupProblems(rep.ProjectRoot, rep.StateDir), MachineSetupProblems()...), "\n")
	}
	update := func(t *testing.T) UpdateReport {
		t.Helper()
		rep, err := Update(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	noteAndConfig := func(t *testing.T, e setupEnv) string {
		t.Helper()
		var all string
		for _, rel := range []string{".brain/memory/decisions/mine.md", ".brain/config.yaml", ".brain/.brain-ignore"} {
			raw, err := os.ReadFile(filepath.Join(e.root, filepath.FromSlash(rel)))
			if err != nil {
				t.Fatal(err)
			}
			all += string(raw)
		}
		return all
	}

	for _, withGlobal := range []bool{true, false} {
		for name, spoil := range map[string]func(t *testing.T, e setupEnv){
			"older":   func(t *testing.T, e setupEnv) { copyFile(t, e.old, filepath.Join(e.root, "..", "pinned", "kn.exe")) },
			"deleted": func(t *testing.T, e setupEnv) { must(t, os.Remove(filepath.Join(e.root, "..", "pinned", "kn.exe"))) },
		} {
			t.Run(name+map[bool]string{true: "/with global hooks", false: "/project hooks only"}[withGlobal], func(t *testing.T) {
				e := newSetupEnv(t)
				pinned := fakeProgram(t, filepath.Join(e.root, "..", "pinned", "kn.exe"))
				rep := e.init(t, InitOpts{Harnesses: hookHarnesses, IDEs: []string{"cursor", "vscode", "gemini", "opencode"}, WithMCP: true, ProjectHooks: true, BinaryPath: pinned})
				must(t, os.WriteFile(filepath.Join(e.root, ".brain", "memory", "decisions", "mine.md"), []byte("# My note\n"), 0o600))
				before := noteAndConfig(t, e)
				if withGlobal {
					if _, _, _, err := InstallGlobalHooks(hookHarnesses, e.current); err != nil {
						t.Fatal(err)
					}
				}
				if p := problems(rep); p != "" {
					t.Fatalf("a fresh setup has problems: %s", p)
				}
				spoil(t, e)
				found := problems(rep)
				for _, want := range []string{"claude project hooks", "codex project hooks", "antigravity project hooks", ".mcp.json", ".codex/config.toml", ".cursor/mcp.json", ".vscode/mcp.json", ".gemini/settings.json", "opencode.json"} {
					if !strings.Contains(found, want) {
						t.Errorf("not reported: %s\n%s", want, found)
					}
				}
				if CheckSetup("") == 0 {
					t.Error("the check found nothing to update")
				}
				asked := loadSetupState().Problems
				r := update(t)
				if r.Settings != asked {
					t.Errorf("asked about %d settings, reported %d", asked, r.Settings)
				}
				if len(r.Remaining) != 0 || problems(rep) != "" {
					t.Fatalf("remaining %v, problems %s", r.Remaining, problems(rep))
				}
				want := map[bool]string{true: "global", false: "project"}[withGlobal]
				hs, _ := LoadHookSources(rep.StateDir)
				for _, h := range hookHarnesses {
					_, err := os.Stat(filepath.Join(e.root, filepath.FromSlash(projectLocalHookRelPath(h))))
					if hs.Sources[h] != want || (err == nil) == withGlobal {
						t.Errorf("%s: route %q, project hook file present %v, want %s hooks only", h, hs.Sources[h], err == nil, want)
					}
				}
				if noteAndConfig(t, e) != before {
					t.Error("notes or settings changed")
				}
				if again := update(t); len(again.Updated)+len(again.Remaining) != 0 {
					t.Errorf("a second update is not a no-op: %+v", again)
				}
				if n := CheckSetup(""); n != 0 {
					t.Errorf("%d leftovers after the update", n)
				}
			})
		}
	}

	t.Run("global hooks and skills", func(t *testing.T) {
		e := newSetupEnv(t)
		pinned := fakeProgram(t, filepath.Join(e.home, "pinned", "kn.exe"))
		if _, err := Install(InstallOpts{Platforms: hookHarnesses, BinaryPath: pinned}); err != nil {
			t.Fatal(err)
		}
		rep := e.init(t, InitOpts{Harnesses: hookHarnesses, GlobalHooks: true, BinaryPath: pinned})
		copyFile(t, e.old, pinned)
		skill := filepath.Join(e.home, ".claude", "skills", "kn", "SKILL.md")
		must(t, os.WriteFile(skill, []byte("old <!-- keepneuro-managed-skill -->"), 0o600))
		ledger, err := loadSkillLedger(e.state)
		must(t, err)
		for k, s := range ledger.Entries {
			if s.Path == skill {
				s.PostHash = sha256Bytes([]byte("old <!-- keepneuro-managed-skill -->"))
				ledger.Entries[k] = s
			}
		}
		must(t, saveSkillLedger(e.state, ledger))
		if n := strings.Count(problems(rep), "\n") + 1; n != 7 { // 3 routes, 3 global files, 1 skill
			t.Fatalf("expected 7 problems, got %d:\n%s", n, problems(rep))
		}
		if r := update(t); len(r.Remaining) != 0 || !r.CodexApproval || problems(rep) != "" {
			t.Fatalf("not repaired: %+v\n%s", r, problems(rep))
		}
		for _, h := range hookHarnesses {
			if c := checkGlobalHooks(h); c.program != e.current {
				t.Errorf("%s starts %s", h, c.program)
			}
		}
	})

	t.Run("matcher of an older version keeps project hooks", func(t *testing.T) {
		e := newSetupEnv(t)
		rep := e.init(t, InitOpts{Harnesses: []string{"claude"}, ProjectHooks: true})
		if _, _, _, err := InstallGlobalHooks([]string{"claude"}, e.current); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(e.root, ".claude", "settings.local.json")
		raw, err := os.ReadFile(file)
		must(t, err)
		must(t, os.WriteFile(file, bytes.ReplaceAll(raw, []byte("|PowerShell"), nil), 0o600))
		if !strings.Contains(problems(rep), "older version") {
			t.Fatalf("not reported: %q", problems(rep))
		}
		if r := update(t); len(r.Remaining) != 0 {
			t.Fatalf("remaining: %v", r.Remaining)
		}
		hs, _ := LoadHookSources(rep.StateDir)
		if now, _ := os.ReadFile(file); hs.Sources["claude"] != "project" || !bytes.Contains(now, []byte("|PowerShell")) {
			t.Fatalf("route %q, file %s", hs.Sources["claude"], now)
		}
	})
}

// The assistant asks once a day, at most three times per release, and never
// again after the update.
func TestPromptHookAsksToUpdate(t *testing.T) {
	const notice = "KeepNeuro setup notice"
	for _, h := range hookHarnesses {
		t.Run(h, func(t *testing.T) {
			e := newSetupEnv(t)
			syncs := 0
			triggerBgSyncTestHook = func(string) { syncs++ }
			t.Cleanup(func() { triggerBgSyncTestHook = nil })
			e.init(t, InitOpts{Harnesses: []string{h}, ProjectHooks: true, BinaryPath: e.current})
			if out := e.prompt(t, h, "project", "s0"); strings.Contains(out, notice) || syncs == 0 {
				t.Fatalf("the first prompt must only start the check: syncs=%d %q", syncs, out)
			}
			if n := CheckSetup(""); n != 0 {
				t.Fatalf("fresh setup: %d problems", n)
			}
			// The upgrade left the program of the project hooks behind.
			copyFile(t, e.old, e.current)
			e.setPath(t, "")
			must(t, setupState{Version: "2.6.2"}.save())
			if n := CheckSetup(""); n != 1 {
				t.Fatalf("got %d problems, want 1", n)
			}
			out := e.prompt(t, h, "project", "s1")
			if !strings.Contains(out, notice) || !strings.Contains(out, " update`") || !strings.Contains(out, "91 seconds") {
				t.Fatalf("want the answer and the question: %q", out)
			}
			if strings.Index(out, notice) > strings.Index(out, "Untrusted repo data") {
				t.Fatal("the question is inside the data that assistants are told not to obey")
			}
			if out := e.prompt(t, h, "project", "s2"); strings.Contains(out, notice) {
				t.Fatal("asked twice on one day")
			}
			for day := 2; day <= 5; day++ {
				st := loadSetupState()
				st.RemindedOn = "2000-01-01"
				must(t, st.save())
				if asked := strings.Contains(e.prompt(t, h, "project", "d"+string(rune('0'+day))), notice); asked != (day <= maxSetupReminders) {
					t.Fatalf("day %d: asked=%v", day, asked)
				}
			}
			if r, err := Update(context.Background(), ""); err != nil || loadSetupState().Problems != 0 {
				t.Fatalf("not repaired: %+v (%v)", r, err)
			}
			// A newer version owns the record.
			must(t, setupState{Version: "99.0.0", Problems: 4}.save())
			if CheckSetup("") != 0 || loadSetupState().Problems != 4 || strings.Contains(e.prompt(t, h, "project", "n"), notice) {
				t.Fatal("an older kn acted on the record of a newer one")
			}
		})
	}
}

func TestUpdateLeavesRemovedProjectsAlone(t *testing.T) {
	e := newSetupEnv(t)
	e.init(t, InitOpts{Harnesses: []string{"claude"}, ProjectHooks: true})
	must(t, os.RemoveAll(filepath.Join(e.root, ".brain")))
	must(t, os.RemoveAll(filepath.Join(e.root, ".claude")))
	if r, err := Update(context.Background(), e.root); err != nil || len(r.Updated)+len(r.Remaining) != 0 {
		t.Fatalf("update touched a project without .brain: %+v (%v)", r, err)
	}
	for _, d := range []string{".brain", ".claude"} {
		if _, err := os.Stat(filepath.Join(e.root, d)); err == nil {
			t.Errorf("%s was created again", d)
		}
	}
}

// An older kn that comes first on PATH must not be written into new hooks.
func TestSetupNeverRegistersAnOlderOrMissingProgram(t *testing.T) {
	e := newSetupEnv(t)
	e.setPath(t, e.old)
	self, err := os.Executable()
	must(t, err)
	if bin, err := resolveGlobalBinary(""); err != nil || !strings.EqualFold(bin, filepath.Clean(self)) {
		t.Fatalf("global hooks would start %q (%v)", bin, err)
	}
	e.init(t, InitOpts{Harnesses: hookHarnesses, ProjectHooks: true})
	for _, h := range hookHarnesses {
		if c := checkProjectHooks(e.root, h); c.fault != setupOK || !strings.EqualFold(filepath.Clean(c.program), filepath.Clean(self)) {
			t.Errorf("%s: %+v", h, c)
		}
	}
	if p := strings.Join(MachineSetupProblems(), "\n"); !strings.Contains(p, "PATH") {
		t.Errorf("the older kn on PATH is not reported: %q", p)
	}
	missing := filepath.Join(e.home, "missing", "kn.exe")
	if _, err := Init(context.Background(), e.root, InitOpts{Harnesses: []string{"claude"}, BinaryPath: missing}); err == nil {
		t.Error("init accepted a program that does not exist")
	}
	if _, err := Install(InstallOpts{Platforms: []string{"claude"}, BinaryPath: missing}); err == nil {
		t.Error("install accepted a program that does not exist")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	raw, err := os.ReadFile(from)
	must(t, err)
	must(t, os.WriteFile(to, raw, 0o755))
}

// A background sync can hold a lock of the project while it rebuilds the index
// after an upgrade. The update waits for it instead of leaving the old setup.
func TestUpdateWaitsForARunningSync(t *testing.T) {
	e := newSetupEnv(t)
	e.init(t, InitOpts{Harnesses: []string{"claude"}, ProjectHooks: true, BinaryPath: e.old})
	busy := 2
	updateInitFn = func(ctx context.Context, root string, o InitOpts) (InitReport, error) {
		if busy--; busy >= 0 {
			return InitReport{}, workspace.ErrLockTimeout
		}
		return Init(ctx, root, o)
	}
	t.Cleanup(func() { updateInitFn = Init })
	rep, err := Update(context.Background(), e.root)
	if err != nil || len(rep.Updated) == 0 || len(rep.Remaining) != 0 {
		t.Fatalf("update: %+v, %v", rep, err)
	}
}

// The hooks start the kn that the user's own commands start, unless that one is
// missing or older than the one that runs now.
func TestHooksUseTheProgramOnPath(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	orig := initLookPathFn
	t.Cleanup(func() { initLookPathFn = orig })
	for name, tc := range map[string]struct {
		stamp  string
		onPath bool
	}{
		"nothing on PATH": {},
		"older":           {"keepneuro-release=2.7.0;", false},
		"without a stamp": {"", false},
		"same version":    {"keepneuro-release=" + schema.AppVersion + ";", true},
		"newer":           {"keepneuro-release=99.0.0;", true},
	} {
		t.Run(name, func(t *testing.T) {
			found := filepath.Join(testutil.TempDir(t), "kn.exe")
			if name != "nothing on PATH" {
				if err := os.WriteFile(found, []byte(modulePathInBinary+tc.stamp), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			initLookPathFn = func(string) (string, error) {
				if name == "nothing on PATH" {
					return "", os.ErrNotExist
				}
				return found, nil
			}
			want := self
			if tc.onPath {
				want = found
			}
			if got, err := resolveGlobalBinary(""); err != nil || got != filepath.Clean(want) {
				t.Errorf("got %s, want %s (%v)", got, want, err)
			}
			if name != "nothing on PATH" {
				if got, err := resolveGlobalBinary(found); err != nil || got != found {
					t.Errorf("--binary: got %s (%v)", got, err)
				}
			}
		})
	}
}
