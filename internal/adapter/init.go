package adapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/consistency"
	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/memory"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/telemetry"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

const (
	keepNeuroTag               = "keepneuro-v2"
	codexBlockStart            = "# BEGIN keepneuro-v2"
	codexBlockEnd              = "# END keepneuro-v2"
	agentsBridgeStart          = "<!-- keepneuro-v2:start -->"
	agentsBridgeEnd            = "<!-- keepneuro-v2:end -->"
	agentsBridgeBody           = agentsBridgeStart + "\nProject memory: call `kn_recall` or `kn recall`.\n" + agentsBridgeEnd
	initBackupsDir             = "init-backups"
	antigravityPostToolMatcher = "write_file|edit_file|write_to_file|replace_file_content|multi_replace_file_content|create_file|delete_file|apply_patch|patch|str_replace|str_replace_editor|insert_file|modify_file|file_edit|file_write|run_command|run_shell_command|bash"
)

var (
	initLstatFn       = os.Lstat
	initLookPathFn    = exec.LookPath
	initRegexOnce     sync.Once
	codexMCPTableRe   *regexp.Regexp
	runtimeStateFiles = []string{
		"index.sqlite3", "index.sqlite3-wal", "index.sqlite3-shm",
		"usage.sqlite3", "usage.sqlite3-wal", "usage.sqlite3-shm",
		"trust.json", "ownership.json", hookSourcesFile, PendingEventsFile, "auto-journal.json",
		"ingest-tx.json", "ingest-backups", consistency.IngestRunFile,
	}
)

func initAdapterInitRegexes() {
	initRegexOnce.Do(func() {
		codexMCPTableRe = regexp.MustCompile(`(?im)^\s*\[\s*mcp_servers\.keepneuro\s*\]`)
	})
}

type InitOpts struct {
	Harnesses    []string
	IDEs         []string // Opt-in 1-command IDE MCP setup: cursor, vscode, gemini, opencode, windsurf, all
	BinaryPath   string
	AgentsBridge bool
	Local        bool // Add created KeepNeuro paths to .git/info/exclude for zero git status pollution
	BootstrapGit bool // Opt-in: mine up to 5 high-signal revert/hotfix/breaking-change commits from git history
	WithMCP      bool // Opt-in: also register stdio MCP server configs on hook-capable harnesses
	GlobalHooks  bool // Opt-in: install user-level global hooks so project repos keep only .brain/
	ProjectHooks bool // Opt-in: force project-local hook configs even if global hooks or plugin are active
	Refresh      bool // Only bring the integrations this project already has up to this version
}

type InitReport struct {
	ProjectRoot         string            `json:"project_root"`
	StateMode           string            `json:"state_mode,omitempty"`
	StateDir            string            `json:"state_dir"`
	MetaDir             string            `json:"meta_dir,omitempty"`
	ActiveSession       string            `json:"active_session,omitempty"`
	Harnesses           []string          `json:"harnesses"`
	HookSources         map[string]string `json:"hook_sources,omitempty"`
	GlobalHookFiles     []string          `json:"global_hook_files,omitempty"`
	IDEs                []string          `json:"ides,omitempty"`
	CodexStatus         string            `json:"codex_status,omitempty"`
	AntigravityMCPMsg   string            `json:"antigravity_mcp_snippet,omitempty"`
	WindsurfMCPMsg      string            `json:"windsurf_mcp_snippet,omitempty"`
	ModifiedFiles       []string          `json:"modified_files"`
	BootstrappedRecords []string          `json:"bootstrapped_records,omitempty"`
	SuggestedIgnores    []string          `json:"suggested_ignores,omitempty"`
	Warnings            []string          `json:"warnings,omitempty"`
	IndexFiles          int               `json:"index_files"`
}

