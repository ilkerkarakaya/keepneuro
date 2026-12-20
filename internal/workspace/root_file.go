package workspace

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ErrSymlinkPath indicates a path or one of its parent directories inside the project root is a symlink.
var ErrSymlinkPath = errors.New("path traverses symlink")

// ErrIgnoredPath indicates a path is excluded by active ignore rules.
var ErrIgnoredPath = errors.New("path is excluded by active ignore rules")

// ErrFileTooLarge indicates a regular file exceeded a caller-specified byte cap.
var ErrFileTooLarge = errors.New("file exceeds size limit")

var caseInsensitiveCache sync.Map

// IsPathCaseInsensitive reports whether the filesystem volume hosting dir treats ASCII path
// components case-insensitively. Returns immediately on Windows (true) and Linux (false), and
// probes the actual volume on macOS to distinguish case-sensitive vs case-insensitive APFS.
func IsPathCaseInsensitive(dir string) bool {
	if runtime.GOOS == "windows" {
		return true
	}
	if runtime.GOOS != "darwin" {
		return false
	}
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "." {
		return true
	}
	if v, ok := caseInsensitiveCache.Load(clean); ok {
		return v.(bool)
	}
	res := false
	if ci, ok := darwinPathconfCaseInsensitive(clean); ok {
		res = ci
	} else {
		res = probeCaseInsensitive(clean)
	}
	if _, serr := os.Lstat(clean); serr == nil {
		caseInsensitiveCache.Store(clean, res)
	}
	return res
}

func probeCaseInsensitive(start string) bool {
	cur := filepath.Clean(start)
	var startFI os.FileInfo
	for i := 0; i < 32; i++ {
		fi, serr := os.Lstat(cur)
		if serr == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				return false
			}
			startFI = fi
			break
		}
		if !errors.Is(serr, os.ErrNotExist) {
			return false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
	if startFI == nil {
		// Fail safe: preserve exact path casing when start cannot be verified.
		return false
	}
	for i := 0; i < 32; i++ {
		fi, err := os.Lstat(cur)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !sameDevice(startFI, fi) {
			break
		}
		// 1. Always probe non-symlink entries strictly INSIDE cur (guaranteed same filesystem volume).
		if fi.IsDir() {
			if ents, rerr := os.ReadDir(cur); rerr == nil {
				names := make(map[string]bool, len(ents))
				for _, e := range ents {
					names[e.Name()] = true
				}
				for _, e := range ents {
					if e.Type()&os.ModeSymlink != 0 {
						continue
					}
					if flipped, ok := flipOneASCIILetter(e.Name()); ok {
						// Two distinct directory entries differing only by ASCII case (even if hard-linked)
						// can only coexist on a case-sensitive volume.
						if names[flipped] {
							return false
						}
						origInfo, e1 := os.Lstat(filepath.Join(cur, e.Name()))
						if e1 != nil || origInfo.Mode()&os.ModeSymlink != 0 || !sameDevice(startFI, origInfo) {
							continue
						}
						flipInfo, e2 := os.Lstat(filepath.Join(cur, flipped))
						if e2 == nil {
							if flipInfo.Mode()&os.ModeSymlink != 0 || !sameDevice(startFI, flipInfo) {
								continue
							}
							return os.SameFile(origInfo, flipInfo)
						}
						if errors.Is(e2, os.ErrNotExist) {
							return false
						}
					}
				}
			}
		}
		// 2. Only probe cur's basename inside parent when parent resides on the EXACT SAME device
		// (never crosses a mount boundary such as /Volumes/CaseSensitiveProj -> /Volumes).
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		parentFI, perr := os.Lstat(parent)
		if perr != nil || parentFI.Mode()&os.ModeSymlink != 0 || !sameDevice(startFI, parentFI) {
			break
		}
		base := filepath.Base(cur)
		if flipped, ok := flipOneASCIILetter(base); ok {
			fi2, err2 := os.Lstat(filepath.Join(parent, flipped))
			if err2 == nil {
				if fi2.Mode()&os.ModeSymlink == 0 && sameDevice(startFI, fi2) {
					return os.SameFile(fi, fi2)
				}
			} else if errors.Is(err2, os.ErrNotExist) {
				return false
			}
		}
		cur = parent
	}
	// Inconclusive on a volume with no ASCII-letter entries: preserve path identity (case-sensitive).
	return false
}

func flipOneASCIILetter(s string) (string, bool) {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - ('a' - 'A')
			return string(b), true
		}
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
			return string(b), true
		}
	}
	return "", false
}

// ResolveCanonicalRelInRoot validates that rel stays inside canonRoot without traversing any
// symlink or .git directory using kernel-enforced os.Root step-by-step directory handles,
// verifies the target is a regular file, and returns its exact relative casing.
func ResolveCanonicalRelInRoot(canonRoot, rel string) (string, os.FileInfo, error) {
	root, err := os.OpenRoot(canonRoot)
	if err != nil {
		return "", nil, err
	}
	defer root.Close()
	exactRel, f, fi, err := OpenNonIgnoredRegularFile(root, canonRoot, rel, 0, nil)
	if err != nil {
		return "", nil, err
	}
	_ = f.Close()
	return exactRel, fi, nil
}

