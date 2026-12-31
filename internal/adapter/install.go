package adapter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
	"github.com/ilkerkarakaya/keepneuro/skills"
)

const (
	skillsOwnershipFile = "skills-ownership.json"
	skillBackupsDir     = "skill-backups"
	skillsLifecycleLock = "skills-lifecycle.lock"
	maxSkillFileBytes   = 1 << 20 // 1 MiB bounded read cap (also blocks giant/FIFO reads)
)

// InstallOpts configures one-command assistant integration (`kn install`).
type InstallOpts struct {
	Platforms  []string // claude, codex, antigravity, cursor, vscode, gemini, opencode, windsurf, agents, all
	Project    bool     // Install skill files scoped to --root instead of user profile
	Root       string   // Target project root when Project=true (default ".")
	HooksOnly  bool     // Only install/uninstall user-level global hooks (global mode only)
	SkillsOnly bool     // Only install/uninstall /kn skill files
	BinaryPath string   // Optional explicit kn binary path for global hooks
	DryRun     bool     // Preview planned actions without modifying any files or locks
	Uninstall  bool     // Remove KeepNeuro-managed skills and/or global hooks
	Force      bool     // Replace a pre-existing unmanaged SKILL.md after saving a restorable backup
}

// InstallReport summarizes actions taken or planned by `kn install`.
type InstallReport struct {
	Scope             string   `json:"scope"`
	ProjectRoot       string   `json:"project_root,omitempty"`
	Platforms         []string `json:"platforms"`
	DryRun            bool     `json:"dry_run,omitempty"`
	Uninstall         bool     `json:"uninstall,omitempty"`
	HooksInstalled    []string `json:"hooks_installed,omitempty"`
	HookFilesModified []string `json:"hook_files_modified,omitempty"`
	SkillsInstalled   []string `json:"skills_installed,omitempty"`
	SkillsUnchanged   []string `json:"skills_unchanged,omitempty"`
	Removed           []string `json:"removed,omitempty"`
	Restored          []string `json:"restored,omitempty"`
	Planned           []string `json:"planned,omitempty"`
	Warnings          []string `json:"warnings,omitempty"`
}

// SkillOwnershipEntry tracks one KeepNeuro-managed SKILL.md independently of JSON hook ledgers.
type SkillOwnershipEntry struct {
	Scope       string   `json:"scope"` // "global" or "project"
	ProjectRoot string   `json:"project_root,omitempty"`
	BaseDir     string   `json:"base_dir"`
	Platform    string   `json:"platform,omitempty"`  // legacy single-platform field (kept for compatibility)
	Platforms   []string `json:"platforms,omitempty"` // all platforms sharing this exact skill destination
	RelPath     string   `json:"rel_path"`
	Path        string   `json:"path"`
	Existed     bool     `json:"existed"`
	Perm        uint32   `json:"perm"`
	PreHash     string   `json:"pre_hash,omitempty"`
	PostHash    string   `json:"post_hash"`
	UpdatedAt   string   `json:"updated_at"`
}

