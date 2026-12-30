package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"gopkg.in/yaml.v3"
)

var defaultIgnorePatterns = []string{
	".git/", ".obsidian/", "node_modules/", ".venv/", "venv/", "__pycache__/",
	"dist/", "build/", "target/", ".next/", "vendor/",
	".claude/", ".codex/", ".agents/", ".mcp.json",
	".cursor/skills/", ".github/skills/", ".gemini/skills/", ".windsurf/skills/",
	"package-lock.json", "pnpm-lock.yaml", "yarn.lock", "Cargo.lock", "composer.lock", "poetry.lock",
	"*.min.js", "*.min.css", "*.map",
	".env", ".env.*", "!.env.example", "!.env.sample", "!.env.template",
	"*.tfvars", "*.pem", "*.key", "id_rsa", "id_rsa.*", "id_ed25519", "id_ed25519.*",
	"credentials*.json", ".npmrc", ".pypirc",
	"*.sqlite", "*.sqlite3", "*.db", "*.exe", "*.dll", "*.so", "*.dylib",
	"*.png", "*.jpg", "*.jpeg", "*.gif", "*.webp", "*.mp4", "*.zip",
}

type ignoreRule struct {
	negated, dirOnly, anchored, matchAll bool
	basePrefix                           string // "" for root rules; "sub/dir" for nested sub/dir/.gitignore
	exact, suffix, prefix                string // fast literal/suffix/prefix match (avoids regexp compilation)
	treePrefix                           string // non-empty for un-negated "<dir>/**" patterns eligible for SkipDir
	rawPattern                           string // cleaned pattern text used for negation safety checks
	glob                                 *globMatcher
}

var (
	defaultRulesCSOnce sync.Once
	defaultRulesCS     []ignoreRule
	defaultRulesCIOnce sync.Once
	defaultRulesCI     []ignoreRule
)

func getDefaultIgnoreRules(caseInsensitive bool) []ignoreRule {
	if caseInsensitive {
		defaultRulesCIOnce.Do(func() {
			defaultRulesCI = make([]ignoreRule, 0, len(defaultIgnorePatterns))
			for _, raw := range defaultIgnorePatterns {
				if r, ok, err := parseIgnoreLine(raw, true); err == nil && ok {
					defaultRulesCI = append(defaultRulesCI, r)
				}
			}
		})
		return defaultRulesCI
	}
	defaultRulesCSOnce.Do(func() {
		defaultRulesCS = make([]ignoreRule, 0, len(defaultIgnorePatterns))
		for _, raw := range defaultIgnorePatterns {
			if r, ok, err := parseIgnoreLine(raw, false); err == nil && ok {
				defaultRulesCS = append(defaultRulesCS, r)
			}
		}
	})
	return defaultRulesCS
}

// IgnoreMatcher evaluates built-in defaults, root and nested .gitignore files,
// <root>/brain/config.yaml exclude entries, and <root>/brain/.brain-ignore
// with gitignore glob semantics and last-match-wins precedence.
type IgnoreMatcher struct {
	mu              sync.Mutex // nested rules load lazily while recall verifies files in parallel
	rules           []ignoreRule
	tailRules       []ignoreRule // config.yaml excludes & brain/.brain-ignore (always evaluated after nested .gitignore)
	rootHandle      *os.Root
	loadedDirs      map[string]bool
	loadedDirInfo   map[string]os.FileInfo
	loadErrs        map[string]error
	gitExcludeSig   string
	lazyNestedOK    bool
	caseInsensitive bool
}

const maxIgnoreFileBytes = 1 << 20 // 1 MiB cap shared across sync and recall paths

// NewIgnoreMatcher builds an IgnoreMatcher for root following gitignore(5) precedence:
// defaults -> .git/info/exclude -> root .gitignore -> nested .gitignore -> config.yaml -> brain/.brain-ignore.
func NewIgnoreMatcher(root string) (*IgnoreMatcher, error) {
	rh, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer rh.Close()
	ci := IsPathCaseInsensitive(root)
	defs := getDefaultIgnoreRules(ci)
	m := &IgnoreMatcher{
		rules:           make([]ignoreRule, len(defs), len(defs)+16),
		loadErrs:        map[string]error{},
		caseInsensitive: ci,
	}
	copy(m.rules, defs)
	if err := m.loadGitInfoExclude(root); err != nil {
		return nil, err
	}
	if err := m.loadIgnoreFileFromRoot(rh, ".gitignore", "", false); err != nil {
		return nil, err
	}
	// Load config.yaml excludes and .brain-ignore into tailRules BEFORE walking nested
	// .gitignore files so directories re-included by .brain-ignore (e.g. `!/private/`
	// overriding `/private/` in .git/info/exclude) are walked and their nested .gitignore loaded
	// while preserving exact root -> nested -> config.yaml -> .brain-ignore precedence.
	if err := m.loadBrainIgnoreFiles(rh, root); err != nil {
		return nil, err
	}
	m.loadNestedGitignores(root)
	return m, nil
}