// OpenNonIgnoredRegularFile walks every parent component via os.Root.OpenRoot (O_NOFOLLOW /
// relative directory handles preventing parent-directory symlink swaps), enforces active ignore
// rules against every ancestor directory and both requested and exact on-disk casing, opens the
// leaf strictly relative to its verified parent handle, and verifies os.SameFile + regular type.
func OpenNonIgnoredRegularFile(root *os.Root, canonRoot, rel string, maxBytes int64, matcher *IgnoreMatcher) (string, *os.File, os.FileInfo, error) {
	if root == nil {
		return "", nil, nil, errors.New("root handle is required")
	}
	norm := normalizeSlashRel(rel)
	if norm == "" || norm == "." || norm == ".." || strings.HasPrefix(norm, "../") {
		return "", nil, nil, fmt.Errorf("invalid relative path %q", rel)
	}
	segs := strings.Split(norm, "/")
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return "", nil, nil, fmt.Errorf("invalid relative path segment in %q", rel)
		}
		if strings.EqualFold(seg, ".git") {
			return "", nil, nil, fmt.Errorf("%w: %q", ErrIgnoredPath, norm)
		}
	}

	// Step-by-step directory-FD descent via os.Root.OpenRoot so no ancestor can be swapped to a symlink.
	curRoot := root
	var openedRoots []*os.Root
	closeIntermediates := func() {
		for i := len(openedRoots) - 1; i >= 0; i-- {
			_ = openedRoots[i].Close()
		}
	}
	defer closeIntermediates()

	prefix := ""
	for i := 0; i < len(segs)-1; i++ {
		seg := segs[i]
		lfi, err := curRoot.Lstat(seg)
		if err != nil {
			return "", nil, nil, err
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			return "", nil, nil, fmt.Errorf("%w: %q", ErrSymlinkPath, norm)
		}
		if !lfi.IsDir() {
			return "", nil, nil, fmt.Errorf("parent %q is not a directory", seg)
		}
		if prefix == "" {
			prefix = seg
		} else {
			prefix += "/" + seg
		}
		nextRoot, err := curRoot.OpenRoot(seg)
		if err != nil {
			return "", nil, nil, err
		}
		openedFI, serr := nextRoot.Stat(".")
		if serr != nil {
			_ = nextRoot.Close()
			return "", nil, nil, serr
		}
		if !openedFI.IsDir() || !os.SameFile(lfi, openedFI) {
			_ = nextRoot.Close()
			return "", nil, nil, fmt.Errorf("%w: directory identity changed for %q", ErrSymlinkPath, prefix)
		}
		openedRoots = append(openedRoots, nextRoot)
		curRoot = nextRoot
		if matcher != nil {
			if matcher.MatchDirForDescent(prefix) {
				return "", nil, nil, fmt.Errorf("%w: %q", ErrIgnoredPath, norm)
			}
			if err := matcher.EnsureDirFromRoot(nextRoot, openedFI, prefix); err != nil {
				return "", nil, nil, fmt.Errorf("load ignore rules for %q: %w", prefix, err)
			}
			if matcher.MatchDirForDescent(prefix) {
				return "", nil, nil, fmt.Errorf("%w: %q", ErrIgnoredPath, norm)
			}
		}
	}

	leaf := segs[len(segs)-1]
	lfi, err := curRoot.Lstat(leaf)
	if err != nil {
		return "", nil, nil, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return "", nil, nil, fmt.Errorf("%w: %q", ErrSymlinkPath, norm)
	}
	if !lfi.Mode().IsRegular() {
		return "", nil, nil, fmt.Errorf("target %q is not a regular file", norm)
	}

	f, err := curRoot.OpenFile(leaf, openRegularReadFlags, 0)
	if err != nil {
		return "", nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return "", nil, nil, err
	}
	if !fi.Mode().IsRegular() || !os.SameFile(lfi, fi) {
		_ = f.Close()
		return "", nil, nil, fmt.Errorf("file identity changed for %q", norm)
	}

	exactRel := norm
	// On Windows NTFS, 8.3 short aliases (including custom fsutil short names that need not
	// contain '~') can alias an ignored long filename or ancestor directory. Always resolve the
	// exact canonical long path directly from the open kernel HANDLE (~15us, zero pathname TOCTOU).
	if runtime.GOOS == "windows" {
		baseCanon := strings.TrimSpace(canonRoot)
		if baseCanon == "" {
			baseCanon = strings.TrimSpace(root.Name())
		}
		if baseCanon == "" {
			_ = f.Close()
			return "", nil, nil, fmt.Errorf("canonical root required to verify Windows handle path %q", norm)
		}
		if expBase, berr := expandLongPath(baseCanon); berr == nil && strings.TrimSpace(expBase) != "" {
			baseCanon = expBase
		}
		finalPath, ferr := finalPathByHandle(f)
		if ferr != nil {
			_ = f.Close()
			return "", nil, nil, fmt.Errorf("resolve handle path for %q: %w", norm, ferr)
		}
		longRel, ok := relInsideCanonicalRoot(baseCanon, finalPath)
		if !ok {
			_ = f.Close()
			return "", nil, nil, fmt.Errorf("%w: handle path escapes root for %q", ErrSymlinkPath, norm)
		}
		longNorm := normalizeSlashRel(longRel)
		if longNorm == "" || longNorm == "." || longNorm == ".." || strings.HasPrefix(longNorm, "../") {
			_ = f.Close()
			return "", nil, nil, fmt.Errorf("invalid resolved handle path for %q", norm)
		}
		if !strings.EqualFold(longNorm, norm) {
			longSegs := strings.Split(longNorm, "/")
			longPrefix := ""
			for i, seg := range longSegs {
				if strings.EqualFold(seg, ".git") {
					_ = f.Close()
					return "", nil, nil, fmt.Errorf("%w: %q", ErrIgnoredPath, longNorm)
				}
				if i < len(longSegs)-1 {
					if longPrefix == "" {
						longPrefix = seg
					} else {
						longPrefix += "/" + seg
					}
					if matcher != nil {
						if i < len(openedRoots) {
							if ofi, oerr := openedRoots[i].Stat("."); oerr == nil {
								if err := matcher.EnsureDirFromRoot(openedRoots[i], ofi, longPrefix); err != nil {
									_ = f.Close()
									return "", nil, nil, fmt.Errorf("load ignore rules for %q: %w", longPrefix, err)
								}
							}
						} else if err := matcher.EnsurePath(longPrefix + "/.probe"); err != nil {
							_ = f.Close()
							return "", nil, nil, fmt.Errorf("load ignore rules for %q: %w", longPrefix, err)
						}
						if matcher.MatchDirForDescent(longPrefix) {
							_ = f.Close()
							return "", nil, nil, fmt.Errorf("%w: %q", ErrIgnoredPath, longNorm)
						}
					}
				}
			}
		}
		exactRel = longNorm
	} else if runtime.GOOS == "darwin" {
		// On macOS case-insensitive APFS, resolve exact on-disk casing directly from the open FD
		// via F_GETPATH so mixed-case inputs (e.g. .Brain/Memory/d1.md) normalize identically to
		// full directory walks and never create duplicate SQLite rows.
		if fdPath, ferr := darwinCanonicalFDPath(f); ferr == nil && strings.TrimSpace(fdPath) != "" {
			baseCanon := strings.TrimSpace(canonRoot)
			if baseCanon == "" {
				baseCanon = strings.TrimSpace(root.Name())
			}
			if resolvedBase, berr := ResolveRoot(baseCanon); berr == nil && resolvedBase != "" {
				baseCanon = resolvedBase
			}
			if canonRel, ok := relInsideCanonicalRoot(baseCanon, fdPath); ok {
				if cn := normalizeSlashRel(canonRel); cn != "" && cn != "." && cn != ".." && !strings.HasPrefix(cn, "../") {
					exactRel = cn
				}
			}
		}
	}
	if matcher != nil {
		if matcher.Match(norm, false) {
			_ = f.Close()
			return "", nil, nil, fmt.Errorf("%w: %q", ErrIgnoredPath, norm)
		}
		if exactRel != norm && matcher.Match(exactRel, false) {
			_ = f.Close()
			return "", nil, nil, fmt.Errorf("%w: %q", ErrIgnoredPath, exactRel)
		}
	}

	if maxBytes > 0 && fi.Size() > maxBytes {
		_ = f.Close()
		return "", nil, nil, fmt.Errorf("target %q: %w (%d bytes)", exactRel, ErrFileTooLarge, maxBytes)
	}
	return exactRel, f, fi, nil
}