func (e SkillOwnershipEntry) allPlatforms() []string {
	var out []string
	for _, p := range e.Platforms {
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	if e.Platform != "" && !slices.Contains(out, e.Platform) {
		out = append(out, e.Platform)
	}
	slices.Sort(out)
	return out
}

// SkillOwnershipLedger persists managed /kn skill files outside project repositories.
type SkillOwnershipLedger struct {
	SchemaVersion int                            `json:"schema_version"`
	Entries       map[string]SkillOwnershipEntry `json:"entries"`
}

type skillTarget struct {
	platforms  []string
	baseDir    string
	targetPath string
	relPath    string // slash-separated relative path under baseDir
}

func skillLedgerKey(scope, baseDir, targetPath string) string {
	clean := filepath.Clean(strings.TrimSpace(targetPath))
	if scope == "project" && baseDir != "" {
		if rel, err := filepath.Rel(filepath.Clean(baseDir), clean); err == nil && !strings.HasPrefix(rel, "..") {
			relSlash := filepath.ToSlash(rel)
			if workspace.IsPathCaseInsensitive(baseDir) {
				relSlash = strings.ToLower(relSlash)
			}
			return "proj:" + workspace.ProjectID(baseDir) + ":" + relSlash
		}
	}
	checkDir := baseDir
	if checkDir == "" {
		checkDir = filepath.Dir(clean)
	}
	if workspace.IsPathCaseInsensitive(checkDir) {
		return strings.ToLower(clean)
	}
	return clean
}

func normalizeInstallPlatforms(in []string) ([]string, error) {
	var out []string
	add := func(name string) {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	for _, raw := range in {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "":
			continue
		case "all":
			for _, p := range []string{"claude", "codex", "antigravity", "cursor", "vscode", "gemini", "opencode", "windsurf", "agents"} {
				add(p)
			}
		case "claude", "claude-code":
			add("claude")
		case "codex", "codex-cli":
			add("codex")
		case "antigravity", "agy":
			add("antigravity")
		case "agents", "skills":
			add("agents")
		case "cursor":
			add("cursor")
		case "vscode", "vs-code", "copilot":
			add("vscode")
		case "gemini", "gemini-cli":
			add("gemini")
		case "opencode":
			add("opencode")
		case "windsurf":
			add("windsurf")
		default:
			return nil, fmt.Errorf("unknown platform %q (supported: claude, codex, antigravity, cursor, vscode, gemini, opencode, windsurf, agents, all)", raw)
		}
	}
	return out, nil
}

func detectInstallPlatforms() []string {
	if active := detectActiveSessionHarness(); active != "" {
		return []string{active}
	}
	if activeIDE := detectActiveSessionIDE(); activeIDE != "" {
		return []string{activeIDE}
	}
	var out []string
	add := func(name string) {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	for _, h := range detectGlobalHarnesses() {
		add(h)
	}
	cliSpecs := []struct {
		platform string
		bin      string
		relDir   string
	}{
		{"cursor", "cursor", ".cursor"},
		{"gemini", "gemini", ".gemini"},
		{"opencode", "opencode", filepath.Join(".config", "opencode")},
		{"windsurf", "windsurf", filepath.Join(".codeium", "windsurf")},
	}
	home, homeErr := initUserHomeDirFn()
	for _, s := range cliSpecs {
		if _, err := initLookPathFn(s.bin); err == nil {
			add(s.platform)
			continue
		}
		if homeErr == nil && strings.TrimSpace(home) != "" {
			dir := filepath.Join(filepath.Clean(home), s.relDir)
			if checkPathChainNoSymlink(home, dir) == nil {
				if fi, serr := os.Stat(dir); serr == nil && fi.IsDir() {
					// Avoid falsely treating Antigravity's ~/.gemini/config as Gemini CLI unless ~/.gemini/settings.json exists.
					if s.platform == "gemini" {
						if _, gerr := os.Stat(filepath.Join(dir, "settings.json")); gerr != nil {
							continue
						}
					}
					add(s.platform)
				}
			}
		}
	}
	if len(out) == 0 {
		return []string{"agents"}
	}
	return out
}

func resolveSkillTarget(platform string, projectScope bool, canonRoot string) (skillTarget, error) {
	if projectScope {
		var rel string
		switch platform {
		case "claude":
			rel = ".claude/skills/kn/SKILL.md"
		case "codex", "antigravity", "agents", "opencode":
			rel = ".agents/skills/kn/SKILL.md"
		case "cursor":
			rel = ".cursor/skills/kn/SKILL.md"
		case "gemini":
			rel = ".gemini/skills/kn/SKILL.md"
		case "vscode":
			rel = ".github/skills/kn/SKILL.md"
		case "windsurf":
			rel = ".windsurf/skills/kn/SKILL.md"
		default:
			return skillTarget{}, fmt.Errorf("unsupported platform %q", platform)
		}
		abs, err := security.SafeJoin(canonRoot, rel)
		if err != nil {
			return skillTarget{}, err
		}
		return skillTarget{platforms: []string{platform}, baseDir: canonRoot, targetPath: abs, relPath: rel}, nil
	}

	home, err := initUserHomeDirFn()
	if err != nil || strings.TrimSpace(home) == "" {
		return skillTarget{}, fmt.Errorf("resolve user home directory: %w", err)
	}
	home = filepath.Clean(home)
	var baseDir, rel string
	switch platform {
	case "claude":
		baseDir, rel = home, ".claude/skills/kn/SKILL.md"
	case "codex":
		if ch := strings.TrimSpace(initGetenvFn("CODEX_HOME")); ch != "" {
			absCH, aerr := filepath.Abs(ch)
			if aerr != nil {
				return skillTarget{}, fmt.Errorf("resolve CODEX_HOME: %w", aerr)
			}
			baseDir, rel = filepath.Clean(absCH), "skills/kn/SKILL.md"
		} else {
			baseDir, rel = home, ".agents/skills/kn/SKILL.md"
		}
	case "antigravity":
		baseDir, rel = home, ".gemini/config/skills/kn/SKILL.md"
	case "agents":
		baseDir, rel = home, ".agents/skills/kn/SKILL.md"
	case "cursor":
		baseDir, rel = home, ".cursor/skills/kn/SKILL.md"
	case "gemini":
		baseDir, rel = home, ".gemini/skills/kn/SKILL.md"
	case "opencode":
		baseDir, rel = home, ".config/opencode/skills/kn/SKILL.md"
	case "vscode":
		baseDir, rel = home, ".copilot/skills/kn/SKILL.md"
	case "windsurf":
		baseDir, rel = home, ".codeium/windsurf/skills/kn/SKILL.md"
	default:
		return skillTarget{}, fmt.Errorf("unsupported platform %q", platform)
	}
	abs := filepath.Join(baseDir, filepath.FromSlash(rel))
	return skillTarget{platforms: []string{platform}, baseDir: baseDir, targetPath: abs, relPath: rel}, nil
}

func loadSkillLedger(stateBase string) (SkillOwnershipLedger, error) {
	l := SkillOwnershipLedger{SchemaVersion: 2, Entries: map[string]SkillOwnershipEntry{}}
	p := filepath.Join(stateBase, skillsOwnershipFile)
	raw, err := readBoundedRegularSkillFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return l, err
	}
	if err := json.Unmarshal(raw, &l); err != nil {
		return SkillOwnershipLedger{SchemaVersion: 2, Entries: map[string]SkillOwnershipEntry{}}, fmt.Errorf("parse skill ownership ledger: %w", err)
	}
	if l.Entries == nil {
		l.Entries = map[string]SkillOwnershipEntry{}
	}
	return l, nil
}

// saveSkillLedger persists skills-ownership.json. It NEVER blindly deletes skill-backups/
// while any backup files remain on disk; individual backups are deleted only after verified restore.
func saveSkillLedger(stateBase string, l SkillOwnershipLedger) error {
	p := filepath.Join(stateBase, skillsOwnershipFile)
	if len(l.Entries) == 0 {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove emptied skill ownership ledger: %w", err)
		}
		// Only remove skill-backups/ if it is already empty (never wipe unreferenced/pending user backups).
		bakDir := filepath.Join(stateBase, skillBackupsDir)
		if entries, err := os.ReadDir(bakDir); err == nil && len(entries) == 0 {
			_ = os.Remove(bakDir)
		}
		return nil
	}
	l.SchemaVersion = 2
	b, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	return workspace.WriteFileAtomic(p, append(b, '\n'), 0o600)
}