// NewIgnoreMatcherFromStaged builds a pure Git stage-0 IgnoreMatcher bound strictly to
// built-in secret/binary defaults plus stage-0 control blobs (.gitignore, nested */.gitignore,
// and tracked brain/config.yaml & brain/.brain-ignore). Local uncommitted files (.git/info/exclude,
// untracked brain/.brain-ignore, unstaged .gitignore edits) are deliberately excluded so they
// can NEVER suppress staged commit errors during `kn check --staged`.
func NewIgnoreMatcherFromStaged(root string, stagedControls map[string][]byte) (*IgnoreMatcher, error) {
	ci := IsPathCaseInsensitive(root)
	defs := getDefaultIgnoreRules(ci)
	m := &IgnoreMatcher{
		rules:           make([]ignoreRule, len(defs), len(defs)+16),
		loadErrs:        map[string]error{},
		caseInsensitive: ci,
	}
	copy(m.rules, defs)

	lookupBlob := func(want string) ([]byte, bool) {
		if b, ok := stagedControls[want]; ok {
			return b, true
		}
		if ci {
			wantFold := toLowerASCIIString(want)
			for k, v := range stagedControls {
				if toLowerASCIIString(k) == wantFold {
					return v, true
				}
			}
		}
		return nil, false
	}

	if data, ok := lookupBlob(".gitignore"); ok {
		if int64(len(data)) > maxIgnoreFileBytes {
			return nil, fmt.Errorf("staged ignore file %q exceeds %d bytes", ".gitignore", maxIgnoreFileBytes)
		}
		if err := m.addPatterns("", strings.Split(string(data), "\n")); err != nil {
			return nil, err
		}
	}

	type nestedControl struct {
		norm string
		data []byte
	}
	var nested []nestedControl
	for k, v := range stagedControls {
		norm := normalizeSlashRel(k)
		if strings.HasSuffix(norm, "/.gitignore") || (ci && strings.HasSuffix(toLowerASCIIString(norm), "/.gitignore")) {
			nested = append(nested, nestedControl{norm: norm, data: v})
		}
	}
	sort.Slice(nested, func(i, j int) bool {
		di, dj := strings.Count(nested[i].norm, "/"), strings.Count(nested[j].norm, "/")
		if di != dj {
			return di < dj
		}
		return nested[i].norm < nested[j].norm
	})
	for _, item := range nested {
		norm, data := item.norm, item.data
		if int64(len(data)) > maxIgnoreFileBytes {
			return nil, fmt.Errorf("staged ignore file %q exceeds %d bytes", norm, maxIgnoreFileBytes)
		}
		basePrefix := path.Dir(norm)
		if basePrefix == "." {
			basePrefix = ""
		}
		if err := m.addPatterns(basePrefix, strings.Split(string(data), "\n")); err != nil {
			// Fail closed on malformed staged nested .gitignore so `kn check --staged --strict`
			// never silently excludes a subtree and exits 0.
			return nil, fmt.Errorf("parse staged ignore file %q: %w", norm, err)
		}
	}

	dotCfgData, hasDotCfg := lookupBlob(schema.BrainConfigRel(schema.DefaultBrainDir))
	legCfgData, hasLegCfg := lookupBlob(schema.BrainConfigRel(schema.LegacyBrainDir))
	_, hasDotIgn := lookupBlob(schema.BrainIgnoreRel(schema.DefaultBrainDir))
	_, hasLegIgn := lookupBlob(schema.BrainIgnoreRel(schema.LegacyBrainDir))
	if hasDotCfg && hasLegCfg {
		var dotMap, legMap map[string]any
		if yaml.Unmarshal(dotCfgData, &dotMap) == nil && schema.IsKeepNeuroConfigMap(dotMap) &&
			yaml.Unmarshal(legCfgData, &legMap) == nil && schema.IsKeepNeuroConfigMap(legMap) {
			return nil, schema.ErrAmbiguousBrainDir
		}
	}
	stagedBrainDir := schema.DefaultBrainDir
	if !hasDotCfg && !hasDotIgn && (hasLegCfg || hasLegIgn) {
		stagedBrainDir = schema.LegacyBrainDir
	}
	cfgRel := schema.BrainConfigRel(stagedBrainDir)
	if data, ok := lookupBlob(cfgRel); ok {
		if int64(len(data)) > 64<<10 {
			return nil, fmt.Errorf("staged %s exceeds %d bytes", cfgRel, 64<<10)
		}
		var cfg struct {
			Exclude []string `yaml:"exclude"`
		}
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("parse staged %s excludes: %w", cfgRel, err)
		}
		if len(cfg.Exclude) > 0 {
			if err := m.addTailPatterns("", cfg.Exclude); err != nil {
				return nil, err
			}
		}
	}

	ignRel := schema.BrainIgnoreRel(stagedBrainDir)
	if data, ok := lookupBlob(ignRel); ok {
		if int64(len(data)) > maxIgnoreFileBytes {
			return nil, fmt.Errorf("staged %s exceeds %d bytes", ignRel, maxIgnoreFileBytes)
		}
		if err := m.addTailPatterns("", strings.Split(string(data), "\n")); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// NewIgnoreMatcherForPaths builds a fast IgnoreMatcher for root without walking the full workspace,
// loading root rules plus any nested .gitignore files along the ancestor directories of relPaths.
func NewIgnoreMatcherForPaths(root string, relPaths []string) (*IgnoreMatcher, error) {
	rh, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer rh.Close()
	m, err := NewIgnoreMatcherForRoot(rh, root, relPaths)
	if err != nil {
		return nil, err
	}
	// Detach closed handle so later EnsurePath calls are no-ops.
	m.rootHandle = nil
	m.lazyNestedOK = false
	return m, nil
}

// NewIgnoreMatcherForRoot reuses an existing os.Root handle to check root rules and
// ancestor .gitignore files for relPaths with minimal syscalls and kernel containment.
// Callers may also call EnsurePath(relPath) lazily while rootHandle remains open.
func NewIgnoreMatcherForRoot(rootHandle *os.Root, root string, relPaths []string) (*IgnoreMatcher, error) {
	if rootHandle == nil {
		return NewIgnoreMatcherForPaths(root, relPaths)
	}
	ci := IsPathCaseInsensitive(root)
	defs := getDefaultIgnoreRules(ci)
	m := &IgnoreMatcher{
		rules:           make([]ignoreRule, len(defs), len(defs)+16),
		rootHandle:      rootHandle,
		loadedDirs:      map[string]bool{"": true, ".": true},
		loadedDirInfo:   map[string]os.FileInfo{},
		loadErrs:        map[string]error{},
		lazyNestedOK:    true,
		caseInsensitive: ci,
	}
	copy(m.rules, defs)
	if err := m.loadGitInfoExclude(root); err != nil {
		return nil, err
	}
	if err := m.loadIgnoreFileFromRoot(rootHandle, ".gitignore", "", false); err != nil {
		return nil, err
	}
	for _, raw := range relPaths {
		if err := m.EnsurePath(raw); err != nil {
			return nil, err
		}
	}
	if err := m.loadBrainIgnoreFiles(rootHandle, root); err != nil {
		return nil, err
	}
	return m, nil
}

// EnsureDirFromRoot loads .gitignore directly from an already-verified directory handle
// (dirRoot + dirFI) and binds the cache entry to that directory identity so an intervening
// directory swap fails closed instead of reusing rules from a different directory.
func (m *IgnoreMatcher) EnsureDirFromRoot(dirRoot *os.Root, dirFI os.FileInfo, dirRel string) error {
	if m == nil || !m.lazyNestedOK || dirRoot == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ensureDirLocked(dirRoot, dirFI, dirRel)
}

func (m *IgnoreMatcher) ensureDirLocked(dirRoot *os.Root, dirFI os.FileInfo, dirRel string) error {
	// Preserve trailing/leading whitespace, '\n', and POSIX literal backslashes so nested
	// .gitignore basePrefix matches Match() verbatim instead of silently drifting.
	anc := path.Clean(strings.Trim(filepath.ToSlash(dirRel), "/"))
	if anc == "" || anc == "." || anc == ".." || strings.HasPrefix(anc, "../") {
		return nil
	}
	ancKey := anc
	if m.caseInsensitive {
		ancKey = toLowerASCIIString(anc)
	}
	if prevErr, failed := m.loadErrs[ancKey]; failed {
		return prevErr
	}
	if m.loadedDirs[ancKey] {
		if prevFI, ok := m.loadedDirInfo[ancKey]; ok && dirFI != nil && !os.SameFile(prevFI, dirFI) {
			err := fmt.Errorf("%w: ignore directory identity changed for %q", ErrSymlinkPath, anc)
			if m.loadErrs == nil {
				m.loadErrs = map[string]error{}
			}
			m.loadErrs[ancKey] = err
			return err
		}
		if prevFI := m.loadedDirInfo[ancKey]; prevFI == nil && dirFI != nil {
			if m.loadedDirInfo == nil {
				m.loadedDirInfo = map[string]os.FileInfo{}
			}
			m.loadedDirInfo[ancKey] = dirFI
		}
		return nil
	}
	if err := m.loadIgnoreFileFromRoot(dirRoot, ".gitignore", anc, false); err != nil {
		if m.loadErrs == nil {
			m.loadErrs = map[string]error{}
		}
		m.loadErrs[ancKey] = err
		return err
	}
	if m.loadedDirs == nil {
		m.loadedDirs = map[string]bool{}
	}
	if m.loadedDirInfo == nil {
		m.loadedDirInfo = map[string]os.FileInfo{}
	}
	m.loadedDirs[ancKey] = true
	if dirFI != nil {
		m.loadedDirInfo[ancKey] = dirFI
	}
	return nil
}

// EnsurePath lazily loads any ancestor nested .gitignore files for relPath while preserving
// parent-before-child and root -> nested -> config.yaml -> brain/.brain-ignore precedence.
// Each ancestor directory is opened via os.Root.OpenRoot and verified against its Lstat identity.
func (m *IgnoreMatcher) EnsurePath(relPath string) error {
	if m == nil || !m.lazyNestedOK || m.rootHandle == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	raw := filepath.ToSlash(relPath)
	if raw == "" || strings.HasPrefix(raw, "/") || filepath.IsAbs(relPath) {
		return nil
	}
	p := path.Clean(strings.Trim(raw, "/"))
	if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return nil
	}
	ancs := ancestorDirs(p)
	if len(ancs) == 0 {
		return nil
	}
	allLoaded := true
	for _, anc := range ancs {
		ancKey := anc
		if m.caseInsensitive {
			ancKey = toLowerASCIIString(anc)
		}
		if prevErr, failed := m.loadErrs[ancKey]; failed {
			return prevErr
		}
		if !m.loadedDirs[ancKey] {
			allLoaded = false
		}
	}
	if allLoaded {
		return nil
	}
	curRoot := m.rootHandle
	var opened []*os.Root
	defer func() {
		for i := len(opened) - 1; i >= 0; i-- {
			_ = opened[i].Close()
		}
	}()
	for _, anc := range ancs {
		seg := path.Base(anc)
		ancKey := anc
		if m.caseInsensitive {
			ancKey = toLowerASCIIString(anc)
		}
		if prevErr, failed := m.loadErrs[ancKey]; failed {
			return prevErr
		}
		lfi, lerr := curRoot.Lstat(seg)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) || errors.Is(lerr, syscall.ENOTDIR) {
				return nil
			}
			m.loadErrs[ancKey] = lerr
			return lerr
		}
		if lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir() {
			return nil
		}
		nextRoot, oerr := curRoot.OpenRoot(seg)
		if oerr != nil {
			if errors.Is(oerr, os.ErrNotExist) || errors.Is(oerr, syscall.ENOTDIR) {
				return nil
			}
			m.loadErrs[ancKey] = oerr
			return oerr
		}
		opened = append(opened, nextRoot)
		ofi, serr := nextRoot.Stat(".")
		if serr != nil {
			m.loadErrs[ancKey] = serr
			return serr
		}
		if !ofi.IsDir() || !os.SameFile(lfi, ofi) {
			idErr := fmt.Errorf("%w: directory identity changed for %q", ErrSymlinkPath, anc)
			m.loadErrs[ancKey] = idErr
			return idErr
		}
		if err := m.ensureDirLocked(nextRoot, ofi, anc); err != nil {
			return err
		}
		curRoot = nextRoot
	}
	return nil
}