// ReadNonIgnoredRegularFile opens a symlink-free, non-ignored regular file strictly via
// directory-FD descent and reads up to maxBytes into memory.
func ReadNonIgnoredRegularFile(root *os.Root, canonRoot, rel string, maxBytes int64, matcher *IgnoreMatcher) (string, []byte, error) {
	if matcher == nil {
		return "", nil, errors.New("ignore matcher is required")
	}
	exactRel, f, _, err := OpenNonIgnoredRegularFile(root, canonRoot, rel, maxBytes, matcher)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	var raw []byte
	if maxBytes > 0 {
		raw, err = io.ReadAll(io.LimitReader(f, maxBytes+1))
		if err != nil {
			return "", nil, err
		}
		if int64(len(raw)) > maxBytes {
			return "", nil, fmt.Errorf("target %q: %w (%d bytes)", exactRel, ErrFileTooLarge, maxBytes)
		}
	} else {
		raw, err = io.ReadAll(f)
		if err != nil {
			return "", nil, err
		}
	}
	return exactRel, raw, nil
}

// ExpandExistingPathInRoot resolves any Windows 8.3 short-name aliases (including custom
// fsutil short names without '~') on an existing relative path inside canonRoot strictly via
// open kernel handles (zero pathname TOCTOU, never following symlinks).
func ExpandExistingPathInRoot(canonRoot, rel string) (string, error) {
	norm := normalizeSlashRel(rel)
	if norm == "" || norm == "." || norm == ".." || strings.HasPrefix(norm, "../") {
		return "", fmt.Errorf("invalid relative path %q", rel)
	}
	if runtime.GOOS != "windows" {
		return norm, nil
	}
	root, err := os.OpenRoot(canonRoot)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()

	dirRel := path.Dir(norm)
	leaf := path.Base(norm)
	parentRoot, _, closeParents, err := OpenDirUnderRoot(root, dirRel, false)
	if err != nil {
		return "", err
	}
	defer closeParents()

	lfi, lerr := parentRoot.Lstat(leaf)
	if lerr != nil {
		return "", lerr
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: %q", ErrSymlinkPath, norm)
	}
	f, oerr := parentRoot.Open(leaf)
	if oerr != nil {
		return "", oerr
	}
	defer func() { _ = f.Close() }()
	fi, serr := f.Stat()
	if serr != nil {
		return "", serr
	}
	if !os.SameFile(lfi, fi) {
		return "", fmt.Errorf("path identity changed for %q", norm)
	}
	baseCanon := strings.TrimSpace(canonRoot)
	if expBase, berr := expandLongPath(baseCanon); berr == nil && strings.TrimSpace(expBase) != "" {
		baseCanon = expBase
	}
	finalPath, ferr := finalPathByHandle(f)
	if ferr != nil {
		return "", ferr
	}
	longRel, ok := relInsideCanonicalRoot(baseCanon, finalPath)
	if !ok {
		return "", fmt.Errorf("%w: handle path escapes root for %q", ErrSymlinkPath, norm)
	}
	return normalizeSlashRel(longRel), nil
}

