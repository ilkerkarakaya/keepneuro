package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

var (
	semverRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)
	sha256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)
	repoRe   = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
)

func main() {
	var (
		version     = flag.String("version", "", "SemVer version without leading v (e.g. 2.6.0)")
		repo        = flag.String("repo", "ilkerkarakaya/keepneuro", "GitHub owner/repo slug")
		sumsPath    = flag.String("sums", "", "path to SHA256SUMS.txt")
		homebrewOut = flag.String("homebrew-out", "", "output path for Homebrew formula (keepneuro.rb)")
		scoopOut    = flag.String("scoop-out", "", "output path for Scoop manifest (keepneuro.json)")
	)
	flag.Parse()

	if err := run(*version, *repo, *sumsPath, *homebrewOut, *scoopOut); err != nil {
		fmt.Fprintf(os.Stderr, "gen-manifests: %v\n", err)
		os.Exit(1)
	}
}

func run(version, repo, sumsPath, homebrewOut, scoopOut string) error {
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
	if !semverRe.MatchString(version) {
		return fmt.Errorf("invalid SemVer version %q", version)
	}
	repo = strings.TrimSpace(repo)
	if !repoRe.MatchString(repo) {
		return fmt.Errorf("invalid GitHub repo slug %q", repo)
	}
	if strings.TrimSpace(sumsPath) == "" {
		return errors.New("-sums is required")
	}
	if strings.TrimSpace(homebrewOut) == "" && strings.TrimSpace(scoopOut) == "" {
		return errors.New("at least one of -homebrew-out or -scoop-out is required")
	}
	if err := checkDistinctPaths(sumsPath, homebrewOut, scoopOut); err != nil {
		return err
	}

	sums, err := parseSHA256Sums(sumsPath)
	if err != nil {
		return err
	}

	required := []string{
		fmt.Sprintf("kn_%s_darwin_arm64.tar.gz", version),
		fmt.Sprintf("kn_%s_darwin_amd64.tar.gz", version),
		fmt.Sprintf("kn_%s_linux_arm64.tar.gz", version),
		fmt.Sprintf("kn_%s_linux_amd64.tar.gz", version),
		fmt.Sprintf("kn_%s_windows_amd64.zip", version),
		fmt.Sprintf("kn_%s_windows_arm64.zip", version),
	}
	for _, name := range required {
		if _, ok := sums[name]; !ok {
			return fmt.Errorf("missing required archive checksum in %s: %s", sumsPath, name)
		}
	}

	if strings.TrimSpace(homebrewOut) != "" {
		rb := renderHomebrewFormula(version, repo, sums)
		if err := writeNormalizedFile(homebrewOut, []byte(rb)); err != nil {
			return err
		}
	}
	if strings.TrimSpace(scoopOut) != "" {
		sc, err := renderScoopManifest(version, repo, sums)
		if err != nil {
			return err
		}
		if err := writeNormalizedFile(scoopOut, sc); err != nil {
			return err
		}
	}
	return nil
}

