package scripts_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/release"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func buildKnBinary(t *testing.T, repoRoot, version, outPath string) {
	t.Helper()
	ldflags := fmt.Sprintf("-s -w -X github.com/ilkerkarakaya/keepneuro/internal/schema.versionStamp=keepneuro-release=%s;", version)
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags="+ldflags, "-o", outPath, "./cmd/kn")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build kn %s: %v\n%s", version, err, string(out))
	}
}

func makeArchiveBytes(t *testing.T, binPath, binName, noticeText string, isZip bool) []byte {
	t.Helper()
	binBytes, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read bin: %v", err)
	}
	files := map[string][]byte{
		binName:                   binBytes,
		"LICENSE":                 []byte("MIT License\n"),
		"THIRD_PARTY_NOTICES.txt": []byte(noticeText),
	}
	var buf bytes.Buffer
	if isZip {
		zw := zip.NewWriter(&buf)
		for name, data := range files {
			w, err := zw.Create(name)
			if err != nil {
				t.Fatalf("zip create %s: %v", name, err)
			}
			if _, err := w.Write(data); err != nil {
				t.Fatalf("zip write %s: %v", name, err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("zip close: %v", err)
		}
		return buf.Bytes()
	}
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for name, data := range files {
		mode := int64(0o644)
		if name == binName {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(data))}); err != nil {
			t.Fatalf("tar header %s: %v", name, err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatalf("tar write %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// installerHome replaces the user profile, because the installer refreshes
// existing assistant setups.
var installerHome string

func isolatedEnv() []string {
	// With an empty profile, PowerShell would write this cache to the current folder.
	cache := filepath.Join(installerHome, "ModuleAnalysisCache")
	// A kn that this computer already has on PATH would be used for the hooks.
	dirs := slices.DeleteFunc(filepath.SplitList(os.Getenv("PATH")), func(dir string) bool {
		for _, name := range []string{"kn", "kn.exe"} {
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
				return true
			}
		}
		return false
	})
	return append(os.Environ(), "PATH="+strings.Join(dirs, string(os.PathListSeparator)), "HOME="+installerHome, "USERPROFILE="+installerHome, "LOCALAPPDATA="+installerHome,
		"XDG_STATE_HOME="+installerHome, "CODEX_HOME=", "KEEPNEURO_STATE_DIR=", "PSModuleAnalysisCachePath="+cache, release.OffEnv+"=1")
}

func runInstaller(t *testing.T, repoRoot, baseURL, version, installDir, expectedSHA string) (string, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		script := filepath.Join(repoRoot, "scripts", "install.ps1")
		args := []string{
			"-NoProfile", "-ExecutionPolicy", "Bypass", "-File", script,
			"-Version", version,
			"-InstallDir", installDir,
			"-BaseUrl", baseURL,
			"-NoPath",
		}
		if expectedSHA != "" {
			args = append(args, "-ExpectedSha256", expectedSHA)
		}
		cmd := exec.Command("powershell", args...)
		cmd.Env = isolatedEnv()
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	script := filepath.Join(repoRoot, "scripts", "install.sh")
	cmd := exec.Command("sh", script)
	env := append(isolatedEnv(),
		"KEEPNEURO_VERSION="+version,
		"INSTALL_DIR="+installDir,
		"KEEPNEURO_BASE_URL="+baseURL,
	)
	if expectedSHA != "" {
		env = append(env, "KEEPNEURO_SHA256="+expectedSHA)
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestInstallerEndToEndLifecycleAndFailureGuards(t *testing.T) {
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	isWin := runtime.GOOS == "windows"
	binName := "kn"
	ext := "tar.gz"
	if isWin {
		binName = "kn.exe"
		ext = "zip"
	}

	buildDir, home := testutil.TempDir(t), testutil.TempDir(t)
	installerHome = home
	binOld := filepath.Join(buildDir, "old-"+binName)
	binNew := filepath.Join(buildDir, "new-"+binName)
	buildKnBinary(t, repoRoot, "2.4.9", binOld)
	buildKnBinary(t, repoRoot, "2.5.0", binNew)

	noticeOld := "KeepNeuro Third-Party Notices v2.4.9\n"
	noticeNew := "KeepNeuro Third-Party Notices v2.5.0\n"
	archOld := makeArchiveBytes(t, binOld, binName, noticeOld, isWin)
	archNew := makeArchiveBytes(t, binNew, binName, noticeNew, isWin)
	// Wrong-version binary packed inside a 2.5.0 archive!
	archWrongVer := makeArchiveBytes(t, binOld, binName, noticeNew, isWin)

	nameOld := fmt.Sprintf("kn_2.4.9_%s_%s.%s", runtime.GOOS, runtime.GOARCH, ext)
	nameNew := fmt.Sprintf("kn_2.5.0_%s_%s.%s", runtime.GOOS, runtime.GOARCH, ext)

	var mu sync.RWMutex
	var servedFiles map[string][]byte
	setServed := func(m map[string][]byte) {
		mu.Lock()
		servedFiles = m
		mu.Unlock()
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/")
		mu.RLock()
		data, ok := servedFiles[key]
		mu.RUnlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	defer srv.Close()

	// Install dir with spaces to verify safe quoting across OSes.
	installDir := filepath.Join(testutil.TempDir(t), "keepneuro bin dir")
	dstBin := filepath.Join(installDir, binName)

	// 1. Clean install v2.4.9
	setServed(map[string][]byte{
		nameOld:          archOld,
		"SHA256SUMS.txt": []byte(fmt.Sprintf("%s  %s\n", shaHex(archOld), nameOld)),
	})
	if out, err := runInstaller(t, repoRoot, srv.URL, "v2.4.9", installDir, shaHex(archOld)); err != nil {
		t.Fatalf("clean install v2.4.9 failed: %v\n%s", err, out)
	}
	verOut, err := exec.Command(dstBin, "version").CombinedOutput()
	if err != nil || strings.TrimSpace(string(verOut)) != "kn 2.4.9" {
		t.Fatalf("expected installed kn 2.4.9, got %q (err=%v)", string(verOut), err)
	}

	// 2. Reject bad checksum in SHA256SUMS.txt & preserve existing v2.4.9 binary
	setServed(map[string][]byte{
		nameNew:          archNew,
		"SHA256SUMS.txt": []byte(fmt.Sprintf("%s  %s\n", strings.Repeat("0", 64), nameNew)),
	})
	if _, err := runInstaller(t, repoRoot, srv.URL, "v2.5.0", installDir, ""); err == nil {
		t.Fatal("expected bad release checksum to fail")
	}
	if out, _ := exec.Command(dstBin, "version").CombinedOutput(); strings.TrimSpace(string(out)) != "kn 2.4.9" {
		t.Fatalf("failed checksum check must preserve v2.4.9, got %q", string(out))
	}

	// 3. Reject duplicate checksum entries and extra trailing fields in SHA256SUMS.txt
	setServed(map[string][]byte{
		nameNew:          archNew,
		"SHA256SUMS.txt": []byte(fmt.Sprintf("%s  %s\n%s  %s\n", shaHex(archNew), nameNew, shaHex(archNew), nameNew)),
	})
	if _, err := runInstaller(t, repoRoot, srv.URL, "v2.5.0", installDir, ""); err == nil {
		t.Fatal("expected duplicate checksum entry to fail")
	}
	setServed(map[string][]byte{
		nameNew:          archNew,
		"SHA256SUMS.txt": []byte(fmt.Sprintf("%s  %s  extra-field\n", shaHex(archNew), nameNew)),
	})
	if _, err := runInstaller(t, repoRoot, srv.URL, "v2.5.0", installDir, ""); err == nil {
		t.Fatal("expected malformed extra-field checksum entry to fail")
	}

	// 4. Reject mismatched independent ExpectedSha256 pin
	setServed(map[string][]byte{
		nameNew:          archNew,
		"SHA256SUMS.txt": []byte(fmt.Sprintf("%s  %s\n", shaHex(archNew), nameNew)),
	})
	if _, err := runInstaller(t, repoRoot, srv.URL, "v2.5.0", installDir, strings.Repeat("a", 64)); err == nil {
		t.Fatal("expected independent SHA pin mismatch to fail")
	}

	// 5. Reject wrong-version binary inside valid-checksum archive & preserve v2.4.9
	setServed(map[string][]byte{
		nameNew:          archWrongVer,
		"SHA256SUMS.txt": []byte(fmt.Sprintf("%s  %s\n", shaHex(archWrongVer), nameNew)),
	})
	if _, err := runInstaller(t, repoRoot, srv.URL, "v2.5.0", installDir, ""); err == nil {
		t.Fatal("expected wrong-version binary (2.4.9 inside 2.5.0 archive) to fail")
	}
	if out, _ := exec.Command(dstBin, "version").CombinedOutput(); strings.TrimSpace(string(out)) != "kn 2.4.9" {
		t.Fatalf("failed version check must preserve v2.4.9, got %q", string(out))
	}

	// Hooks that start a deleted copy of the old version.
	stale := filepath.Join(home, "stale", binName)
	if err := os.MkdirAll(filepath.Dir(stale), 0o755); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(binOld); err != nil || os.WriteFile(stale, raw, 0o755) != nil {
		t.Fatalf("copy old program: %v", err)
	}
	hookCmd := exec.Command(stale, "install", "--hooks-only", "--platform", "claude", "--binary", stale)
	hookCmd.Env = isolatedEnv()
	if out, err := hookCmd.CombinedOutput(); err != nil {
		t.Fatalf("register old hooks: %v\n%s", err, out)
	}
	if err := os.Remove(stale); err != nil {
		t.Fatal(err)
	}

	// 6. Clean upgrade v2.4.9 -> v2.5.0 + verify notices updated to exact v2.5.0 content + idempotent re-install
	setServed(map[string][]byte{
		nameNew:          archNew,
		"SHA256SUMS.txt": []byte(fmt.Sprintf("%s  %s\n", shaHex(archNew), nameNew)),
	})
	if out, err := runInstaller(t, repoRoot, srv.URL, "v2.5.0", installDir, shaHex(archNew)); err != nil {
		t.Fatalf("upgrade to v2.5.0 failed: %v\n%s", err, out)
	}
	if out, err := exec.Command(dstBin, "version").CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "kn 2.5.0" {
		t.Fatalf("expected upgraded kn 2.5.0, got %q (err=%v)", string(out), err)
	}
	if raw, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json")); err != nil ||
		bytes.Contains(raw, []byte("stale")) || !bytes.Contains(raw, []byte("keepneuro bin dir")) {
		t.Fatalf("the installer left old hooks behind (err=%v):\n%s", err, raw)
	}
	noticePath := filepath.Join(installDir, "..", "share", "keepneuro", "THIRD_PARTY_NOTICES.txt")
	if isWin {
		noticePath = filepath.Join(installDir, "licenses", "THIRD_PARTY_NOTICES.txt")
	}
	gotNotice, err := os.ReadFile(noticePath)
	if err != nil {
		t.Fatalf("expected installed THIRD_PARTY_NOTICES.txt at %s: %v", noticePath, err)
	}
	if string(gotNotice) != noticeNew {
		t.Fatalf("expected upgraded notice content %q, got %q", noticeNew, string(gotNotice))
	}
	// Re-install same version idempotently.
	if out, err := runInstaller(t, repoRoot, srv.URL, "v2.5.0", installDir, shaHex(archNew)); err != nil {
		t.Fatalf("idempotent re-install v2.5.0 failed: %v\n%s", err, out)
	}

	// 7. Failure-injection: if notice swap fails after binary swap, installer MUST roll back binary cleanly!
	// Replace installed notice file with a non-empty directory so moving THIRD_PARTY_NOTICES.txt fails.
	if err := os.Remove(noticePath); err != nil {
		t.Fatalf("remove noticePath for failure injection: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(noticePath, "blocker"), 0o755); err != nil {
		t.Fatalf("mkdir noticePath blocker: %v", err)
	}
	setServed(map[string][]byte{
		nameOld:          archOld,
		"SHA256SUMS.txt": []byte(fmt.Sprintf("%s  %s\n", shaHex(archOld), nameOld)),
	})
	if _, err := runInstaller(t, repoRoot, srv.URL, "v2.4.9", installDir, shaHex(archOld)); err == nil {
		t.Fatal("expected notice installation failure when THIRD_PARTY_NOTICES.txt destination is a non-empty directory")
	}
	if out, err := exec.Command(dstBin, "version").CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "kn 2.5.0" {
		t.Fatalf("expected binary rolled back to kn 2.5.0 after notice install failure, got %q (err=%v)", string(out), err)
	}

	// 8. Fresh-install failure-injection: when NO prior binary or LICENSE existed and THIRD_PARTY_NOTICES.txt
	// fails to install, rollback MUST leave NEITHER binary NOR newly created LICENSE behind!
	freshDir := filepath.Join(testutil.TempDir(t), "fresh-bin")
	freshNoticeDir := filepath.Join(freshDir, "..", "share", "keepneuro")
	if isWin {
		freshNoticeDir = filepath.Join(freshDir, "licenses")
	}
	if err := os.MkdirAll(filepath.Join(freshNoticeDir, "THIRD_PARTY_NOTICES.txt", "blocker"), 0o755); err != nil {
		t.Fatalf("mkdir fresh notice blocker: %v", err)
	}
	if _, err := runInstaller(t, repoRoot, srv.URL, "v2.4.9", freshDir, shaHex(archOld)); err == nil {
		t.Fatal("expected fresh install notice failure when THIRD_PARTY_NOTICES.txt is a directory")
	}
	freshBin := filepath.Join(freshDir, binName)
	if _, err := os.Stat(freshBin); !os.IsNotExist(err) {
		t.Fatalf("fresh install rollback left binary behind at %s (err=%v)", freshBin, err)
	}
	freshLic := filepath.Join(freshNoticeDir, "LICENSE")
	if _, err := os.Stat(freshLic); !os.IsNotExist(err) {
		t.Fatalf("fresh install rollback left newly written LICENSE behind at %s (err=%v)", freshLic, err)
	}

	// 9. Existing directory at destination binary path MUST fail cleanly without nesting binary inside it!
	dirDst := filepath.Join(testutil.TempDir(t), "dir-bin")
	if err := os.MkdirAll(filepath.Join(dirDst, binName), 0o755); err != nil {
		t.Fatalf("mkdir dirDst binary collision: %v", err)
	}
	outDirFail, err := runInstaller(t, repoRoot, srv.URL, "v2.4.9", dirDst, shaHex(archOld))
	if err == nil {
		t.Fatal("expected install to fail when destination binary path is an existing directory")
	}
	if strings.Contains(outDirFail, "cannot be retrieved because it has not been set") {
		t.Fatalf("PowerShell StrictMode finally masked original directory-collision error: %s", outDirFail)
	}
	if _, err := os.Stat(filepath.Join(dirDst, binName, binName)); !os.IsNotExist(err) {
		t.Fatalf("installer moved binary inside existing %s directory!", binName)
	}
	// Verify ZERO leftover staged temporary executables remain in dirDst after early directory-collision abort!
	dirEntries, err := os.ReadDir(dirDst)
	if err != nil {
		t.Fatalf("ReadDir(dirDst): %v", err)
	}
	if len(dirEntries) != 1 || dirEntries[0].Name() != binName {
		names := make([]string, 0, len(dirEntries))
		for _, e := range dirEntries {
			names = append(names, e.Name())
		}
		t.Fatalf("expected only original %s dir in %s after failed install, found leftovers: %v", binName, dirDst, names)
	}
}

func TestInstallMDContractAndCleanUnicode(t *testing.T) {
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot, "install.md"))
	if err != nil {
		t.Fatalf("read install.md: %v", err)
	}
	text := string(raw)
	// Reject hidden/BiDi/invisible Unicode control runes (Rules File Backdoor defense).
	for idx, r := range text {
		if (r >= 0x200B && r <= 0x200F) || (r >= 0x202A && r <= 0x202E) || (r >= 0x2060 && r <= 0x206F) || r == 0xFEFF {
			t.Fatalf("install.md contains forbidden invisible/BiDi rune U+%04X at byte %d", r, idx)
		}
	}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if len(lines) > 150 {
		t.Fatalf("install.md should stay concise (<= 150 lines), got %d lines", len(lines))
	}
	wantTag := "v" + schema.AppVersion
	for _, needle := range []string{
		`PINNED_VERSION="` + wantTag + `"`,
		"https://raw.githubusercontent.com/ilkerkarakaya/keepneuro/" + wantTag + "/scripts/install.sh",
		"https://raw.githubusercontent.com/ilkerkarakaya/keepneuro/" + wantTag + "/scripts/install.ps1",
		"kn " + schema.AppVersion,
		"SHA256SUMS.txt",
		"gh attestation verify",
		"kn status",
		"kn doctor",
		"kn recall",
		"Zero Pre-Trust Execution",
	} {
		if !strings.Contains(text, needle) {
			t.Fatalf("install.md missing required contract clause %q", needle)
		}
	}
}
