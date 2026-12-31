package testutil

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// RunIsolated runs the tests of a package with an empty user profile and
// without an installed kn on PATH, so they can neither read nor change the
// setup of the person who runs them. Use it from TestMain.
func RunIsolated(m *testing.M) int {
	home, err := os.MkdirTemp("", "keepneuro-profile-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, "isolate user profile:", err)
		return 1
	}
	defer os.RemoveAll(home)
	// The Go caches depend on the profile. Keep them for tests that build kn.
	out, err := exec.Command("go", "env", "GOCACHE", "GOMODCACHE", "GOPATH").Output()
	if err != nil {
		fmt.Fprintln(os.Stderr, "read go env:", err)
		return 1
	}
	values := strings.Split(strings.ReplaceAll(string(out), "\r", ""), "\n")
	env := map[string]string{"GOCACHE": values[0], "GOMODCACHE": values[1], "GOPATH": values[2]}
	for _, k := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		env[k] = home
	}
	env["CODEX_HOME"], env["KEEPNEURO_STATE_DIR"] = "", ""
	var path []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		_, unix := os.Stat(filepath.Join(dir, "kn"))
		_, windows := os.Stat(filepath.Join(dir, "kn.exe"))
		if unix != nil && windows != nil {
			path = append(path, dir)
		}
	}
	env["PATH"] = strings.Join(path, string(os.PathListSeparator))
	for k, v := range env {
		if err := os.Setenv(k, v); err != nil {
			fmt.Fprintln(os.Stderr, "isolate user profile:", err)
			return 1
		}
	}
	return m.Run()
}