func parseSHA256Sums(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	out := map[string]string{}
	sc := bufio.NewScanner(f)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("%s:%d: malformed checksum line (expected 2 fields, got %d)", path, lineNo, len(fields))
		}
		digest := strings.ToLower(fields[0])
		if !sha256Re.MatchString(digest) {
			return nil, fmt.Errorf("%s:%d: invalid sha256 digest %q", path, lineNo, fields[0])
		}
		name := strings.TrimPrefix(fields[1], "*")
		name = strings.TrimPrefix(name, "./")
		if name == "" || strings.ContainsAny(name, `/\`) {
			return nil, fmt.Errorf("%s:%d: invalid filename %q", path, lineNo, fields[1])
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("%s:%d: duplicate checksum entry for %q", path, lineNo, name)
		}
		out[name] = digest
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func renderHomebrewFormula(version, repo string, sums map[string]string) string {
	baseURL := fmt.Sprintf("https://github.com/%s/releases/download/v%s", repo, version)
	darwinArm := fmt.Sprintf("kn_%s_darwin_arm64.tar.gz", version)
	darwinAmd := fmt.Sprintf("kn_%s_darwin_amd64.tar.gz", version)
	linuxArm := fmt.Sprintf("kn_%s_linux_arm64.tar.gz", version)
	linuxAmd := fmt.Sprintf("kn_%s_linux_amd64.tar.gz", version)

	return fmt.Sprintf(`class Keepneuro < Formula
  desc "Local, SHA-256-verified project memory and consistency checker for AI coding agents"
  homepage "https://github.com/%s"
  version "%s"
  license "MIT"

  on_macos do
    on_arm do
      url "%s/%s"
      sha256 "%s"
    end

    on_intel do
      url "%s/%s"
      sha256 "%s"
    end
  end

  on_linux do
    on_arm do
      url "%s/%s"
      sha256 "%s"
    end

    on_intel do
      url "%s/%s"
      sha256 "%s"
    end
  end

  def install
    bin.install "kn"
    pkgshare.install "LICENSE", "THIRD_PARTY_NOTICES.txt", "licenses"
  end

  def caveats
    <<~EOS
      After an upgrade, update the hooks and skills of your assistants once:
        kn update
    EOS
  end

  test do
    assert_match "kn #{version}", shell_output("#{bin}/kn version")
  end
end
`,
		repo, version,
		baseURL, darwinArm, sums[darwinArm],
		baseURL, darwinAmd, sums[darwinAmd],
		baseURL, linuxArm, sums[linuxArm],
		baseURL, linuxAmd, sums[linuxAmd],
	)
}

type scoopArch struct {
	URL  string `json:"url"`
	Hash string `json:"hash"`
}

type scoopAutoupdateArch struct {
	URL string `json:"url"`
}

type scoopManifest struct {
	Version      string               `json:"version"`
	Description  string               `json:"description"`
	Homepage     string               `json:"homepage"`
	License      string               `json:"license"`
	Architecture map[string]scoopArch `json:"architecture"`
	Bin          string               `json:"bin"`
	PostInstall  string               `json:"post_install"`
	Checkver     string               `json:"checkver"`
	Autoupdate   map[string]any       `json:"autoupdate"`
}

func renderScoopManifest(version, repo string, sums map[string]string) ([]byte, error) {
	baseURL := fmt.Sprintf("https://github.com/%s/releases/download/v%s", repo, version)
	winAmd := fmt.Sprintf("kn_%s_windows_amd64.zip", version)
	winArm := fmt.Sprintf("kn_%s_windows_arm64.zip", version)

	m := scoopManifest{
		Version:     version,
		Description: "Local, SHA-256-verified project memory and consistency checker for AI coding agents",
		Homepage:    fmt.Sprintf("https://github.com/%s", repo),
		License:     "MIT",
		Architecture: map[string]scoopArch{
			"64bit": {
				URL:  fmt.Sprintf("%s/%s", baseURL, winAmd),
				Hash: sums[winAmd],
			},
			"arm64": {
				URL:  fmt.Sprintf("%s/%s", baseURL, winArm),
				Hash: sums[winArm],
			},
		},
		Bin: "kn.exe",
		// Updates hooks, skills and projects set up by an earlier version.
		PostInstall: `& "$dir\kn.exe" update`,
		Checkver:    "github",
		Autoupdate: map[string]any{
			"architecture": map[string]scoopAutoupdateArch{
				"64bit": {URL: fmt.Sprintf("https://github.com/%s/releases/download/v$version/kn_$version_windows_amd64.zip", repo)},
				"arm64": {URL: fmt.Sprintf("https://github.com/%s/releases/download/v$version/kn_$version_windows_arm64.zip", repo)},
			},
			"hash": map[string]string{
				"url": "$baseurl/SHA256SUMS.txt",
			},
		},
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func checkDistinctPaths(sumsPath, homebrewOut, scoopOut string) error {
	norm := func(p string) (string, error) {
		if strings.TrimSpace(p) == "" {
			return "", nil
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", err
		}
		clean := filepath.Clean(abs)
		if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
			return strings.ToLower(clean), nil
		}
		return clean, nil
	}
	sKey, err := norm(sumsPath)
	if err != nil {
		return err
	}
	hKey, err := norm(homebrewOut)
	if err != nil {
		return err
	}
	cKey, err := norm(scoopOut)
	if err != nil {
		return err
	}
	if hKey != "" && hKey == sKey {
		return errors.New("-homebrew-out must not collide with -sums")
	}
	if cKey != "" && cKey == sKey {
		return errors.New("-scoop-out must not collide with -sums")
	}
	if hKey != "" && cKey != "" && hKey == cKey {
		return errors.New("-homebrew-out and -scoop-out must not point to the same file")
	}
	return nil
}

func writeNormalizedFile(outPath string, data []byte) error {
	clean := filepath.Clean(outPath)
	if fi, err := os.Lstat(clean); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return fmt.Errorf("refusing non-regular or symlink output path %q", clean)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dir := filepath.Dir(clean)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".gen-manifests-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil && runtime.GOOS != "windows" {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, clean); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