func readBoundedRegularSkillFile(p string) ([]byte, error) {
	fi, err := initLstatFn(p)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing non-regular or symlink file %q", p)
	}
	if fi.Size() > maxSkillFileBytes {
		return nil, fmt.Errorf("file %q exceeds %d-byte limit", p, maxSkillFileBytes)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ffi, err := f.Stat()
	if err != nil || !ffi.Mode().IsRegular() || !os.SameFile(fi, ffi) {
		return nil, fmt.Errorf("file identity changed during open for %q", p)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxSkillFileBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxSkillFileBytes {
		return nil, fmt.Errorf("file %q exceeds %d-byte limit", p, maxSkillFileBytes)
	}
	return raw, nil
}

func ensureStateBaseOutsideProject(stateBase, canonRoot string) error {
	if strings.TrimSpace(canonRoot) == "" || strings.TrimSpace(stateBase) == "" {
		return nil
	}
	absBase, err := filepath.Abs(stateBase)
	if err != nil {
		return err
	}
	if resolved, rerr := security.SafeJoin(absBase, "."); rerr == nil {
		absBase = resolved
	}
	rel, err := filepath.Rel(filepath.Clean(canonRoot), filepath.Clean(absBase))
	if err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
		return fmt.Errorf("machine state directory %q must remain outside project root %q", stateBase, canonRoot)
	}
	return nil
}

