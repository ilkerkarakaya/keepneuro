package main

import (
	"bytes"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
)

type goModule struct {
	Path    string    `json:"Path"`
	Version string    `json:"Version"`
	Dir     string    `json:"Dir"`
	Main    bool      `json:"Main"`
	Replace *goModule `json:"Replace"`
}

type noticeBundle struct {
	Module  string
	Version string
	Slug    string
	Files   []noticeFile
}

type noticeFile struct {
	Name    string
	Content []byte
}

func main() {
	binPath := flag.String("binary", "", "path to compiled Go binary to inspect via debug/buildinfo")
	outPath := flag.String("out", "THIRD_PARTY_NOTICES.txt", "output consolidated notices file path")
	licDir := flag.String("licenses-dir", "", "optional directory to copy individual license/notice files into")
	modDir := flag.String("mod-dir", ".", "Go module root directory for resolving module cache paths")
	flag.Parse()

	if strings.TrimSpace(*binPath) == "" {
		fmt.Fprintln(os.Stderr, "gen-notices: -binary is required")
		os.Exit(2)
	}
	bundles, err := collectNotices(*binPath, *modDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gen-notices: %v\n", err)
		os.Exit(1)
	}
	rendered := renderNotices(bundles)
	if err := os.MkdirAll(filepath.Dir(*outPath), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "gen-notices: mkdir %s: %v\n", filepath.Dir(*outPath), err)
		os.Exit(1)
	}
	if err := os.WriteFile(*outPath, rendered, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "gen-notices: write %s: %v\n", *outPath, err)
		os.Exit(1)
	}
	if strings.TrimSpace(*licDir) != "" {
		if err := writeLicensesDir(*licDir, bundles); err != nil {
			fmt.Fprintf(os.Stderr, "gen-notices: write licenses dir: %v\n", err)
			os.Exit(1)
		}
	}
}

func collectNotices(binaryPath, modDir string) ([]noticeBundle, error) {
	bi, err := buildinfo.ReadFile(binaryPath)
	if err != nil {
		return nil, fmt.Errorf("read buildinfo from %q: %w", binaryPath, err)
	}
	modDirs, err := resolveModuleDirs(modDir)
	if err != nil {
		return nil, err
	}

	var bundles []noticeBundle

	// Always include the Go standard library / runtime license.
	goroot := strings.TrimSpace(runtime.GOROOT())
	if goroot != "" {
		goFiles, err := findLicenseFiles(goroot)
		if err != nil {
			return nil, fmt.Errorf("scan Go runtime license in %q: %w", goroot, err)
		}
		if len(goFiles) == 0 {
			return nil, fmt.Errorf("no LICENSE file found in GOROOT %q", goroot)
		}
		goVer := strings.TrimSpace(bi.GoVersion)
		if goVer == "" {
			goVer = runtime.Version()
		}
		bundles = append(bundles, noticeBundle{
			Module:  "go-runtime",
			Version: goVer,
			Slug:    "go-runtime",
			Files:   goFiles,
		})
	}

	seen := map[string]bool{}
	var deps []*debug.Module
	for _, d := range bi.Deps {
		if d == nil {
			continue
		}
		eff := d
		if d.Replace != nil {
			eff = d.Replace
		}
		key := eff.Path + "@" + eff.Version
		if seen[key] {
			continue
		}
		seen[key] = true
		deps = append(deps, eff)
	}
	sort.Slice(deps, func(i, j int) bool {
		if deps[i].Path != deps[j].Path {
			return deps[i].Path < deps[j].Path
		}
		return deps[i].Version < deps[j].Version
	})

	for _, dep := range deps {
		modPath := strings.TrimSpace(dep.Path)
		modVer := strings.TrimSpace(dep.Version)
		if modPath == "" || modVer == "" {
			return nil, fmt.Errorf("unresolved dependency in buildinfo: path=%q version=%q", dep.Path, dep.Version)
		}
		dir := modDirs[modPath+"@"+modVer]
		if dir == "" {
			return nil, fmt.Errorf("cannot locate exact local module directory for %s@%s (run 'go mod download')", modPath, modVer)
		}
		files, err := findLicenseFiles(dir)
		if err != nil {
			return nil, fmt.Errorf("scan license files for %s@%s: %w", modPath, modVer, err)
		}
		if len(files) == 0 {
			return nil, fmt.Errorf("missing required LICENSE/NOTICE files for linked dependency %s@%s in %q", modPath, modVer, dir)
		}
		bundles = append(bundles, noticeBundle{
			Module:  modPath,
			Version: modVer,
			Slug:    safeSlug(modPath),
			Files:   files,
		})
	}
	return bundles, nil
}

