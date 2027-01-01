package scripts_test

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/release"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

// An installed release finds the next one on its own, tells the user, and
// replaces itself with "kn update".
func TestUpdateFindsAndInstallsTheNextRelease(t *testing.T) {
	const old, next = "90.0.0", "91.0.0"
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	win, name, ext := runtime.GOOS == "windows", "kn", "tar.gz"
	if win {
		name, ext = "kn.exe", "zip"
	}
	archive := fmt.Sprintf("kn_%s_%s_%s.%s", next, runtime.GOOS, runtime.GOARCH, ext)
	var packed []byte
	var broken atomic.Bool
	var questions atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			questions.Add(1)
			http.Redirect(w, r, "/releases/tag/v"+next, http.StatusFound)
		case "/" + archive:
			_, _ = w.Write(packed)
		case "/SHA256SUMS.txt":
			sum := shaHex(packed)
			if broken.Load() {
				sum = strings.Repeat("a", 64)
			}
			_, _ = fmt.Fprintf(w, "%s  %s\n", sum, archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	base := testutil.TempDir(t)
	home, project := filepath.Join(base, "home"), filepath.Join(base, "my project")
	kn := filepath.Join(base, "kn bin", name)
	const pkg = "github.com/ilkerkarakaya/keepneuro/internal/"
	build := func(version, out string) {
		cmd := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w -X "+pkg+"schema.versionStamp=keepneuro-release="+version+
			"; -X "+pkg+"release.latestURL="+srv.URL+"/releases/latest -X "+pkg+"release.baseURL="+srv.URL, "-o", out, "./cmd/kn")
		cmd.Dir, cmd.Env = repoRoot, append(os.Environ(), "CGO_ENABLED=0")
		if msg, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", version, err, msg)
		}
	}
	build(old, kn)
	build(next, filepath.Join(base, "next", name))
	packed = makeArchiveBytes(t, filepath.Join(base, "next", name), name, "notices\n", win)
	for _, d := range []string{filepath.Join(home, ".claude"), project} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(project, "notes.md"), []byte("# Alpha Policy\nThe Alpha cache TTL is 91 seconds.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	call := func(stdin string, extraEnv []string, args ...string) (stdout, stderr string, code int) {
		t.Helper()
		var out, errOut bytes.Buffer
		cmd := exec.Command(kn, args...)
		cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = project, strings.NewReader(stdin), &out, &errOut
		cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "LOCALAPPDATA="+home, "XDG_STATE_HOME="+home, "CODEX_HOME=",
			"KEEPNEURO_STATE_DIR="+filepath.Join(base, "state"), "PSModuleAnalysisCachePath="+filepath.Join(home, "cache"),
			"CLAUDECODE=", "GH_TOKEN=not-a-token", release.OffEnv+"=")
		cmd.Env = append(cmd.Env, extraEnv...)
		if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
			t.Fatal(err)
		}
		return out.String(), errOut.String(), cmd.ProcessState.ExitCode()
	}
	prompt := func(session string) (out string) {
		// A hook says nothing when it needs longer than 250 ms, as on a busy machine.
		for try := 0; out == "" && try < 10; try++ {
			out, _, _ = call(`{"session_id":"`+session+`","turn_id":"t","prompt":"What is the Alpha cache TTL?"}`, nil, "hook", "claude", "UserPromptSubmit", "--root", project)
		}
		return out
	}
	version := func() string {
		out, _, _ := call("", nil, "version")
		return strings.TrimSpace(out)
	}

	off := []string{release.OffEnv + "=1"}
	if out, errOut, code := call("", off, "init", "--harness", "claude", "--project-hooks"); code != 0 {
		t.Fatalf("init: %s%s", out, errOut)
	}
	call("", off, "sync", "--bg")
	if out := prompt("before"); !strings.Contains(out, "91 seconds") || strings.Contains(out, next) || questions.Load() != 0 {
		t.Fatalf("the switch or the hook: %d questions, %q", questions.Load(), out)
	}

	if out, _, _ := call("", off, "status", "--json"); !strings.Contains(out, `"update_check": "off, `+release.OffEnv) {
		t.Errorf("the switch is not visible: %s", out)
	}
	if questions.Load() != 0 {
		t.Errorf("%d questions although it is off", questions.Load())
	}

	// The background sync finds the release, the next prompt mentions it.
	call("", nil, "sync", "--bg")
	call("", nil, "sync", "--bg")
	if questions.Load() != 1 {
		t.Fatalf("%d questions in one day", questions.Load())
	}
	if out := prompt("after"); !strings.Contains(out, "kn "+next+" is available") || !strings.Contains(out, "91 seconds") {
		t.Fatalf("the assistant does not learn about the release: %q", out)
	}

	// Without a yes nothing is installed.
	if out, _, code := call("", nil, "update"); code != 0 || !strings.Contains(out, next+" is available") || version() != "kn "+old {
		t.Fatalf("update without an answer: exit %d, now %s\n%s", code, version(), out)
	}
	broken.Store(true)
	if out, errOut, code := call("", nil, "update", "--yes"); code == 0 || !strings.Contains(errOut, "was not installed") || version() != "kn "+old {
		t.Fatalf("a wrong checksum was accepted: exit %d, now %s\n%s%s", code, version(), out, errOut)
	}
	broken.Store(false)
	out, errOut, code := call("", nil, "update", "--yes")
	if code != 0 || version() != "kn "+next || !strings.Contains(out, "kn "+next+": ") {
		t.Fatalf("update --yes: exit %d, now %s\n%s%s", code, version(), out, errOut)
	}
	if out, _, code := call("", nil, "update"); code != 0 || !strings.Contains(out, "kn "+next+" is the newest version") {
		t.Fatalf("second update: exit %d\n%s", code, out)
	}
	if out := prompt("new"); !strings.Contains(out, "91 seconds") || strings.Contains(out, "is available") {
		t.Fatalf("after the update: %q", out)
	}
	// Windows keeps the replaced program while it runs. The next sync deletes
	// it, but no file that the installer did not leave.
	mine := map[string]string{"kn.old.manual.bak": "my backup", "kn.old.0123456789ab.bak": "my other backup", "manual.bak": "mine too",
		"kn.old.aaaaaaaaaaaa.bak": "changed since", "kn.old.aaaaaaaaaaaa.bak.replaced": strings.Repeat("0", 64)}
	for f, text := range mine {
		if err := os.WriteFile(filepath.Join(filepath.Dir(kn), f), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	call("", nil, "sync", "--bg")
	left, err := os.ReadDir(filepath.Dir(kn))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range left {
		if _, ok := mine[f.Name()]; !ok && f.Name() != name && f.Name() != "licenses" {
			t.Errorf("left behind: %s", f.Name())
		}
		delete(mine, f.Name())
	}
	if len(mine) > 0 {
		t.Errorf("deleted files of the user: %v", mine)
	}
}
