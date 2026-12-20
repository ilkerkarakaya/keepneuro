package security

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
)

// SafeJoin resolves rel underneath root and guarantees that the resulting path
// cannot escape root via traversal, absolute/UNC/drive paths, symlinks, or junctions.
// It supports both existing targets and not-yet-created destination paths inside root.
func SafeJoin(root, rel string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", errors.New("root path must not be empty")
	}
	if strings.ContainsRune(root, 0) || strings.ContainsRune(rel, 0) {
		return "", errors.New("path contains null byte")
	}
	if isRejectedRelPath(rel) {
		return "", fmt.Errorf("relative path rejected: %q", rel)
	}

	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve root: %w", err)
	}

	// Use filepath.ToSlash (only converts '\' on Windows) so literal POSIX backslashes
	// in filenames are preserved rather than silently collapsed into subdirectories.
	normRel := filepath.FromSlash(filepath.ToSlash(rel))
	joined := filepath.Join(rootAbs, normRel)
	if !isWithin(rootAbs, joined) {
		return "", fmt.Errorf("path %q escapes root %q", rel, root)
	}

	resolvedRoot, err := evalPathWithMissing(rootAbs)
	if err != nil {
		return "", fmt.Errorf("resolve root links: %w", err)
	}
	resolvedTarget, err := evalPathWithMissing(joined)
	if err != nil {
		return "", fmt.Errorf("resolve target links: %w", err)
	}

	if !isWithin(resolvedRoot, resolvedTarget) {
		return "", fmt.Errorf("resolved path %q escapes root %q", rel, root)
	}
	return resolvedTarget, nil
}

func isRejectedRelPath(rel string) bool {
	if filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" {
		return true
	}
	if strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, `\`) {
		return true
	}
	// Reject Windows drive-letter prefixes (e.g. C:\foo and drive-relative C:foo) on all OSes.
	if len(rel) >= 2 && isASCIIAlpha(rel[0]) && rel[1] == ':' {
		return true
	}
	// Reject backslash-delimited parent traversal (e.g. `brain\..\..\outside.txt`) on all OSes
	// while still permitting harmless literal POSIX backslashes that do not traverse upward.
	if strings.ContainsRune(rel, '\\') {
		cleaned := path.Clean(strings.ReplaceAll(rel, `\`, "/"))
		if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			return true
		}
	}
	return false
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

var (
	evalSymlinksFn = evalSymlinksPlatform
	lstatFn        = os.Lstat
)

// EvalLinks resolves symlinks and Windows NTFS directory junctions for an existing path.
func EvalLinks(p string) (string, error) {
	return evalSymlinksFn(p)
}

// evalPathWithMissing resolves symlinks and Windows junctions for the longest
// existing ancestor of p, then re-attaches any non-existent trailing segments.
// Dangling symlinks or unresolved reparse points fail closed.
func evalPathWithMissing(p string) (string, error) {
	cur := filepath.Clean(p)
	var tail []string

	for {
		resolved, err := evalSymlinksFn(cur)
		if err == nil {
			out := resolved
			for i := len(tail) - 1; i >= 0; i-- {
				out = filepath.Join(out, tail[i])
			}
			return out, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		// If Lstat succeeds, cur itself exists (e.g. dangling symlink/junction OR concurrently created
		// real file/dir between evalSymlinksFn and lstatFn). Reject symlinks immediately and retry
		// evalSymlinksFn once for non-symlinks so concurrent real directory creation succeeds cleanly
		// while dangling NTFS junctions still fail closed.
		if lfi, lerr := lstatFn(cur); lerr == nil {
			if lfi.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("unresolved link at %q: %w", cur, err)
			}
			if resolved, rerr := evalSymlinksFn(cur); rerr == nil {
				out := resolved
				for i := len(tail) - 1; i >= 0; i-- {
					out = filepath.Join(out, tail[i])
				}
				return out, nil
			}
			return "", fmt.Errorf("unresolved link at %q: %w", cur, err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isWithin(root, target string) bool {
	if !equalPathPrefix(filepath.VolumeName(root), filepath.VolumeName(target)) {
		return false
	}
	r, t := root, target
	if runtime.GOOS == "windows" {
		r = foldWindowsPath(r)
		t = foldWindowsPath(t)
	}
	rel, err := filepath.Rel(r, t)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func equalPathPrefix(a, b string) bool {
	if runtime.GOOS == "windows" {
		return foldWindowsPath(a) == foldWindowsPath(b)
	}
	return a == b
}

// foldWindowsPath mirrors workspace.SameCanonicalRoot on Windows, keeping
// Turkish U+0130 ('İ' -> "i\u0307") distinct from ASCII 'I'/'i'.
func foldWindowsPath(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\u0130' {
			b.WriteString("i\u0307")
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}