func readSmallFileFromRoot(rh *os.Root, relSlash string, maxBytes int64) ([]byte, bool, error) {
	norm := normalizeSlashRel(relSlash)
	if norm == "" || norm == "." || norm == ".." || strings.HasPrefix(norm, "../") {
		return nil, false, fmt.Errorf("invalid ignore control path %q", relSlash)
	}
	segs := strings.Split(norm, "/")
	curRoot := rh
	var opened []*os.Root
	defer func() {
		for i := len(opened) - 1; i >= 0; i-- {
			_ = opened[i].Close()
		}
	}()
	for i := 0; i < len(segs)-1; i++ {
		seg := segs[i]
		lfi, lerr := curRoot.Lstat(seg)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) || errors.Is(lerr, syscall.ENOTDIR) {
				return nil, false, nil
			}
			return nil, false, lerr
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			return nil, false, fmt.Errorf("%w: ignore control parent %q must not be a symlink", ErrSymlinkPath, seg)
		}
		if !lfi.IsDir() {
			// Non-symlink non-directory parent (e.g. a foreign regular file named "brain"):
			// equivalent to ENOTDIR, so no ignore control file exists beneath it.
			return nil, false, nil
		}
		nextRoot, oerr := curRoot.OpenRoot(seg)
		if oerr != nil {
			if errors.Is(oerr, os.ErrNotExist) || errors.Is(oerr, syscall.ENOTDIR) {
				return nil, false, nil
			}
			return nil, false, oerr
		}
		opened = append(opened, nextRoot)
		ofi, serr := nextRoot.Stat(".")
		if serr != nil {
			return nil, false, serr
		}
		if !ofi.IsDir() || !os.SameFile(lfi, ofi) {
			return nil, false, fmt.Errorf("%w: ignore control parent identity changed for %q", ErrSymlinkPath, seg)
		}
		curRoot = nextRoot
	}

	leaf := segs[len(segs)-1]
	lfi, lerr := curRoot.Lstat(leaf)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) || errors.Is(lerr, syscall.ENOTDIR) {
			return nil, false, nil
		}
		return nil, false, lerr
	}
	// Fail closed on symlinks (including dangling or in-root symlinks) and non-regular control files.
	if lfi.Mode()&os.ModeSymlink != 0 {
		return nil, false, fmt.Errorf("%w: ignore control file %q must not be a symlink", ErrSymlinkPath, relSlash)
	}
	if !lfi.Mode().IsRegular() {
		return nil, false, fmt.Errorf("ignore control file %q must be a regular file", relSlash)
	}
	if lfi.Size() > maxBytes {
		return nil, false, fmt.Errorf("ignore file %q exceeds %d bytes", relSlash, maxBytes)
	}
	f, err := curRoot.Open(leaf)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if !fi.Mode().IsRegular() || !os.SameFile(lfi, fi) {
		return nil, false, fmt.Errorf("ignore control file identity changed for %q", relSlash)
	}
	if fi.Size() > maxBytes {
		return nil, false, fmt.Errorf("ignore file %q exceeds %d bytes", relSlash, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > maxBytes {
		return nil, false, fmt.Errorf("ignore file %q exceeds %d bytes", relSlash, maxBytes)
	}
	return data, true, nil
}

func (m *IgnoreMatcher) loadIgnoreFileFromRoot(rh *os.Root, relSlash, basePrefix string, toTail bool) error {
	data, ok, err := readSmallFileFromRoot(rh, relSlash, maxIgnoreFileBytes)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if toTail {
		return m.addTailPatterns(basePrefix, strings.Split(string(data), "\n"))
	}
	return m.addPatterns(basePrefix, strings.Split(string(data), "\n"))
}

func resolveIgnoreBrainDirFromRoot(rh *os.Root, root string) (string, error) {
	// Reject ambiguous dual KeepNeuro directories fail-closed.
	dir, err := schema.ResolveBrainDir(root)
	if err != nil {
		return "", err
	}
	// If .brain/ has config.yaml or .brain-ignore (even malformed), prefer .brain/.
	if hasIgnoreControlUnderRoot(rh, schema.DefaultBrainDir) {
		return schema.DefaultBrainDir, nil
	}
	// Otherwise if legacy brain/ has config.yaml or .brain-ignore, honor it cleanly.
	if hasIgnoreControlUnderRoot(rh, schema.LegacyBrainDir) {
		return schema.LegacyBrainDir, nil
	}
	return dir, nil
}

func hasIgnoreControlUnderRoot(rh *os.Root, dirName string) bool {
	if rh == nil {
		return false
	}
	if fi, err := rh.Lstat(dirName); err != nil || (!fi.IsDir() && fi.Mode()&os.ModeSymlink == 0) {
		return false
	} else if fi.Mode()&os.ModeSymlink != 0 {
		return true // surface symlink error fail-closed during load
	}
	for _, rel := range []string{schema.BrainConfigRel(dirName), schema.BrainIgnoreRel(dirName)} {
		if _, err := rh.Lstat(rel); err == nil {
			return true
		}
	}
	return false
}

// Read live exclusions through the directory handle on every search. In
// the default layout the same bytes also establish the v2 marker. Retain
// full discovery for dual, legacy, marker-only or unrecognized layouts.
func readBrainIgnoreConfig(rh *os.Root, root string) (string, []byte, error) {
	const dir = schema.DefaultBrainDir
	if _, err := rh.Lstat(schema.LegacyBrainDir); errors.Is(err, os.ErrNotExist) {
		if _, err := rh.Lstat(dir + "/.keepneuro-v2"); errors.Is(err, os.ErrNotExist) {
			data, ok, err := readSmallFileFromRoot(rh, schema.BrainConfigRel(dir), 64<<10)
			if err != nil {
				return "", nil, err
			}
			var top map[string]any
			if ok && yaml.Unmarshal(data, &top) == nil && schema.IsKeepNeuroConfigMap(top) {
				return dir, data, nil
			}
		}
	}
	brainDir, err := resolveIgnoreBrainDirFromRoot(rh, root)
	if err != nil {
		return "", nil, err
	}
	data, _, err := readSmallFileFromRoot(rh, schema.BrainConfigRel(brainDir), 64<<10)
	return brainDir, data, err
}

func (m *IgnoreMatcher) loadBrainIgnoreFiles(rh *os.Root, root string) error {
	brainDir, data, err := readBrainIgnoreConfig(rh, root)
	if err != nil {
		return fmt.Errorf("read ignore configuration: %w", err)
	}
	var cfg struct {
		Exclude []string `yaml:"exclude"`
	}
	if len(data) > 0 {
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return fmt.Errorf("parse %s excludes: %w", schema.BrainConfigRel(brainDir), err)
		}
	}
	if len(cfg.Exclude) > 0 {
		if err := m.addTailPatterns("", cfg.Exclude); err != nil {
			return err
		}
	}
	return m.loadIgnoreFileFromRoot(rh, schema.BrainIgnoreRel(brainDir), "", true)
}