// OpenVerifiedGitInfoRoot opens <commonGitDir> and its direct non-symlink "info" child
// strictly through os.Root handles with Lstat + SameFile verification, failing closed if
// either .git or .git/info is a symlink (even when .git/info/exclude itself is a regular file).
func OpenVerifiedGitInfoRoot(canonRoot string, createInfo bool) (gitRoot *os.Root, infoRoot *os.Root, commonGitDir string, closeFn func(), err error) {
	noop := func() {}
	if strings.TrimSpace(canonRoot) == "" {
		return nil, nil, "", noop, os.ErrNotExist
	}
	dotGit := filepath.Join(canonRoot, ".git")
	dgFI, dgErr := os.Lstat(dotGit)
	if dgErr != nil {
		if errors.Is(dgErr, os.ErrNotExist) {
			return nil, nil, "", noop, os.ErrNotExist
		}
		return nil, nil, "", noop, dgErr
	}
	if dgFI.Mode()&os.ModeSymlink != 0 {
		return nil, nil, "", noop, fmt.Errorf("%w: .git must not be a symlink", ErrSymlinkPath)
	}
	if !dgFI.IsDir() && !dgFI.Mode().IsRegular() {
		return nil, nil, "", noop, fmt.Errorf(".git at %q must be a directory or regular file", dotGit)
	}
	commonGit, _, _, ok := ResolveVerifiedGitCommonDir(canonRoot)
	if !ok {
		if createInfo || !dgFI.Mode().IsRegular() {
			return nil, nil, "", noop, os.ErrNotExist
		}
		// Read-only exclude loading supports `git init --separate-git-dir` and submodules
		// whose regular `.git` pointer file has no linked-worktree `commondir`, failing closed
		// on malformed pointers or symlinked git directories so info/exclude is never silently dropped.
		sepGit, serr := resolveReadOnlyGitDirFromPointer(canonRoot, dotGit, dgFI)
		if serr != nil {
			return nil, nil, "", noop, serr
		}
		commonGit = sepGit
	}
	gitLFI, gerr := os.Lstat(commonGit)
	if gerr != nil {
		return nil, nil, commonGit, noop, gerr
	}
	if gitLFI.Mode()&os.ModeSymlink != 0 {
		return nil, nil, commonGit, noop, fmt.Errorf("%w: git common dir %q must not be a symlink", ErrSymlinkPath, commonGit)
	}
	if !gitLFI.IsDir() {
		return nil, nil, commonGit, noop, fmt.Errorf("git common dir %q is not a directory", commonGit)
	}
	gr, oerr := os.OpenRoot(commonGit)
	if oerr != nil {
		return nil, nil, commonGit, noop, oerr
	}
	grFI, serr := gr.Stat(".")
	if serr != nil || !grFI.IsDir() || !os.SameFile(gitLFI, grFI) {
		_ = gr.Close()
		if serr != nil {
			return nil, nil, commonGit, noop, serr
		}
		return nil, nil, commonGit, noop, fmt.Errorf("%w: git common dir identity changed", ErrSymlinkPath)
	}
	infoLFI, ilerr := gr.Lstat("info")
	if errors.Is(ilerr, os.ErrNotExist) {
		if !createInfo {
			_ = gr.Close()
			return nil, nil, commonGit, noop, os.ErrNotExist
		}
		if mkErr := gr.Mkdir("info", 0o755); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			_ = gr.Close()
			return nil, nil, commonGit, noop, mkErr
		}
		infoLFI, ilerr = gr.Lstat("info")
	}
	if ilerr != nil {
		_ = gr.Close()
		return nil, nil, commonGit, noop, ilerr
	}
	if infoLFI.Mode()&os.ModeSymlink != 0 {
		_ = gr.Close()
		return nil, nil, commonGit, noop, fmt.Errorf("%w: .git/info must not be a symlink", ErrSymlinkPath)
	}
	if !infoLFI.IsDir() {
		_ = gr.Close()
		return nil, nil, commonGit, noop, errors.New(".git/info is not a directory")
	}
	ir, ierr := gr.OpenRoot("info")
	if ierr != nil {
		_ = gr.Close()
		return nil, nil, commonGit, noop, ierr
	}
	irFI, iserr := ir.Stat(".")
	if iserr != nil || !irFI.IsDir() || !os.SameFile(infoLFI, irFI) {
		_ = ir.Close()
		_ = gr.Close()
		if iserr != nil {
			return nil, nil, commonGit, noop, iserr
		}
		return nil, nil, commonGit, noop, fmt.Errorf("%w: .git/info identity changed", ErrSymlinkPath)
	}
	closeAll := func() {
		_ = ir.Close()
		_ = gr.Close()
	}
	return gr, ir, commonGit, closeAll, nil
}

// OpenDirUnderRoot walks every segment of relDir strictly via os.Root.OpenRoot with Lstat +
// os.SameFile verification (optionally creating missing directories via curRoot.Mkdir).
func OpenDirUnderRoot(root *os.Root, relDir string, createMissing bool) (*os.Root, os.FileInfo, func(), error) {
	if root == nil {
		return nil, nil, nil, errors.New("root handle is required")
	}
	norm := normalizeSlashRel(relDir)
	if norm == "" || norm == "." {
		fi, err := root.Stat(".")
		if err != nil {
			return nil, nil, nil, err
		}
		return root, fi, func() {}, nil
	}
	if norm == ".." || strings.HasPrefix(norm, "../") {
		return nil, nil, nil, fmt.Errorf("invalid relative dir %q", relDir)
	}
	segs := strings.Split(norm, "/")
	curRoot := root
	var opened []*os.Root
	closeAll := func() {
		for i := len(opened) - 1; i >= 0; i-- {
			_ = opened[i].Close()
		}
	}
	var lastFI os.FileInfo
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." || strings.EqualFold(seg, ".git") {
			closeAll()
			return nil, nil, nil, fmt.Errorf("invalid relative dir segment %q", seg)
		}
		lfi, lerr := curRoot.Lstat(seg)
		if errors.Is(lerr, os.ErrNotExist) && createMissing {
			if mkErr := curRoot.Mkdir(seg, 0o755); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				closeAll()
				return nil, nil, nil, mkErr
			}
			lfi, lerr = curRoot.Lstat(seg)
		}
		if lerr != nil {
			closeAll()
			return nil, nil, nil, lerr
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			closeAll()
			return nil, nil, nil, fmt.Errorf("%w: %q", ErrSymlinkPath, relDir)
		}
		if !lfi.IsDir() {
			closeAll()
			return nil, nil, nil, fmt.Errorf("parent %q is not a directory", seg)
		}
		nextRoot, oerr := curRoot.OpenRoot(seg)
		if oerr != nil {
			closeAll()
			return nil, nil, nil, oerr
		}
		ofi, serr := nextRoot.Stat(".")
		if serr != nil {
			_ = nextRoot.Close()
			closeAll()
			return nil, nil, nil, serr
		}
		if !ofi.IsDir() || !os.SameFile(lfi, ofi) {
			_ = nextRoot.Close()
			closeAll()
			return nil, nil, nil, fmt.Errorf("%w: directory identity changed for %q", ErrSymlinkPath, relDir)
		}
		opened = append(opened, nextRoot)
		curRoot = nextRoot
		lastFI = ofi
	}
	return curRoot, lastFI, closeAll, nil
}