// Install configures user-level or project-scoped KeepNeuro assistant integrations (`/kn` skill + global hooks).
func Install(opts InstallOpts) (InstallReport, error) {
	if opts.HooksOnly && opts.SkillsOnly {
		return InstallReport{}, errors.New("install: --hooks-only and --skills-only are mutually exclusive")
	}
	if opts.Project && opts.HooksOnly {
		return InstallReport{}, errors.New("install: --hooks-only cannot be combined with --project (use 'kn init --project-hooks' for repo hooks)")
	}
	if opts.Uninstall {
		return Uninstall(opts)
	}

	platforms, err := normalizeInstallPlatforms(opts.Platforms)
	if err != nil {
		return InstallReport{}, err
	}
	autoDetected := false
	if len(platforms) == 0 {
		platforms = detectInstallPlatforms()
		autoDetected = true
	}

	rep := InstallReport{
		Scope:     "global",
		Platforms: platforms,
		DryRun:    opts.DryRun,
	}
	var canonRoot string
	if opts.Project {
		rep.Scope = "project"
		rootArg := strings.TrimSpace(opts.Root)
		if rootArg == "" {
			rootArg = "."
		}
		canonRoot, err = workspace.ResolveRoot(rootArg)
		if err != nil {
			return rep, fmt.Errorf("resolve project root: %w", err)
		}
		rep.ProjectRoot = canonRoot
	}
	if autoDetected && len(platforms) == 1 && platforms[0] == "agents" {
		rep.Warnings = append(rep.Warnings, "no specific assistant detected; defaulting to cross-framework Agent Skills (.agents/skills/kn). Pass --platform claude|codex|antigravity|cursor|all to target specific assistants.")
	}

	stateBase, err := initGlobalStateBaseFn()
	if err != nil {
		return rep, err
	}
	if opts.Project {
		if cerr := ensureStateBaseOutsideProject(stateBase, canonRoot); cerr != nil {
			return rep, cerr
		}
	}

	// Resolve hook-capable harnesses for global scope.
	var hookHarnesses []string
	if !opts.Project && !opts.SkillsOnly {
		for _, p := range platforms {
			if ch := canonicalHarnessName(p); ch != "" && !slices.Contains(hookHarnesses, ch) {
				if ch == "claude" && isClaudePluginEnabled() {
					rep.Warnings = append(rep.Warnings, "skipped claude global hooks because KeepNeuro Claude Code plugin is already active")
					continue
				}
				hookHarnesses = append(hookHarnesses, ch)
			}
		}
	}

	// Build deduplicated /kn SKILL.md targets merging all platforms sharing the same file path.
	var targets []skillTarget
	if !opts.HooksOnly {
		idxByKey := map[string]int{}
		for _, p := range platforms {
			if p == "claude" {
				checkLegacyClaudeCommandShadow(opts.Project, canonRoot, &rep)
			}
			t, terr := resolveSkillTarget(p, opts.Project, canonRoot)
			if terr != nil {
				return rep, terr
			}
			k := skillLedgerKey(rep.Scope, t.baseDir, t.targetPath)
			if existingIdx, seen := idxByKey[k]; seen {
				if !slices.Contains(targets[existingIdx].platforms, p) {
					targets[existingIdx].platforms = append(targets[existingIdx].platforms, p)
				}
				continue
			}
			idxByKey[k] = len(targets)
			targets = append(targets, t)
		}
		// Pre-validate every skill target path BEFORE mutating any hooks or files.
		for _, t := range targets {
			if err := validateSkillTargetPath(t, opts.Project); err != nil {
				return rep, err
			}
		}
	}

	content := skills.KnSkillMD
	wantHash := sha256Bytes(content)

	// Strictly read-only dry-run with full parity validation (binary, hook paths, bounded regular skill files).
	if opts.DryRun {
		if len(hookHarnesses) > 0 {
			if _, berr := resolveGlobalBinary(opts.BinaryPath); berr != nil {
				return rep, berr
			}
			for _, ch := range hookHarnesses {
				baseDir, targetPath, terr := globalHookTargetPath(ch)
				if terr != nil {
					return rep, terr
				}
				if serr := checkPathChainNoSymlink(baseDir, targetPath); serr != nil {
					return rep, fmt.Errorf("global hook %s: %w", ch, serr)
				}
				rep.Planned = append(rep.Planned, fmt.Sprintf("install global %s hooks in %s", ch, targetPath))
			}
		}
		if len(targets) > 0 {
			ledger, lerr := loadSkillLedger(stateBase)
			if lerr != nil {
				return rep, lerr
			}
			for _, t := range targets {
				if perr := planSkillWrite(t, wantHash, opts.Force, ledger, &rep); perr != nil {
					return rep, perr
				}
			}
		}
		return rep, nil
	}

	// Coordinate global hooks transactionally so any skill write failure rolls back global hooks cleanly.
	// Canonical lock order: global-lifecycle.lock (held by hooks tx) -> skills-lifecycle.lock.
	var (
		commitHooks   = func() error { return nil }
		rollbackHooks = func() error { return nil }
	)
	if len(hookHarnesses) > 0 {
		inst, modPaths, warns, cf, rf, herr := InstallGlobalHooksTransactional(hookHarnesses, opts.BinaryPath)
		rep.Warnings = append(rep.Warnings, warns...)
		if herr != nil {
			return rep, herr
		}
		rep.HooksInstalled = inst
		rep.HookFilesModified = modPaths
		commitHooks = cf
		rollbackHooks = rf
	}

	if opts.HooksOnly || len(targets) == 0 {
		if cerr := commitHooks(); cerr != nil {
			return rep, cerr
		}
		return rep, nil
	}

	if err := os.MkdirAll(stateBase, 0o700); err != nil {
		return rep, errors.Join(err, rollbackHooks())
	}
	unlockSkills, lerr := workspace.AcquireLock(filepath.Join(stateBase, skillsLifecycleLock), 5*time.Second)
	if lerr != nil {
		return rep, errors.Join(fmt.Errorf("acquire skills lifecycle lock: %w", lerr), rollbackHooks())
	}
	defer unlockSkills()

	ledger, err := loadSkillLedger(stateBase)
	if err != nil {
		return rep, errors.Join(err, rollbackHooks())
	}

	type writtenSnap struct {
		key      string
		target   skillTarget
		existed  bool
		origRaw  []byte
		perm     os.FileMode
		postHash string
		hadPrev  bool
		prev     SkillOwnershipEntry
	}
	var written []writtenSnap

	rollbackAll := func(cause error) error {
		var errs []error
		errs = append(errs, cause)
		for i := len(written) - 1; i >= 0; i-- {
			w := written[i]
			restoredOK := false
			cur, rerr := readBoundedRegularSkillFile(w.target.targetPath)
			if rerr == nil && sha256Bytes(cur) == w.postHash {
				rh, oerr := openVerifiedRoot(w.target.baseDir)
				if oerr != nil {
					errs = append(errs, oerr)
				} else {
					if w.existed {
						if werr := workspace.WriteFileAtomicInRootChecked(rh, w.target.baseDir, w.target.relPath, w.origRaw, w.perm, false, w.postHash, nil); werr != nil {
							errs = append(errs, werr)
						} else {
							restoredOK = true
						}
					} else {
						preserved, remErr := workspace.RemoveVerifiedFileInRoot(rh, w.target.baseDir, w.target.relPath, w.postHash, maxSkillFileBytes)
						if remErr != nil && !errors.Is(remErr, os.ErrNotExist) {
							errs = append(errs, remErr)
						} else if preserved {
							errs = append(errs, fmt.Errorf("rollback preserved concurrently edited skill at %s", w.target.targetPath))
						} else {
							pruneEmptySkillDirsInRoot(rh, w.target.relPath, opts.Project)
							restoredOK = true
						}
					}
					_ = rh.Close()
				}
			} else if errors.Is(rerr, os.ErrNotExist) && !w.existed {
				restoredOK = true
			} else if rerr != nil {
				errs = append(errs, rerr)
			}
			// Only revert the ledger entry if disk rollback actually succeeded; otherwise keep entry + backup for recovery.
			if restoredOK {
				if w.hadPrev {
					ledger.Entries[w.key] = w.prev
				} else {
					delete(ledger.Entries, w.key)
				}
			}
		}
		if serr := saveSkillLedger(stateBase, ledger); serr != nil {
			errs = append(errs, serr)
		}
		if rbErr := rollbackHooks(); rbErr != nil {
			errs = append(errs, rbErr)
		}
		return errors.Join(errs...)
	}

	for _, t := range targets {
		if err := validateSkillTargetPath(t, opts.Project); err != nil {
			return rep, rollbackAll(err)
		}
		key := skillLedgerKey(rep.Scope, t.baseDir, t.targetPath)
		prev, hadPrev := ledger.Entries[key]

		var (
			existed bool
			perm    os.FileMode = 0o644
			origRaw []byte
		)
		if fi, serr := initLstatFn(t.targetPath); serr == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
				return rep, rollbackAll(fmt.Errorf("refusing non-regular or symlink skill target %q", t.targetPath))
			}
			existed = true
			if fi.Mode().Perm() != 0 {
				perm = fi.Mode().Perm()
			}
			origRaw, err = readBoundedRegularSkillFile(t.targetPath)
			if err != nil {
				return rep, rollbackAll(err)
			}
		} else if !errors.Is(serr, os.ErrNotExist) {
			return rep, rollbackAll(serr)
		}

		curHash := ""
		if existed {
			curHash = sha256Bytes(origRaw)
		}

		if existed && curHash == wantHash {
			// Idempotent no-op. NEVER adopt an unmanaged pre-existing file (e.g. committed by a teammate)
			// as Existed=false; only merge additional platform tags if KeepNeuro already owns this entry.
			if hadPrev && prev.PostHash == wantHash {
				merged := mergePlatforms(prev.allPlatforms(), t.platforms)
				if !slices.Equal(merged, prev.allPlatforms()) {
					prev.Platforms = merged
					prev.Platform = merged[0]
					prev.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
					ledger.Entries[key] = prev
					if serr := saveSkillLedger(stateBase, ledger); serr != nil {
						return rep, rollbackAll(serr)
					}
				}
			}
			rep.SkillsUnchanged = append(rep.SkillsUnchanged, displaySkillPath(t, opts.Project))
			continue
		}

		// Ownership & conflict check on existing file.
		canReplace := !existed
		if existed {
			if hadPrev && prev.PostHash != "" && curHash == prev.PostHash {
				canReplace = true
			} else if opts.Force {
				canReplace = true
			}
		}
		if !canReplace {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("preserved existing skill file at %s (pass --force to replace with backup)", displaySkillPath(t, opts.Project)))
			continue
		}

		preExisted := existed
		preHash := ""
		if hadPrev && existed && prev.PostHash != "" && curHash == prev.PostHash {
			preExisted = prev.Existed
			preHash = prev.PreHash
		} else if existed {
			preHash = curHash
			bakPath := filepath.Join(stateBase, skillBackupsDir, preHash+".bak")
			if err := workspace.WriteFileAtomic(bakPath, origRaw, 0o600); err != nil {
				return rep, rollbackAll(err)
			}
		}

		// Ensure baseDir exists (e.g. overridden CODEX_HOME) and open an os.Root handle bound to baseDir
		// so Windows NTFS junctions and symlink TOCTOU races are blocked inside the kernel handle.
		if !opts.Project {
			if err := os.MkdirAll(t.baseDir, 0o755); err != nil {
				return rep, rollbackAll(err)
			}
			if err := checkPathChainNoSymlink(t.baseDir, t.targetPath); err != nil {
				return rep, rollbackAll(err)
			}
		}
		rh, err := openVerifiedRoot(t.baseDir)
		if err != nil {
			return rep, rollbackAll(err)
		}

		mergedPlatforms := mergePlatforms(prev.allPlatforms(), t.platforms)
		// Persist ledger entry BEFORE mutating the target file so an abrupt crash preserves backup + recovery metadata.
		ledger.Entries[key] = SkillOwnershipEntry{
			Scope:       rep.Scope,
			ProjectRoot: canonRoot,
			BaseDir:     t.baseDir,
			Platform:    mergedPlatforms[0],
			Platforms:   mergedPlatforms,
			RelPath:     t.relPath,
			Path:        t.targetPath,
			Existed:     preExisted,
			Perm:        uint32(perm),
			PreHash:     preHash,
			PostHash:    wantHash,
			UpdatedAt:   time.Now().UTC().Format(time.RFC3339),
		}
		if err := saveSkillLedger(stateBase, ledger); err != nil {
			_ = rh.Close()
			if hadPrev {
				ledger.Entries[key] = prev
			} else {
				delete(ledger.Entries, key)
			}
			return rep, rollbackAll(err)
		}

		writeErr := workspace.WriteFileAtomicInRootChecked(rh, t.baseDir, t.relPath, content, perm, !existed, curHash, nil)
		_ = rh.Close()
		if writeErr != nil {
			// Target write did not happen; restore ledger entry for this key before rolling back prior writes.
			if hadPrev {
				ledger.Entries[key] = prev
			} else {
				delete(ledger.Entries, key)
			}
			_ = saveSkillLedger(stateBase, ledger)
			return rep, rollbackAll(writeErr)
		}

		written = append(written, writtenSnap{
			key: key, target: t, existed: existed, origRaw: origRaw, perm: perm,
			postHash: wantHash, hadPrev: hadPrev, prev: prev,
		})
		rep.SkillsInstalled = append(rep.SkillsInstalled, displaySkillPath(t, opts.Project))
	}

	if cerr := commitHooks(); cerr != nil {
		return rep, cerr
	}
	return rep, nil
}