func (m *IgnoreMatcher) loadGitInfoExclude(root string) error {
	data, found, err := readVerifiedGitInfoExclude(root)
	if err != nil {
		return err
	}
	if !found {
		m.gitExcludeSig = ""
		return nil
	}
	sum := sha256.Sum256(data)
	m.gitExcludeSig = hex.EncodeToString(sum[:])
	cleaned := stripManagedKeepNeuroExcludeBlocks(string(data))
	return m.addPatterns("", strings.Split(cleaned, "\n"))
}

// GitInfoExcludeSignature returns the exact SHA-256 signature of the <commonGitDir>/info/exclude
// bytes loaded into this IgnoreMatcher (or "" when absent), avoiding double-read TOCTOU mismatches.
func (m *IgnoreMatcher) GitInfoExcludeSignature() string {
	if m == nil {
		return ""
	}
	return m.gitExcludeSig
}

// GitInfoExcludeSignature returns a deterministic signature for <commonGitDir>/info/exclude
// so incremental sync paths detect edits or removals of repo-local git excludes.
// Returns "" when no verified git exclude file exists, or "err" when unreadable/unsafe.
func GitInfoExcludeSignature(root string) string {
	data, found, err := readVerifiedGitInfoExclude(root)
	if err != nil {
		return "err"
	}
	if !found {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func readVerifiedGitInfoExclude(root string) ([]byte, bool, error) {
	if strings.TrimSpace(root) == "" {
		return nil, false, nil
	}
	_, infoRoot, _, closeFn, err := OpenVerifiedGitInfoRoot(root, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer closeFn()
	data, ok, rerr := readSmallFileFromRoot(infoRoot, "exclude", maxIgnoreFileBytes)
	if rerr != nil {
		return nil, false, fmt.Errorf("read .git/info/exclude: %w", rerr)
	}
	if ok && len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		data = data[3:]
	}
	return data, ok, nil
}

const (
	// GitExcludeBlockStartPrefix and GitExcludeBlockEndPrefix delimit KeepNeuro --local blocks
	// inside <gitCommonDir>/info/exclude. Every block uses symmetric suffixes (`:<projectID>`).
	GitExcludeBlockStartPrefix = "# BEGIN keepneuro-v2"
	GitExcludeBlockEndPrefix   = "# END keepneuro-v2"
	// GitExcludeNoTrailingNLTag is an internal comment line stored INSIDE a managed block when
	// the pre-existing exclude file ended without a trailing newline, enabling lossless teardown
	// regardless of multi-worktree removal order without altering block marker symmetry.
	GitExcludeNoTrailingNLTag = "# keepneuro:no-trailing-nl"
)

// GitExcludeMarkers returns the canonical symmetric start/end markers for projectID.
func GitExcludeMarkers(projectID string) (string, string) {
	return GitExcludeBlockStartPrefix + ":" + projectID, GitExcludeBlockEndPrefix + ":" + projectID
}

type gitExcludeSpan struct {
	suffix   string
	startIdx int
	endIdx   int
}

// scanGitExcludeBlocks is the single shared parser for KeepNeuro-managed blocks inside
// <gitCommonDir>/info/exclude. Any unclosed BEGIN is discarded immediately if a nested BEGIN
// appears before its matching END so malformed blocks can never swallow intervening user rules.
func scanGitExcludeBlocks(content string) []gitExcludeSpan {
	var spans []gitExcludeSpan
	offset := 0
	openIdx := -1
	openSuffix := ""
	for offset <= len(content) {
		nl := strings.IndexByte(content[offset:], '\n')
		var line string
		var nextOffset int
		if nl < 0 {
			line = content[offset:]
			nextOffset = len(content) + 1
		} else {
			line = content[offset : offset+nl]
			nextOffset = offset + nl + 1
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, GitExcludeBlockStartPrefix) {
			suffix := strings.TrimPrefix(trimmed, GitExcludeBlockStartPrefix)
			if suffix == "" || strings.HasPrefix(suffix, ":") {
				// Reset any unclosed prior BEGIN so nested/malformed markers never swallow user lines.
				openIdx = offset
				openSuffix = suffix
				offset = nextOffset
				continue
			}
		}
		if openIdx >= 0 && trimmed == GitExcludeBlockEndPrefix+openSuffix {
			eIdx := offset + len(line)
			if strings.HasSuffix(line, "\r") {
				eIdx--
			}
			spans = append(spans, gitExcludeSpan{suffix: openSuffix, startIdx: openIdx, endIdx: eIdx})
			openIdx = -1
			openSuffix = ""
		}
		offset = nextOffset
	}
	return spans
}

// FindGitExcludeBlock locates the exact byte range [startIdx, endIdx) of a balanced managed
// block for projectID inside content using the shared line-anchored scanner.
func FindGitExcludeBlock(content, projectID string) (startIdx, endIdx int, ok bool) {
	wantSuffix := ":" + projectID
	for _, sp := range scanGitExcludeBlocks(content) {
		if sp.suffix == wantSuffix {
			return sp.startIdx, sp.endIdx, true
		}
	}
	return -1, -1, false
}

// stripManagedKeepNeuroExcludeBlocks omits ONLY balanced KeepNeuro --local marker blocks
// (`# BEGIN keepneuro-v2[:<id>]` ... matching `# END keepneuro-v2[:<id>]`) using the exact same
// scanner as FindGitExcludeBlock so `kn init --local` never self-ignores `brain/`.
func stripManagedKeepNeuroExcludeBlocks(content string) string {
	spans := scanGitExcludeBlocks(content)
	if len(spans) == 0 {
		return content
	}
	var b strings.Builder
	b.Grow(len(content))
	pos := 0
	for _, sp := range spans {
		if sp.startIdx > pos {
			b.WriteString(content[pos:sp.startIdx])
		}
		end := sp.endIdx
		if strings.HasPrefix(content[end:], "\r\n") {
			end += 2
		} else if strings.HasPrefix(content[end:], "\n") {
			end++
		}
		pos = end
	}
	if pos < len(content) {
		b.WriteString(content[pos:])
	}
	return b.String()
}

func (m *IgnoreMatcher) loadNestedGitignores(root string) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == "." {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if !d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || m.matchDirForNestedWalk(relSlash) {
			return filepath.SkipDir
		}
		// Load this directory's .gitignore immediately upon entry so parent rules ALWAYS
		// precede child rules regardless of sibling directory lexical ordering (e.g. !dir vs .gitignore).
		giPath := filepath.Join(p, ".gitignore")
		if fi, lerr := os.Lstat(giPath); lerr == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
				// Fail closed on symlink/special .gitignore by excluding this subtree permanently.
				if m.loadErrs == nil {
					m.loadErrs = map[string]error{}
				}
				m.loadErrs[relSlash] = fmt.Errorf("nested %s/.gitignore must be a regular non-symlink file", relSlash)
				_ = m.addPatterns("", []string{"/" + relSlash + "/"})
				return filepath.SkipDir
			}
			if err := m.loadIgnoreFile(root, filepath.Join(rel, ".gitignore"), relSlash); err != nil {
				// Fail closed on oversized/unreadable/malformed nested .gitignore by excluding this subtree permanently.
				if m.loadErrs == nil {
					m.loadErrs = map[string]error{}
				}
				m.loadErrs[relSlash] = err
				_ = m.addPatterns("", []string{"/" + relSlash + "/"})
				return filepath.SkipDir
			}
		}
		return nil
	})
}