// WriteFileAtomicInRoot publishes data to relPath under root strictly through a verified
// kernel directory handle (parentRoot). When createOnly is true, publication uses atomic
// parentRoot.Link so a concurrently created file is NEVER overwritten. When expectedPreHash
// is non-empty, the existing target is verified against expectedPreHash right before publishing.
func WriteFileAtomicInRoot(root *os.Root, canonRoot, relPath string, data []byte, perm os.FileMode, createOnly bool, expectedPreHash string) error {
	return WriteFileAtomicInRootChecked(root, canonRoot, relPath, data, perm, createOnly, expectedPreHash, nil)
}

// WriteFileAtomicInRootChecked behaves like WriteFileAtomicInRoot and additionally verifies
// active ignore rules (including handle-resolved Windows canonical long paths on parentRoot
// and any existing target leaf) right before publishing so alias swaps never bypass ignore policy.
func WriteFileAtomicInRootChecked(root *os.Root, canonRoot, relPath string, data []byte, perm os.FileMode, createOnly bool, expectedPreHash string, matcher *IgnoreMatcher) error {
	norm := normalizeSlashRel(relPath)
	if norm == "" || norm == "." || norm == ".." || strings.HasPrefix(norm, "../") {
		return fmt.Errorf("invalid relative path %q", relPath)
	}
	dirRel := path.Dir(norm)
	leaf := path.Base(norm)
	parentRoot, parentFI, closeParents, err := OpenDirUnderRoot(root, dirRel, true)
	if err != nil {
		return err
	}
	defer closeParents()

	verifyParentStillAnchored := func() error {
		if dirRel == "" || dirRel == "." {
			return nil
		}
		_, liveFI, closeVerify, verr := OpenDirUnderRoot(root, dirRel, false)
		if verr != nil {
			return fmt.Errorf("%w: target parent %q no longer anchored inside root: %v", ErrSymlinkPath, dirRel, verr)
		}
		defer closeVerify()
		if !os.SameFile(parentFI, liveFI) {
			return fmt.Errorf("%w: target parent %q was relocated or replaced before publish", ErrSymlinkPath, dirRel)
		}
		return nil
	}

	verifyDirAndIgnore := func() error {
		checkRel := norm
		if runtime.GOOS == "windows" && strings.TrimSpace(canonRoot) != "" {
			dirF, derr := parentRoot.Open(".")
			if derr != nil {
				return derr
			}
			finalDir, ferr := finalPathByHandle(dirF)
			_ = dirF.Close()
			if ferr != nil {
				return fmt.Errorf("resolve parent directory handle for %q: %w", norm, ferr)
			}
			baseCanon := strings.TrimSpace(canonRoot)
			if expBase, berr := expandLongPath(baseCanon); berr == nil && strings.TrimSpace(expBase) != "" {
				baseCanon = expBase
			}
			var canonDirRel string
			if strings.EqualFold(filepath.Clean(finalDir), filepath.Clean(baseCanon)) {
				canonDirRel = "."
			} else {
				relDirLong, ok := relInsideCanonicalRoot(baseCanon, finalDir)
				if !ok {
					return fmt.Errorf("%w: parent handle escapes root for %q", ErrSymlinkPath, norm)
				}
				canonDirRel = normalizeSlashRel(relDirLong)
			}
			if canonDirRel == "" || canonDirRel == "." {
				checkRel = leaf
			} else {
				checkRel = canonDirRel + "/" + leaf
			}
		}
		if matcher != nil {
			if ierr := matcher.EnsurePath(checkRel); ierr != nil {
				return fmt.Errorf("load ignore rules for %q: %w", checkRel, ierr)
			}
			if matcher.Match(checkRel, false) {
				return fmt.Errorf("%w: %q", ErrIgnoredPath, checkRel)
			}
		}
		return nil
	}
	if err := verifyDirAndIgnore(); err != nil {
		return err
	}

	verifyTargetPreState := func() error {
		lfi, lerr := parentRoot.Lstat(leaf)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				if expectedPreHash != "" {
					return fmt.Errorf("concurrent deletion detected at %q before write", norm)
				}
				return nil
			}
			return lerr
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %q", ErrSymlinkPath, norm)
		}
		if !lfi.Mode().IsRegular() {
			return fmt.Errorf("refusing to overwrite non-regular target %q", norm)
		}
		if expectedPreHash == "" && !(runtime.GOOS == "windows" && matcher != nil) {
			return nil
		}
		f, oerr := parentRoot.OpenFile(leaf, openRegularReadFlags, 0)
		if oerr != nil {
			return oerr
		}
		fi, serr := f.Stat()
		var winFinal string
		var winErr error
		if serr == nil && runtime.GOOS == "windows" && strings.TrimSpace(canonRoot) != "" {
			winFinal, winErr = finalPathByHandle(f)
		}
		var cur []byte
		var rerr error
		if serr == nil && winErr == nil && fi.Mode().IsRegular() && os.SameFile(lfi, fi) && expectedPreHash != "" {
			cur, rerr = io.ReadAll(f)
		}
		_ = f.Close()
		if serr != nil || winErr != nil || rerr != nil || !fi.Mode().IsRegular() || !os.SameFile(lfi, fi) {
			return fmt.Errorf("target identity changed before write for %q", norm)
		}
		if winFinal != "" && matcher != nil {
			baseCanon := strings.TrimSpace(canonRoot)
			if expBase, berr := expandLongPath(baseCanon); berr == nil && strings.TrimSpace(expBase) != "" {
				baseCanon = expBase
			}
			longRel, ok := relInsideCanonicalRoot(baseCanon, winFinal)
			if !ok {
				return fmt.Errorf("%w: target handle escapes root for %q", ErrSymlinkPath, norm)
			}
			longNorm := normalizeSlashRel(longRel)
			if ierr := matcher.EnsurePath(longNorm); ierr != nil {
				return fmt.Errorf("load ignore rules for %q: %w", longNorm, ierr)
			}
			if matcher.Match(longNorm, false) {
				return fmt.Errorf("%w: %q", ErrIgnoredPath, longNorm)
			}
		}
		if expectedPreHash != "" {
			sum := sha256.Sum256(cur)
			if hex.EncodeToString(sum[:]) != expectedPreHash {
				return fmt.Errorf("concurrent modification detected at %q before write", norm)
			}
		}
		return nil
	}

	// Fast-fail initial check before allocating/syncing temp file.
	if createOnly {
		if _, lerr := parentRoot.Lstat(leaf); !errors.Is(lerr, os.ErrNotExist) {
			if lerr == nil {
				return fmt.Errorf("%w: target %q already exists", os.ErrExist, norm)
			}
			return lerr
		}
	} else {
		if err := verifyTargetPreState(); err != nil {
			return err
		}
	}

	mode := perm & 0o777
	if mode == 0 {
		mode = 0o644
	}
	tmpLeaf, tmp, err := createTempInRoot(parentRoot, ".kn-root-tmp-", mode)
	if err != nil {
		return err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = parentRoot.Remove(tmpLeaf)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(mode); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	tmpRel := tmpLeaf
	if dirRel != "" && dirRel != "." {
		tmpRel = dirRel + "/" + tmpLeaf
	}
	if createOnly {
		if err := verifyDirAndIgnore(); err != nil {
			return err
		}
		if err := verifyParentStillAnchored(); err != nil {
			return err
		}
		// Execute final Link directly through `root` (kernel-anchored to canonRoot) so even a
		// concurrent POSIX move of dirRel outside root fails closed with ENOENT.
		if err := root.Link(tmpRel, norm); err != nil {
			if errors.Is(err, os.ErrExist) {
				return fmt.Errorf("%w: concurrent creation detected at %q", os.ErrExist, norm)
			}
			return err
		}
		return nil
	}
	// Re-verify target pre-hash, ignore policy, AND parent anchoring inside root AFTER tmp.Sync()
	// completes and immediately before every root.Rename attempt.
	if err := renameInRootWithRetry(root, parentRoot, tmpRel, norm, leaf, func() error {
		if err := verifyTargetPreState(); err != nil {
			return err
		}
		if err := verifyDirAndIgnore(); err != nil {
			return err
		}
		return verifyParentStillAnchored()
	}); err != nil {
		return err
	}
	cleanupTmp = false
	return nil
}

