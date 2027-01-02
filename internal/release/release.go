// Package release finds and installs newer releases of kn. It is the only
// package of kn that uses the network. A request carries no data about the
// user or the project.
package release

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/lazy"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/scripts"
)

// OffEnv turns every network use of kn off.
const OffEnv = "KEEPNEURO_NO_UPDATE_CHECK"

// Tests point these at a local server with -ldflags -X.
var (
	latestURL = "https://github.com/ilkerkarakaya/keepneuro/releases/latest"
	baseURL   = "" // folder with the files of one release
)

// Only stable versions are offered. The strict form also keeps any other text
// out of the note that an assistant reads.
var stableTag = lazy.Regexp(`^v\d{1,5}\.\d{1,5}\.\d{1,5}$`)

// Off tells why kn does not look for releases, or returns "".
func Off() string {
	if !schema.IsRelease() {
		return "this kn was built from source"
	}
	for _, name := range []string{OffEnv, "KEEPNEURO_OFF"} {
		if !slices.Contains([]string{"", "0", "false", "no", "off"}, strings.ToLower(strings.TrimSpace(os.Getenv(name)))) {
			return name + " is set"
		}
	}
	return ""
}

// Latest asks GitHub which release is the newest. The answer is the address
// that the "latest" page redirects to, so nothing is downloaded.
func Latest(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, latestURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "keepneuro")
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	to, err := resp.Location()
	if err != nil {
		return "", fmt.Errorf("unexpected answer from GitHub: %s", resp.Status)
	}
	tag := path.Base(to.Path)
	if !stableTag().MatchString(tag) {
		return "", errors.New("GitHub names no stable release")
	}
	return tag[1:], nil
}

// PackageManagerCommand returns the command that upgrades a program which a
// package manager installed, or "" for the official installer.
func PackageManagerCommand(exe string) string {
	p := strings.ToLower(filepath.ToSlash(exe))
	switch {
	case strings.Contains(p, "/cellar/keepneuro/"):
		return "brew upgrade keepneuro"
	case strings.Contains(p, "/scoop/apps/keepneuro/"), strings.HasSuffix(p, "/scoop/shims/kn.exe"):
		return "scoop update keepneuro"
	}
	return ""
}

// Program returns the program file that runs now.
func Program() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

// Install replaces the program at exe with the given release. It runs the
// official installer that is part of this kn. The installer checks the
// SHA-256 of the download and the version of the new program before it
// replaces anything, puts the old program back after an error, and lets the
// new program update the assistants and projects.
func Install(ctx context.Context, version, exe, dir string, out io.Writer) error {
	name := "kn"
	if runtime.GOOS == "windows" {
		name = "kn.exe"
	}
	if filepath.Base(exe) != name {
		return fmt.Errorf("this program is called %s and not %s, so the installer would not replace it", filepath.Base(exe), name)
	}
	tmp, err := os.MkdirTemp("", "keepneuro-update-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		script := filepath.Join(tmp, "install.ps1")
		if err := os.WriteFile(script, scripts.InstallPS1, 0o600); err != nil {
			return err
		}
		shell := filepath.Join(cmp.Or(os.Getenv("SystemRoot"), `C:\Windows`), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
		cmd = exec.CommandContext(ctx, shell, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", script, "-NoPath")
	} else {
		script := filepath.Join(tmp, "install.sh")
		if err := os.WriteFile(script, scripts.InstallSh, 0o600); err != nil {
			return err
		}
		cmd = exec.CommandContext(ctx, "sh", script)
	}
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, out, out
	cmd.Env = append(cleanEnv(os.Environ()), "KEEPNEURO_VERSION=v"+version, "INSTALL_DIR="+filepath.Dir(exe), OffEnv+"=1")
	if baseURL != "" {
		cmd.Env = append(cmd.Env, "KEEPNEURO_BASE_URL="+baseURL)
	}
	return cmd.Run()
}

// cleanEnv drops settings that would change what the installer does, and
// tokens, because a public download needs none. PSModulePath of PowerShell 7
// would keep Windows PowerShell from finding its own commands.
func cleanEnv(env []string) []string {
	drop := []string{"KEEPNEURO_VERSION", "KEEPNEURO_REPO", "KEEPNEURO_SHA256", "KEEPNEURO_BASE_URL", "KEEPNEURO_TOKEN",
		"KEEPNEURO_ADD_TO_PATH", "INSTALL_DIR", "GH_TOKEN", "GITHUB_TOKEN", "PSMODULEPATH"}
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return slices.Contains(drop, strings.ToUpper(k))
	})
}

// RemoveLeftovers deletes old programs that Windows kept, because they were
// still running while they were replaced. The installer writes a receipt with
// the checksum of such a file when the installation is complete. Without a
// receipt that fits, a file belongs to someone else or may still be needed.
func RemoveLeftovers(exe string) {
	receipts, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), "kn.old.*.bak.replaced"))
	for _, r := range receipts {
		want, err := os.ReadFile(r)
		if err != nil {
			continue
		}
		old := strings.TrimSuffix(r, ".replaced")
		raw, err := os.ReadFile(old)
		if err == nil {
			if sum := sha256.Sum256(raw); !strings.EqualFold(strings.TrimSpace(string(want)), hex.EncodeToString(sum[:])) {
				continue
			}
			err = os.Remove(old)
		} else if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		if err == nil {
			_ = os.Remove(r)
		}
	}
}