func (m *IgnoreMatcher) loadIgnoreFile(root, rel, basePrefix string) error {
	return m.loadIgnoreFileWithTail(root, rel, basePrefix, false)
}

func (m *IgnoreMatcher) loadIgnoreFileWithTail(root, rel, basePrefix string, toTail bool) error {
	if parent := filepath.Dir(rel); parent != "." {
		safeParent, err := security.SafeJoin(root, parent)
		if err != nil {
			return fmt.Errorf("resolve ignore dir %q: %w", parent, err)
		}
		fi, err := os.Stat(safeParent)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || (err == nil && !fi.IsDir()) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("stat ignore dir %q: %w", parent, err)
		}
	}
	safePath, err := security.SafeJoin(root, rel)
	if err != nil {
		return fmt.Errorf("resolve ignore file %q: %w", rel, err)
	}
	f, err := os.Open(safePath)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read ignore file %q: %w", rel, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxIgnoreFileBytes+1))
	if err != nil {
		return fmt.Errorf("read ignore file %q: %w", rel, err)
	}
	if len(data) > maxIgnoreFileBytes {
		return fmt.Errorf("ignore file %q exceeds %d bytes", rel, maxIgnoreFileBytes)
	}
	lines := strings.Split(string(data), "\n")
	if toTail {
		return m.addTailPatterns(basePrefix, lines)
	}
	return m.addPatterns(basePrefix, lines)
}