type DeinitReport struct {
	ProjectRoot string   `json:"project_root"`
	StateDir    string   `json:"state_dir"`
	Applied     bool     `json:"applied"`
	Planned     []string `json:"planned"`
	Removed     []string `json:"removed,omitempty"`
	Restored    []string `json:"restored,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
}

type snapExpect struct {
	root    *os.Root
	checked bool
	existed bool
	preHash string
	created bool // created by this init or a verified, uninterrupted earlier init
}

// Init safely initializes .brain/ (or verified legacy brain/) v2 scaffolding, trust record, harness configs, and initial index.
func Init(ctx context.Context, projectRoot string, opts InitOpts) (rep InitReport, retErr error) {
	initAdapterInitRegexes()
	canonRoot, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		return InitReport{}, err
	}
	brainDir, own, err := workspace.ResolveActiveBrainDir(canonRoot)
	if err != nil {
		return InitReport{}, err
	}
	if own == workspace.OwnershipForeign {
		return InitReport{}, fmt.Errorf("refusing to initialize: existing %s/ directory is foreign", brainDir)
	}
	activeHarness := detectActiveSessionHarness()
	activeIDE := ""
	if activeHarness == "" {
		activeIDE = detectActiveSessionIDE()
	}
	activeSession := activeHarness
	if activeSession == "" {
		activeSession = activeIDE
	}
	harnesses, explicitNone, err := normalizeHarnessesForRoot(canonRoot, opts.Harnesses)
	if err != nil {
		return InitReport{}, err
	}
	if opts.GlobalHooks && explicitNone {
		return InitReport{}, errors.New("--global-hooks cannot be combined with --harness none")
	}
	if opts.GlobalHooks && opts.ProjectHooks {
		return InitReport{}, errors.New("--global-hooks cannot be combined with --project-hooks")
	}
	ides, err := normalizeIDEs(opts.IDEs)
	if err != nil {
		return InitReport{}, err
	}
	// When no explicit --harness / --ide was passed and kn init was invoked from an active
	// MCP-only IDE (Cursor, VS Code, Gemini CLI, OpenCode, Windsurf), auto-wire that IDE's
	// MCP config instead of falling back to unrelated CLI hooks on PATH.
	if opts.Refresh {
		harnesses = nil // read from the project's records below
	} else if len(opts.Harnesses) == 0 && len(opts.IDEs) == 0 && !opts.GlobalHooks && activeIDE != "" {
		ides = []string{activeIDE}
		harnesses = detectProjectHarnessDirs(canonRoot)
	}
	bin := strings.TrimSpace(opts.BinaryPath)
	rootArg := "."
	var initWarnings []string
	if bin == "" {
		pathKn := checkProgram("kn")
		if pathKn == setupOK {
			bin = "kn"
		} else if exe, exeErr := os.Executable(); exeErr == nil && strings.TrimSpace(exe) != "" {
			bin = exe
			rootArg = canonRoot
			if pathKn == setupProgramOld {
				initWarnings = append(initWarnings, "the first kn on PATH is older than this one; wrote the absolute path of this one")
			} else if len(harnesses) != 0 || len(ides) != 0 {
				initWarnings = append(initWarnings, "kn not found on PATH; wrote absolute binary path (put kn on PATH and re-run kn init for team-portable configs)")
			}
		} else {
			bin = "kn"
		}
	} else if filepath.IsAbs(bin) && checkProgram(bin) == setupProgramGone {
		return InitReport{}, fmt.Errorf("--binary %q does not exist", bin)
	} else if filepath.IsAbs(bin) {
		rootArg = canonRoot
	}

	// Track pre-call snapshots for transaction-level rollback if any later Init step fails.
	// Only files that were readable before mutation AND actually written (marked dirty after write)
	// are restored, with postHash checks preventing rollback from clobbering concurrent user edits.
	type fileSnap struct {
		abs      string
		existed  bool
		dirty    bool
		raw      []byte
		perm     os.FileMode
		postHash string
	}
	var snaps []fileSnap
	snapIdx := map[string]int{}
	snapRelAbs := map[string]string{}
	captureSnap := func(abs string) error {
		if _, ok := snapIdx[abs]; ok {
			return nil
		}
		lfi, serr := initLstatFn(abs)
		if errors.Is(serr, os.ErrNotExist) {
			snapIdx[abs] = len(snaps)
			snaps = append(snaps, fileSnap{abs: abs, existed: false})
			return nil
		}
		if serr != nil {
			return serr
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink target %q", abs)
		}
		raw, rerr := os.ReadFile(abs)
		if rerr != nil {
			return fmt.Errorf("snapshot existing file %q: %w", abs, rerr)
		}
		snapIdx[abs] = len(snaps)
		snaps = append(snaps, fileSnap{abs: abs, existed: true, raw: raw, perm: lfi.Mode().Perm()})
		return nil
	}
	markDirty := func(abs string) {
		if idx, ok := snapIdx[abs]; ok {
			snaps[idx].dirty = true
		}
	}
	markDirtyWithHash := func(abs, postHash string) {
		if idx, ok := snapIdx[abs]; ok {
			snaps[idx].dirty = true
			snaps[idx].postHash = postHash
		}
	}
	// Resolve existing config (if already present) so state_mode: external is honored before creating state dirs.
	existingStateMode := ""
	if _, cfgStatErr := os.Stat(filepath.Join(canonRoot, filepath.FromSlash(schema.BrainConfigRel(brainDir)))); cfgStatErr == nil {
		preCfg, cfgErr := schema.LoadConfig(canonRoot)
		if cfgErr != nil {
			return InitReport{}, cfgErr
		}
		existingStateMode = preCfg.StateMode
	}

	// Acquire project lifecycle lock (ALWAYS out-of-repo under <stateBase>/locks/) BEFORE any
	// filesystem mutation so rollback runs WHILE holding the lock (Go defers execute LIFO).
	envStateDir := strings.TrimSpace(os.Getenv("KEEPNEURO_STATE_DIR"))
	ps, err := workspace.ResolveProjectState(canonRoot, envStateDir, existingStateMode, workspace.ResolveStateOpts{
		Create:        false,
		PreferProject: true,
	})
	if err != nil {
		return InitReport{}, err
	}
	stateDir := ps.StateDir
	metaDir := ps.MetaDir
	if ps.CloudReason != "" {
		initWarnings = append(initWarnings, fmt.Sprintf("detected cloud/network path (%s); using external state storage at %s to protect SQLite WAL integrity", ps.CloudReason, stateDir))
	}
	if ps.Mode == workspace.StateModeExternal {
		if mkErr := os.MkdirAll(stateDir, 0o700); mkErr != nil {
			return InitReport{}, fmt.Errorf("create state dir: %w", mkErr)
		}
	}
	unlockLifecycle, lerr := acquireLifecycleLock(stateDir, canonRoot)
	if lerr != nil {
		return InitReport{}, fmt.Errorf("acquire lifecycle lock: %w", lerr)
	}
	defer unlockLifecycle()
	projRootHandle, rerr := os.OpenRoot(canonRoot)
	if rerr != nil {
		return InitReport{}, fmt.Errorf("open project root handle: %w", rerr)
	}
	defer projRootHandle.Close()
	if !opts.GlobalHooks {
		if rerr := reconcilePendingGlobalHooksTx(); rerr != nil {
			return InitReport{}, fmt.Errorf("reconcile pending global hooks transaction: %w", rerr)
		}
	}

	prevTrustEntry, hadPrevTrust, trustLookupErr := workspace.LookupTrustedEntry(ps.StateBase, canonRoot)
	if trustLookupErr != nil {
		return InitReport{}, fmt.Errorf("read machine trust registry: %w", trustLookupErr)
	}
	liveDirID, idErr := workspace.FileIdentity(canonRoot)
	if idErr != nil {
		return InitReport{}, fmt.Errorf("read project root identity: %w", idErr)
	}
	alreadyTrustedProject := hadPrevTrust && !prevTrustEntry.Revoked &&
		prevTrustEntry.StateMode == string(workspace.StateModeProject) &&
		prevTrustEntry.DirID != "" && liveDirID == prevTrustEntry.DirID

	// Detect legacy v2.5.0 external state directory (<stateBase>/projects/<id>) for safe migration
	// into .brain/.local/ + lazy <stateBase>/meta/<id>/ during `kn init` ONLY.
	// Never re-enter migration when this project is ALREADY actively trusted in project mode
	// (prevents stale leftover legacy files from wiping valid .brain/.local/ history).
	legacyExtDir := filepath.Join(ps.StateBase, "projects", ps.ProjectID)
	migratingLegacy := false
	if ps.Mode == workspace.StateModeProject && hasMigratableLegacyState(legacyExtDir) {
		if alreadyTrustedProject {
			initWarnings = append(initWarnings, "leftover legacy external state directory detected while project is already active in .brain/.local/; preserving current project state")
		} else {
			if verr := consistency.ValidateIngestTxForDeinit(canonRoot, legacyExtDir); verr != nil {
				return InitReport{}, fmt.Errorf("cannot migrate legacy state with pending ingest transaction: %w", verr)
			}
			if verr := consistency.ValidateIngestTxForDeinit(canonRoot, metaDir); verr != nil {
				return InitReport{}, fmt.Errorf("cannot initialize with pending ingest transaction: %w", verr)
			}
			migratingLegacy = true
		}
	}

	trustRegistryTouched := false
	writtenNonce := ""
	_, brainExistedErr := os.Lstat(filepath.Join(canonRoot, brainDir))
	if brainExistedErr != nil && !errors.Is(brainExistedErr, os.ErrNotExist) {
		return InitReport{}, fmt.Errorf("stat %s directory: %w", brainDir, brainExistedErr)
	}
	brainPreExisted := brainExistedErr == nil
	_, localExistedErr := os.Lstat(filepath.Join(canonRoot, brainDir, schema.BrainLocalDir))
	if localExistedErr != nil && !errors.Is(localExistedErr, os.ErrNotExist) {
		return InitReport{}, fmt.Errorf("stat %s/%s directory: %w", brainDir, schema.BrainLocalDir, localExistedErr)
	}
	localPreExisted := localExistedErr == nil
	localCreatedByInit := false
	initCommitted := false
	commitGlobalHooks := func() error { return nil }
	rollbackGlobalHooks := func() error { return nil }
	undoGitExclude := func() error { return nil }
	var createdEmptyDirs []string
	var createdBootFiles []string
	defer func() {
		if initCommitted {
			return
		}
		if trustRegistryTouched && writtenNonce != "" {
			var prevPtr *workspace.TrustedProject
			if hadPrevTrust {
				cp := prevTrustEntry
				prevPtr = &cp
			}
			if rbErr := workspace.RestoreTrustedProjectEntry(ps.StateBase, ps.ProjectID, writtenNonce, prevPtr); rbErr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("trusted registry rollback failed: %w", rbErr))
			}
		}
		if rbErr := rollbackGlobalHooks(); rbErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("global hooks rollback failed: %w", rbErr))
		}
		if geErr := undoGitExclude(); geErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("git exclude rollback failed: %w", geErr))
		}
		for i := len(createdBootFiles) - 1; i >= 0; i-- {
			_ = os.Remove(filepath.Join(canonRoot, filepath.FromSlash(createdBootFiles[i])))
		}
		for i := len(snaps) - 1; i >= 0; i-- {
			s := snaps[i]
			if !s.dirty {
				continue
			}
			if s.postHash != "" {
				cur, rerr := os.ReadFile(s.abs)
				if errors.Is(rerr, os.ErrNotExist) {
					continue
				}
				if rerr != nil {
					retErr = errors.Join(retErr, fmt.Errorf("rollback cannot verify %q: %w", s.abs, rerr))
					continue
				}
				if sha256Bytes(cur) != s.postHash {
					continue
				}
			}
			if s.existed {
				if werr := workspace.WriteFileAtomic(s.abs, s.raw, s.perm); werr != nil {
					retErr = errors.Join(retErr, fmt.Errorf("rollback restore %q: %w", s.abs, werr))
				}
			} else {
				if rerr := os.Remove(s.abs); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
					retErr = errors.Join(retErr, fmt.Errorf("rollback remove %q: %w", s.abs, rerr))
				}
			}
		}
		for i := len(createdEmptyDirs) - 1; i >= 0; i-- {
			_ = os.Remove(createdEmptyDirs[i])
		}
		if ps.Mode == workspace.StateModeProject && localCreatedByInit {
			if cerr := clearKnownUntrustedRuntimeFiles(stateDir); cerr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("rollback clear runtime files: %w", cerr))
			}
			_ = removeFileRetry(filepath.Join(stateDir, ".gitignore"))
			_ = removeEmptyDirRetry(stateDir)
		}
		if !brainPreExisted {
			for _, d := range []string{
				schema.BrainDecisionsRel(brainDir),
				schema.BrainSolvedRel(brainDir),
				schema.BrainMemoryRel(brainDir),
				schema.BrainWikiRel(brainDir),
				brainDir,
			} {
				_ = os.Remove(filepath.Join(canonRoot, filepath.FromSlash(d)))
			}
		}
	}()

	for _, dir := range []string{schema.BrainDecisionsRel(brainDir), schema.BrainSolvedRel(brainDir), schema.BrainWikiRel(brainDir)} {
		abs, err := resolveNoSymlink(canonRoot, dir)
		if err != nil {
			return InitReport{}, err
		}
		if err := os.MkdirAll(abs, 0o755); err != nil {
			return InitReport{}, err
		}
	}
	defCfg := schema.DefaultConfig()
	archiveCandidates := detectArchiveCandidateDirs(canonRoot)
	var modified []string
	for _, f := range [][2]string{
		{schema.BrainConfigRel(brainDir), fmt.Sprintf("schema_version: %d\ntoken_budget_turn: %d\ntoken_budget_session: %d\nrecall_budget_open: %d\nautonomy: %s\nmax_auto_per_session: %d\nstrict_floor: %.2f\n",
			schema.SchemaVersion, defCfg.TokenBudgetTurn, defCfg.TokenBudgetSession, defCfg.RecallBudgetOpen, defCfg.Autonomy, defCfg.MaxAutoPerSession, defCfg.StrictFloor)},
		{schema.BrainIgnoreRel(brainDir), buildDefaultBrainIgnore(archiveCandidates)},
	} {
		abs, err := resolveNoSymlink(canonRoot, f[0])
		if err != nil {
			return InitReport{}, err
		}
		if _, err := os.Stat(abs); errors.Is(err, os.ErrNotExist) {
			if err := captureSnap(abs); err != nil {
				return InitReport{}, err
			}
			rawDoc := []byte(f[1])
			if err := workspace.WriteFileAtomic(abs, rawDoc, 0o644); err != nil {
				return InitReport{}, err
			}
			markDirtyWithHash(abs, sha256Bytes(rawDoc))
			modified = append(modified, f[0])
		}
	}
	if _, err := schema.LoadConfig(canonRoot); err != nil {
		return InitReport{}, err
	}
	var migratedMetaHashes map[string]string
	if migratingLegacy {
		var merr error
		migratedMetaHashes, merr = copyLegacyMetaArtifacts(legacyExtDir, metaDir)
		if merr != nil {
			return InitReport{}, fmt.Errorf("migrate legacy ownership/backups: %w", merr)
		}
	}
	trustPath := filepath.Join(stateDir, "trust.json")
	ownPath := filepath.Join(metaDir, "ownership.json")
	hookSrcPath := filepath.Join(stateDir, hookSourcesFile)
	if ps.Mode == workspace.StateModeExternal {
		if err := captureSnap(trustPath); err != nil {
			return InitReport{}, err
		}
		if err := captureSnap(hookSrcPath); err != nil {
			return InitReport{}, err
		}
		markDirty(hookSrcPath)
	}
	if err := captureSnap(ownPath); err != nil {
		return InitReport{}, err
	}
	ledger, err := workspace.LoadOwnership(metaDir)
	if err != nil {
		return InitReport{}, err
	}
	var moved movedOwnership
	if brainPreExisted && !hadPrevTrust && len(ledger.Entries) == 0 {
		moved = findMovedOwnership(ps, liveDirID)
	}
	markDirty(ownPath)
	explicitHarnesses := len(opts.Harnesses) > 0
	hookSources := map[string]string{}
	if prevHS, ok := LoadHookSources(stateDir); ok {
		for k, v := range prevHS.Sources {
			hookSources[k] = v
		}
	} else if migratingLegacy {
		if prevHS, ok := LoadHookSources(legacyExtDir); ok {
			for k, v := range prevHS.Sources {
				hookSources[k] = v
			}
		}
	}
	if opts.Refresh {
		if len(hookSources) == 0 {
			hookSources = projectHookSources(stateDir, ledger)
		}
		for _, h := range hookHarnesses {
			// A route to global hooks or the plugin that are gone has nothing to refresh.
			if src := hookSources[h]; src == "project" || (src != "" && (isGlobalHookActive(h) || (h == "claude" && isClaudePluginEnabled()))) {
				harnesses = append(harnesses, h)
			}
		}
		for rel := range ledger.Entries {
			if ide := ideOfConfig(rel); ide != "" && !slices.Contains(ides, ide) {
				ides = append(ides, ide)
			}
		}
	}
	// ownsMCP keeps MCP entries of earlier inits up to date during a refresh.
	ownsMCP := func(rel string) bool {
		_, owned := ledger.Entries[rel]
		return opts.WithMCP || (opts.Refresh && owned)
	}
	rep = InitReport{
		ProjectRoot:   canonRoot,
		StateMode:     string(ps.Mode),
		StateDir:      stateDir,
		MetaDir:       metaDir,
		ActiveSession: activeSession,
		Harnesses:     harnesses,
		IDEs:          ides,
		Warnings:      initWarnings,
	}
	globalCommitToken := ""
	if opts.GlobalHooks {
		reqHarnesses := harnesses
		if !explicitHarnesses {
			reqHarnesses = nil
		}
		tok, terr := generateTxToken()
		if terr != nil {
			return InitReport{}, terr
		}
		gInstalled, gFiles, gWarns, gCommit, gRollback, gErr := InstallGlobalHooksTransactionalForProject(canonRoot, stateDir, tok, reqHarnesses, opts.BinaryPath)
		if gErr != nil {
			return InitReport{}, gErr
		}
		globalCommitToken = tok
		commitGlobalHooks = gCommit
		rollbackGlobalHooks = gRollback
		rep.GlobalHookFiles = gFiles
		rep.Warnings = append(rep.Warnings, gWarns...)
		// Hand-edited global hooks are preserved. If they are incomplete, keep
		// the working project hooks instead of leaving the assistant without any.
		gInstalled = slices.DeleteFunc(gInstalled, func(h string) bool {
			if !globalHooksOutdated(h) {
				return false
			}
			_, target, _ := globalHookTargetPath(h)
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s: the global hooks in %s are incomplete, so this project was not switched to them; delete the KeepNeuro entries there and run the command again", h, target))
			return true
		})
		harnesses = gInstalled
		rep.Harnesses = gInstalled
		for _, h := range gInstalled {
			hookSources[h] = "global"
			if h == "claude" && isClaudePluginEnabled() {
				rep.Warnings = append(rep.Warnings, "Claude Code plugin is also enabled; routing this project to global hooks in hook-sources.json to avoid duplicate runs")
			}
			if h == "codex" {
				rep.CodexStatus = "pending_trust"
			}
		}
	} else if len(harnesses) == 0 && !explicitHarnesses && len(ides) == 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("no harness or active IDE detected (.claude/.codex/.agents or CLI on PATH); initialized %s/ only — run 'kn init --harness claude|codex|antigravity|all', '--global-hooks', or '--ide cursor|vscode|gemini|opencode|windsurf'", brainDir))
	}
	hookCmd := func(harness, ev string) string {
		if bin == "kn" && rootArg == "." {
			return fmt.Sprintf("kn hook %s %s --root .", harness, ev)
		}
		// Codex CLI on Windows executes hook commands via pwsh.exe / powershell.exe -Command,
		// where a leading quoted path requires the PowerShell call operator (&) and single-quoted literal args.
		if harness == "codex" && runtime.GOOS == "windows" {
			return fmt.Sprintf("& %s hook %s %s --root %s", quotePowerShellArg(bin), harness, ev, quotePowerShellArg(rootArg))
		}
		return fmt.Sprintf("%s hook %s %s --root %s", quoteShellArg(bin), harness, ev, quoteShellArg(rootArg))
	}
	snapManagedRel := func(rel string) (snapExpect, error) {
		abs, aerr := resolveNoSymlink(canonRoot, rel)
		if aerr != nil {
			return snapExpect{}, aerr
		}
		if err := captureSnap(abs); err != nil {
			return snapExpect{}, err
		}
		snapRelAbs[rel] = abs
		parent := filepath.Dir(abs)
		if parent != canonRoot {
			if _, perr := os.Stat(parent); errors.Is(perr, os.ErrNotExist) {
				createdEmptyDirs = append(createdEmptyDirs, parent)
			}
		}
		s := snaps[snapIdx[abs]]
		exp := snapExpect{root: projRootHandle, checked: true, existed: s.existed, created: !s.existed}
		if s.existed {
			exp.preHash = sha256Bytes(s.raw)
			if isHookOrBlockFile(rel) {
				if err := moved.recoverEntry(metaDir, &ledger, rel, abs, exp.preHash); err != nil {
					return snapExpect{}, err
				}
				prev := ledger.Entries[rel]
				exp.created = prev.PreHash == "" && matchesManagedFile(prev, rel, abs, exp.preHash)
			}
		}
		return exp, nil
	}
	onWrittenRel := func(rel string) func(string) {
		return func(postHash string) {
			if abs, ok := snapRelAbs[rel]; ok {
				markDirtyWithHash(abs, postHash)
			}
		}
	}
	cleanLocalHookIfOwned := func(rel string, stripFn func(map[string]any) bool) error {
		entry, owned := ledger.Entries[rel]
		if !owned {
			return nil
		}
		abs, aerr := resolveNoSymlink(canonRoot, rel)
		if aerr != nil {
			return aerr
		}
		if _, serr := os.Stat(abs); errors.Is(serr, os.ErrNotExist) {
			delete(ledger.Entries, rel)
			return nil
		}
		if _, err := snapManagedRel(rel); err != nil {
			return err
		}
		action, cerr := cleanOwnedJSONFile(canonRoot, metaDir, abs, entry, true, stripFn)
		if cerr != nil {
			return cerr
		}
		if action != "" && action != "noop" {
			markDirty(abs)
		}
		if action == "remove" || action == "restore" {
			delete(ledger.Entries, rel)
			_ = workspace.RemoveOwnership(metaDir, rel)
			parent := filepath.Dir(abs)
			if parent != canonRoot {
				if rem, rerr := os.ReadDir(parent); rerr == nil && len(rem) == 0 {
					_ = os.Remove(parent)
				}
			}
		}
		return nil
	}
	wroteProjectLocalHook := false
	for _, h := range harnesses {
		// Determine whether this harness should skip project-local hook files (global/plugin already active).
		skipLocalHooks := opts.GlobalHooks
		forceProjectHooks := explicitHarnesses || opts.ProjectHooks
		// A refresh moves project hooks to the global ones only when they are dead
		// or start an older kn. Otherwise it rewrites them in place.
		stayProject := opts.Refresh && hookSources[h] == "project" && !checkProjectHooks(canonRoot, h).replaceable()
		if !opts.GlobalHooks {
			if h == "claude" && isClaudePluginEnabled() {
				if !forceProjectHooks && !stayProject {
					skipLocalHooks = true
					hookSources["claude"] = "plugin"
				} else {
					hookSources["claude"] = "project"
					rep.Warnings = append(rep.Warnings, "Claude Code plugin is enabled; routing this repo to project hooks to prevent double execution")
				}
			} else if isGlobalHookActive(h) {
				keepProject := stayProject || (hookSources[h] == "project" && globalHooksOutdated(h))
				if !forceProjectHooks && !keepProject {
					skipLocalHooks = true
					hookSources[h] = "global"
				} else {
					hookSources[h] = "project"
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("user-global KeepNeuro hooks are active for %s; routing this repo to project hooks to prevent double execution", h))
				}
			} else {
				hookSources[h] = "project"
			}
		}
		switch h {
		case "claude":
			if skipLocalHooks {
				err = cleanLocalHookIfOwned(".claude/settings.local.json", stripProjectHooks)
			} else {
				var exp snapExpect
				if exp, err = snapManagedRel(".claude/settings.local.json"); err == nil {
					err = mergeJSONFile(canonRoot, metaDir, &ledger, ".claude/settings.local.json", keepNeuroTag, exp, onWrittenRel(".claude/settings.local.json"), func(obj map[string]any) (bool, string) {
						hooks := ensureMap(obj, "hooks")
						matchers := map[string]string{
							"PostToolUse":        claudePostToolMatcher,
							"PostToolUseFailure": claudeShellMatcher,
						}
						for _, ev := range []string{"UserPromptSubmit", "PostToolUse", "PostToolUseFailure", "Stop"} {
							entry := map[string]any{
								"id":    keepNeuroTag,
								"hooks": []any{map[string]any{"type": "command", "command": hookCmd("claude", ev)}},
							}
							if m := matchers[ev]; m != "" {
								entry["matcher"] = m
							}
							hooks[ev] = upsertTaggedHook(hooks[ev], entry)
						}
						return true, ""
					})
				}
				if err == nil {
					modified = append(modified, ".claude/settings.local.json")
					wroteProjectLocalHook = true
				}
			}
			if err == nil {
				if ownsMCP(".mcp.json") {
					var exp snapExpect
					if exp, err = snapManagedRel(".mcp.json"); err == nil {
						prev, alreadyOwned := ledger.Entries[".mcp.json"]
						var warn, entryHash string
						err = mergeJSONFileWithEntry(canonRoot, metaDir, &ledger, ".mcp.json", "mcpServers.keepneuro", exp, onWrittenRel(".mcp.json"), &entryHash, func(obj map[string]any, fileModified bool) (bool, string) {
							servers := ensureMap(obj, "mcpServers")
							if cur, exists := servers["keepneuro"]; exists {
								if msg := checkMCPEntryConflict(".mcp.json", "mcpServers.keepneuro", alreadyOwned, prev, cur, fileModified); msg != "" {
									warn = msg
									return false, warn
								}
							}
							ev := map[string]any{"command": bin, "args": []string{"mcp", "--root", rootArg}}
							entryHash = canonicalEntryHash(ev)
							servers["keepneuro"] = ev
							return true, ""
						})
						if warn != "" {
							rep.Warnings = append(rep.Warnings, warn)
						} else if err == nil {
							modified = append(modified, ".mcp.json")
						}
					}
				} else if _, hadMCP := ledger.Entries[".mcp.json"]; hadMCP {
					if _, serr := os.Stat(filepath.Join(canonRoot, ".mcp.json")); serr == nil {
						rep.Warnings = append(rep.Warnings, "legacy KeepNeuro MCP entry remains in .mcp.json (hooks-only is now default; pass '--with-mcp' to keep MCP or run 'kn deinit --apply && kn init' to switch to hooks-only)")
					}
				}
			}
		case "codex":
			if skipLocalHooks {
				err = cleanLocalHookIfOwned(".codex/hooks.json", stripProjectHooks)
			} else {
				var exp snapExpect
				if exp, err = snapManagedRel(".codex/hooks.json"); err == nil {
					err = mergeJSONFile(canonRoot, metaDir, &ledger, ".codex/hooks.json", keepNeuroTag, exp, onWrittenRel(".codex/hooks.json"), func(obj map[string]any) (bool, string) {
						hooks := ensureMap(obj, "hooks")
						for _, ev := range []string{"UserPromptSubmit", "PostToolUse", "Stop"} {
							entry := map[string]any{
								"id":    keepNeuroTag,
								"hooks": []any{map[string]any{"type": "command", "command": hookCmd("codex", ev)}},
							}
							if ev == "PostToolUse" {
								entry["matcher"] = "Bash|apply_patch"
							}
							hooks[ev] = upsertTaggedHook(hooks[ev], entry)
						}
						return true, ""
					})
				}
				if err == nil {
					modified = append(modified, ".codex/hooks.json")
					rep.CodexStatus = "pending_trust"
					wroteProjectLocalHook = true
				}
			}
			if err == nil {
				if ownsMCP(".codex/config.toml") {
					var exp snapExpect
					if exp, err = snapManagedRel(".codex/config.toml"); err == nil {
						block := fmt.Sprintf("%s\n[mcp_servers.keepneuro]\ncommand = %s\nargs = [\"mcp\", \"--root\", %s]\n%s", codexBlockStart, strconv.Quote(bin), strconv.Quote(rootArg), codexBlockEnd)
						var warn string
						warn, err = upsertTextBlockFile(canonRoot, metaDir, &ledger, ".codex/config.toml", codexBlockStart, codexBlockEnd, block, codexMCPTableRe, exp, onWrittenRel(".codex/config.toml"))
						if warn != "" {
							rep.Warnings = append(rep.Warnings, warn)
						} else if err == nil {
							modified = append(modified, ".codex/config.toml")
						}
					}
				} else if _, hadMCP := ledger.Entries[".codex/config.toml"]; hadMCP {
					if _, serr := os.Stat(filepath.Join(canonRoot, ".codex", "config.toml")); serr == nil {
						rep.Warnings = append(rep.Warnings, "legacy KeepNeuro MCP entry remains in .codex/config.toml (hooks-only is now default; pass '--with-mcp' to keep MCP or run 'kn deinit --apply && kn init' to switch to hooks-only)")
					}
				}
			}
		case "antigravity":
			if skipLocalHooks {
				err = cleanLocalHookIfOwned(".agents/hooks.json", stripProjectAgyHooks)
			} else {
				var exp snapExpect
				if exp, err = snapManagedRel(".agents/hooks.json"); err == nil {
					err = mergeJSONFile(canonRoot, metaDir, &ledger, ".agents/hooks.json", keepNeuroTag, exp, onWrittenRel(".agents/hooks.json"), func(obj map[string]any) (bool, string) {
						obj[keepNeuroTag] = map[string]any{
							"PreInvocation": []any{
								map[string]any{"type": "command", "command": hookCmd("antigravity", "PreInvocation")},
							},
							"PostToolUse": []any{
								map[string]any{
									"matcher": antigravityPostToolMatcher,
									"hooks":   []any{map[string]any{"type": "command", "command": hookCmd("antigravity", "PostToolUse")}},
								},
							},
							"Stop": []any{
								map[string]any{"type": "command", "command": hookCmd("antigravity", "Stop")},
							},
						}
						return true, ""
					})
				}
				if err == nil {
					modified = append(modified, ".agents/hooks.json")
					wroteProjectLocalHook = true
				}
			}
			if err == nil && opts.WithMCP {
				mcpKey := "keepneuro-" + sanitizeProjectSlug(filepath.Base(canonRoot))
				rep.AntigravityMCPMsg = fmt.Sprintf(`Add to ~/.gemini/config/mcp_config.json (Antigravity 2.0 / agy CLI; legacy IDE: ~/.gemini/antigravity/mcp_config.json): {"mcpServers":{%s:{"command":%s,"args":["mcp","--root",%s]}}}`, strconv.Quote(mcpKey), strconv.Quote(bin), strconv.Quote(canonRoot))
			}
		}
		if err != nil {
			return InitReport{}, err
		}
	}
	if len(ides) > 0 {
		ideMods, ideErr := applyIDEConfigs(canonRoot, metaDir, bin, rootArg, ides, &ledger, snapManagedRel, onWrittenRel, &rep)
		if ideErr != nil {
			return InitReport{}, ideErr
		}
		modified = append(modified, ideMods...)
	}
	if opts.AgentsBridge {
		exp, err := snapManagedRel("AGENTS.md")
		if err != nil {
			return InitReport{}, err
		}
		if _, err := upsertTextBlockFile(canonRoot, metaDir, &ledger, "AGENTS.md", agentsBridgeStart, agentsBridgeEnd, agentsBridgeBody, nil, exp, onWrittenRel("AGENTS.md")); err != nil {
			return InitReport{}, err
		}
		modified = append(modified, "AGENTS.md")
	}
	if opts.Local {
		if commonGit, _, _, ok := workspace.ResolveVerifiedGitCommonDir(canonRoot); ok {
			brainPat := brainDir + "/"
			patSet := map[string]bool{brainPat: true}
			addLocalPat := func(p string) {
				p = strings.TrimSpace(filepath.ToSlash(p))
				if p == "" || strings.HasPrefix(p, brainPat) || p == brainDir {
					return
				}
				if !patSet[p] {
					patSet[p] = true
					if isGitTrackedFile(ctx, canonRoot, p) {
						rep.Warnings = append(rep.Warnings, fmt.Sprintf("--local: %s is already tracked by git (.git/info/exclude only hides untracked files)", p))
					}
				}
			}
			for rel := range ledger.Entries {
				addLocalPat(rel)
			}
			for _, m := range modified {
				addLocalPat(m)
			}
			localPatterns := []string{brainPat}
			var extraPats []string
			for p := range patSet {
				if p != brainPat {
					extraPats = append(extraPats, p)
				}
			}
			slices.Sort(extraPats)
			localPatterns = append(localPatterns, extraPats...)
			projID := workspace.ProjectID(canonRoot)
			unlockEx, lerr := workspace.AcquireGitExcludeLock(stateDir, commonGit)
			if lerr != nil {
				return InitReport{}, fmt.Errorf("acquire git exclude lock: %w", lerr)
			}
			prevBlock, hadPrevBlock, berr := extractGitLocalExcludeBlock(canonRoot, projID)
			if berr != nil {
				unlockEx()
				return InitReport{}, berr
			}
			uerr := upsertGitLocalExclude(canonRoot, projID, localPatterns)
			unlockEx()
			if uerr != nil {
				return InitReport{}, uerr
			}
			undoGitExclude = func() error {
				uLock, gerr := workspace.AcquireGitExcludeLock(stateDir, commonGit)
				if gerr != nil {
					return gerr
				}
				defer uLock()
				if hadPrevBlock {
					return upsertGitLocalExcludeRawBlock(canonRoot, projID, prevBlock)
				}
				_, cerr := cleanGitLocalExclude(canonRoot, projID, true)
				return cerr
			}
		} else {
			rep.Warnings = append(rep.Warnings, "--local specified but no verified .git repository found; skipped .git/info/exclude")
		}
	}
	if opts.BootstrapGit {
		bootRecs, bootWarn := bootstrapGitHistory(ctx, canonRoot)
		if bootWarn != "" {
			rep.Warnings = append(rep.Warnings, bootWarn)
		}
		if len(bootRecs) > 0 {
			createdBootFiles = append(createdBootFiles, bootRecs...)
			rep.BootstrappedRecords = bootRecs
			modified = append(modified, bootRecs...)
		}
	}

	var syncStats index.SyncStats
	var legacyMigrationUnlocks []func()
	releaseLegacyMigrationLocks := func() {
		for i := len(legacyMigrationUnlocks) - 1; i >= 0; i-- {
			legacyMigrationUnlocks[i]()
		}
		legacyMigrationUnlocks = nil
	}
	defer releaseLegacyMigrationLocks()
	finalizeUsageMigration := func(bool) error { return nil }
	defer func() { _ = finalizeUsageMigration(false) }()

	if ps.Mode == workspace.StateModeProject {
		localDir, lerr := workspace.EnsureProjectLocalDir(canonRoot, brainDir)
		if lerr != nil {
			return InitReport{}, lerr
		}
		if !localPreExisted {
			localCreatedByInit = true
		}
		stateDir = localDir
		rep.StateDir = stateDir

		trustedProjectReinit := !migratingLegacy && alreadyTrustedProject

		if migratingLegacy {
			// Freeze legacy external writers strictly in canonical lock order
			// (lifecycle -> queue-process -> memory-auto -> pending-events -> sync -> usage-recover -> usage BEGIN EXCLUSIVE -> trusted.lock)
			// across snapshot + trusted.json commit + trust.json removal so zero events or telemetry are lost.
			for _, lockName := range []string{"queue-process.lock", "memory-auto.lock", "pending-events.lock", "sync.lock", "usage-recover.lock"} {
				unlock, lkErr := workspace.AcquireLock(filepath.Join(legacyExtDir, lockName), 5*time.Second)
				if lkErr != nil {
					return InitReport{}, fmt.Errorf("acquire legacy migration lock %s: %w", lockName, lkErr)
				}
				legacyMigrationUnlocks = append(legacyMigrationUnlocks, unlock)
			}
		}

		alreadyBoundIndex := false
		if trustedProjectReinit {
			idxVErr := workspace.VerifySQLiteBeforeOpen(stateDir, canonRoot, "index.sqlite3", false)
			switch {
			case idxVErr == nil:
				alreadyBoundIndex = true
			case errors.Is(idxVErr, os.ErrNotExist) || errors.Is(idxVErr, workspace.ErrSQLiteBindingMismatch):
				alreadyBoundIndex = false
			default:
				return InitReport{}, fmt.Errorf("verify index store before re-init: %w", idxVErr)
			}
		}
		var st *index.Store
		if alreadyBoundIndex {
			st, err = index.Open(stateDir, canonRoot)
		} else {
			if trustedProjectReinit {
				// Trusted re-init whose index is missing or has a definitive binding mismatch:
				// clear ONLY index.sqlite3* so valid usage.sqlite3, HMAC auto-journal.json, and pending-events.jsonl survive!
				if cerr := clearSQLiteFilesOnly(stateDir, "index.sqlite3"); cerr != nil {
					return InitReport{}, cerr
				}
			} else {
				// Fresh / untrusted / cross-PC copy / legacy migration: clear ONLY known rebuildable runtime
				// files before creating fresh DBs so untrusted pre-existing SQLite files are never opened.
				if cerr := clearKnownUntrustedRuntimeFiles(stateDir); cerr != nil {
					return InitReport{}, cerr
				}
			}
			st, err = index.OpenForInit(stateDir, canonRoot)
		}
		if err != nil {
			return InitReport{}, err
		}
		syncStats, err = st.Sync(ctx, canonRoot, false)
		closeErr := st.Close()
		if err != nil {
			return InitReport{}, errors.Join(err, closeErr)
		}
		if closeErr != nil {
			return InitReport{}, closeErr
		}

		if migratingLegacy {
			fin, merr := telemetry.MigrateUsageSnapshot(ctx, legacyExtDir, stateDir)
			if merr != nil {
				return InitReport{}, fmt.Errorf("migrate legacy telemetry: %w", merr)
			}
			finalizeUsageMigration = fin
		} else if trustedProjectReinit {
			usageVErr := workspace.VerifySQLiteBeforeOpen(stateDir, "", "usage.sqlite3", false)
			switch {
			case usageVErr == nil:
				u, uerr := telemetry.Open(stateDir)
				if uerr != nil {
					return InitReport{}, fmt.Errorf("open usage store: %w", uerr)
				}
				if cerr := u.Close(); cerr != nil {
					return InitReport{}, fmt.Errorf("close usage store: %w", cerr)
				}
			case errors.Is(usageVErr, os.ErrNotExist) || errors.Is(usageVErr, workspace.ErrSQLiteBindingMismatch):
				// Only rebuild usage.sqlite3 on genuine absence or definitive binding mismatch;
				// transient I/O, symlink/directory, or registry-read errors fail closed below.
				if cerr := clearSQLiteFilesOnly(stateDir, "usage.sqlite3"); cerr != nil {
					return InitReport{}, cerr
				}
				u, uerr := telemetry.OpenForInit(stateDir)
				if uerr != nil {
					return InitReport{}, fmt.Errorf("init usage store: %w", uerr)
				}
				if cerr := u.Close(); cerr != nil {
					return InitReport{}, fmt.Errorf("close usage store: %w", cerr)
				}
			default:
				return InitReport{}, fmt.Errorf("verify usage store before re-init: %w", usageVErr)
			}
		} else {
			u, uerr := telemetry.OpenForInit(stateDir)
			if uerr != nil {
				return InitReport{}, fmt.Errorf("init usage store: %w", uerr)
			}
			if cerr := u.Close(); cerr != nil {
				return InitReport{}, fmt.Errorf("close usage store: %w", cerr)
			}
		}

		hmacKey := ""
		var migratedRev uint64
		preserveMinRev := false
		unlockReinitAuto := func() {}
		defer func() { unlockReinitAuto() }()
		if migratingLegacy {
			if hadPrevTrust && len(prevTrustEntry.HMACKey) >= 32 {
				hmacKey = prevTrustEntry.HMACKey
			} else {
				hmacKey, err = workspace.GenerateHMACKey()
				if err != nil {
					return InitReport{}, err
				}
			}
			migratedRev, err = memory.MigrateAutoJournal(legacyExtDir, stateDir, hmacKey, ps.ProjectID)
			if err != nil {
				return InitReport{}, fmt.Errorf("migrate legacy auto-journal: %w", err)
			}
			if perr := MigratePendingEvents(legacyExtDir, stateDir, hmacKey, ps.ProjectID); perr != nil {
				return InitReport{}, fmt.Errorf("migrate legacy pending events: %w", perr)
			}
			preserveMinRev = migratedRev > 0
		} else if trustedProjectReinit {
			// Hold memory-auto.lock (canonical order: lifecycle -> memory-auto -> trusted.lock)
			// across InspectSignedJournal and WriteTrustedProject so concurrent autonomous writes
			// cannot advance journal_min_rev mid-inspection and trigger a false rollback reset.
			ul, lkErr := workspace.AcquireLock(filepath.Join(stateDir, "memory-auto.lock"), 5*time.Second)
			if lkErr != nil {
				return InitReport{}, fmt.Errorf("acquire memory-auto lock for re-init: %w", lkErr)
			}
			unlockReinitAuto = ul
			validJournal, jerr := memory.InspectSignedJournal(canonRoot, stateDir)
			if jerr != nil {
				return InitReport{}, fmt.Errorf("inspect auto-journal.json: %w", jerr)
			}
			if validJournal {
				preserveMinRev = true
			} else {
				if rerr := removeFileRetry(filepath.Join(stateDir, "auto-journal.json")); rerr != nil {
					return InitReport{}, fmt.Errorf("clear invalid auto-journal.json: %w", rerr)
				}
			}
		}

		// Publish trusted.json LAST as the single atomic commit point across project and global state,
		// binding live DirID + DB/WAL/SHM FileIDs + HMACKey + HookSources + InitTxToken.
		trustRegistryTouched = true
		savedEntry, werr := workspace.WriteTrustedProject(workspace.WriteTrustedProjectParams{
			StateBase:      ps.StateBase,
			ProjectRoot:    canonRoot,
			StateMode:      workspace.StateModeProject,
			BrainDir:       brainDir,
			StateDir:       stateDir,
			InitTxToken:    globalCommitToken,
			HookSources:    hookSources,
			HMACKey:        hmacKey,
			MinJournalRev:  migratedRev,
			PreserveHMAC:   hmacKey == "" && trustedProjectReinit,
			PreserveMinRev: preserveMinRev,
		})
		if werr != nil {
			return InitReport{}, werr
		}
		writtenNonce = savedEntry.WriteNonce
		unlockReinitAuto()
		unlockReinitAuto = func() {}
		if migratingLegacy {
			// 1. Disarm legacy trust.json while legacy locks & BEGIN EXCLUSIVE on usage.sqlite3 are held.
			if rerr := removeFileRetry(filepath.Join(legacyExtDir, "trust.json")); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("legacy cleanup could not disarm trust.json: %v", rerr))
			}
			// 2. Fence legacy usage.sqlite3 with RAISE(ABORT) triggers inside BEGIN EXCLUSIVE and close it
			//    so no lingering legacy handle can commit lost rows before file deletion. If fencing fails,
			//    preserve legacy usage.sqlite3* rather than deleting an unfenced DB.
			skipUsageDelete := false
			if ferr := finalizeUsageMigration(true); ferr != nil {
				skipUsageDelete = true
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("legacy usage db fencing failed (preserved legacy usage.sqlite3): %v", ferr))
			}
			// 3. Clean SHA-256-reverified non-lock legacy data while the 5 file locks remain held.
			if cw := cleanupLegacyExternalDataLocked(legacyExtDir, migratedMetaHashes, skipUsageDelete); len(cw) > 0 {
				rep.Warnings = append(rep.Warnings, cw...)
			}
			// 4. Release our 5 legacy file locks (ownership-verified FileLock.Release removes our locks).
			releaseLegacyMigrationLocks()
		}
		if len(hookSources) > 0 {
			rep.HookSources = hookSources
		}
	} else {
		if len(hookSources) > 0 {
			if err := WriteHookSources(stateDir, hookSources); err != nil {
				return InitReport{}, err
			}
			rep.HookSources = hookSources
		}
		st, err := index.Open(stateDir, canonRoot)
		if err != nil {
			return InitReport{}, err
		}
		syncStats, err = st.Sync(ctx, canonRoot, false)
		closeErr := st.Close()
		if err != nil {
			return InitReport{}, errors.Join(err, closeErr)
		}
		if closeErr != nil {
			return InitReport{}, closeErr
		}
		u, uerr := telemetry.Open(stateDir)
		if uerr != nil {
			return InitReport{}, fmt.Errorf("open usage store: %w", uerr)
		}
		if cerr := u.Close(); cerr != nil {
			return InitReport{}, fmt.Errorf("close usage store: %w", cerr)
		}
		// Write trust.json LAST after hooks and initial sync succeed so interrupted Init never trusts partial state.
		markDirty(trustPath)
		trustRegistryTouched = true
		if err := workspace.WriteTrustWithToken(stateDir, canonRoot, globalCommitToken); err != nil {
			return InitReport{}, err
		}
	}

	initCommitted = true
	if cerr := commitGlobalHooks(); cerr != nil {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("global hooks journal cleanup warning (reconciled on next run): %v", cerr))
	}
	if migratingLegacy {
		if cw := finalizeLegacyExternalDirCleanup(legacyExtDir); len(cw) > 0 {
			rep.Warnings = append(rep.Warnings, cw...)
		}
	}
	_, _ = workspace.PruneTrustedRegistrySilent(envStateDir, time.Now().UTC())
	if ps.Mode == workspace.StateModeProject {
		if dw := dockerIgnoreLocalWarning(canonRoot, brainDir); dw != "" {
			rep.Warnings = append(rep.Warnings, dw)
		}
	}
	if wroteProjectLocalHook && !opts.GlobalHooks && !opts.ProjectHooks && !explicitHarnesses {
		rep.Warnings = append(rep.Warnings, "tip: run 'kn init --global-hooks' once on this machine so every project keeps only a single .brain/ folder (no .claude/.codex/.agents)")
	}
	if syncStats.Errors > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("initial index completed with %d unreadable/skipped file error(s); run 'kn doctor' or 'kn sync --full' for details", syncStats.Errors))
	}
	if len(archiveCandidates) > 0 {
		if m, merr := workspace.NewIgnoreMatcher(canonRoot); merr == nil {
			for _, cand := range archiveCandidates {
				rawDir := strings.TrimSuffix(strings.TrimPrefix(cand, "/"), "/")
				if !m.Match(rawDir, true) {
					rep.SuggestedIgnores = append(rep.SuggestedIgnores, escapeBrainIgnoreRule(cand))
				}
			}
		} else {
			for _, cand := range archiveCandidates {
				rep.SuggestedIgnores = append(rep.SuggestedIgnores, escapeBrainIgnoreRule(cand))
			}
		}
	}
	rep.ModifiedFiles, rep.IndexFiles = modified, syncStats.Indexed+syncStats.Skipped
	RefreshObsidianQuiet(canonRoot)
	return rep, nil
}

// buildDefaultBrainIgnore formats the initial .brain/.brain-ignore file with
// conservative defaults plus commented archive/backup suggestions (never
// silently auto-excluding user directories).
func buildDefaultBrainIgnore(suggested []string) string {
	var b strings.Builder
	b.WriteString(".git/\n.obsidian/\nnode_modules/\ndist/\nbuild/\n*.lock\n")
	if len(suggested) > 0 {
		b.WriteString("\n# Suggested archive/backup folders detected at init (uncomment to exclude from recall & kn check):\n")
		for _, dir := range suggested {
			b.WriteString("# ")
			b.WriteString(escapeBrainIgnoreRule(dir))
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// escapeBrainIgnoreRule anchors a top-level directory entry to root ("/<name>/") and
// escapes gitignore glob metacharacters so brackets/wildcards in folder names never
// cause over-broad matching or malformed-glob parse errors.
func escapeBrainIgnoreRule(dir string) string {
	trimmed := strings.TrimSuffix(strings.TrimPrefix(dir, "/"), "/")
	var b strings.Builder
	b.Grow(len(trimmed) + 4)
	b.WriteByte('/')
	for _, r := range trimmed {
		switch r {
		case '\\', '[', ']', '*', '?':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('/')
	return b.String()
}

// detectArchiveCandidateDirs inspects top-level non-symlink directories under
// canonRoot and returns sorted "<name>/" suggestions for likely archive, old-version,
// or backup folders using token-boundary matching (so "gold", "folder", "scaffold",
// or "preview" never false-match).
func detectArchiveCandidateDirs(canonRoot string) []string {
	entries, err := os.ReadDir(canonRoot)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || e.Type()&os.ModeSymlink != 0 {
			continue
		}
		name := e.Name()
		if name == "" || strings.HasPrefix(name, ".") {
			continue
		}
		// Avoid characters that could inject comments/newlines into .brain-ignore.
		if strings.ContainsAny(name, "\r\n#") {
			continue
		}
		low := foldArchiveDirName(name)
		switch low {
		case "node_modules", "dist", "build", "target", "vendor", "venv", "__pycache__", "brain":
			continue
		}
		if isArchiveCandidateName(low) {
			out = append(out, name+"/")
		}
	}
	slices.Sort(out)
	if len(out) > 16 {
		out = out[:16]
	}
	return out
}

func foldArchiveDirName(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case 'İ', 'I', 'ı':
			b.WriteByte('i')
		case 'Ş', 'ş':
			b.WriteByte('s')
		case 'Ğ', 'ğ':
			b.WriteByte('g')
		case 'Ü', 'ü':
			b.WriteByte('u')
		case 'Ö', 'ö':
			b.WriteByte('o')
		case 'Ç', 'ç':
			b.WriteByte('c')
		default:
			if r >= 'A' && r <= 'Z' {
				b.WriteRune(r + ('a' - 'A'))
			} else {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

func splitDirTokens(folded string) []string {
	var toks []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			toks = append(toks, cur.String())
			cur.Reset()
		}
	}
	for _, r := range folded {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return toks
}

func isArchiveCandidateName(folded string) bool {
	if strings.HasPrefix(folded, "99_") || strings.HasPrefix(folded, "99-") {
		return true
	}
	toks := splitDirTokens(folded)
	for _, tok := range toks {
		switch tok {
		case "archive", "archives", "archived", "arsiv", "arsivi", "arsivler",
			"backup", "backups", "bak", "yedek", "yedekler", "yedegi",
			"old", "eski", "legacy", "deprecated", "obsolete",
			"onceki", "prev", "previous", "history":
			return true
		}
		if strings.HasPrefix(tok, "arsiv") || strings.HasPrefix(tok, "archive") ||
			strings.HasPrefix(tok, "backup") || strings.HasPrefix(tok, "yedek") ||
			strings.HasPrefix(tok, "onceki") || strings.HasPrefix(tok, "deprecated") {
			return true
		}
	}
	return false
}

func acquireLifecycleLock(stateDir, canonRoot string) (func(), error) {
	return workspace.AcquireProjectLifecycleLock(stateDir, canonRoot)
}

// Deinit reports (apply=false) or removes (apply=true) only KeepNeuro-owned entries and runtime state,
// preserving migrate-backups/ and restoring exact pre-edit bytes whenever files were untouched since Init.
func Deinit(projectRoot string, apply bool) (DeinitReport, error) {
	initAdapterInitRegexes()
	canonRoot, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		return DeinitReport{}, err
	}
	cfg, err := schema.LoadConfig(canonRoot)
	if err != nil {
		// Never trap the user inside a broken brain/config.yaml during deinit.
		cfg = schema.DefaultConfig()
		cfg.StateDir = strings.TrimSpace(os.Getenv("KEEPNEURO_STATE_DIR"))
	}
	ps, err := workspace.ResolveProjectState(canonRoot, cfg.StateDir, cfg.StateMode, workspace.ResolveStateOpts{Create: false})
	if err != nil {
		return DeinitReport{}, err
	}
	stateDir := ps.StateDir
	metaDir := ps.MetaDir
	if apply {
		unlockLifecycle, lerr := acquireLifecycleLock(stateDir, canonRoot)
		if lerr != nil {
			return DeinitReport{}, fmt.Errorf("acquire lifecycle lock: %w", lerr)
		}
		defer unlockLifecycle()
		// Reconcile any pending global-hooks-tx.json under global-lifecycle.lock BEFORE deleting trust
		// so a committed global-hooks transaction never loses its commit proof.
		if rerr := reconcilePendingGlobalHooksTx(); rerr != nil {
			return DeinitReport{}, fmt.Errorf("reconcile pending global hooks transaction: %w", rerr)
		}
		// Pre-check BEFORE any file or git-exclude mutation using the exact shared bounded validator.
		if verr := consistency.ValidateIngestTxForDeinit(canonRoot, metaDir); verr != nil {
			return DeinitReport{}, verr
		}
		if metaDir != stateDir {
			if verr := consistency.ValidateIngestTxForDeinit(canonRoot, stateDir); verr != nil {
				return DeinitReport{}, verr
			}
		}
	}
	ledger, err := workspace.LoadOwnership(metaDir)
	if err != nil {
		return DeinitReport{}, err
	}
	// After a rename the ledger still belongs to the previous project ID. Use it
	// here too, so removing a moved project does not require another init first.
	backupDir := metaDir
	if len(ledger.Entries) == 0 {
		if dirID, err := workspace.FileIdentity(canonRoot); err == nil {
			if moved := findMovedOwnership(ps, dirID); moved.dir != "" {
				ledger, backupDir = moved.ledger, moved.dir
			}
		}
	}
	rep := DeinitReport{ProjectRoot: canonRoot, StateDir: stateDir, Applied: apply}
	stripHooks := func(obj map[string]any) bool {
		hooks, ok := obj["hooks"].(map[string]any)
		if !ok {
			return false
		}
		changed := false
		for ev, rawList := range hooks {
			list, ok := rawList.([]any)
			if !ok {
				continue
			}
			var kept []any
			for _, it := range list {
				if isKeepNeuroHookItem(it) {
					changed = true
				} else {
					kept = append(kept, it)
				}
			}
			if len(kept) == 0 {
				delete(hooks, ev)
			} else {
				hooks[ev] = kept
			}
		}
		if changed && len(hooks) == 0 {
			delete(obj, "hooks")
		}
		return changed
	}
	stripAgy := func(obj map[string]any) bool {
		if _, ok := obj[keepNeuroTag]; ok {
			delete(obj, keepNeuroTag)
			return true
		}
		return stripHooks(obj)
	}
	stripMCP := func(obj map[string]any) bool {
		servers, ok := obj["mcpServers"].(map[string]any)
		if !ok {
			return false
		}
		if _, exists := servers["keepneuro"]; !exists {
			return false
		}
		delete(servers, "keepneuro")
		if len(servers) == 0 {
			delete(obj, "mcpServers")
		}
		return true
	}
	targets := []struct {
		rel string
		fn  func(string, workspace.OwnershipEntry, bool) (string, error)
	}{
		{".claude/settings.local.json", func(a string, e workspace.OwnershipEntry, d bool) (string, error) {
			return cleanOwnedJSONFile(canonRoot, backupDir, a, e, d, stripHooks)
		}},
		{".mcp.json", func(a string, e workspace.OwnershipEntry, d bool) (string, error) {
			return cleanOwnedJSONFile(canonRoot, backupDir, a, e, d, stripMCP)
		}},
		{".codex/hooks.json", func(a string, e workspace.OwnershipEntry, d bool) (string, error) {
			return cleanOwnedJSONFile(canonRoot, backupDir, a, e, d, stripHooks)
		}},
		{".codex/config.toml", func(a string, e workspace.OwnershipEntry, d bool) (string, error) {
			return cleanOwnedBlockFile(canonRoot, backupDir, a, e, codexBlockStart, codexBlockEnd, d)
		}},
		{".agents/hooks.json", func(a string, e workspace.OwnershipEntry, d bool) (string, error) {
			return cleanOwnedJSONFile(canonRoot, backupDir, a, e, d, stripAgy)
		}},
		{".cursor/mcp.json", func(a string, e workspace.OwnershipEntry, d bool) (string, error) {
			return cleanOwnedJSONFile(canonRoot, backupDir, a, e, d, stripMCP)
		}},
		{".vscode/mcp.json", func(a string, e workspace.OwnershipEntry, d bool) (string, error) {
			return cleanOwnedJSONFile(canonRoot, backupDir, a, e, d, stripVSCodeMCP)
		}},
		{".gemini/settings.json", func(a string, e workspace.OwnershipEntry, d bool) (string, error) {
			return cleanOwnedJSONFile(canonRoot, backupDir, a, e, d, stripMCP)
		}},
		{"opencode.json", func(a string, e workspace.OwnershipEntry, d bool) (string, error) {
			return cleanOwnedJSONCFile(backupDir, a, e, d, stripOpenCodeMCP)
		}},
		{"opencode.jsonc", func(a string, e workspace.OwnershipEntry, d bool) (string, error) {
			return cleanOwnedJSONCFile(backupDir, a, e, d, stripOpenCodeMCP)
		}},
		{"AGENTS.md", func(a string, e workspace.OwnershipEntry, d bool) (string, error) {
			return cleanOwnedBlockFile(canonRoot, backupDir, a, e, agentsBridgeStart, agentsBridgeEnd, d)
		}},
	}
	touchedDirs := map[string]bool{}
	for _, t := range targets {
		abs, err := resolveNoSymlink(canonRoot, t.rel)
		if err != nil {
			return rep, fmt.Errorf("deinit %s: %w", t.rel, err)
		}
		entry, owned := ledger.Entries[t.rel]
		if !owned {
			continue
		}
		if _, err := os.Stat(abs); errors.Is(err, os.ErrNotExist) {
			continue
		}
		action, err := t.fn(abs, entry, apply)
		if err != nil {
			return rep, fmt.Errorf("deinit %s: %w", t.rel, err)
		}
		if action == "conflict" {
			rep.Planned = append(rep.Planned, "conflict: preserved user-edited KeepNeuro entry in "+t.rel)
			continue
		}
		if action == "remove" {
			rep.Planned = append(rep.Planned, "remove "+t.rel)
			if apply {
				rep.Removed = append(rep.Removed, t.rel)
			}
			if dir := filepath.Dir(t.rel); dir != "." && dir != "" {
				touchedDirs[dir] = true
			}
		} else if action == "restore" {
			rep.Planned = append(rep.Planned, "clean "+t.rel)
			if apply {
				rep.Restored = append(rep.Restored, t.rel)
			}
		}
		if t.rel == ".agents/hooks.json" && (action == "remove" || action == "restore") {
			rep.Planned = append(rep.Planned, "manual reminder: remove keepneuro-* entry from ~/.gemini/config/mcp_config.json if added")
		}
	}
	if apply {
		// Remove ONLY harness/IDE config directories that KeepNeuro actually emptied during this deinit.
		for _, dir := range []string{".claude", ".codex", ".agents", ".cursor", ".vscode", ".gemini"} {
			if !touchedDirs[dir] {
				continue
			}
			absDir := filepath.Join(canonRoot, dir)
			if rem, rerr := os.ReadDir(absDir); rerr == nil && len(rem) == 0 {
				_ = os.Remove(absDir)
			}
		}
	}
	if commonGit, _, _, ok := workspace.ResolveVerifiedGitCommonDir(canonRoot); ok {
		var (
			cleaned bool
			cerr    error
		)
		if apply {
			unlockEx, lerr := workspace.AcquireGitExcludeLock(stateDir, commonGit)
			if lerr != nil {
				return rep, fmt.Errorf("acquire git exclude lock: %w", lerr)
			}
			cleaned, cerr = cleanGitLocalExclude(canonRoot, workspace.ProjectID(canonRoot), true)
			unlockEx()
		} else {
			cleaned, cerr = cleanGitLocalExclude(canonRoot, workspace.ProjectID(canonRoot), false)
		}
		if cerr != nil {
			return rep, cerr
		} else if cleaned {
			rep.Planned = append(rep.Planned, "clean .git/info/exclude")
			if apply {
				rep.Restored = append(rep.Restored, ".git/info/exclude")
			}
		}
	}
	// For linked Git worktrees, persist the revocation marker BEFORE deleting runtime
	// state so there is zero window where main-repo trust could be re-inherited during teardown.
	_, _, isWT, okWT := workspace.ResolveVerifiedGitCommonDir(canonRoot)
	isLinkedWT := okWT && isWT
	if isLinkedWT {
		rep.Planned = append(rep.Planned, "revoke inherited worktree trust")
		if apply {
			if ps.Mode == workspace.StateModeExternal {
				if mkErr := os.MkdirAll(stateDir, 0o700); mkErr != nil {
					return rep, mkErr
				}
			}
			if revErr := workspace.WriteWorktreeRevoked(stateDir, canonRoot); revErr != nil {
				return rep, revErr
			}
		}
	} else {
		if _, hasReg, _ := workspace.LookupTrustedEntry(ps.StateBase, canonRoot); hasReg {
			rep.Planned = append(rep.Planned, "remove trusted registry entry")
			if apply {
				if remErr := workspace.RemoveTrustedProjectEntry(ps.StateBase, canonRoot); remErr != nil {
					return rep, remErr
				}
				rep.Removed = append(rep.Removed, filepath.Join(ps.StateBase, "trusted.json")+"#"+ps.ProjectID)
			}
		}
	}
	if err := cleanRuntimeState(stateDir, apply, isLinkedWT, ps.Mode == workspace.StateModeProject, &rep); err != nil {
		return rep, err
	}
	if metaDir != stateDir {
		if err := cleanRuntimeState(metaDir, apply, false, false, &rep); err != nil {
			return rep, err
		}
	}
	if err := deinitProjectSkills(canonRoot, apply, &rep); err != nil {
		return rep, err
	}
	if brainDir, err := schema.ResolveBrainDir(canonRoot); err == nil {
		removed, kept, err := removeMapCards(canonRoot, brainDir, !apply)
		if err != nil {
			return rep, err
		}
		if removed > 0 {
			rep.Planned = append(rep.Planned, fmt.Sprintf("remove %d generated map cards", removed))
			if apply {
				rep.Removed = append(rep.Removed, fmt.Sprintf("%s (%d cards)", schema.BrainMapDirRel(brainDir), removed))
			}
		}
		if kept > 0 {
			rep.Planned = append(rep.Planned, fmt.Sprintf("keep %d edited files in %s", kept, schema.BrainMapDirRel(brainDir)))
		}
	}
	return rep, nil
}

// cleanRuntimeState removes ONLY KeepNeuro runtime files/locks and init-backups/,
// explicitly preserving migrate-backups/, revoked.json (for linked worktrees), and any unknown entries.
func cleanRuntimeState(stateDir string, apply, preserveWorktreeRevoked, isProjectLocal bool, rep *DeinitReport) error {
	entries, err := os.ReadDir(stateDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	hasUnknown := false
	hasManagedGitIgnore := false
	for _, e := range entries {
		name := e.Name()
		if isProjectLocal && name == ".gitignore" && !e.IsDir() {
			if raw, rerr := os.ReadFile(filepath.Join(stateDir, name)); rerr == nil && strings.TrimSpace(string(raw)) == "*" {
				hasManagedGitIgnore = true
				continue
			}
		}
		if name == "migrate-backups" || (preserveWorktreeRevoked && (name == "trust.json" || name == "revoked.json")) {
			hasUnknown = true
			continue
		}
		isDirAllowed := name == initBackupsDir || name == "ingest-backups"
		if name == consistency.WikiPreviousDir && !isProjectLocal && e.IsDir() {
			// Only the machine-local metadata directory may own these backups.
			backups, err := os.ReadDir(filepath.Join(stateDir, name))
			if err != nil {
				return err
			}
			owned := 0
			for _, file := range backups {
				hash := strings.TrimSuffix(file.Name(), ".bak")
				if _, err := hex.DecodeString(hash); err != nil || len(hash) != sha256.Size*2 || hash == file.Name() || !file.Type().IsRegular() {
					hasUnknown = true
					continue
				}
				owned++
				if apply {
					full := filepath.Join(stateDir, name, file.Name())
					if err := os.Remove(full); err != nil {
						return err
					}
					rep.Removed = append(rep.Removed, full)
				}
			}
			rep.Planned = append(rep.Planned, fmt.Sprintf("remove %d retained wiki backup(s)", owned))
			if owned == len(backups) && apply {
				if err := os.Remove(filepath.Join(stateDir, name)); err != nil {
					return err
				}
			}
			continue
		}
		_, _, expires, offer := pendingOfferInfo(e)
		removable := isDirAllowed || (offer && time.Since(expires) > pendingCleanupGrace) || slices.Contains(runtimeStateFiles, name) ||
			isKnownStateLockFile(name) || isKnownQuarantineFile(name)
		if !removable {
			hasUnknown = true
			continue
		}
		// Never recursively delete unexpected directories that merely share a file name.
		if e.IsDir() && !isDirAllowed {
			hasUnknown = true
			continue
		}
		full := filepath.Join(stateDir, name)
		rep.Planned = append(rep.Planned, "remove state "+name)
		if apply {
			if e.IsDir() {
				if err := removeAllRetry(full); err != nil {
					return err
				}
			} else if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			rep.Removed = append(rep.Removed, full)
		}
	}
	// Remove our own .brain/.local/.gitignore only when no unknown files remain in .brain/.local/.
	if isProjectLocal && hasManagedGitIgnore && !hasUnknown {
		giFull := filepath.Join(stateDir, ".gitignore")
		rep.Planned = append(rep.Planned, "remove state .gitignore")
		if apply {
			if err := os.Remove(giFull); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			rep.Removed = append(rep.Removed, giFull)
		}
	}
	if apply {
		if rem, err := os.ReadDir(stateDir); err == nil && len(rem) == 0 {
			_ = os.Remove(stateDir)
		}
	}
	return nil
}

func hasMigratableLegacyState(legacyDir string) bool {
	fi, err := os.Lstat(legacyDir)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return false
	}
	for _, name := range []string{"trust.json", "usage.sqlite3", "ownership.json", "auto-journal.json", PendingEventsFile} {
		if _, serr := os.Lstat(filepath.Join(legacyDir, name)); serr == nil {
			return true
		}
	}
	return false
}

func clearSQLiteFilesOnly(stateDir, baseName string) error {
	for _, ext := range []string{"", "-wal", "-shm", "-journal"} {
		if err := removeFileRetry(filepath.Join(stateDir, baseName+ext)); err != nil {
			return fmt.Errorf("clear sqlite file %s%s: %w", baseName, ext, err)
		}
	}
	return nil
}

func copyLegacyMetaArtifacts(legacyDir, metaDir string) (map[string]string, error) {
	verified := map[string]string{}
	copyVerifiedFile := func(src, dst, relKey string) error {
		lfi, err := os.Lstat(src)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
			return fmt.Errorf("refusing to migrate non-regular/symlink legacy artifact %q", relKey)
		}
		raw, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		srcHash := sha256Bytes(raw)
		if dfi, derr := os.Lstat(dst); derr == nil {
			if dfi.Mode()&os.ModeSymlink != 0 || !dfi.Mode().IsRegular() {
				return fmt.Errorf("destination metadata artifact %q is not a regular file", relKey)
			}
			dstRaw, rerr := os.ReadFile(dst)
			if rerr != nil {
				return rerr
			}
			if sha256Bytes(dstRaw) == srcHash {
				verified[relKey] = srcHash
				return nil
			}
			return fmt.Errorf("migration metadata conflict at %q (existing destination content differs from legacy source)", relKey)
		} else if !errors.Is(derr, os.ErrNotExist) {
			return derr
		}
		if werr := workspace.WriteFileAtomic(dst, raw, 0o600); werr != nil {
			return werr
		}
		checkRaw, cerr := os.ReadFile(dst)
		if cerr != nil || sha256Bytes(checkRaw) != srcHash {
			return fmt.Errorf("verify migrated metadata artifact %q: checksum mismatch", relKey)
		}
		verified[relKey] = srcHash
		return nil
	}

	if err := copyVerifiedFile(filepath.Join(legacyDir, "ownership.json"), filepath.Join(metaDir, "ownership.json"), "ownership.json"); err != nil {
		return nil, err
	}
	for _, sub := range []string{initBackupsDir, "ingest-backups", consistency.WikiPreviousDir, "migrate-backups"} {
		srcSub := filepath.Join(legacyDir, sub)
		lfi, err := os.Lstat(srcSub)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir() {
			return nil, fmt.Errorf("legacy backup path %q must be a regular directory", sub)
		}
		walkErr := filepath.WalkDir(srcSub, func(path string, d os.DirEntry, werr error) error {
			if werr != nil {
				return werr
			}
			if d.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("symlink rejected inside legacy backup dir %q", sub)
			}
			if d.IsDir() {
				return nil
			}
			rel, rerr := filepath.Rel(legacyDir, path)
			if rerr != nil {
				return rerr
			}
			relSlash := filepath.ToSlash(rel)
			dst := filepath.Join(metaDir, filepath.FromSlash(relSlash))
			return copyVerifiedFile(path, dst, relSlash)
		})
		if walkErr != nil {
			return nil, walkErr
		}
	}
	return verified, nil
}

// cleanupLegacyExternalDataLocked removes ONLY SHA-256-reverified legacy backup/ownership files
// and migrated runtime DB/queue/journal files while legacy operation locks are still held.
// When skipUsageDelete is true (usage fencing failed), usage.sqlite3* files are preserved.
// Unverified files and forensic *.corrupt-* quarantine files are NEVER deleted.
func cleanupLegacyExternalDataLocked(legacyDir string, verifiedHashes map[string]string, skipUsageDelete bool) []string {
	var warnings []string
	verifyBeforeRemove := func(absPath, relKey string) bool {
		wantHash, ok := verifiedHashes[relKey]
		if !ok || wantHash == "" {
			warnings = append(warnings, fmt.Sprintf("kept unverified legacy file %s", relKey))
			return false
		}
		curRaw, err := os.ReadFile(absPath)
		if err != nil || sha256Bytes(curRaw) != wantHash {
			warnings = append(warnings, fmt.Sprintf("kept legacy file %s (content changed after verification)", relKey))
			return false
		}
		return true
	}

	// 1. Delete SHA-256-reverified backup files bottom-up, removing directories ONLY when empty.
	for _, sub := range []string{initBackupsDir, "ingest-backups", consistency.WikiPreviousDir, "migrate-backups"} {
		srcSub := filepath.Join(legacyDir, sub)
		if _, serr := os.Lstat(srcSub); serr != nil {
			continue
		}
		var dirs []string
		_ = filepath.WalkDir(srcSub, func(path string, d os.DirEntry, werr error) error {
			if werr != nil {
				return nil
			}
			if d.IsDir() {
				dirs = append(dirs, path)
				return nil
			}
			rel, rerr := filepath.Rel(legacyDir, path)
			if rerr != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			if !verifyBeforeRemove(path, relSlash) {
				return nil
			}
			if rerr := removeFileRetry(path); rerr != nil {
				warnings = append(warnings, fmt.Sprintf("legacy cleanup could not remove %s: %v", relSlash, rerr))
			}
			return nil
		})
		for i := len(dirs) - 1; i >= 0; i-- {
			if rem, rerr := os.ReadDir(dirs[i]); rerr == nil && len(rem) == 0 {
				_ = removeEmptyDirRetry(dirs[i])
			}
		}
	}

	// 2. Delete SHA-256-reverified ownership.json and migrated/rebuildable runtime files (NOT lock or quarantine files).
	entries, err := os.ReadDir(legacyDir)
	if err != nil {
		return warnings
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || isKnownStateLockFile(name) || isKnownQuarantineFile(name) {
			continue
		}
		full := filepath.Join(legacyDir, name)
		if name == "ownership.json" {
			if !verifyBeforeRemove(full, "ownership.json") {
				continue
			}
		} else if skipUsageDelete && (name == "usage.sqlite3" || name == "usage.sqlite3-wal" || name == "usage.sqlite3-shm" || name == "usage.sqlite3-journal") {
			continue
		} else if !slices.Contains(runtimeStateFiles, name) {
			continue
		}
		if rerr := removeFileRetry(full); rerr != nil {
			warnings = append(warnings, fmt.Sprintf("legacy cleanup could not remove %s: %v", name, rerr))
		}
	}
	return warnings
}

// finalizeLegacyExternalDirCleanup safely reclaims only stale/unowned known primary lock files
// (never deleting an active lock owned by another live process) and deletes legacyDir ONLY if empty.
func finalizeLegacyExternalDirCleanup(legacyDir string) []string {
	var warnings []string
	entries, err := os.ReadDir(legacyDir)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !isKnownStateLockFile(name) || strings.HasSuffix(name, ".reclaim") {
			continue
		}
		// Never blindly unlink a lock file: acquiring with 0ms timeout succeeds ONLY if the lock is
		// absent or provably stale (dead PID / past StaleLockAge), and unlock() removes ONLY our own lock.
		unlock, lkErr := workspace.AcquireLock(filepath.Join(legacyDir, name), 0)
		if lkErr != nil {
			warnings = append(warnings, fmt.Sprintf("legacy cleanup kept active lock %s: %v", name, lkErr))
			continue
		}
		unlock()
	}
	if rem, err := os.ReadDir(legacyDir); err == nil && len(rem) == 0 {
		if rerr := removeEmptyDirRetry(legacyDir); rerr != nil {
			warnings = append(warnings, fmt.Sprintf("legacy cleanup could not remove empty dir: %v", rerr))
		}
	}
	return warnings
}

func dockerIgnoreLocalWarning(canonRoot, brainDir string) string {
	hasDocker := false
	for _, name := range []string{"Dockerfile", ".dockerignore"} {
		if fi, err := os.Lstat(filepath.Join(canonRoot, name)); err == nil && fi.Mode().IsRegular() {
			hasDocker = true
			break
		}
	}
	if !hasDocker {
		return ""
	}
	diPath := filepath.Join(canonRoot, ".dockerignore")
	if raw, err := os.ReadFile(diPath); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			t := strings.TrimSpace(strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(line), "/"), "./"))
			if t == brainDir || t == brainDir+"/"+schema.BrainLocalDir || t == "**/"+brainDir+"/"+schema.BrainLocalDir {
				return ""
			}
		}
		return fmt.Sprintf("Dockerfile/.dockerignore detected: consider adding '%s/%s/' to .dockerignore so local SQLite indexes stay out of Docker build contexts", brainDir, schema.BrainLocalDir)
	}
	return fmt.Sprintf("Dockerfile detected without .dockerignore: consider adding '%s/%s/' to .dockerignore so local SQLite indexes stay out of Docker build contexts", brainDir, schema.BrainLocalDir)
}

func isKnownStateLockFile(name string) bool {
	knownLocks := []string{
		"sync.lock",
		"memory.lock",
		"memory-auto.lock",
		"pending-events.lock",
		"queue-process.lock",
		"index-recover.lock",
		"usage-recover.lock",
		"ingest.lock",
		"ownership.lock",
	}
	for _, base := range knownLocks {
		if name == base || name == base+".reclaim" {
			return true
		}
	}
	return false
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isKnownQuarantineFile(name string) bool {
	if strings.HasPrefix(name, "pending-events.corrupt-") && strings.HasSuffix(name, ".jsonl") {
		mid := strings.TrimSuffix(strings.TrimPrefix(name, "pending-events.corrupt-"), ".jsonl")
		return isAllASCIIDigits(mid)
	}
	for _, prefix := range []string{
		"index.sqlite3.corrupt-",
		"index.sqlite3-wal.corrupt-",
		"index.sqlite3-shm.corrupt-",
		"usage.sqlite3.corrupt-",
		"usage.sqlite3-wal.corrupt-",
		"usage.sqlite3-shm.corrupt-",
	} {
		if strings.HasPrefix(name, prefix) {
			return isAllASCIIDigits(strings.TrimPrefix(name, prefix))
		}
	}
	return false
}

func resolveNoSymlink(canonRoot, rel string) (string, error) {
	abs, err := security.SafeJoin(canonRoot, rel)
	if err != nil {
		return "", err
	}
	cleanRel := filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel)))
	cur := canonRoot
	for _, seg := range strings.Split(cleanRel, "/") {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		fi, lerr := initLstatFn(cur)
		if errors.Is(lerr, os.ErrNotExist) {
			break
		}
		if lerr != nil {
			return "", lerr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("refusing symlink path %q", rel)
		}
	}
	return abs, nil
}

func quotePOSIXArg(s string) string { return `'` + strings.ReplaceAll(s, `'`, `'\''`) + `'` }

func quoteShellArg(s string) string {
	if runtime.GOOS != "windows" {
		return quotePOSIXArg(s)
	}
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}
func quotePowerShellArg(s string) string { return `'` + strings.ReplaceAll(s, `'`, `''`) + `'` }

func sha256Bytes(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }

// removeFileRetry removes a single regular file or symlink with transient Windows AV retries.
// Refuses to delete directories so unexpected directory entries at file paths are never wiped.
func removeFileRetry(p string) error {
	lfi, lerr := os.Lstat(p)
	if errors.Is(lerr, os.ErrNotExist) {
		return nil
	}
	if lerr != nil {
		return lerr
	}
	if lfi.IsDir() {
		return fmt.Errorf("refusing to delete unexpected directory at file path %q", p)
	}
	var err error
	for i := 0; i < 10; i++ {
		err = os.Remove(p)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return err
}

// removeEmptyDirRetry removes an empty directory non-recursively with transient retries.
func removeEmptyDirRetry(p string) error {
	var err error
	for i := 0; i < 10; i++ {
		err = os.Remove(p)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return err
}

func removeAllRetry(p string) error {
	var err error
	for i := 0; i < 10; i++ {
		if err = os.RemoveAll(p); err == nil {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return err
}

func normalizeHarnessesForRoot(canonRoot string, in []string) ([]string, bool, error) {
	if len(in) == 0 {
		detected := detectHarnesses(canonRoot)
		return detected, false, nil
	}
	var out []string
	sawNone := false
	for _, raw := range in {
		var h string
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "none":
			sawNone = true
			continue
		case "all":
			if sawNone {
				return nil, false, errors.New("harness 'none' cannot be combined with other harnesses")
			}
			return []string{"claude", "codex", "antigravity"}, false, nil
		case "claude", "claude-code":
			h = "claude"
		case "codex", "codex-cli":
			h = "codex"
		case "antigravity", "agy":
			h = "antigravity"
		default:
			return nil, false, fmt.Errorf("unknown harness %q (supported: claude, codex, antigravity, all, none)", raw)
		}
		if !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	if sawNone {
		if len(out) > 0 {
			return nil, false, errors.New("harness 'none' cannot be combined with other harnesses")
		}
		return nil, true, nil
	}
	return out, false, nil
}

func isGitTrackedFile(ctx context.Context, canonRoot, rel string) bool {
	gctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	cmd := workspace.OfflineGitCommand(gctx, canonRoot, "ls-files", "--error-unmatch", "--", filepath.ToSlash(rel))
	return cmd.Run() == nil
}

func stripProjectHooks(obj map[string]any) bool {
	hooks, ok := obj["hooks"].(map[string]any)
	if !ok {
		return false
	}
	changed := false
	for ev, rawList := range hooks {
		list, ok := rawList.([]any)
		if !ok {
			continue
		}
		var kept []any
		for _, it := range list {
			if isKeepNeuroHookItem(it) {
				changed = true
			} else {
				kept = append(kept, it)
			}
		}
		if len(kept) == 0 {
			delete(hooks, ev)
		} else {
			hooks[ev] = kept
		}
	}
	if changed && len(hooks) == 0 {
		delete(obj, "hooks")
	}
	return changed
}

func stripProjectAgyHooks(obj map[string]any) bool {
	if _, ok := obj[keepNeuroTag]; ok {
		delete(obj, keepNeuroTag)
		return true
	}
	return stripProjectHooks(obj)
}

func cleanOwnedJSONCFile(stateDir, abs string, entry workspace.OwnershipEntry, apply bool, strip func(map[string]any) bool) (string, error) {
	if restored, err := tryExactRestore(stateDir, abs, entry, apply); err != nil || restored {
		if err != nil {
			return "", err
		}
		return "restore", nil
	}
	// Operate on a single file snapshot to avoid TOCTOU between parse and lossless strip.
	raw, err := os.ReadFile(abs)
	if errors.Is(err, os.ErrNotExist) || len(strings.TrimSpace(string(raw))) == 0 {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	obj, err := parseJSONCBytes(raw)
	if err != nil {
		return "", err
	}
	if curVal, exists := extractManagedMCPEntry(obj, entry.BlockMarker); exists {
		if entry.EntryHash != "" {
			if canonicalEntryHash(curVal) != entry.EntryHash {
				return "conflict", nil
			}
		} else if postHash := extractPostHash(entry.BlockMarker); postHash == "" || sha256Bytes(raw) != postHash {
			// Legacy v2.4.3 ledger entry without EntryHash: preserve only when file was modified since init.
			return "conflict", nil
		}
	}
	if strings.HasSuffix(strings.ToLower(abs), ".jsonc") {
		removeEmptyMCP := strings.Contains(entry.BlockMarker, "created_mcp")
		updated, ok, serr := stripOpenCodeMCPJSONCLossless(raw, removeEmptyMCP)
		if serr != nil {
			// Fail closed rather than silently stripping user comments via json.MarshalIndent.
			return "", fmt.Errorf("lossless JSONC cleanup failed: %w", serr)
		}
		if !ok {
			return "", nil
		}
		parsedAfter, perr := parseJSONCBytes(updated)
		if perr != nil {
			return "", fmt.Errorf("lossless JSONC post-check failed: %w", perr)
		}
		if len(parsedAfter) == 0 && entry.PreHash == "" && !jsoncSliceHasComment(updated) {
			if apply {
				if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
					return "", err
				}
			}
			return "remove", nil
		}
		if apply {
			if err := workspace.WriteFileAtomic(abs, updated, restorePermFor(entry, abs)); err != nil {
				return "", err
			}
		}
		return "restore", nil
	}
	if !strip(obj) {
		return "", nil
	}
	if len(obj) == 0 && entry.PreHash == "" {
		if apply {
			if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
		}
		return "remove", nil
	}
	if apply {
		b, err := json.MarshalIndent(obj, "", "  ")
		if err != nil {
			return "", err
		}
		if err := workspace.WriteFileAtomic(abs, append(b, '\n'), restorePermFor(entry, abs)); err != nil {
			return "", err
		}
	}
	return "restore", nil
}

// ActiveAssistant names the assistant that runs this command, or "" when a
// person seems to run it. Editor variables do not count, because the editor's
// own terminal has them too.
func ActiveAssistant() string { return detectActiveSessionHarness() }

// detectActiveSessionHarness inspects standard runtime environment variables to identify
// the active hook-capable coding agent invoking `kn init`. Checks inner CLIs first so
// nested runs (e.g. Claude Code or Codex launched inside Antigravity) pick the active CLI.
// Deliberately ignores CLAUDE_CODE_SSE_PORT alone because IDE extensions expose it passively.
func detectActiveSessionHarness() string {
	has := func(k string) bool { return strings.TrimSpace(initGetenvFn(k)) != "" }
	switch {
	case has("CLAUDECODE") || has("CLAUDE_CODE_ENTRYPOINT"):
		return "claude"
	case has("CODEX_THREAD_ID") || has("CODEX_SANDBOX") || has("CODEX_MANAGED_BY_NPM") || has("CODEX_CI"):
		return "codex"
	case has("ANTIGRAVITY_AGENT") || has("ANTIGRAVITY_CONVERSATION_ID") || has("ANTIGRAVITY_LS_ADDRESS") || has("AGY_SESSION_ID"):
		return "antigravity"
	default:
		return ""
	}
}

// detectActiveSessionIDE identifies an active MCP-only IDE session when no hook-capable
// agent harness is active. Checks Cursor and Windsurf before generic VS Code variables
// because VS Code forks inherit VSCODE_* environment variables.
func detectActiveSessionIDE() string {
	has := func(k string) bool { return strings.TrimSpace(initGetenvFn(k)) != "" }
	switch {
	case has("CURSOR_AGENT") || has("CURSOR_TRACE_ID") || has("CURSOR_CLI"):
		return "cursor"
	case has("WINDSURF_SESSION") || has("CODEIUM_EDITOR"):
		return "windsurf"
	case has("GEMINI_CLI") || has("GEMINI_CLI_SYSTEM_SETTINGS_PATH"):
		return "gemini"
	case has("OPENCODE") || has("OPENCODE_SESSION"):
		return "opencode"
	case has("VSCODE_PID") || has("VSCODE_IPC_HOOK_CLI") || strings.EqualFold(strings.TrimSpace(initGetenvFn("TERM_PROGRAM")), "vscode"):
		return "vscode"
	default:
		return ""
	}
}

func detectProjectHarnessDirs(canonRoot string) []string {
	hasDir := func(dir string) bool {
		fi, err := os.Stat(filepath.Join(canonRoot, dir))
		return err == nil && fi.IsDir()
	}
	// .agents/skills/ is the cross-framework Agent Skills directory (used by Codex, Claude, Cursor, etc.).
	// Treat .agents/ as an Antigravity harness directory only when it contains non-skills config (e.g. hooks.json)
	// or is an explicit empty Antigravity directory rather than a skills-only folder.
	hasAntigravityAgentsDir := func() bool {
		agentsPath := filepath.Join(canonRoot, ".agents")
		fi, err := os.Stat(agentsPath)
		if err != nil || !fi.IsDir() {
			return false
		}
		if _, herr := os.Stat(filepath.Join(agentsPath, "hooks.json")); herr == nil {
			return true
		}
		entries, rerr := os.ReadDir(agentsPath)
		if rerr != nil {
			return false
		}
		if len(entries) == 0 {
			return true
		}
		for _, e := range entries {
			low := strings.ToLower(e.Name())
			if low == "skills" || low == ".gitignore" || low == ".ds_store" || low == "thumbs.db" || low == ".gitkeep" {
				continue
			}
			return true
		}
		return false
	}
	var byDir []string
	if hasDir(".claude") {
		byDir = append(byDir, "claude")
	}
	if hasDir(".codex") {
		byDir = append(byDir, "codex")
	}
	if hasAntigravityAgentsDir() {
		byDir = append(byDir, "antigravity")
	}
	return byDir
}

func detectHarnesses(canonRoot string) []string {
	hasBin := func(bin string) bool {
		if bin == "" {
			return false
		}
		_, err := initLookPathFn(bin)
		return err == nil
	}
	byDir := detectProjectHarnessDirs(canonRoot)
	// Active-session-first: when invoked inside an active hook-capable coding agent
	// (Claude Code, Codex CLI, Antigravity), wire that active agent plus any existing
	// project-local harness directories without cluttering the repo with every CLI on PATH.
	if active := detectActiveSessionHarness(); active != "" {
		out := append([]string(nil), byDir...)
		if !slices.Contains(out, active) {
			out = append(out, active)
		}
		return out
	}
	// Project-first: if the repository already has harness config directories,
	// bind only those instead of cluttering the root with every CLI on PATH.
	if len(byDir) > 0 {
		return byDir
	}
	specs := []struct {
		name string
		bin  string
	}{
		{"claude", "claude"},
		{"codex", "codex"},
		{"antigravity", "agy"},
	}
	var byBin []string
	for _, s := range specs {
		if hasBin(s.bin) {
			byBin = append(byBin, s.name)
		}
	}
	return byBin
}

func sanitizeProjectSlug(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		case r == '-' || r == '_' || r == ' ':
			if b.Len() > 0 && b.String()[b.Len()-1] != '-' {
				b.WriteByte('-')
			}
		}
		if b.Len() >= 24 {
			break
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		return "project"
	}
	return s
}

func readGitExcludeFromInfoRoot(infoRoot *os.Root) ([]byte, bool, error) {
	lfi, err := infoRoot.Lstat("exclude")
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%w: .git/info/exclude must be a regular non-symlink file", workspace.ErrSymlinkPath)
	}
	f, err := infoRoot.Open("exclude")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(lfi, fi) {
		if err != nil {
			return nil, false, err
		}
		return nil, false, errors.New(".git/info/exclude identity changed")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 2<<20))
	if err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

func gitExcludeMarkers(projectID string) (string, string) {
	return workspace.GitExcludeMarkers(projectID)
}

func extractGitLocalExcludeBlock(canonRoot, projectID string) (string, bool, error) {
	_, infoRoot, _, closeFn, err := workspace.OpenVerifiedGitInfoRoot(canonRoot, false)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer closeFn()
	raw, exists, err := readGitExcludeFromInfoRoot(infoRoot)
	if err != nil || !exists {
		return "", false, err
	}
	content := string(raw)
	sIdx, eIdx, ok := workspace.FindGitExcludeBlock(content, projectID)
	if !ok {
		return "", false, nil
	}
	return content[sIdx:eIdx], true, nil
}

func tagBlockWithNoTrailingNL(block, startMark string) string {
	tagLine := workspace.GitExcludeNoTrailingNLTag
	if strings.Contains(block, "\n"+tagLine+"\n") {
		return block
	}
	if strings.HasPrefix(block, startMark+"\n") {
		return startMark + "\n" + tagLine + "\n" + block[len(startMark)+1:]
	}
	return block
}

func upsertGitLocalExcludeRawBlock(canonRoot, projectID, block string) error {
	_, infoRoot, _, closeFn, err := workspace.OpenVerifiedGitInfoRoot(canonRoot, true)
	if err != nil {
		return err
	}
	defer closeFn()
	raw, existed, rerr := readGitExcludeFromInfoRoot(infoRoot)
	if rerr != nil {
		return rerr
	}
	existing := string(raw)
	preHash := ""
	if existed {
		preHash = sha256Bytes(raw)
	}
	startMark, _ := gitExcludeMarkers(projectID)
	var next string
	if sIdx, eIdx, ok := workspace.FindGitExcludeBlock(existing, projectID); ok {
		hadNoNL := strings.Contains(existing[sIdx:eIdx], "\n"+workspace.GitExcludeNoTrailingNLTag+"\n")
		repl := block
		if hadNoNL {
			repl = tagBlockWithNoTrailingNL(repl, startMark)
		}
		next = existing[:sIdx] + repl + existing[eIdx:]
	}
	if next == "" {
		if existing == "" {
			next = block + "\n"
		} else if strings.HasSuffix(existing, "\n") {
			next = existing + "\n" + block + "\n"
		} else {
			tagged := tagBlockWithNoTrailingNL(block, startMark)
			next = existing + "\n\n" + tagged + "\n"
		}
	}
	excludePerm := os.FileMode(0o644)
	if existed {
		if fi, serr := infoRoot.Stat("exclude"); serr == nil && fi.Mode().Perm() != 0 {
			excludePerm = fi.Mode().Perm()
		}
	}
	return workspace.WriteFileAtomicInRoot(infoRoot, "", "exclude", []byte(next), excludePerm, !existed, preHash)
}

func upsertGitLocalExclude(canonRoot, projectID string, patterns []string) error {
	startMark, endMark := gitExcludeMarkers(projectID)
	block := startMark + "\n" + strings.Join(patterns, "\n") + "\n" + endMark
	return upsertGitLocalExcludeRawBlock(canonRoot, projectID, block)
}

func cleanGitLocalExclude(canonRoot, projectID string, apply bool) (bool, error) {
	_, infoRoot, _, closeFn, err := workspace.OpenVerifiedGitInfoRoot(canonRoot, false)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer closeFn()
	raw, exists, err := readGitExcludeFromInfoRoot(infoRoot)
	if err != nil || !exists {
		return false, err
	}
	preHash := sha256Bytes(raw)
	content := string(raw)
	sIdx, eIdx, ok := workspace.FindGitExcludeBlock(content, projectID)
	if !ok {
		return false, nil
	}
	before := content[:sIdx]
	blockBody := content[sIdx:eIdx]
	after := content[eIdx:]
	noTrailingNL := strings.Contains(blockBody, "\n"+workspace.GitExcludeNoTrailingNLTag+"\n")
	// Remove at most one line break right after the block and the exact separator added before it,
	// preserving every byte (including original CRLF/LF and absence of trailing newline) of user content.
	if strings.HasPrefix(after, "\r\n") {
		after = after[2:]
	} else if strings.HasPrefix(after, "\n") {
		after = after[1:]
	}
	if after == "" {
		if noTrailingNL {
			if strings.HasSuffix(before, "\r\n\r\n") {
				before = before[:len(before)-4]
			} else if strings.HasSuffix(before, "\n\n") {
				before = before[:len(before)-2]
			}
		} else if strings.HasSuffix(before, "\r\n\r\n") {
			before = before[:len(before)-2]
		} else if strings.HasSuffix(before, "\n\n") {
			before = before[:len(before)-1]
		} else if before == "\r\n" || before == "\n" {
			before = ""
		}
	} else {
		if strings.HasSuffix(before, "\r\n\r\n") {
			before = before[:len(before)-2]
		} else if strings.HasSuffix(before, "\n\n") {
			before = before[:len(before)-1]
		}
		// Order-independent worktree teardown: if this block carried the no-trailing-nl tag and
		// another managed KeepNeuro block immediately follows in `after`, transfer the tag to the
		// next managed block so removing the last remaining worktree restores exact original bytes.
		if noTrailingNL {
			leadNL := ""
			rest := after
			if strings.HasPrefix(rest, "\r\n") {
				leadNL, rest = "\r\n", rest[2:]
			} else if strings.HasPrefix(rest, "\n") {
				leadNL, rest = "\n", rest[1:]
			}
			if strings.HasPrefix(rest, workspace.GitExcludeBlockStartPrefix+":") {
				if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
					firstLine := rest[:nl]
					tail := rest[nl+1:]
					if !strings.HasPrefix(tail, workspace.GitExcludeNoTrailingNLTag+"\n") &&
						!strings.HasPrefix(tail, workspace.GitExcludeNoTrailingNLTag+"\r\n") {
						after = leadNL + firstLine + "\n" + workspace.GitExcludeNoTrailingNLTag + "\n" + tail
					}
				}
			}
		}
	}
	updated := before + after
	if apply {
		excludePerm := os.FileMode(0o644)
		if fi, serr := infoRoot.Stat("exclude"); serr == nil && fi.Mode().Perm() != 0 {
			excludePerm = fi.Mode().Perm()
		}
		if err := workspace.WriteFileAtomicInRoot(infoRoot, "", "exclude", []byte(updated), excludePerm, false, preHash); err != nil {
			return false, err
		}
	}
	return true, nil
}

func savePreBackupSnapshot(stateDir string, ledger *workspace.OwnershipLedger, rel string, existed bool, raw []byte) (string, error) {
	if ex, exists := ledger.Entries[rel]; exists {
		if ex.PreHash != "" {
			postHash := extractPostHash(ex.BlockMarker)
			if !existed || postHash == "" || sha256Bytes(raw) != postHash {
				return "", nil
			}
		}
		return ex.PreHash, nil
	}
	if !existed {
		return "", nil
	}
	preHash := sha256Bytes(raw)
	bakPath := filepath.Join(stateDir, initBackupsDir, preHash+".bak")
	if err := workspace.WriteFileAtomic(bakPath, raw, 0o600); err != nil {
		return "", err
	}
	return preHash, nil
}

func recordManagedEntryWithPerm(stateDir string, ledger *workspace.OwnershipLedger, rel, preHash, marker, postHash string, perm uint32) error {
	return recordManagedEntryFull(stateDir, ledger, rel, preHash, marker, postHash, perm, "")
}

func recordManagedEntryFull(stateDir string, ledger *workspace.OwnershipLedger, rel, preHash, marker, postHash string, perm uint32, entryHash string) error {
	entry := workspace.OwnershipEntry{
		Path:        rel,
		PreHash:     preHash,
		Perm:        perm,
		EntryHash:   entryHash,
		ManagedBy:   keepNeuroTag,
		BlockMarker: marker + "|post=" + postHash,
	}
	ledger.Entries[rel] = entry
	return workspace.RecordOwnershipEntry(stateDir, entry)
}

func resolveManagedWritePerm(abs string, existed bool, prev workspace.OwnershipEntry, hasPrev bool) os.FileMode {
	if existed {
		if fi, serr := os.Stat(abs); serr == nil && fi.Mode().Perm() != 0 {
			return fi.Mode().Perm()
		}
	}
	if hasPrev && prev.Perm != 0 {
		return os.FileMode(prev.Perm) & 0o777
	}
	return 0o644
}

func restorePermFor(entry workspace.OwnershipEntry, abs string) os.FileMode {
	if fi, err := os.Stat(abs); err == nil {
		if p := fi.Mode().Perm(); p != 0 {
			return p
		}
	}
	if entry.Perm != 0 {
		return os.FileMode(entry.Perm) & 0o777
	}
	return 0o644
}

func checkMCPEntryConflict(rel, keyLabel string, alreadyOwned bool, prev workspace.OwnershipEntry, curVal any, fileModified bool) string {
	if !alreadyOwned {
		return "preserved existing user " + keyLabel + " in " + rel
	}
	if prev.EntryHash != "" {
		if canonicalEntryHash(curVal) != prev.EntryHash {
			return "preserved user-edited " + keyLabel + " in " + rel
		}
		return ""
	}
	// Legacy v2.4.3 ledger entry without EntryHash: if file was modified after init, preserve user edit.
	if fileModified {
		return "preserved user-edited " + keyLabel + " in " + rel
	}
	return ""
}

func tryExactRestore(stateDir, abs string, entry workspace.OwnershipEntry, apply bool) (bool, error) {
	if entry.PreHash == "" {
		return false, nil
	}
	postHash := extractPostHash(entry.BlockMarker)
	if postHash == "" {
		return false, nil
	}
	cur, err := os.ReadFile(abs)
	if err != nil || sha256Bytes(cur) != postHash {
		return false, nil
	}
	bak, ok := readInitBackup(stateDir, entry.PreHash)
	if !ok {
		return false, nil
	}
	// After a move the original snapshot can already contain our integration.
	// Use selective cleanup rather than restoring our own hooks.
	switch filepath.ToSlash(entry.Path) {
	case ".claude/settings.local.json", ".codex/hooks.json":
		if obj, e := parseJSONObjectBytes(bak); e == nil && stripProjectHooks(obj) {
			return false, nil
		}
	case ".agents/hooks.json":
		if obj, e := parseJSONObjectBytes(bak); e == nil && stripProjectAgyHooks(obj) {
			return false, nil
		}
	case "AGENTS.md":
		if strings.Contains(string(bak), agentsBridgeStart) {
			return false, nil
		}
	case ".codex/config.toml":
		if strings.Contains(string(bak), codexBlockStart) {
			return false, nil
		}
	}
	if apply {
		if err := workspace.WriteFileAtomic(abs, bak, restorePermFor(entry, abs)); err != nil {
			return false, err
		}
	}
	return true, nil
}

func extractPostHash(marker string) string {
	if _, after, ok := strings.Cut(marker, "|post="); ok {
		return strings.TrimSpace(after)
	}
	return ""
}

func readJSONObject(abs string) (map[string]any, error) {
	raw, err := os.ReadFile(abs)
	if errors.Is(err, os.ErrNotExist) || len(strings.TrimSpace(string(raw))) == 0 {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("unexpected trailing tokens after JSON object")
	}
	if obj == nil {
		return map[string]any{}, nil
	}
	return obj, nil
}

func mergeJSONFile(canonRoot, stateDir string, ledger *workspace.OwnershipLedger, rel, marker string, expect snapExpect, onWritten func(string), mutate func(map[string]any) (bool, string)) error {
	return mergeJSONFileWithEntry(canonRoot, stateDir, ledger, rel, marker, expect, onWritten, nil, func(obj map[string]any, _ bool) (bool, string) {
		return mutate(obj)
	})
}

func mergeJSONFileWithEntry(canonRoot, stateDir string, ledger *workspace.OwnershipLedger, rel, marker string, expect snapExpect, onWritten func(string), entryHashOut *string, mutate func(map[string]any, bool) (bool, string)) error {
	abs, err := resolveNoSymlink(canonRoot, rel)
	if err != nil {
		return err
	}
	raw, readErr := os.ReadFile(abs)
	existed := true
	if errors.Is(readErr, os.ErrNotExist) {
		existed = false
	} else if readErr != nil {
		return readErr
	}
	prev, hasPrev := ledger.Entries[rel]
	filePerm := resolveManagedWritePerm(abs, existed, prev, hasPrev)
	if expect.checked {
		if existed != expect.existed || (existed && sha256Bytes(raw) != expect.preHash) {
			return fmt.Errorf("concurrent modification detected in %s; refusing to overwrite", rel)
		}
	}
	var obj map[string]any
	if !existed || len(strings.TrimSpace(string(raw))) == 0 {
		obj = map[string]any{}
	} else {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&obj); err != nil {
			return err
		}
		var trailing any
		if err := dec.Decode(&trailing); err != io.EOF {
			return errors.New("unexpected trailing tokens after JSON object")
		}
		if obj == nil {
			obj = map[string]any{}
		}
	}
	fileModified := false
	if existed && hasPrev {
		if prevPost := extractPostHash(prev.BlockMarker); prevPost != "" && sha256Bytes(raw) != prevPost {
			fileModified = true
		}
	}
	changed, _ := mutate(obj, fileModified)
	if !changed {
		return nil
	}
	preHash, err := savePreBackupSnapshot(stateDir, ledger, rel, existed, raw)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return err
	}
	out := append(b, '\n')
	preReadHash := ""
	if existed {
		preReadHash = sha256Bytes(raw)
	}
	if expect.root != nil {
		if err := workspace.WriteFileAtomicInRoot(expect.root, canonRoot, rel, out, filePerm, !existed, preReadHash); err != nil {
			return err
		}
	} else if err := workspace.WriteFileAtomic(abs, out, filePerm); err != nil {
		return err
	}
	postHash := sha256Bytes(out)
	if onWritten != nil {
		onWritten(postHash)
	}
	var savedPerm uint32
	if existed || filePerm != 0o644 {
		savedPerm = uint32(filePerm)
	}
	eh := ""
	if entryHashOut != nil {
		eh = *entryHashOut
	}
	if isHookOrBlockFile(rel) {
		marker = bindManagedFile(marker, abs, expect.created)
	}
	return recordManagedEntryFull(stateDir, ledger, rel, preHash, marker, postHash, savedPerm, eh)
}