func resolveModuleDirs(modDir string) (map[string]string, error) {
	cmd := exec.Command("go", "list", "-m", "-json", "all")
	cmd.Dir = modDir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list -m -json all: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	dirs := map[string]string{}
	for {
		var m goModule
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("decode go list output: %w", err)
		}
		eff := m
		if m.Replace != nil {
			eff = *m.Replace
		}
		if strings.TrimSpace(eff.Dir) == "" {
			continue
		}
		dirs[eff.Path] = eff.Dir
		if eff.Version != "" {
			dirs[eff.Path+"@"+eff.Version] = eff.Dir
		}
	}
	return dirs, nil
}

func findLicenseFiles(dir string) ([]noticeFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if isNoticeFileName(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	var files []noticeFile
	for _, name := range names {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		// Normalize CRLF -> LF for deterministic cross-OS output.
		norm := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
		files = append(files, noticeFile{Name: name, Content: norm})
	}
	return files, nil
}

func isNoticeFileName(name string) bool {
	up := strings.ToUpper(strings.TrimSpace(name))
	for _, prefix := range []string{"LICENSE", "LICENCE", "NOTICE", "COPYING", "PATENTS"} {
		if up == prefix || strings.HasPrefix(up, prefix+".") || strings.HasPrefix(up, prefix+"-") || strings.HasPrefix(up, prefix+"_") {
			return true
		}
	}
	return false
}

func safeSlug(modPath string) string {
	var b strings.Builder
	for _, r := range modPath {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func renderNotices(bundles []noticeBundle) []byte {
	var b strings.Builder
	b.WriteString("KeepNeuro Third-Party Open-Source Software Notices\n")
	b.WriteString("==================================================\n\n")
	b.WriteString("This static KeepNeuro binary links the Go runtime and the third-party Go modules\n")
	b.WriteString("listed below. Required copyright, license, and notice texts are reproduced with\n")
	b.WriteString("normalized LF line endings. Each release archive ships notices generated for its\n")
	b.WriteString("exact target binary's linked buildinfo.\n\n")

	b.WriteString("Included components:\n")
	for _, bun := range bundles {
		fileNames := make([]string, len(bun.Files))
		for i, f := range bun.Files {
			fileNames[i] = f.Name
		}
		fmt.Fprintf(&b, "- %s (%s): %s\n", bun.Module, bun.Version, strings.Join(fileNames, ", "))
	}
	b.WriteString("\n")

	for _, bun := range bundles {
		fmt.Fprintf(&b, "================================================================================\n")
		fmt.Fprintf(&b, "COMPONENT: %s (%s)\n", bun.Module, bun.Version)
		fmt.Fprintf(&b, "================================================================================\n\n")
		for _, f := range bun.Files {
			fmt.Fprintf(&b, "--- %s ---\n\n", f.Name)
			b.Write(bytes.TrimRight(f.Content, "\n"))
			b.WriteString("\n\n")
		}
	}
	return []byte(b.String())
}

func writeLicensesDir(rootDir string, bundles []noticeBundle) error {
	cleanDir := filepath.Clean(strings.TrimSpace(rootDir))
	if cleanDir == "" || cleanDir == "." || cleanDir == string(filepath.Separator) {
		return fmt.Errorf("refusing invalid licenses directory %q", rootDir)
	}
	if lfi, err := os.Lstat(cleanDir); err == nil {
		if lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir() {
			return fmt.Errorf("licenses output path %q must be an empty or non-existent directory", rootDir)
		}
		entries, rerr := os.ReadDir(cleanDir)
		if rerr != nil {
			return fmt.Errorf("inspect licenses directory %q: %w", rootDir, rerr)
		}
		if len(entries) > 0 {
			return fmt.Errorf("refusing to overwrite non-empty licenses directory %q", rootDir)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(cleanDir, 0o755); err != nil {
		return err
	}
	for _, bun := range bundles {
		sub := filepath.Join(cleanDir, bun.Slug)
		if err := os.MkdirAll(sub, 0o755); err != nil {
			return err
		}
		for _, f := range bun.Files {
			if err := os.WriteFile(filepath.Join(sub, f.Name), f.Content, 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}