func (m *IgnoreMatcher) loadConfigExcludes(root string) error {
	brainDir, berr := schema.ResolveBrainDir(root)
	if berr != nil {
		return berr
	}
	safeBrain, err := security.SafeJoin(root, brainDir)
	if err != nil {
		return fmt.Errorf("resolve %s dir: %w", brainDir, err)
	}
	bfi, err := os.Lstat(safeBrain)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s dir: %w", brainDir, err)
	}
	if bfi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s directory must not be a symlink", brainDir)
	}
	if !bfi.IsDir() {
		return nil
	}
	cfgRel := schema.BrainConfigRel(brainDir)
	safeCfg, err := security.SafeJoin(root, filepath.Join(brainDir, "config.yaml"))
	if err != nil {
		return fmt.Errorf("resolve %s: %w", cfgRel, err)
	}
	fi, err := os.Lstat(safeCfg)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s: %w", cfgRel, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return fmt.Errorf("%s must be a regular non-symlink file", cfgRel)
	}
	if fi.Size() > 64<<10 {
		return fmt.Errorf("%s exceeds %d bytes", cfgRel, 64<<10)
	}
	f, err := os.Open(safeCfg)
	if err != nil {
		return fmt.Errorf("open %s: %w", cfgRel, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (64<<10)+1))
	if err != nil {
		return fmt.Errorf("read %s: %w", cfgRel, err)
	}
	if len(data) > 64<<10 {
		return fmt.Errorf("%s exceeds %d bytes", cfgRel, 64<<10)
	}
	var cfg struct {
		Exclude []string `yaml:"exclude"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("parse %s excludes: %w", cfgRel, err)
	}
	if len(cfg.Exclude) == 0 {
		return nil
	}
	return m.addTailPatterns("", cfg.Exclude)
}

func (m *IgnoreMatcher) addPatterns(basePrefix string, lines []string) error {
	if m.caseInsensitive {
		basePrefix = toLowerASCIIString(basePrefix)
	}
	for i, raw := range lines {
		if i == 0 {
			// Match Git: ignore a leading UTF-8 BOM on the first line of ignore files.
			raw = strings.TrimPrefix(raw, "\uFEFF")
		}
		r, ok, err := parseIgnoreLine(raw, m.caseInsensitive)
		if err != nil {
			return err
		}
		if ok {
			r.basePrefix = basePrefix
			m.rules = append(m.rules, r)
		}
	}
	return nil
}

func (m *IgnoreMatcher) addTailPatterns(basePrefix string, lines []string) error {
	if m.caseInsensitive {
		basePrefix = toLowerASCIIString(basePrefix)
	}
	for i, raw := range lines {
		if i == 0 {
			raw = strings.TrimPrefix(raw, "\uFEFF")
		}
		r, ok, err := parseIgnoreLine(raw, m.caseInsensitive)
		if err != nil {
			return err
		}
		if ok {
			r.basePrefix = basePrefix
			m.tailRules = append(m.tailRules, r)
		}
	}
	return nil
}

func trimTrailingUnescapedSpaces(s string) string {
	end := len(s)
	// Per gitignore(5), only unescaped trailing ASCII spaces (' ') are trimmed; trailing tabs ('\t') are literal.
	for end > 0 && s[end-1] == ' ' {
		bs := 0
		for i := end - 2; i >= 0 && s[i] == '\\'; i-- {
			bs++
		}
		if bs%2 == 1 {
			break
		}
		end--
	}
	return s[:end]
}

func hasUnescapedGlobMeta(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '*' || s[i] == '?' || s[i] == '[' {
			return true
		}
	}
	return false
}

func unescapeGitignore(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func parseIgnoreLine(raw string, caseInsensitive bool) (ignoreRule, bool, error) {
	line := trimTrailingUnescapedSpaces(strings.TrimSuffix(raw, "\r"))
	if line == "" || strings.HasPrefix(line, "#") {
		return ignoreRule{}, false, nil
	}
	var r ignoreRule
	if strings.HasPrefix(line, `\!`) || strings.HasPrefix(line, `\#`) {
		line = line[1:]
	} else if strings.HasPrefix(line, "!") {
		r.negated = true
		line = line[1:]
	}
	if strings.HasSuffix(line, "/") {
		r.dirOnly = true
		line = strings.TrimRight(line, "/")
	}
	if strings.HasPrefix(line, "/") {
		r.anchored = true
		line = strings.TrimLeft(line, "/")
	}
	if line == "" {
		return ignoreRule{}, false, nil
	}
	if strings.Contains(line, "/") {
		r.anchored = true
	}
	rawGlob := line
	if caseInsensitive {
		// Git wildmatch WM_CASEFOLD performs byte-preserving ASCII case folding only (never
		// collapsing 3-byte UTF-8 runes like Kelvin sign U+212A into 1-byte 'k').
		// Keep rawGlob untouched for bracket-range compilation (e.g. `[A-z]` includes `_`).
		line = toLowerASCIIString(line)
	}
	r.rawPattern = line
	if !r.negated && !r.dirOnly && strings.HasSuffix(line, "/**") {
		base := strings.TrimSuffix(line, "/**")
		if base != "" && !hasUnescapedGlobMeta(base) {
			r.treePrefix = unescapeGitignore(base)
		}
	}
	if line == "*" && !r.anchored {
		r.matchAll = true
		return r, true, nil
	}
	if !hasUnescapedGlobMeta(line) {
		r.exact = unescapeGitignore(line)
		return r, true, nil
	}
	if !strings.ContainsRune(line, '\\') {
		if len(line) > 1 && strings.HasPrefix(line, "*") && !strings.ContainsAny(line[1:], "*?[/") && !r.anchored {
			r.suffix = line[1:]
			return r, true, nil
		}
		if len(line) > 1 && strings.HasSuffix(line, "*") && !strings.ContainsAny(line[:len(line)-1], "*?[/") && !r.anchored {
			r.prefix = line[:len(line)-1]
			return r, true, nil
		}
		if !r.anchored && !strings.ContainsAny(line, "?[/") {
			if star := strings.IndexByte(line, '*'); star > 0 && star < len(line)-1 && strings.IndexByte(line[star+1:], '*') < 0 {
				r.prefix = line[:star]
				r.suffix = line[star+1:]
				return r, true, nil
			}
		}
	}
	gm, err := compileGlobMatcher(rawGlob, caseInsensitive)
	if err != nil {
		return ignoreRule{}, false, fmt.Errorf("invalid ignore glob %q: %w", raw, err)
	}
	r.glob = gm
	return r, true, nil
}

func countStars(s string, pos int) int {
	n := 0
	for pos+n < len(s) && s[pos+n] == '*' {
		n++
	}
	return n
}

type globStateKind uint8

const (
	globLit globStateKind = iota
	globAnySeg
	globClass
	globStarSeg
	globStarAll
	globDirPrefixStart
	globDirPrefixBody
)

type globState struct {
	kind     globStateKind
	lit      byte
	classIdx int
}

// globMatcher is a byte-oriented NFA matching Git wildmatch(3) / gitignore(5) semantics
// byte-for-byte on both ASCII and multi-byte UTF-8 paths in linear O(len(text)*len(states)) time.
type globMatcher struct {
	states          []globState
	classes         [][256]bool
	caseInsensitive bool
}

func toLowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b - 'A' + 'a'
	}
	return b
}

func toLowerASCIIString(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			buf := []byte(s)
			for j := i; j < len(buf); j++ {
				if buf[j] >= 'A' && buf[j] <= 'Z' {
					buf[j] = buf[j] - 'A' + 'a'
				}
			}
			return string(buf)
		}
	}
	return s
}

func (g *globMatcher) MatchString(text string) bool {
	if g == nil {
		return false
	}
	n := len(g.states)
	if n < 64 {
		return g.matchFast64(text)
	}
	return g.matchSlice(text)
}

func (g *globMatcher) matchFast64(text string) bool {
	n := len(g.states)
	acceptBit := uint64(1) << uint(n)
	closeEps := func(mask uint64) uint64 {
		for i := 0; i < n; i++ {
			if mask&(uint64(1)<<uint(i)) == 0 {
				continue
			}
			switch g.states[i].kind {
			case globStarSeg, globStarAll:
				mask |= uint64(1) << uint(i+1)
			case globDirPrefixStart:
				mask |= uint64(1) << uint(i+2)
			}
		}
		return mask
	}
	cur := closeEps(1)
	for pos := 0; pos < len(text); pos++ {
		if cur == 0 {
			return false
		}
		b := text[pos]
		var next uint64
		for i := 0; i < n; i++ {
			if cur&(uint64(1)<<uint(i)) == 0 {
				continue
			}
			st := g.states[i]
			switch st.kind {
			case globLit:
				if b == st.lit || (g.caseInsensitive && toLowerASCII(b) == toLowerASCII(st.lit)) {
					next |= uint64(1) << uint(i+1)
				}
			case globAnySeg:
				if b != '/' {
					next |= uint64(1) << uint(i+1)
				}
			case globClass:
				if g.classes[st.classIdx][b] {
					next |= uint64(1) << uint(i+1)
				}
			case globStarSeg:
				if b != '/' {
					next |= uint64(1) << uint(i)
				}
			case globStarAll:
				next |= uint64(1) << uint(i)
			case globDirPrefixStart:
				next |= uint64(1) << uint(i+1)
			case globDirPrefixBody:
				next |= uint64(1) << uint(i)
				if b == '/' {
					next |= uint64(1) << uint(i+1)
				}
			}
		}
		cur = closeEps(next)
	}
	return cur&acceptBit != 0
}