func ensureMap(parent map[string]any, key string) map[string]any {
	if m, ok := parent[key].(map[string]any); ok && m != nil {
		return m
	}
	m := map[string]any{}
	parent[key] = m
	return m
}

func isKeepNeuroHookItem(item any) bool {
	m, ok := item.(map[string]any)
	return ok && (m["id"] == keepNeuroTag || m["name"] == keepNeuroTag)
}

func upsertTaggedHook(existing any, entry map[string]any) []any {
	var out []any
	if list, ok := existing.([]any); ok {
		for _, it := range list {
			if !isKeepNeuroHookItem(it) {
				out = append(out, it)
			}
		}
	}
	return append(out, entry)
}

func upsertTextBlockFile(canonRoot, stateDir string, ledger *workspace.OwnershipLedger, rel, startMarker, endMarker, block string, conflictRe *regexp.Regexp, expect snapExpect, onWritten func(string)) (string, error) {
	abs, err := resolveNoSymlink(canonRoot, rel)
	if err != nil {
		return "", err
	}
	var existing string
	var raw []byte
	existed := false
	if b, rerr := os.ReadFile(abs); rerr == nil {
		existed, raw, existing = true, b, string(b)
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return "", rerr
	}
	if expect.checked {
		if existed != expect.existed || (existed && sha256Bytes(raw) != expect.preHash) {
			return "", fmt.Errorf("concurrent modification detected in %s; refusing to overwrite", rel)
		}
	}
	if conflictRe != nil && !strings.Contains(existing, startMarker) && conflictRe.MatchString(existing) {
		return fmt.Sprintf("preserved existing user [mcp_servers.keepneuro] in %s", rel), nil
	}
	preHash, err := savePreBackupSnapshot(stateDir, ledger, rel, existed, raw)
	if err != nil {
		return "", err
	}
	nlTag := "|lf"
	if ex, ok := ledger.Entries[rel]; ok && strings.Contains(ex.BlockMarker, "|nonl") {
		nlTag = "|nonl"
	} else if existing != "" {
		if strings.HasSuffix(existing, "\r\n") {
			nlTag = "|crlf"
		} else if !strings.HasSuffix(existing, "\n") {
			nlTag = "|nonl"
		}
	}
	var updated string
	if sIdx := strings.Index(existing, startMarker); sIdx >= 0 {
		if relEnd := strings.Index(existing[sIdx:], endMarker); relEnd >= 0 {
			updated = existing[:sIdx] + block + existing[sIdx+relEnd+len(endMarker):]
		}
	}
	if updated == "" {
		if existing == "" {
			updated = block + "\n"
		} else if strings.HasSuffix(existing, "\r\n") {
			updated = existing + "\r\n" + block + "\r\n"
		} else if strings.HasSuffix(existing, "\n") {
			updated = existing + "\n" + block + "\n"
		} else {
			updated = existing + "\n\n" + block + "\n"
		}
	}
	prevEntry, hasPrev := ledger.Entries[rel]
	filePerm := resolveManagedWritePerm(abs, existed, prevEntry, hasPrev)
	out := []byte(updated)
	preReadHash := ""
	if existed {
		preReadHash = sha256Bytes(raw)
	}
	if expect.root != nil {
		if err := workspace.WriteFileAtomicInRoot(expect.root, canonRoot, rel, out, filePerm, !existed, preReadHash); err != nil {
			return "", err
		}
	} else if err := workspace.WriteFileAtomic(abs, out, filePerm); err != nil {
		return "", err
	}
	postHash := sha256Bytes(out)
	if onWritten != nil {
		onWritten(postHash)
	}
	var savedPerm uint32
	if existed || filePerm != 0o644 {
		savedPerm = uint32(filePerm)
	}
	marker := bindManagedFile(startMarker+nlTag, abs, expect.created)
	return "", recordManagedEntryWithPerm(stateDir, ledger, rel, preHash, marker, postHash, savedPerm)
}