// Uninstall removes KeepNeuro-managed /kn skills and/or global hooks honoring --hooks-only, --skills-only, --platform, and --dry-run.
func Uninstall(opts InstallOpts) (InstallReport, error) {
	if opts.HooksOnly && opts.SkillsOnly {
		return InstallReport{}, errors.New("install: --hooks-only and --skills-only are mutually exclusive")
	}
	if opts.Project && opts.HooksOnly {
		return InstallReport{}, errors.New("install: --hooks-only cannot be combined with --project")
	}
	rep := InstallReport{
		Scope:     "global",
		DryRun:    opts.DryRun,
		Uninstall: true,
	}
	var canonRoot string
	if opts.Project {
		rep.Scope = "project"
		rootArg := strings.TrimSpace(opts.Root)
		if rootArg == "" {
			rootArg = "."
		}
		var err error
		canonRoot, err = workspace.ResolveRoot(rootArg)
		if err != nil {
			return rep, fmt.Errorf("resolve project root: %w", err)
		}
		rep.ProjectRoot = canonRoot
	}

	var filterPlatforms []string
	if len(opts.Platforms) > 0 {
		var err error
		filterPlatforms, err = normalizeInstallPlatforms(opts.Platforms)
		if err != nil {
			return rep, err
		}
		rep.Platforms = filterPlatforms
	}

	apply := !opts.DryRun

	// 1. Global hooks teardown (global scope only, unless --skills-only).
	if !opts.Project && !opts.SkillsOnly {
		var hookFilter []string
		runHooksTeardown := true
		if len(filterPlatforms) > 0 {
			for _, p := range filterPlatforms {
				if ch := canonicalHarnessName(p); ch != "" && !slices.Contains(hookFilter, ch) {
					hookFilter = append(hookFilter, ch)
				}
			}
			if len(hookFilter) == 0 {
				runHooksTeardown = false
			}
		}
		if runHooksTeardown {
			gd, err := DeinitGlobalHooksFiltered(hookFilter, apply)
			if err != nil {
				return rep, err
			}
			rep.Planned = append(rep.Planned, gd.Planned...)
			rep.Removed = append(rep.Removed, gd.Removed...)
			rep.Restored = append(rep.Restored, gd.Restored...)
			rep.Warnings = append(rep.Warnings, gd.Warnings...)
		}
	}

	// 2. Managed /kn skill teardown (unless --hooks-only).
	if !opts.HooksOnly {
		if err := uninstallSkillsScoped(rep.Scope, canonRoot, filterPlatforms, apply, &rep.Planned, &rep.Removed, &rep.Restored, &rep.Warnings); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

func deinitProjectSkills(canonRoot string, apply bool, rep *DeinitReport) error {
	return uninstallSkillsScoped("project", canonRoot, nil, apply, &rep.Planned, &rep.Removed, &rep.Restored, &rep.Warnings)
}

func uninstallSkillsScoped(scope, canonRoot string, filterPlatforms []string, apply bool, planned, removed, restored, warnings *[]string) error {
	stateBase, err := initGlobalStateBaseFn()
	if err != nil {
		return err
	}
	if scope == "project" {
		if cerr := ensureStateBaseOutsideProject(stateBase, canonRoot); cerr != nil {
			return cerr
		}
	}
	if _, serr := os.Stat(filepath.Join(stateBase, skillsOwnershipFile)); errors.Is(serr, os.ErrNotExist) {
		return nil
	}
	if apply {
		unlock, lerr := workspace.AcquireLock(filepath.Join(stateBase, skillsLifecycleLock), 5*time.Second)
		if lerr != nil {
			return fmt.Errorf("acquire skills lifecycle lock: %w", lerr)
		}
		defer unlock()
	}

	ledger, err := loadSkillLedger(stateBase)
	if err != nil {
		return err
	}
	if len(ledger.Entries) == 0 {
		return nil
	}

	keys := make([]string, 0, len(ledger.Entries))
	for k := range ledger.Entries {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var projRootHandle *os.Root
	if scope == "project" {
		if strings.TrimSpace(canonRoot) == "" {
			return errors.New("project skill uninstall requires canonical project root")
		}
		r, rerr := openVerifiedRoot(canonRoot)
		if rerr != nil {
			return fmt.Errorf("open project root for skill uninstall: %w", rerr)
		}
		projRootHandle = r
		defer projRootHandle.Close()
	}

	changed := false
	var restoredBackups []string
	for _, k := range keys {
		e := ledger.Entries[k]
		if e.Scope != scope {
			continue
		}
		if scope == "project" && !workspace.SameCanonicalRoot(e.ProjectRoot, canonRoot) {
			continue
		}
		ownedPlatforms := e.allPlatforms()
		if len(filterPlatforms) > 0 {
			matched := false
			var remainingPlatforms []string
			for _, op := range ownedPlatforms {
				if slices.Contains(filterPlatforms, op) {
					matched = true
				} else {
					remainingPlatforms = append(remainingPlatforms, op)
				}
			}
			if !matched {
				continue
			}
			// If another platform still owns this shared SKILL.md path, detach only the requested platform(s) and keep the file.
			if len(remainingPlatforms) > 0 {
				label := e.Path
				if scope == "project" && e.RelPath != "" {
					label = e.RelPath
				}
				*planned = append(*planned, fmt.Sprintf("detach platform(s) from shared skill %s (still owned by %s)", label, strings.Join(remainingPlatforms, ",")))
				if apply {
					e.Platforms = remainingPlatforms
					e.Platform = remainingPlatforms[0]
					e.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
					ledger.Entries[k] = e
					changed = true
				}
				continue
			}
		}

		// Use the original verified BaseDir + RelPath stored at install time (survives CODEX_HOME changes).
		baseDir := e.BaseDir
		relPath := e.RelPath
		targetPath := e.Path
		if baseDir == "" || relPath == "" {
			primaryPlat := e.Platform
			if primaryPlat == "" && len(ownedPlatforms) > 0 {
				primaryPlat = ownedPlatforms[0]
			}
			t, terr := resolveSkillTarget(primaryPlat, scope == "project", e.ProjectRoot)
			if terr != nil {
				return terr
			}
			if baseDir == "" {
				baseDir = t.baseDir
			}
			if relPath == "" {
				relPath = t.relPath
			}
			if targetPath == "" {
				targetPath = t.targetPath
			}
		}

		if err := checkPathChainNoSymlink(baseDir, targetPath); err != nil {
			return fmt.Errorf("uninstall skill %s: %w", targetPath, err)
		}

		label := targetPath
		if scope == "project" && relPath != "" {
			label = relPath
		}

		fi, serr := initLstatFn(targetPath)
		if errors.Is(serr, os.ErrNotExist) {
			if e.Existed && e.PreHash != "" {
				// File was manually deleted after --force replaced an original user file: preserve backup & warn!
				msg := fmt.Sprintf("conflict: %s is missing on disk; original backup preserved at %s", label, filepath.Join(stateBase, skillBackupsDir, e.PreHash+".bak"))
				*warnings = append(*warnings, msg)
				continue
			}
			if apply {
				delete(ledger.Entries, k)
				changed = true
			}
			continue
		}
		if serr != nil {
			return serr
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return fmt.Errorf("refusing non-regular or symlink skill target %q", targetPath)
		}
		curRaw, rerr := readBoundedRegularSkillFile(targetPath)
		if rerr != nil {
			return rerr
		}
		curHash := sha256Bytes(curRaw)
		if e.PostHash == "" || curHash != e.PostHash {
			msg := fmt.Sprintf("conflict: preserved user-edited KeepNeuro skill at %s", label)
			*warnings = append(*warnings, msg)
			continue
		}

		var rh *os.Root
		if scope == "project" {
			rh = projRootHandle
		} else {
			r, oerr := openVerifiedRoot(baseDir)
			if oerr != nil {
				return fmt.Errorf("open skill base dir %q: %w", baseDir, oerr)
			}
			rh = r
		}
		closeRH := func() {
			if scope != "project" && rh != nil {
				_ = rh.Close()
			}
		}

		if e.Existed && e.PreHash != "" {
			bakPath := filepath.Join(stateBase, skillBackupsDir, e.PreHash+".bak")
			bak, berr := readBoundedRegularSkillFile(bakPath)
			if berr != nil || sha256Bytes(bak) != e.PreHash {
				closeRH()
				msg := fmt.Sprintf("conflict: missing pre-install backup for skill %s; preserving file", label)
				*warnings = append(*warnings, msg)
				continue
			}
			*planned = append(*planned, "restore "+label)
			if apply {
				perm := os.FileMode(e.Perm)
				if perm == 0 {
					perm = 0o644
				}
				if werr := workspace.WriteFileAtomicInRootChecked(rh, baseDir, relPath, bak, perm, false, curHash, nil); werr != nil {
					closeRH()
					return werr
				}
				closeRH()
				*restored = append(*restored, label)
				restoredBackups = append(restoredBackups, e.PreHash)
				delete(ledger.Entries, k)
				changed = true
			} else {
				closeRH()
			}
			continue
		}

		*planned = append(*planned, "remove "+label)
		if apply {
			preserved, rerr := workspace.RemoveVerifiedFileInRoot(rh, baseDir, relPath, curHash, maxSkillFileBytes)
			if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				closeRH()
				return rerr
			}
			if preserved {
				closeRH()
				msg := fmt.Sprintf("conflict: preserved concurrently edited KeepNeuro skill at %s", label)
				*warnings = append(*warnings, msg)
				continue
			}
			pruneEmptySkillDirsInRoot(rh, relPath, scope == "project")
			closeRH()
			*removed = append(*removed, label)
			delete(ledger.Entries, k)
			changed = true
		} else {
			closeRH()
		}
	}

	if apply && changed {
		if err := saveSkillLedger(stateBase, ledger); err != nil {
			return err
		}
		// Remove backup files ONLY for successfully restored entries not referenced by any remaining entry.
		stillUsed := map[string]bool{}
		for _, rem := range ledger.Entries {
			if rem.PreHash != "" {
				stillUsed[rem.PreHash] = true
			}
		}
		for _, h := range restoredBackups {
			if !stillUsed[h] {
				_ = os.Remove(filepath.Join(stateBase, skillBackupsDir, h+".bak"))
			}
		}
		bakDir := filepath.Join(stateBase, skillBackupsDir)
		if entries, rerr := os.ReadDir(bakDir); rerr == nil && len(entries) == 0 {
			_ = os.Remove(bakDir)
		}
	}
	return nil
}

func openVerifiedRoot(baseDir string) (*os.Root, error) {
	cleanBase := filepath.Clean(baseDir)
	if fi, lerr := initLstatFn(cleanBase); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing symlink root %q", cleanBase)
	}
	if _, sjErr := security.SafeJoin(cleanBase, "."); sjErr != nil {
		return nil, fmt.Errorf("refusing redirected root %q: %w", cleanBase, sjErr)
	}
	return os.OpenRoot(cleanBase)
}

func mergePlatforms(a, b []string) []string {
	var out []string
	for _, s := range a {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	for _, s := range b {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}

func validateSkillTargetPath(t skillTarget, projectScope bool) error {
	if err := checkPathChainNoSymlink(t.baseDir, t.targetPath); err != nil {
		return fmt.Errorf("skill %s: %w", strings.Join(t.platforms, ","), err)
	}
	if projectScope {
		if _, err := security.SafeJoin(t.baseDir, t.relPath); err != nil {
			return fmt.Errorf("skill %s: %w", strings.Join(t.platforms, ","), err)
		}
	}
	return nil
}

func planSkillWrite(t skillTarget, wantHash string, force bool, ledger SkillOwnershipLedger, rep *InstallReport) error {
	label := displaySkillPath(t, rep.Scope == "project")
	cur, err := readBoundedRegularSkillFile(t.targetPath)
	if errors.Is(err, os.ErrNotExist) {
		rep.Planned = append(rep.Planned, "install /kn skill at "+label)
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect %s: %w", label, err)
	}
	curHash := sha256Bytes(cur)
	if curHash == wantHash {
		rep.SkillsUnchanged = append(rep.SkillsUnchanged, label)
		return nil
	}
	prev, hadPrev := ledger.Entries[skillLedgerKey(rep.Scope, t.baseDir, t.targetPath)]
	if (hadPrev && prev.PostHash == curHash) || force {
		rep.Planned = append(rep.Planned, "update /kn skill at "+label)
		return nil
	}
	rep.Warnings = append(rep.Warnings, fmt.Sprintf("would preserve existing skill file at %s (pass --force to replace with backup)", label))
	return nil
}

func checkLegacyClaudeCommandShadow(projectScope bool, canonRoot string, rep *InstallReport) {
	var cmdPath string
	if projectScope {
		cmdPath = filepath.Join(canonRoot, ".claude", "commands", "kn.md")
	} else if home, err := initUserHomeDirFn(); err == nil && strings.TrimSpace(home) != "" {
		cmdPath = filepath.Join(filepath.Clean(home), ".claude", "commands", "kn.md")
	}
	if cmdPath == "" {
		return
	}
	if _, err := initLstatFn(cmdPath); err == nil {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("existing legacy Claude command %s may shadow the /kn skill; remove or rename it if /kn runs the older command", cmdPath))
	}
}

func displaySkillPath(t skillTarget, projectScope bool) string {
	if projectScope && t.relPath != "" {
		return t.relPath
	}
	return t.targetPath
}

// PlatformInstallStatus summarizes global hook and /kn skill status for one assistant platform.
type PlatformInstallStatus struct {
	Platform    string `json:"platform"`
	HookMode    string `json:"hook_mode"` // "global", "plugin", "none", or "n/a"
	HookPath    string `json:"hook_path,omitempty"`
	HookStatus  string `json:"hook_status,omitempty"` // "up-to-date" or "outdated" for global hooks
	SkillStatus string `json:"skill_status"`          // "up-to-date", "outdated", "custom", or "missing"
	SkillPath   string `json:"skill_path,omitempty"`
}

// InstallStatusReport summarizes the active kn binary and connected assistant integrations (read-only).
type InstallStatusReport struct {
	Version   string                  `json:"version"`
	Binary    string                  `json:"binary,omitempty"`
	OnPath    string                  `json:"on_path,omitempty"`
	Scope     string                  `json:"scope"`
	Platforms []PlatformInstallStatus `json:"platforms"`
	Problems  []string                `json:"problems,omitempty"`
}

// InstallStatus inspects active global (or --project) hooks and /kn skill status without mutating any files.
func InstallStatus(opts InstallOpts) (InstallStatusReport, error) {
	scope := "global"
	canonRoot := ""
	if opts.Project {
		scope = "project"
		r, err := workspace.ResolveRoot(opts.Root)
		if err != nil {
			return InstallStatusReport{}, err
		}
		canonRoot = r
	}
	platforms := opts.Platforms
	if len(platforms) == 0 {
		platforms = []string{"all"}
	}
	normPlatforms, err := normalizeInstallPlatforms(platforms)
	if err != nil {
		return InstallStatusReport{}, err
	}
	exePath := ""
	if exe, eerr := os.Executable(); eerr == nil && strings.TrimSpace(exe) != "" {
		exePath = filepath.Clean(exe)
	}
	onPath := ""
	if lp, lerr := initLookPathFn("kn"); lerr == nil && strings.TrimSpace(lp) != "" {
		onPath = filepath.Clean(lp)
	}
	rep := InstallStatusReport{
		Version: schema.AppVersion,
		Binary:  exePath,
		OnPath:  onPath,
		Scope:   scope,
	}
	desired := skills.KnSkillMD
	for _, p := range normPlatforms {
		st := PlatformInstallStatus{
			Platform:    p,
			HookMode:    "n/a",
			SkillStatus: "missing",
		}
		if !opts.Project && (p == "claude" || p == "codex" || p == "antigravity") {
			st.HookMode = "none"
			if _, hp, herr := globalHookTargetPath(p); herr == nil {
				st.HookPath = hp
			}
			if isGlobalHookActive(p) {
				st.HookMode, st.HookStatus = "global", "up-to-date"
				if globalHooksOutdated(p) {
					st.HookStatus = "outdated"
				}
			} else if p == "claude" && isClaudePluginEnabled() {
				st.HookMode = "plugin"
			}
		}
		if t, terr := resolveSkillTarget(p, opts.Project, canonRoot); terr == nil {
			st.SkillPath = displaySkillPath(t, opts.Project)
			if checkPathChainNoSymlink(t.baseDir, t.targetPath) == nil {
				if raw, rerr := readBoundedRegularSkillFile(t.targetPath); rerr == nil {
					if bytes.Equal(raw, desired) {
						st.SkillStatus = "up-to-date"
					} else if bytes.Contains(raw, []byte("keepneuro-managed-skill")) {
						st.SkillStatus = "outdated"
					} else {
						st.SkillStatus = "custom"
					}
				}
			}
		}
		rep.Platforms = append(rep.Platforms, st)
	}
	if !opts.Project {
		rep.Problems = setupProblems(registeredProjects(""))
	}
	return rep, nil
}

func pruneEmptySkillDirsInRoot(rh *os.Root, relFile string, pruneEmptyParent bool) {
	if rh == nil {
		return
	}
	dir := path.Dir(filepath.ToSlash(relFile))
	maxDepth := 2
	if pruneEmptyParent {
		maxDepth = 3
	}
	for i := 0; i < maxDepth; i++ {
		if dir == "" || dir == "." || dir == "/" {
			break
		}
		base := strings.ToLower(path.Base(dir))
		allowed := base == "kn" || base == "skills"
		if !allowed && pruneEmptyParent && i == 2 {
			allowed = base == ".agents" || base == ".claude" || base == ".cursor" || base == ".gemini" || base == ".windsurf"
		}
		if !allowed {
			break
		}
		// os.Root.Remove refuses non-empty directories safely inside the root handle.
		if rh.Remove(dir) != nil {
			break
		}
		dir = path.Dir(dir)
	}
}