func (g *globMatcher) matchSlice(text string) bool {
	n := len(g.states)
	cur := make([]bool, n+1)
	next := make([]bool, n+1)
	closeEps := func(arr []bool) {
		for i := 0; i < n; i++ {
			if !arr[i] {
				continue
			}
			switch g.states[i].kind {
			case globStarSeg, globStarAll:
				arr[i+1] = true
			case globDirPrefixStart:
				arr[i+2] = true
			}
		}
	}
	cur[0] = true
	closeEps(cur)
	for pos := 0; pos < len(text); pos++ {
		clear(next)
		anyActive := false
		b := text[pos]
		for i := 0; i < n; i++ {
			if !cur[i] {
				continue
			}
			st := g.states[i]
			switch st.kind {
			case globLit:
				if b == st.lit || (g.caseInsensitive && toLowerASCII(b) == toLowerASCII(st.lit)) {
					next[i+1] = true
					anyActive = true
				}
			case globAnySeg:
				if b != '/' {
					next[i+1] = true
					anyActive = true
				}
			case globClass:
				if g.classes[st.classIdx][b] {
					next[i+1] = true
					anyActive = true
				}
			case globStarSeg:
				if b != '/' {
					next[i] = true
					anyActive = true
				}
			case globStarAll:
				next[i] = true
				anyActive = true
			case globDirPrefixStart:
				next[i+1] = true
				anyActive = true
			case globDirPrefixBody:
				next[i] = true
				anyActive = true
				if b == '/' {
					next[i+1] = true
				}
			}
		}
		if !anyActive {
			return false
		}
		closeEps(next)
		cur, next = next, cur
	}
	return cur[n]
}

func compileGlobMatcher(pattern string, caseInsensitive bool) (*globMatcher, error) {
	g := &globMatcher{caseInsensitive: caseInsensitive}
	for i := 0; i < len(pattern); {
		switch {
		case pattern[i] == '\\' && i+1 < len(pattern):
			g.states = append(g.states, globState{kind: globLit, lit: pattern[i+1]})
			i += 2
		case (i == 0 || pattern[i-1] == '/') && countStars(pattern, i) >= 2 && i+countStars(pattern, i) < len(pattern) && pattern[i+countStars(pattern, i)] == '/':
			// Git wildmatch: a path segment consisting solely of >=2 '*' (`**/`, `***/`, ...) crosses '/'.
			g.states = append(g.states, globState{kind: globDirPrefixStart}, globState{kind: globDirPrefixBody})
			i += countStars(pattern, i) + 1
		case pattern[i] == '/' && countStars(pattern, i+1) >= 2 && i+1+countStars(pattern, i+1) < len(pattern) && pattern[i+1+countStars(pattern, i+1)] == '/':
			// Git wildmatch: mid-path segment consisting solely of >=2 '*' (`/**/`, `/***/`, ...) crosses '/'.
			g.states = append(g.states, globState{kind: globLit, lit: '/'}, globState{kind: globDirPrefixStart}, globState{kind: globDirPrefixBody})
			i += countStars(pattern, i+1) + 2
		case pattern[i] == '/' && countStars(pattern, i+1) >= 2 && i+1+countStars(pattern, i+1) == len(pattern):
			// Git wildmatch: trailing segment consisting solely of >=2 '*' (`/**`, `/***`, ...) matches subtree.
			g.states = append(g.states, globState{kind: globLit, lit: '/'}, globState{kind: globStarAll})
			i = len(pattern)
		case i == 0 && countStars(pattern, 0) >= 2 && countStars(pattern, 0) == len(pattern):
			// Git wildmatch: standalone `**`, `***`, ...
			g.states = append(g.states, globState{kind: globStarAll})
			i = len(pattern)
		case pattern[i] == '*':
			g.states = append(g.states, globState{kind: globStarSeg})
			i++
		case pattern[i] == '?':
			g.states = append(g.states, globState{kind: globAnySeg})
			i++
		case pattern[i] == '[':
			// Scan forward respecting backslash-escaped bytes (e.g. `[\]]`), POSIX `[:...:]`, and leading `]`.
			closeIdx := -1
			j := i + 1
			if j < len(pattern) && (pattern[j] == '!' || pattern[j] == '^') {
				j++
			}
			if j < len(pattern) && pattern[j] == ']' {
				j++
			}
			for ; j < len(pattern); j++ {
				if pattern[j] == '\\' && j+1 < len(pattern) {
					j++
					continue
				}
				if pattern[j] == '[' && j+1 < len(pattern) && pattern[j+1] == ':' {
					if endRel := strings.Index(pattern[j+2:], ":]"); endRel >= 0 {
						j = j + 2 + endRel + 1
						continue
					}
				}
				if pattern[j] == ']' {
					closeIdx = j
					break
				}
			}
			if closeIdx < 0 {
				g.states = append(g.states, globState{kind: globLit, lit: '['})
				i++
				continue
			}
			bm, err := parseGlobCharClass(pattern[i+1:closeIdx], caseInsensitive)
			if err != nil {
				return nil, err
			}
			classIdx := len(g.classes)
			g.classes = append(g.classes, bm)
			g.states = append(g.states, globState{kind: globClass, classIdx: classIdx})
			i = closeIdx + 1
		default:
			g.states = append(g.states, globState{kind: globLit, lit: pattern[i]})
			i++
		}
	}
	return g, nil
}

func fillPOSIXClass(bm *[256]bool, name string) bool {
	setRange := func(lo, hi byte) {
		for c := int(lo); c <= int(hi); c++ {
			bm[c] = true
		}
	}
	switch name {
	case "alnum":
		setRange('0', '9')
		setRange('A', 'Z')
		setRange('a', 'z')
	case "alpha":
		setRange('A', 'Z')
		setRange('a', 'z')
	case "ascii":
		setRange(0x00, 0x7f)
	case "blank":
		bm[' '] = true
		bm['\t'] = true
	case "cntrl":
		setRange(0x00, 0x1f)
		bm[0x7f] = true
	case "digit":
		setRange('0', '9')
	case "graph":
		setRange(0x21, 0x7e)
	case "lower":
		setRange('a', 'z')
	case "print":
		setRange(0x20, 0x7e)
	case "punct":
		setRange(0x21, 0x2f)
		setRange(0x3a, 0x40)
		setRange(0x5b, 0x60)
		setRange(0x7b, 0x7e)
	case "space":
		for _, c := range []byte{' ', '\t', '\n', '\v', '\f', '\r'} {
			bm[c] = true
		}
	case "upper":
		setRange('A', 'Z')
	case "word":
		setRange('0', '9')
		setRange('A', 'Z')
		setRange('a', 'z')
		bm['_'] = true
	case "xdigit":
		setRange('0', '9')
		setRange('A', 'F')
		setRange('a', 'f')
	default:
		return false
	}
	return true
}

func parseGlobCharClass(cls string, caseInsensitive bool) ([256]bool, error) {
	var bm [256]bool
	negated := false
	k := 0
	if len(cls) > 0 && (cls[0] == '!' || cls[0] == '^') {
		negated = true
		k = 1
	}
	readLit := func(pos int) (byte, int) {
		if cls[pos] == '\\' && pos+1 < len(cls) {
			return cls[pos+1], pos + 2
		}
		return cls[pos], pos + 1
	}
	for k < len(cls) {
		if cls[k] == '[' && k+1 < len(cls) && cls[k+1] == ':' {
			if endRel := strings.Index(cls[k+2:], ":]"); endRel >= 0 {
				name := cls[k+2 : k+2+endRel]
				if endRel == 0 || !fillPOSIXClass(&bm, name) {
					return bm, fmt.Errorf("invalid POSIX character class: [:%s:]", name)
				}
				k += 2 + endRel + 2
				continue
			}
		}
		lo, next := readLit(k)
		if next+1 < len(cls) && cls[next] == '-' {
			hi, after := readLit(next + 1)
			if lo > hi {
				return bm, fmt.Errorf("invalid character class range: %c-%c", lo, hi)
			}
			for c := int(lo); c <= int(hi); c++ {
				bm[c] = true
			}
			k = after
			continue
		}
		bm[lo] = true
		k = next
	}
	if caseInsensitive {
		for c := byte('a'); c <= 'z'; c++ {
			u := c - 'a' + 'A'
			if bm[c] || bm[u] {
				bm[c] = true
				bm[u] = true
			}
		}
	}
	if negated {
		for c := 0; c < 256; c++ {
			bm[c] = !bm[c]
		}
	}
	// fnmatch(3) FNM_PATHNAME / gitignore(5): bracket expressions NEVER match '/'.
	bm['/'] = false
	return bm, nil
}

