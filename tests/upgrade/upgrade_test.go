// Package upgrade_test is a release gate. It builds every released version from
// its Git tag, sets up projects with it, installs the current source over it and
// checks that nothing keeps running the old version. A new release tag joins the
// test by itself.
package upgrade_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	kn "github.com/ilkerkarakaya/keepneuro/internal/release"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

const (
	nextVersion = "99.0.0"
	// maxReleases bounds the run time once there are many releases.
	maxReleases = 8
	stampFlag   = "-X github.com/ilkerkarakaya/keepneuro/internal/schema.versionStamp=keepneuro-release=" + nextVersion + ";"
	question    = "What is the Alpha cache TTL?"
	answer      = "91 seconds"
)

var (
	exe       = map[bool]string{true: "kn.exe", false: "kn"}[runtime.GOOS == "windows"]
	harnesses = []string{"claude", "codex", "antigravity"}
	nextBin   string
	releases  []release // newest first
)

type release struct{ version, bin string }

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "keepneuro-upgrade-*")
	if err == nil {
		err = buildAll(dir)
	}
	code := 1
	if err != nil {
		fmt.Fprintln(os.Stderr, "upgrade test setup:", err)
	} else {
		code = m.Run()
	}
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func buildAll(dir string) error {
	root, err := filepath.Abs("../..")
	if err != nil {
		return err
	}
	out, err := exec.Command("git", "-C", root, "tag", "--list", "v*").Output()
	if err != nil {
		return fmt.Errorf("list release tags: %w", err)
	}
	for _, tag := range strings.Fields(string(out)) {
		v := strings.TrimPrefix(tag, "v")
		if !strings.Contains(v, "-") {
			releases = append(releases, release{v, filepath.Join(dir, tag, exe)})
		}
	}
	if len(releases) == 0 {
		return errors.New("no release tags found; run 'git fetch --tags' (in CI: checkout with fetch-depth: 0)")
	}
	slices.SortFunc(releases, func(a, b release) int { return schema.CompareVersions(b.version, a.version) })
	releases = releases[:min(len(releases), maxReleases)]

	nextBin = filepath.Join(dir, "next", exe)
	errs := make([]error, len(releases)+1)
	var wg sync.WaitGroup
	wg.Go(func() { errs[len(releases)] = build(root, nextBin, stampFlag) })
	for i, r := range releases {
		wg.Go(func() {
			src := filepath.Join(dir, "src-"+r.version)
			if errs[i] = export(root, "v"+r.version, src); errs[i] == nil {
				errs[i] = build(src, r.bin, "")
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func build(src, bin, ldflags string) error {
	cmd := exec.Command("go", "build", "-buildvcs=false", "-trimpath", "-ldflags=-s -w "+ldflags, "-o", bin, "./cmd/kn")
	cmd.Dir, cmd.Env = src, append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build %s: %w\n%s", bin, err, out)
	}
	return nil
}

// export writes the files of a tag to dir without touching the repository.
func export(root, tag, dir string) error {
	raw, err := exec.Command("git", "-C", root, "archive", "--format=tar", tag).Output()
	if err != nil {
		return fmt.Errorf("export %s: %w", tag, err)
	}
	for tr := tar.NewReader(bytes.NewReader(raw)); ; {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		p := filepath.Join(dir, filepath.FromSlash(h.Name))
		data, err := io.ReadAll(tr)
		if err == nil {
			err = os.MkdirAll(filepath.Dir(p), 0o755)
		}
		if err == nil {
			err = os.WriteFile(p, data, 0o600)
		}
		if err != nil {
			return err
		}
	}
}

// machine is an isolated user profile with one project.
type machine struct {
	t                                 *testing.T
	home, state, root, onPath, pinned string
	sessions                          int
}

// newMachine installs an old version. Project state lives in .brain/.local, or
// with external set, outside of the project.
func newMachine(t *testing.T, old release, external bool) *machine {
	t.Helper()
	base := testutil.TempDir(t)
	m := &machine{
		t: t, home: filepath.Join(base, "home"), root: filepath.Join(base, "my project"),
		onPath: filepath.Join(base, "bin", exe), pinned: filepath.Join(base, "pinned copy", exe),
	}
	if external {
		m.state = filepath.Join(base, "state")
	}
	for _, d := range []string{".claude", ".codex", ".gemini/config"} {
		m.check(os.MkdirAll(filepath.Join(m.home, filepath.FromSlash(d)), 0o755))
	}
	m.check(os.MkdirAll(m.root, 0o755))
	m.check(os.WriteFile(filepath.Join(m.root, "notes.md"), []byte("# Alpha Policy\nThe Alpha cache TTL is "+answer+".\n"), 0o600))
	m.install(old.bin, m.onPath)
	m.install(old.bin, m.pinned)
	return m
}

func (m *machine) check(err error) {
	m.t.Helper()
	if err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) install(from, to string) {
	m.t.Helper()
	raw, err := os.ReadFile(from)
	m.check(err)
	m.check(os.MkdirAll(filepath.Dir(to), 0o755))
	// Hooks of the old version may have left a background sync that still runs.
	for try := 0; ; try++ {
		// Without the lock, a process that a parallel test starts now can keep the
		// file open for writing. Linux then refuses to run it: "text file busy".
		syscall.ForkLock.RLock()
		err = os.WriteFile(to, raw, 0o755)
		syscall.ForkLock.RUnlock()
		if err == nil || try == 50 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	m.check(err)
}

func (m *machine) command(program string, args ...string) *exec.Cmd {
	cmd := exec.Command(program, args...)
	cmd.Dir = m.root
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "PATH", "HOME", "USERPROFILE", "LOCALAPPDATA", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "CODEX_HOME", "KEEPNEURO_STATE_DIR", "CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT":
			continue
		}
		cmd.Env = append(cmd.Env, kv)
	}
	cmd.Env = append(cmd.Env, "HOME="+m.home, "USERPROFILE="+m.home, "LOCALAPPDATA="+m.home, "XDG_STATE_HOME="+m.home,
		"KEEPNEURO_STATE_DIR="+m.state, kn.OffEnv+"=1", "PATH="+filepath.Dir(m.onPath)+string(os.PathListSeparator)+os.Getenv("PATH"))
	return cmd
}

func (m *machine) run(program string, args ...string) string {
	m.t.Helper()
	cmd := m.command(program, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		m.t.Fatalf("%s %v: %v\n%s%s", filepath.Base(filepath.Dir(program)), args, err, out, stderr.String())
	}
	return string(out)
}

type hook struct{ harness, file, program, command string }

func (h hook) global() bool { return strings.Contains(h.command, "--registration global") }

// hooks returns the prompt hooks that the assistants would run in the project.
func (m *machine) hooks() []hook {
	m.t.Helper()
	var out []hook
	for _, f := range []struct{ harness, path string }{
		{"claude", filepath.Join(m.home, ".claude", "settings.json")},
		{"claude", filepath.Join(m.root, ".claude", "settings.local.json")},
		{"codex", filepath.Join(m.home, ".codex", "hooks.json")},
		{"codex", filepath.Join(m.root, ".codex", "hooks.json")},
		{"antigravity", filepath.Join(m.home, ".gemini", "config", "hooks.json")},
		{"antigravity", filepath.Join(m.root, ".agents", "hooks.json")},
	} {
		raw, err := os.ReadFile(f.path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		m.check(err)
		var v any
		m.check(json.Unmarshal(raw, &v))
		var walk func(v any)
		walk = func(v any) {
			switch v := v.(type) {
			case []any:
				for _, x := range v {
					walk(x)
				}
			case map[string]any:
				if c, _ := v["command"].(string); strings.Contains(c, " UserPromptSubmit") || strings.Contains(c, " PreInvocation") {
					program, _, _ := strings.Cut(strings.TrimPrefix(c, "& "), " hook ")
					program = strings.Trim(program, `'"`)
					if program == "kn" {
						program = m.onPath
					}
					out = append(out, hook{f.harness, f.path, filepath.Clean(program), c})
				}
				for _, x := range v {
					walk(x)
				}
			}
		}
		walk(v)
	}
	return out
}

// fire runs a hook for a new session like the assistant does and reports
// whether it delivered the answer.
func (m *machine) fire(h hook) bool {
	m.t.Helper()
	m.sessions++
	id := fmt.Sprintf("session-%d", m.sessions)
	event, payload := "UserPromptSubmit", map[string]any{"session_id": id, "turn_id": "t1", "cwd": m.root, "prompt": question}
	if h.harness == "antigravity" {
		event = "PreInvocation"
		payload = map[string]any{"conversationId": id, "lastUserInput": question, "invocationNum": 0, "initialNumSteps": 0, "cwd": m.root, "workspacePaths": []string{m.root}}
	}
	args := []string{"hook", h.harness, event, "--registration", "global"}
	if !h.global() {
		args = []string{"hook", h.harness, event, "--root", m.root}
	}
	raw, err := json.Marshal(payload)
	m.check(err)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := m.command(h.program, args...)
	run := exec.CommandContext(ctx, cmd.Path, cmd.Args[1:]...)
	run.Dir, run.Env, run.Stdin = cmd.Dir, cmd.Env, bytes.NewReader(raw)
	out, _ := run.Output() // a missing program is what some cases test
	return strings.Contains(string(out), answer)
}

// answering returns the hooks of a harness that deliver the answer. A hook
// gives up after 250 ms, so a busy machine gets several tries.
func (m *machine) answering(harness string) []hook {
	m.t.Helper()
	var out []hook
	for _, h := range m.hooks() {
		if h.harness != harness {
			continue
		}
		for range 6 {
			if m.fire(h) {
				out = append(out, h)
				break
			}
		}
	}
	return out
}

func (m *machine) version(program string) string {
	if _, err := os.Stat(program); err != nil {
		return "(missing)"
	}
	return strings.TrimSpace(strings.TrimPrefix(m.run(program, "version"), "kn "))
}

// expectOnlyNext checks the promise of an upgrade: in every assistant exactly
// one hook answers, and it runs the new version.
func (m *machine) expectOnlyNext(when string) {
	m.t.Helper()
	for _, h := range harnesses {
		got := m.answering(h)
		if len(got) != 1 {
			m.t.Errorf("%s: %d %s hooks answer, want exactly one: %+v", when, len(got), h, got)
		} else if v := m.version(got[0].program); v != nextVersion {
			m.t.Errorf("%s: %s still runs kn %s", when, h, v)
		}
	}
}

type status struct {
	Healthy    bool     `json:"healthy"`
	Issues     []string `json:"issues"`
	IndexStats struct{ Files int }
	Usage      struct {
		Sessions int `json:"sessions"`
	} `json:"usage"`
	Records []struct {
		ID string `json:"id"`
	} `json:"records"`
}

func (m *machine) status() status {
	m.t.Helper()
	var s status
	m.check(json.Unmarshal([]byte(m.run(m.onPath, "status", "--json")), &s))
	return s
}

// expectClean checks the state after 'kn update'.
func (m *machine) expectClean(before status) {
	m.t.Helper()
	m.expectOnlyNext("after the update")
	for _, h := range m.hooks() {
		if v := m.version(h.program); v != nextVersion {
			m.t.Errorf("%s still starts kn %s", h.file, v)
		}
	}
	s := m.status()
	if !s.Healthy {
		m.t.Errorf("unhealthy after the update: %v", s.Issues)
	}
	if s.Usage.Sessions < before.Usage.Sessions || len(s.Records) != len(before.Records) || len(s.Records) == 0 {
		m.t.Errorf("usage or records were lost: %+v, before %+v", s, before)
	}
	var again struct{ Updated, Remaining []string }
	m.check(json.Unmarshal([]byte(m.run(m.onPath, "update", "--json")), &again))
	if len(again.Updated)+len(again.Remaining) != 0 {
		m.t.Errorf("a second update is not a no-op: %+v", again)
	}
	if out := m.run(m.onPath, "recall", "Alpha cache TTL"); !strings.Contains(out, answer) {
		m.t.Errorf("recall lost the project: %s", out)
	}
	m.run(m.onPath, "sync") // finishes the rebuild if no hook started it yet
	if out := m.run(m.onPath, "sync"); !strings.Contains(out, "indexed=0 ") {
		m.t.Errorf("the index is rebuilt again and again: %s", out)
	}
}

func TestUpgradeFromEveryRelease(t *testing.T) {
	for _, old := range releases {
		t.Run(old.version, func(t *testing.T) {
			// setup uses the old version and returns after the new one replaced
			// the program on PATH.
			setup := func(t *testing.T, external bool, args ...string) (*machine, status) {
				m := newMachine(t, old, external)
				if got := m.version(m.onPath); got != old.version {
					t.Fatalf("old program is %s", got)
				}
				m.run(m.onPath, append([]string{"init", "--root", m.root, "--harness", "claude,codex,antigravity"}, args...)...)
				m.run(m.onPath, "remember", "Alpha uses blue", "--kind", "decision", "--root", m.root)
				for _, h := range harnesses {
					if len(m.answering(h)) != 1 {
						t.Fatalf("kn %s does not answer in %s before the upgrade", old.version, h)
					}
				}
				before := m.status()
				m.install(nextBin, m.onPath)
				return m, before
			}
			update := func(m *machine) { m.t.Logf("kn update: %s", m.run(m.onPath, "update")) }
			reported := func(m *machine) {
				m.t.Helper()
				if s := m.status(); s.Healthy {
					m.t.Error("status reports a healthy project that still depends on the old setup")
				}
			}

			t.Run("global hooks", func(t *testing.T) {
				t.Parallel()
				m, before := setup(t, false, "--global-hooks")
				m.expectOnlyNext("before the update")
				update(m)
				m.expectClean(before)
			})
			t.Run("project hooks with kn on PATH", func(t *testing.T) {
				t.Parallel()
				m, before := setup(t, true, "--project-hooks")
				m.expectOnlyNext("before the update")
				update(m)
				m.expectClean(before)
			})
			for name, removed := range map[string]bool{"project hooks with an old copy": false, "project hooks with a deleted copy": true} {
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					m := newMachine(t, old, removed)
					args := []string{"--project-hooks", "--binary", m.pinned, "--ide", "cursor", "--with-mcp"}
					m.run(m.onPath, append([]string{"init", "--root", m.root, "--harness", "claude,codex,antigravity"}, args...)...)
					m.run(m.onPath, "remember", "Alpha uses blue", "--kind", "decision", "--root", m.root)
					before := m.status()
					m.install(nextBin, m.onPath)
					if removed {
						m.check(os.Remove(m.pinned))
					}
					reported(m)

					// Without global hooks only the update can help.
					update(m)
					m.expectClean(before)
					for _, rel := range []string{".cursor/mcp.json", ".mcp.json", ".codex/config.toml"} {
						raw, err := os.ReadFile(filepath.Join(m.root, filepath.FromSlash(rel)))
						m.check(err)
						if strings.Contains(string(raw), "pinned copy") {
							t.Errorf("%s still starts the old copy", rel)
						}
					}
				})
				t.Run(name+" and global hooks", func(t *testing.T) {
					t.Parallel()
					m := newMachine(t, old, !removed)
					m.run(m.onPath, "init", "--root", m.root, "--harness", "claude,codex,antigravity", "--project-hooks", "--binary", m.pinned)
					m.run(m.onPath, "remember", "Alpha uses blue", "--kind", "decision", "--root", m.root)
					before := m.status()
					m.run(m.onPath, "install", "--platform", "claude,codex,antigravity")
					m.install(nextBin, m.onPath)
					if removed {
						m.check(os.Remove(m.pinned))
					}
					reported(m)

					// The global hooks notice the dead end by themselves.
					for _, h := range harnesses {
						m.answering(h)
					}
					m.expectOnlyNext("without any command")
					update(m)
					m.expectClean(before)
				})
			}
		})
	}
}