// readSmallRegularNonBlock opens a previously Lstat-verified regular file with O_NONBLOCK on
// POSIX (preventing writerless FIFO hangs if swapped after Lstat), verifies os.SameFile and
// regular file type on the open descriptor, and reads at most maxBytes.
func readSmallRegularNonBlock(absPath string, lfi os.FileInfo, maxBytes int64) ([]byte, error) {
	if lfi == nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() || lfi.Size() > maxBytes {
		return nil, fmt.Errorf("invalid regular file %q", absPath)
	}
	f, err := os.OpenFile(absPath, openRegularReadFlags, 0)
	if err != nil {
		return nil, err
	}
	fi, serr := f.Stat()
	var raw []byte
	var rerr error
	if serr == nil && fi.Mode().IsRegular() && os.SameFile(lfi, fi) {
		raw, rerr = io.ReadAll(io.LimitReader(f, maxBytes+1))
	} else {
		rerr = fmt.Errorf("file identity changed for %q", absPath)
	}
	_ = f.Close()
	if serr != nil {
		return nil, serr
	}
	if rerr != nil {
		return nil, rerr
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d bytes", absPath, maxBytes)
	}
	return raw, nil
}

func resolveReadOnlyGitDirFromPointer(canonRoot, dotGit string, lfi os.FileInfo) (string, error) {
	raw, err := readSmallRegularNonBlock(dotGit, lfi, 4096)
	if err != nil {
		return "", fmt.Errorf("unreadable or modified .git pointer file %q: %v", dotGit, err)
	}
	line := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(strings.ToLower(line), "gitdir:") {
		return "", fmt.Errorf("invalid .git pointer file %q (missing gitdir:)", dotGit)
	}
	target := strings.TrimSpace(line[len("gitdir:"):])
	if target == "" {
		return "", fmt.Errorf("empty gitdir in %q", dotGit)
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(canonRoot, target)
	}
	cleanTarget := filepath.Clean(target)
	tfi, terr := os.Lstat(cleanTarget)
	if terr != nil {
		// Deliberately do NOT wrap os.ErrNotExist (%v) so a broken .git pointer targeting a
		// missing directory fails closed instead of being mistaken for "not a git repo".
		return "", fmt.Errorf("missing or unreadable gitdir %q: %v", cleanTarget, terr)
	}
	if tfi.Mode()&os.ModeSymlink != 0 || !tfi.IsDir() {
		return "", fmt.Errorf("%w: gitdir %q must be a non-symlink directory", ErrSymlinkPath, cleanTarget)
	}
	cdPath := filepath.Join(cleanTarget, "commondir")
	if cdfi, cderr := os.Lstat(cdPath); cderr == nil {
		if cdfi.Mode()&os.ModeSymlink != 0 || !cdfi.Mode().IsRegular() || cdfi.Size() > 4096 {
			return "", fmt.Errorf("%w: invalid commondir at %q", ErrSymlinkPath, cdPath)
		}
		cdRaw, crerr := readSmallRegularNonBlock(cdPath, cdfi, 4096)
		if crerr != nil {
			return "", fmt.Errorf("read commondir %q: %v", cdPath, crerr)
		}
		cdTarget := strings.TrimSpace(string(cdRaw))
		if cdTarget == "" {
			return "", fmt.Errorf("empty commondir at %q", cdPath)
		}
		if !filepath.IsAbs(cdTarget) {
			cdTarget = filepath.Join(cleanTarget, cdTarget)
		}
		cleanCD := filepath.Clean(cdTarget)
		cfi, cerr := os.Lstat(cleanCD)
		if cerr != nil || cfi.Mode()&os.ModeSymlink != 0 || !cfi.IsDir() {
			return "", fmt.Errorf("%w: commondir target %q must be a non-symlink directory", ErrSymlinkPath, cleanCD)
		}
		return cleanCD, nil
	} else if !errors.Is(cderr, os.ErrNotExist) {
		return "", fmt.Errorf("stat commondir %q: %v", cdPath, cderr)
	}
	return cleanTarget, nil
}