// Match returns true if relPath or any of its ancestor directories is ignored.
// Backslashes are normalized to '/' on Windows while preserving literal '\' in POSIX filenames.
func (m *IgnoreMatcher) Match(relPath string, isDir bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := filepath.ToSlash(relPath)
	for strings.HasPrefix(p, "./") {
		p = p[2:]
	}
	p = path.Clean(strings.Trim(p, "/"))
	if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return false
	}
	// Hard-exclude per-project local runtime storage (.brain/.local/), Obsidian vault settings
	// (.brain/.obsidian/), and generated Obsidian navigation hub (.brain/_kn_map.md):
	// never re-openable via negation rules in .gitignore or .brain-ignore.
	if schema.IsAnyBrainLocalPath(p) || schema.IsAnyBrainObsidianPath(p) || schema.IsAnyBrainObsidianMapPath(p) {
		return true
	}
	if m.caseInsensitive {
		p = toLowerASCIIString(p)
	}
	// Fail closed for any subtree whose nested .gitignore failed to load or parse:
	// later negation rules must never re-open a failed subtree.
	for failedDir := range m.loadErrs {
		fd := failedDir
		if m.caseInsensitive {
			fd = toLowerASCIIString(fd)
		}
		if fd != "" && (p == fd || strings.HasPrefix(p, fd+"/")) {
			return true
		}
	}

	for _, a := range ancestorDirs(p) {
		if m.matchSingle(a, true, false) {
			return true
		}
	}
	return m.matchSingle(p, isDir, true)
}

// MatchDirForDescent reports whether directory relPath is genuinely excluded by a directory
// ignore rule (ignoring the treePrefix SkipDir shortcut used only for full-tree pruning),
// so callers descending toward a specific file still load nested `.gitignore` negations
// such as `!keep.md` under `/docs/private/**`.
func (m *IgnoreMatcher) MatchDirForDescent(relPath string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.matchDirForNestedWalk(relPath)
}

// matchDirForNestedWalk reports whether directory relPath is genuinely excluded (ignoring the
// `treePrefix` `/**` SkipDir shortcut) so loadNestedGitignores still descends into directories
// matched only by `<dir>/**` to discover nested `.gitignore` negation rules (e.g. `!keep.md`).
func (m *IgnoreMatcher) matchDirForNestedWalk(relPath string) bool {
	p := filepath.ToSlash(relPath)
	for strings.HasPrefix(p, "./") {
		p = p[2:]
	}
	p = path.Clean(strings.Trim(p, "/"))
	if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return false
	}
	// Hard-exclude per-project local runtime storage (.brain/.local/), Obsidian vault settings
	// (.brain/.obsidian/), and generated Obsidian navigation hub (.brain/_kn_map.md):
	// never re-openable via negation rules in .gitignore or .brain-ignore.
	if schema.IsAnyBrainLocalPath(p) || schema.IsAnyBrainObsidianPath(p) || schema.IsAnyBrainObsidianMapPath(p) {
		return true
	}
	if m.caseInsensitive {
		p = toLowerASCIIString(p)
	}
	for failedDir := range m.loadErrs {
		fd := failedDir
		if m.caseInsensitive {
			fd = toLowerASCIIString(fd)
		}
		if fd != "" && (p == fd || strings.HasPrefix(p, fd+"/")) {
			return true
		}
	}
	for _, a := range ancestorDirs(p) {
		if m.matchSingle(a, true, false) {
			return true
		}
	}
	return m.matchSingle(p, true, false)
}

func (m *IgnoreMatcher) matchSingle(p string, isDir bool, allowTreePrefixSkip bool) bool {
	ignored := false
	eval := func(rules []ignoreRule, tail []ignoreRule) {
		for idx, r := range rules {
			if r.dirOnly && !isDir {
				continue
			}
			rel := p
			if r.basePrefix != "" {
				prefix := r.basePrefix + "/"
				if !strings.HasPrefix(p, prefix) {
					continue
				}
				rel = p[len(prefix):]
			}
			target := path.Base(rel)
			if r.anchored {
				target = rel
			}
			var matched bool
			switch {
			case r.matchAll:
				matched = target != "" && !strings.Contains(target, "/")
			case r.exact != "":
				matched = target == r.exact
			case r.prefix != "" && r.suffix != "":
				matched = len(target) >= len(r.prefix)+len(r.suffix) && strings.HasPrefix(target, r.prefix) && strings.HasSuffix(target, r.suffix)
			case r.suffix != "":
				matched = strings.HasSuffix(target, r.suffix)
			case r.prefix != "":
				matched = strings.HasPrefix(target, r.prefix)
			case r.glob != nil:
				matched = r.glob.MatchString(target)
				if !matched && allowTreePrefixSkip && isDir && r.treePrefix != "" && target == r.treePrefix {
					if !hasLaterNegationUnder(p, rules[idx+1:]) && !hasLaterNegationUnder(p, tail) {
						matched = true
					}
				}
			}
			if matched {
				ignored = !r.negated
			}
		}
	}
	eval(m.rules, m.tailRules)
	if len(m.tailRules) > 0 {
		eval(m.tailRules, nil)
	}
	return ignored
}

func hasLaterNegationUnder(dirSlash string, later []ignoreRule) bool {
	if len(later) == 0 {
		return false
	}
	dirPrefix := dirSlash + "/"
	for _, r := range later {
		if !r.negated {
			continue
		}
		// Any unanchored negation or negation inside/matching this directory could un-ignore a descendant.
		if !r.anchored {
			return true
		}
		pat := r.rawPattern
		if r.basePrefix != "" {
			pat = r.basePrefix + "/" + pat
		}
		// Any negation containing glob metacharacters (`*`, `?`, `[...]` e.g. `!/docs/privat[e]/keep.md`)
		// could match a descendant under dirSlash, so disable the treePrefix SkipDir shortcut conservatively.
		if hasUnescapedGlobMeta(pat) {
			return true
		}
		lit := unescapeGitignore(pat)
		if lit == dirSlash || strings.HasPrefix(lit, dirPrefix) || strings.HasPrefix(dirPrefix, lit+"/") {
			return true
		}
	}
	return false
}

func ancestorDirs(p string) []string {
	var out []string
	for i := 0; i < len(p); i++ {
		if p[i] == '/' {
			out = append(out, p[:i])
		}
	}
	return out
}