func canonicalEntryHash(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return sha256Bytes(b)
}

func extractManagedMCPEntry(obj map[string]any, marker string) (any, bool) {
	base, _, _ := strings.Cut(marker, "|post=")
	base, _, _ = strings.Cut(base, ":")
	parentKey, childKey, ok := strings.Cut(base, ".")
	if !ok || parentKey == "" || childKey == "" {
		return nil, false
	}
	parent, ok := obj[parentKey].(map[string]any)
	if !ok {
		return nil, false
	}
	val, exists := parent[childKey]
	return val, exists
}

func cleanOwnedJSONFile(canonRoot, stateDir, abs string, entry workspace.OwnershipEntry, apply bool, strip func(map[string]any) bool) (string, error) {
	if restored, err := tryExactRestore(stateDir, abs, entry, apply); err != nil || restored {
		if err != nil {
			return "", err
		}
		return "restore", nil
	}
	raw, err := os.ReadFile(abs)
	if errors.Is(err, os.ErrNotExist) || len(strings.TrimSpace(string(raw))) == 0 {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	obj, err := parseJSONObjectBytes(raw)
	if err != nil {
		return "", err
	}
	if curVal, exists := extractManagedMCPEntry(obj, entry.BlockMarker); exists {
		if entry.EntryHash != "" {
			if canonicalEntryHash(curVal) != entry.EntryHash {
				return "conflict", nil
			}
		} else if postHash := extractPostHash(entry.BlockMarker); postHash == "" || sha256Bytes(raw) != postHash {
			// Legacy v2.4.3 MCP ledger entry without EntryHash: preserve only when file was modified since init.
			return "conflict", nil
		}
	}
	if !strip(obj) {
		return "", nil
	}
	if len(obj) == 0 && isHookOrBlockFile(entry.Path) {
		if action, err := cleanEmptyIntegration(canonRoot, abs, entry, raw, apply); action != "" || err != nil {
			return action, err
		}
	} else if len(obj) == 0 && entry.PreHash == "" {
		if apply {
			if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
		}
		return "remove", nil
	}
	if apply {
		b, err := json.MarshalIndent(obj, "", "  ")
		if err != nil {
			return "", err
		}
		if err := workspace.WriteFileAtomic(abs, append(b, '\n'), restorePermFor(entry, abs)); err != nil {
			return "", err
		}
	}
	return "restore", nil
}

func cleanOwnedBlockFile(canonRoot, stateDir, abs string, entry workspace.OwnershipEntry, startMarker, endMarker string, apply bool) (string, error) {
	if restored, err := tryExactRestore(stateDir, abs, entry, apply); err != nil || restored {
		if err != nil {
			return "", err
		}
		return "restore", nil
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return "", err
	}
	content := string(raw)
	sIdx := strings.Index(content, startMarker)
	if sIdx < 0 {
		return "", nil
	}
	relEnd := strings.Index(content[sIdx:], endMarker)
	if relEnd < 0 {
		return "", nil
	}
	before, after := content[:sIdx], strings.TrimPrefix(strings.TrimPrefix(content[sIdx+relEnd+len(endMarker):], "\r\n"), "\n")
	if after == "" {
		switch {
		case strings.Contains(entry.BlockMarker, "|nonl"):
			before = strings.TrimSuffix(strings.TrimSuffix(before, "\n\n"), "\r\n\r\n")
		case strings.HasSuffix(before, "\r\n\r\n"):
			before = before[:len(before)-2]
		case strings.HasSuffix(before, "\n\n"):
			before = before[:len(before)-1]
		}
	}
	updated := before + after
	if strings.TrimSpace(updated) == "" {
		if action, err := cleanEmptyIntegration(canonRoot, abs, entry, raw, apply); action != "" || err != nil {
			return action, err
		}
	}
	if apply {
		if err := workspace.WriteFileAtomic(abs, []byte(updated), restorePermFor(entry, abs)); err != nil {
			return "", err
		}
	}
	return "restore", nil
}