func createTempInRoot(parentRoot *os.Root, prefix string, perm os.FileMode) (string, *os.File, error) {
	var raw [8]byte
	for i := 0; i < 32; i++ {
		if _, err := rand.Read(raw[:]); err != nil {
			return "", nil, err
		}
		name := prefix + hex.EncodeToString(raw[:])
		f, err := parentRoot.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, perm)
		if err == nil {
			return name, f, nil
		}
		if errors.Is(err, os.ErrExist) {
			continue
		}
		return "", nil, err
	}
	return "", nil, fmt.Errorf("exhausted temporary filename attempts under root")
}

func renameInRootWithRetry(root, parentRoot *os.Root, srcRel, dstRel, dstLeaf string, preCheck func() error) error {
	attempts := 1
	if runtime.GOOS == "windows" {
		attempts = 5
	}
	var lastErr error
	for i := 0; i < attempts; i++ {
		if preCheck != nil {
			if err := preCheck(); err != nil {
				return err
			}
		} else if lfi, lerr := parentRoot.Lstat(dstLeaf); lerr == nil && (lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular()) {
			return fmt.Errorf("%w: target replaced with non-regular file at %q", ErrSymlinkPath, dstLeaf)
		}
		if lastErr = root.Rename(srcRel, dstRel); lastErr == nil {
			return nil
		}
		if runtime.GOOS == "windows" && errors.Is(lastErr, os.ErrPermission) {
			if lfi, lerr := parentRoot.Lstat(dstLeaf); lerr == nil && lfi.Mode()&os.ModeSymlink == 0 && lfi.Mode().IsRegular() {
				_ = parentRoot.Chmod(dstLeaf, 0o600)
			}
		}
		if i+1 < attempts {
			time.Sleep(time.Duration(i+1) * 10 * time.Millisecond)
		}
	}
	return lastErr
}

// RemoveVerifiedFileInRoot removes relPath strictly via parentRoot.Remove(leaf) ONLY after
// verifying via the open kernel handle that its live SHA-256 matches expectedPostHash and
// re-verifying file identity (SameFile + ModTime + Size) immediately prior to unlink.
// Returns (preserved=true, nil) if an external edit changed the file; returns (false, nil) if already absent or removed.
func RemoveVerifiedFileInRoot(root *os.Root, canonRoot, relPath, expectedPostHash string, maxBytes int64) (preserved bool, err error) {
	norm := normalizeSlashRel(relPath)
	if norm == "" || norm == "." || norm == ".." || strings.HasPrefix(norm, "../") {
		return false, fmt.Errorf("invalid relative path %q", relPath)
	}
	if strings.TrimSpace(expectedPostHash) == "" {
		return false, fmt.Errorf("missing expected post_hash for %q", norm)
	}
	dirRel := path.Dir(norm)
	leaf := path.Base(norm)
	parentRoot, parentFI, closeParents, err := OpenDirUnderRoot(root, dirRel, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer closeParents()

	lfi, lerr := parentRoot.Lstat(leaf)
	if errors.Is(lerr, os.ErrNotExist) {
		return false, nil
	}
	if lerr != nil {
		return false, lerr
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("%w: %q", ErrSymlinkPath, norm)
	}
	if !lfi.Mode().IsRegular() {
		return false, fmt.Errorf("target %q is not a regular file", norm)
	}
	f, oerr := parentRoot.OpenFile(leaf, openRegularReadFlags, 0)
	if oerr != nil {
		if errors.Is(oerr, os.ErrNotExist) {
			return false, nil
		}
		return false, oerr
	}
	closed := false
	closeFile := func() {
		if !closed {
			closed = true
			_ = f.Close()
		}
	}
	defer closeFile()

	fi, serr := f.Stat()
	if serr != nil {
		return false, serr
	}
	if !fi.Mode().IsRegular() || !os.SameFile(lfi, fi) {
		return false, fmt.Errorf("file identity changed for %q", norm)
	}
	if runtime.GOOS == "windows" && strings.TrimSpace(canonRoot) != "" {
		baseCanon := strings.TrimSpace(canonRoot)
		if expBase, berr := expandLongPath(baseCanon); berr == nil && strings.TrimSpace(expBase) != "" {
			baseCanon = expBase
		}
		finalPath, ferr := finalPathByHandle(f)
		if ferr != nil {
			return false, fmt.Errorf("resolve handle path for %q: %w", norm, ferr)
		}
		if _, ok := relInsideCanonicalRoot(baseCanon, finalPath); !ok {
			return false, fmt.Errorf("%w: handle path escapes root for %q", ErrSymlinkPath, norm)
		}
	}
	var cur []byte
	var rerr error
	if maxBytes > 0 {
		cur, rerr = io.ReadAll(io.LimitReader(f, maxBytes+1))
	} else {
		cur, rerr = io.ReadAll(f)
	}
	if rerr != nil {
		return false, rerr
	}
	if maxBytes > 0 && int64(len(cur)) > maxBytes {
		return true, nil
	}
	sum := sha256.Sum256(cur)
	if hex.EncodeToString(sum[:]) != expectedPostHash {
		return true, nil
	}
	// On Windows we must close the handle before unlink; on Unix keep f open across Lstat+Remove
	// so the verified inode cannot be freed or recycled between check and unlink.
	if runtime.GOOS == "windows" {
		closeFile()
	}
	lfi2, lerr2 := parentRoot.Lstat(leaf)
	if errors.Is(lerr2, os.ErrNotExist) {
		return false, nil
	}
	if lerr2 != nil {
		return false, lerr2
	}
	if lfi2.Mode()&os.ModeSymlink != 0 || !lfi2.Mode().IsRegular() {
		return false, fmt.Errorf("%w: target replaced before remove at %q", ErrSymlinkPath, norm)
	}
	if !os.SameFile(fi, lfi2) || !lfi2.ModTime().Equal(fi.ModTime()) || lfi2.Size() != fi.Size() {
		return true, nil
	}
	// Re-verify parent directory is still anchored at dirRel inside root immediately before
	// calling root.Remove(norm), which is kernel-anchored to root so a relocated parent fails closed.
	if dirRel != "" && dirRel != "." {
		_, liveParentFI, closeVerify, verr := OpenDirUnderRoot(root, dirRel, false)
		if verr != nil {
			return false, fmt.Errorf("%w: target parent %q no longer anchored inside root before remove: %v", ErrSymlinkPath, dirRel, verr)
		}
		closeVerify()
		if !os.SameFile(parentFI, liveParentFI) {
			return false, fmt.Errorf("%w: target parent %q relocated before remove", ErrSymlinkPath, dirRel)
		}
	}
	if rerr := root.Remove(norm); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return false, rerr
	}
	return false, nil
}

// OfflineGitCommand constructs a Git subprocess strictly bound to local object storage:
// --no-replace-objects prevents replacement-ref spoofing, -c protocol.allow=never AND a
// per-invocation random unmatchable GIT_ALLOW_PROTOCOL ("/<128-bit-hex>/") unconditionally
// block ALL remote/promisor transports, custom URL helpers, and attacker-controlled
// remote.<name>.vcs helpers on every Git version (overriding any repo/global
// protocol.<scheme>.allow=always or inherited GIT_ALLOW_PROTOCOL), while
// GIT_NO_LAZY_FETCH=1 + GIT_TERMINAL_PROMPT=0 uphold KeepNeuro's zero-network invariant.
func OfflineGitCommand(ctx context.Context, canonRoot string, args ...string) *exec.Cmd {
	full := make([]string, 0, len(args)+10)
	full = append(full,
		"--no-replace-objects",
		"-c", "protocol.allow=never",
		"-c", "core.quotePath=false",
		"-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false",
		"-C", canonRoot,
	)
	full = append(full, args...)
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		sum := sha256.Sum256([]byte(fmt.Sprintf("kn-offline-%d-%d", os.Getpid(), time.Now().UnixNano())))
		copy(nonce[:], sum[:16])
	}
	denyProto := "/" + hex.EncodeToString(nonce[:]) + "/"
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = withEnvOverrides(os.Environ(), map[string]string{
		"GIT_ALLOW_PROTOCOL":  denyProto,
		"GIT_NO_LAZY_FETCH":   "1",
		"GIT_TERMINAL_PROMPT": "0",
	})
	return cmd
}

func withEnvOverrides(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			out = append(out, kv)
			continue
		}
		skip := false
		for okKey := range overrides {
			if strings.EqualFold(k, okKey) {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, kv)
		}
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

// AcquireProjectLifecycleLock serializes project-scoped mutating lifecycle operations
// (init, deinit --apply, ingest --apply, worktree bootstrap) via an out-of-repo lock file
// inside <stateBase>/locks/ so it NEVER writes inside .brain/ and cleanRuntimeState never deletes it.
func AcquireProjectLifecycleLock(stateDir, canonRoot string) (func(), error) {
	baseDir, err := StateBaseForStateDir(stateDir)
	if err != nil || strings.TrimSpace(baseDir) == "" {
		if err == nil {
			err = errors.New("empty state base for project lifecycle lock")
		}
		return nil, fmt.Errorf("resolve state base for project lifecycle lock: %w", err)
	}
	lockDir := filepath.Join(baseDir, "locks")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(lockDir, "lifecycle-"+ProjectID(canonRoot)+".lock")
	return AcquireLock(lockPath, 5*time.Second)
}

// AcquireGitExcludeLock serializes mutations and rollbacks to a shared <gitCommonDir>/info/exclude
// file across concurrent linked Git worktrees using a single canonical lock path keyed by the
// resolved Git common directory (independent of per-project state_dir overrides).
func AcquireGitExcludeLock(_ string, commonGitDir string) (func(), error) {
	baseDir, err := StateBasePath("")
	if err != nil || strings.TrimSpace(baseDir) == "" {
		if err == nil {
			err = errors.New("empty canonical state base path")
		}
		return nil, fmt.Errorf("resolve canonical state base for git exclude lock: %w", err)
	}
	lockDir := filepath.Join(baseDir, "locks")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return nil, err
	}
	key := filepath.Clean(commonGitDir)
	if IsPathCaseInsensitive(key) {
		key = strings.ToLower(key)
	}
	sum := sha256.Sum256([]byte(key))
	lockPath := filepath.Join(lockDir, "git-exclude-"+hex.EncodeToString(sum[:8])+".lock")
	return AcquireLock(lockPath, 5*time.Second)
}

func normalizeSlashRel(rel string) string {
	// Use filepath.ToSlash (only converts '\' on Windows) so literal POSIX backslashes stay distinct.
	s := filepath.ToSlash(rel)
	for strings.HasPrefix(s, "./") {
		s = s[2:]
	}
	s = strings.TrimLeft(s, "/")
	if s == "" {
		return ""
	}
	return path.Clean(s)
}

func relInsideCanonicalRoot(canonRoot, target string) (string, bool) {
	cRoot := filepath.Clean(canonRoot)
	cTarget := filepath.Clean(target)
	if rel, err := filepath.Rel(cRoot, cTarget); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
		return filepath.ToSlash(rel), true
	}
	if IsPathCaseInsensitive(cRoot) {
		lowRoot := strings.ToLower(cRoot)
		lowTarget := strings.ToLower(cTarget)
		sep := string(filepath.Separator)
		if !strings.HasSuffix(lowRoot, sep) {
			lowRoot += sep
		}
		if strings.HasPrefix(lowTarget, lowRoot) && len(cTarget) > len(lowRoot) {
			return filepath.ToSlash(cTarget[len(lowRoot):]), true
		}
	}
	return "", false
}
