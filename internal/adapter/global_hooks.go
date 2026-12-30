package adapter

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

const (
	hookSourcesFile     = "hook-sources.json"
	globalOwnershipFile = "global-ownership.json"
	globalBackupsDir    = "global-backups"
	globalLifecycleLock = "global-lifecycle.lock"
	globalHooksTxFile   = "global-hooks-tx.json"
	claudePluginID      = "keepneuro@keepneuro-marketplace"
)

var (
	initUserHomeDirFn     = os.UserHomeDir
	initGlobalStateBaseFn = func() (string, error) { return workspace.StateBasePath("") }
	initGetenvFn          = os.Getenv
	globalWriteFileFn     = workspace.WriteFileAtomic
)

// SetGlobalPathsForTest overrides home, global state base, and env lookup for hermetic tests.
func SetGlobalPathsForTest(homeFn func() (string, error), stateBaseFn func() (string, error), getenvFn func(string) string) func() {
	prevHome, prevBase, prevEnv := initUserHomeDirFn, initGlobalStateBaseFn, initGetenvFn
	if homeFn != nil {
		initUserHomeDirFn = homeFn
	}
	if stateBaseFn != nil {
		initGlobalStateBaseFn = stateBaseFn
	}
	if getenvFn != nil {
		initGetenvFn = getenvFn
	}
	return func() {
		initUserHomeDirFn, initGlobalStateBaseFn, initGetenvFn = prevHome, prevBase, prevEnv
	}
}

// HookSources records the authoritative hook registration source per harness for a project.
type HookSources struct {
	SchemaVersion int               `json:"schema_version"`
	Sources       map[string]string `json:"sources"`
}

// GlobalOwnershipEntry tracks a KeepNeuro-managed user-level global hook config file.
type GlobalOwnershipEntry struct {
	Harness   string `json:"harness"`
	Path      string `json:"path"`
	Existed   bool   `json:"existed"`
	Perm      uint32 `json:"perm"`
	PreHash   string `json:"pre_hash,omitempty"`
	PostHash  string `json:"post_hash"`
	EntryHash string `json:"entry_hash"`
	UpdatedAt string `json:"updated_at"`
}

// GlobalOwnershipLedger persists managed user-level global hook files outside project roots.
type GlobalOwnershipLedger struct {
	SchemaVersion    int                             `json:"schema_version"`
	Entries          map[string]GlobalOwnershipEntry `json:"entries"`
	ProjectStateDirs []string                        `json:"project_state_dirs,omitempty"`
}

// GlobalDeinitReport summarizes planned or executed teardown of user-level global hooks.
type GlobalDeinitReport struct {
	StateBase string   `json:"state_base"`
	Applied   bool     `json:"applied"`
	Planned   []string `json:"planned"`
	Removed   []string `json:"removed,omitempty"`
	Restored  []string `json:"restored,omitempty"`
	Warnings  []string `json:"warnings,omitempty"`
}

func normalizeHookRegistration(reg string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(reg)) {
	case "", "project":
		return "project", true
	case "global":
		return "global", true
	case "plugin":
		return "plugin", true
	default:
		return "", false
	}
}

func canonicalHarnessName(h string) string {
	switch strings.ToLower(strings.TrimSpace(h)) {
	case "claude", "claude-code":
		return "claude"
	case "codex", "codex-cli":
		return "codex"
	case "antigravity", "agy":
		return "antigravity"
	default:
		return ""
	}
}

// WriteHookSources atomically persists hook sources for a project.
// In project mode (.brain/.local/), hook_sources is stored ONLY in machine-local trusted.json
// (NEVER inside the repository where an attacker could tamper with dispatch routing).
// In external mode, writes <stateDir>/hook-sources.json (0600) and mirrors into trusted.json.
func WriteHookSources(stateDir string, sources map[string]string) error {
	if strings.TrimSpace(stateDir) == "" {
		return errors.New("stateDir must not be empty")
	}
	clean := make(map[string]string, len(sources))
	for k, v := range sources {
		if ch := canonicalHarnessName(k); ch != "" {
			if nv, ok := normalizeHookRegistration(v); ok {
				clean[ch] = nv
			}
		}
	}
	if canonRoot, _, inRepo := workspace.InferProjectLocalRoot(stateDir); inRepo {
		stateBase, err := workspace.StateBaseForStateDir(stateDir)
		if err != nil {
			return err
		}
		return workspace.WriteTrustedHookSources(stateBase, canonRoot, clean)
	}
	b, err := json.MarshalIndent(HookSources{SchemaVersion: 2, Sources: clean}, "", "  ")
	if err != nil {
		return err
	}
	return workspace.WriteFileAtomic(filepath.Join(stateDir, hookSourcesFile), append(b, '\n'), 0o600)
}

// LoadHookSources reads project hook sources from machine-local trusted.json (in project mode)
// or <stateDir>/hook-sources.json (in external mode).
func LoadHookSources(stateDir string) (HookSources, bool) {
	if canonRoot, _, inRepo := workspace.InferProjectLocalRoot(stateDir); inRepo {
		stateBase, err := workspace.StateBaseForStateDir(stateDir)
		if err != nil {
			return HookSources{}, false
		}
		src, ok := workspace.LoadTrustedHookSources(stateBase, canonRoot)
		if !ok {
			return HookSources{}, false
		}
		return HookSources{SchemaVersion: 2, Sources: src}, true
	}
	p := filepath.Join(stateDir, hookSourcesFile)
	lfi, err := os.Lstat(p)
	if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return HookSources{}, false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return HookSources{}, false
	}
	var hs HookSources
	if json.Unmarshal(raw, &hs) != nil || hs.SchemaVersion != 2 || hs.Sources == nil {
		return HookSources{}, false
	}
	return hs, true
}

// allowHookRegistration enforces single-source hook dispatch per harness BEFORE opening SQLite or queuing events.
func allowHookRegistration(stateDir, canonRoot, harness, reg string) bool {
	return allowHookRegistrationContext(context.Background(), stateDir, canonRoot, harness, reg)
}

func allowHookRegistrationContext(ctx context.Context, stateDir, canonRoot, harness, reg string) bool {
	ch := canonicalHarnessName(harness)
	if ch == "" {
		return false
	}
	var hs HookSources
	var ok bool
	if ht := workspace.HookTrustFromContext(ctx); ht != nil && ht.Mode == workspace.StateModeProject && ht.HasEntry && workspace.SameCanonicalRoot(ht.StateDir, stateDir) {
		if len(ht.Entry.HookSources) > 0 {
			hs, ok = HookSources{SchemaVersion: 2, Sources: ht.Entry.HookSources}, true
		}
	} else {
		hs, ok = LoadHookSources(stateDir)
	}
	if ok {
		if want, exists := hs.Sources[ch]; exists && want != "" {
			if reg == want {
				return true
			}
			// If a project previously routed to "global" hooks that were since uninstalled,
			// allow an active Claude plugin to take over cleanly rather than staying silent.
			if want == "global" && reg == "plugin" && ch == "claude" && !isGlobalHookStillActive(ch) {
				return true
			}
			return false
		}
		// Harness not explicitly listed in hook-sources.json: allow project/global/plugin cleanly.
		return true
	}
	// Legacy pre-v2.4.2 project without hook-sources.json:
	// project-local hooks always win; global/plugin yields if a live owned project-local hook file exists.
	if reg == "project" {
		return true
	}
	localRel := projectLocalHookRelPath(ch)
	if localRel == "" {
		return true
	}
	ownDir := stateDir
	if ht := workspace.HookTrustFromContext(ctx); ht != nil && ht.Mode == workspace.StateModeProject && workspace.SameCanonicalRoot(ht.StateDir, stateDir) {
		ownDir = filepath.Join(ht.StateBase, "meta", ht.ProjectID)
	} else if _, _, inRepo := workspace.InferProjectLocalRoot(stateDir); inRepo {
		if base, berr := workspace.StateBaseForStateDir(stateDir); berr == nil {
			ownDir = filepath.Join(base, "meta", workspace.ProjectID(canonRoot))
		}
	}
	ledger, err := workspace.LoadOwnership(ownDir)
	if err != nil {
		return true
	}
	if _, owned := ledger.Entries[localRel]; owned {
		if _, serr := os.Stat(filepath.Join(canonRoot, filepath.FromSlash(localRel))); serr == nil {
			return false
		}
	}
	return true
}

func projectLocalHookRelPath(ch string) string {
	switch ch {
	case "claude":
		return ".claude/settings.local.json"
	case "codex":
		return ".codex/hooks.json"
	case "antigravity":
		return ".agents/hooks.json"
	default:
		return ""
	}
}

func globalHookTargetPath(harness string) (baseDir, targetPath string, err error) {
	home, err := initUserHomeDirFn()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", "", fmt.Errorf("resolve user home directory: %w", err)
	}
	home = filepath.Clean(home)
	switch canonicalHarnessName(harness) {
	case "claude":
		return home, filepath.Join(home, ".claude", "settings.json"), nil
	case "codex":
		if ch := strings.TrimSpace(initGetenvFn("CODEX_HOME")); ch != "" {
			absCH, aerr := filepath.Abs(ch)
			if aerr != nil {
				return "", "", fmt.Errorf("resolve CODEX_HOME: %w", aerr)
			}
			return filepath.Clean(absCH), filepath.Join(filepath.Clean(absCH), "hooks.json"), nil
		}
		return home, filepath.Join(home, ".codex", "hooks.json"), nil
	case "antigravity":
		return home, filepath.Join(home, ".gemini", "config", "hooks.json"), nil
	default:
		return "", "", fmt.Errorf("unsupported global hook harness %q", harness)
	}
}

func checkPathChainNoSymlink(baseDir, targetPath string) error {
	cleanBase := filepath.Clean(baseDir)
	if fi, lerr := initLstatFn(cleanBase); lerr == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink base path %q", cleanBase)
		}
		// On Windows, also catch NTFS directory junctions via SafeJoin's GetFinalPathNameByHandleW check.
		if _, sjErr := security.SafeJoin(cleanBase, "."); sjErr != nil {
			return fmt.Errorf("refusing redirected base path %q: %w", cleanBase, sjErr)
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return lerr
	}
	cleanTarget := filepath.Clean(targetPath)
	rel, err := filepath.Rel(cleanBase, cleanTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("target %q escapes base %q", targetPath, baseDir)
	}
	cur := cleanBase
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		fi, lerr := initLstatFn(cur)
		if errors.Is(lerr, os.ErrNotExist) {
			break
		}
		if lerr != nil {
			return lerr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink path %q", cur)
		}
	}
	// Resolve symlinks and Windows NTFS junctions across existing components against cleanBase.
	if _, baseStatErr := os.Stat(cleanBase); baseStatErr == nil {
		if _, sjErr := security.SafeJoin(cleanBase, filepath.ToSlash(rel)); sjErr != nil {
			return fmt.Errorf("target %q escapes base %q (symlink/junction): %w", targetPath, baseDir, sjErr)
		}
	}
	return nil
}

// isClaudePluginEnabled reports whether keepneuro@keepneuro-marketplace is enabled in ~/.claude/settings.json.
func isClaudePluginEnabled() bool {
	base, settingsPath, err := globalHookTargetPath("claude")
	if err != nil || checkPathChainNoSymlink(base, settingsPath) != nil {
		return false
	}
	obj, err := readJSONObject(settingsPath)
	if err != nil {
		return false
	}
	enabled, ok := obj["enabledPlugins"].(map[string]any)
	if !ok {
		return false
	}
	v, exists := enabled[claudePluginID]
	if !exists {
		return false
	}
	b, ok := v.(bool)
	return ok && b
}

// isGlobalHookActive reports whether KeepNeuro global hooks are already registered for harness.
func isGlobalHookActive(harness string) bool {
	ch := canonicalHarnessName(harness)
	base, targetPath, err := globalHookTargetPath(ch)
	if err != nil || checkPathChainNoSymlink(base, targetPath) != nil {
		return false
	}
	if _, serr := os.Stat(targetPath); serr != nil {
		return false
	}
	obj, err := readJSONObject(targetPath)
	if err != nil {
		return false
	}
	if ch == "antigravity" {
		grp, ok := obj[keepNeuroTag].(map[string]any)
		if !ok {
			return false
		}
		return jsonContainsKeepNeuroGlobal(grp, ch)
	}
	hooks, ok := obj["hooks"].(map[string]any)
	if !ok {
		return false
	}
	return jsonContainsKeepNeuroGlobal(hooks, ch)
}

func jsonContainsKeepNeuroGlobal(v any, harness string) bool {
	b, err := json.Marshal(v)
	if err != nil {
		return false
	}
	s := string(b)
	return strings.Contains(s, "hook "+harness+" ") && strings.Contains(s, "--registration global")
}

func resolveGlobalBinary(explicitBin string) (string, error) {
	bin := strings.TrimSpace(explicitBin)
	if bin != "" {
		if !filepath.IsAbs(bin) {
			lp, err := initLookPathFn(bin)
			if err != nil {
				return "", fmt.Errorf("--binary %q must be an absolute executable path or on PATH: %w", bin, err)
			}
			bin = lp
		}
		abs, err := filepath.Abs(bin)
		if err != nil {
			return "", err
		}
		return filepath.Clean(abs), nil
	}
	if lp, err := initLookPathFn("kn"); err == nil && strings.TrimSpace(lp) != "" {
		if abs, aerr := filepath.Abs(lp); aerr == nil {
			return filepath.Clean(abs), nil
		}
	}
	if exe, err := os.Executable(); err == nil && strings.TrimSpace(exe) != "" {
		if abs, aerr := filepath.Abs(exe); aerr == nil {
			return filepath.Clean(abs), nil
		}
	}
	return "", errors.New("could not resolve absolute kn binary path for global hooks (pass --binary /path/to/kn)")
}

func renderGlobalHookCommand(harness, event, absBin string) string {
	ch := canonicalHarnessName(harness)
	if ch == "codex" && runtime.GOOS == "windows" {
		return fmt.Sprintf("& %s hook %s %s --registration global", quotePowerShellArg(absBin), ch, event)
	}
	return fmt.Sprintf("%s hook %s %s --registration global", quoteShellArg(absBin), ch, event)
}

func isKeepNeuroCommandItem(item any, harness string) bool {
	if isKeepNeuroHookItem(item) {
		return true
	}
	m, ok := item.(map[string]any)
	if !ok {
		return false
	}
	handlers, ok := m["hooks"].([]any)
	if !ok || len(handlers) == 0 {
		return false
	}
	needle := "hook " + harness + " "
	for _, h := range handlers {
		hm, ok := h.(map[string]any)
		if !ok {
			continue
		}
		if cmd, ok := hm["command"].(string); ok && strings.Contains(cmd, needle) && strings.Contains(cmd, "--registration global") {
			return true
		}
	}
	return false
}

// globalHookEntries returns the hook entries this version registers, keyed by event.
func globalHookEntries(ch, absBin string) map[string]any {
	events, matchers := []string{"UserPromptSubmit", "PostToolUse", "Stop"}, map[string]string{}
	switch ch {
	case "claude":
		events = append(events, "PostToolUseFailure")
		matchers["PostToolUse"], matchers["PostToolUseFailure"] = claudePostToolMatcher, claudeShellMatcher
	case "codex":
		matchers["PostToolUse"] = "Bash|apply_patch"
	case "antigravity":
		events = []string{"PreInvocation", "PostToolUse", "Stop"}
		matchers["PostToolUse"] = antigravityPostToolMatcher
	}
	out := map[string]any{}
	for _, ev := range events {
		handler := map[string]any{"type": "command", "command": renderGlobalHookCommand(ch, ev, absBin)}
		if ch == "antigravity" && matchers[ev] == "" {
			out[ev] = []any{handler}
			continue
		}
		entry := map[string]any{"hooks": []any{handler}}
		if m := matchers[ev]; m != "" {
			entry["matcher"] = m
		}
		out[ev] = []any{entry}
	}
	return out
}

// globalHooksOutdated reports whether a registered harness lacks an event or
// tool matcher that this version relies on, or runs another event's command.
// Binary paths are not compared.
func globalHooksOutdated(harness string) bool {
	ch := canonicalHarnessName(harness)
	_, targetPath, err := globalHookTargetPath(ch)
	if err != nil {
		return false
	}
	obj, err := readJSONObject(targetPath)
	if err != nil {
		return false
	}
	key := "hooks"
	if ch == "antigravity" {
		key = keepNeuroTag
	}
	current, _ := obj[key].(map[string]any)
	for ev, want := range globalHookEntries(ch, "kn") {
		wantMatcher, _ := want.([]any)[0].(map[string]any)["matcher"].(string)
		items, _ := current[ev].([]any)
		found := false
		for _, it := range items {
			if b, err := json.Marshal(it); err != nil || !strings.Contains(string(b), "hook "+ch+" "+ev+" --registration global") {
				continue
			}
			m, _ := it.(map[string]any)
			matcher, _ := m["matcher"].(string)
			found = found || matcher == wantMatcher
		}
		if !found {
			return true
		}
	}
	return false
}

func upsertGlobalHookItem(existing any, harness string, entry map[string]any) []any {
	var out []any
	if list, ok := existing.([]any); ok {
		for _, it := range list {
			if !isKeepNeuroCommandItem(it, harness) {
				out = append(out, it)
			}
		}
	}
	return append(out, entry)
}

func extractGlobalKeepNeuroSnapshot(obj map[string]any, harness string) string {
	ch := canonicalHarnessName(harness)
	if ch == "antigravity" {
		grp, ok := obj[keepNeuroTag]
		if !ok {
			return ""
		}
		b, _ := json.Marshal(grp)
		return sha256Bytes(b)
	}
	hooks, ok := obj["hooks"].(map[string]any)
	if !ok {
		return ""
	}
	snap := map[string][]any{}
	for ev, rawList := range hooks {
		list, ok := rawList.([]any)
		if !ok {
			continue
		}
		for _, it := range list {
			if isKeepNeuroCommandItem(it, ch) {
				snap[ev] = append(snap[ev], it)
			}
		}
	}
	if len(snap) == 0 {
		return ""
	}
	b, _ := json.Marshal(snap)
	return sha256Bytes(b)
}

func loadGlobalLedger(stateBase string) (GlobalOwnershipLedger, error) {
	l := GlobalOwnershipLedger{SchemaVersion: 2, Entries: map[string]GlobalOwnershipEntry{}}
	p := filepath.Join(stateBase, globalOwnershipFile)
	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return l, err
	}
	if err := json.Unmarshal(raw, &l); err != nil {
		return GlobalOwnershipLedger{SchemaVersion: 2, Entries: map[string]GlobalOwnershipEntry{}}, fmt.Errorf("parse global ownership ledger: %w", err)
	}
	if l.Entries == nil {
		l.Entries = map[string]GlobalOwnershipEntry{}
	}
	return l, nil
}

func saveGlobalLedger(stateBase string, l GlobalOwnershipLedger) error {
	if len(l.Entries) == 0 {
		if err := os.Remove(filepath.Join(stateBase, globalOwnershipFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove emptied global ownership ledger: %w", err)
		}
		return nil
	}
	l.SchemaVersion = 2
	b, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	return workspace.WriteFileAtomic(filepath.Join(stateBase, globalOwnershipFile), append(b, '\n'), 0o600)
}

func detectGlobalHarnesses() []string {
	specs := []struct {
		name string
		bin  string
	}{
		{"claude", "claude"},
		{"codex", "codex"},
		{"antigravity", "agy"},
	}
	var out []string
	for _, s := range specs {
		if _, err := initLookPathFn(s.bin); err == nil {
			out = append(out, s.name)
			continue
		}
		if base, target, err := globalHookTargetPath(s.name); err == nil && checkPathChainNoSymlink(base, target) == nil {
			if fi, serr := os.Stat(filepath.Dir(target)); serr == nil && fi.IsDir() {
				out = append(out, s.name)
			}
		}
	}
	return out
}

type globalHooksTxEntry struct {
	Harness      string                `json:"harness"`
	Path         string                `json:"path"`
	Existed      bool                  `json:"existed"`
	LedgerOnly   bool                  `json:"ledger_only,omitempty"`
	PreHash      string                `json:"pre_hash,omitempty"`
	PostHash     string                `json:"post_hash"`
	Perm         uint32                `json:"perm"`
	HadPrevEntry bool                  `json:"had_prev_entry"`
	PrevEntry    *GlobalOwnershipEntry `json:"prev_entry,omitempty"`
}

type globalHooksTxRecord struct {
	SchemaVersion   int                  `json:"schema_version"`
	Committed       bool                 `json:"committed"`
	CommitToken     string               `json:"commit_token,omitempty"`
	ProjectRoot     string               `json:"project_root,omitempty"`
	ProjectStateDir string               `json:"project_state_dir,omitempty"`
	Entries         []globalHooksTxEntry `json:"entries"`
}

func generateTxToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate transaction token: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// reconcilePendingGlobalHooksTx reconciles any pending global-hooks-tx.json under global-lifecycle.lock
// BEFORE project Init or Deinit mutates or deletes trust.json, preserving the canonical lock order
// (project lifecycle.lock -> global-lifecycle.lock) so a committed global-hooks transaction can never
// lose its trust.json commit token before cleanup.
func reconcilePendingGlobalHooksTx() error {
	stateBase, err := initGlobalStateBaseFn()
	if err != nil || strings.TrimSpace(stateBase) == "" {
		return nil
	}
	txPath := filepath.Join(stateBase, globalHooksTxFile)
	if _, serr := os.Lstat(txPath); errors.Is(serr, os.ErrNotExist) {
		return nil
	}
	unlock, lerr := workspace.AcquireLock(filepath.Join(stateBase, globalLifecycleLock), 5*time.Second)
	if lerr != nil {
		return fmt.Errorf("acquire global lifecycle lock for tx reconciliation: %w", lerr)
	}
	defer unlock()
	return recoverInterruptedGlobalHooksTx(stateBase)
}

// recoverInterruptedGlobalHooksTx reconciles an incomplete global-hooks-tx.json while the caller
// holds global-lifecycle.lock. Committed journals (including transactions whose bound project
// trust.json was durably published before a crash) are cleaned up; uncommitted journals roll back
// only files whose live SHA matches PostHash and restore only touched harness ledger entries.
func recoverInterruptedGlobalHooksTx(stateBase string) error {
	txPath := filepath.Join(stateBase, globalHooksTxFile)
	raw, err := os.ReadFile(txPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read global hooks recovery journal: %w", err)
	}
	var tx globalHooksTxRecord
	if err := json.Unmarshal(raw, &tx); err != nil {
		return fmt.Errorf("corrupt global hooks recovery journal %q: %w", txPath, err)
	}
	projectCommitted := false
	if tx.ProjectRoot != "" && tx.ProjectStateDir != "" {
		if strings.TrimSpace(tx.CommitToken) != "" {
			projectCommitted = workspace.TrustMatchesToken(tx.ProjectStateDir, tx.ProjectRoot, tx.CommitToken)
		} else {
			projectCommitted = workspace.IsTrusted(tx.ProjectStateDir, tx.ProjectRoot)
		}
	}
	if tx.Committed || projectCommitted {
		if rerr := os.Remove(txPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return rerr
		}
		return nil
	}
	ledger, err := loadGlobalLedger(stateBase)
	if err != nil {
		return err
	}
	var errs []error
	ioErr := false
	for i := len(tx.Entries) - 1; i >= 0; i-- {
		e := tx.Entries[i]
		if !e.LedgerOnly {
			baseDir, expectedPath, perr := globalHookTargetPath(e.Harness)
			if perr != nil {
				ioErr = true
				errs = append(errs, perr)
				continue
			}
			targetPath := e.Path
			if strings.TrimSpace(targetPath) == "" {
				targetPath = expectedPath
			}
			if serr := checkPathChainNoSymlink(baseDir, targetPath); serr != nil {
				ioErr = true
				errs = append(errs, serr)
				continue
			}
			cur, rerr := os.ReadFile(targetPath)
			if rerr == nil {
				if e.PostHash == "" {
					ioErr = true
					errs = append(errs, fmt.Errorf("global recovery entry for %q missing post_hash", targetPath))
					continue
				}
				if sha256Bytes(cur) == e.PostHash {
					if e.Existed {
						bakPath := filepath.Join(stateBase, globalBackupsDir, e.PreHash+".bak")
						bak, berr := os.ReadFile(bakPath)
						if berr != nil || sha256Bytes(bak) != e.PreHash {
							ioErr = true
							errs = append(errs, fmt.Errorf("global recovery backup missing for %q", targetPath))
							continue
						}
						perm := os.FileMode(e.Perm)
						if perm == 0 {
							perm = 0o600
						}
						if werr := workspace.WriteFileAtomic(targetPath, bak, perm); werr != nil {
							ioErr = true
							errs = append(errs, werr)
							continue
						}
					} else {
						if remErr := os.Remove(targetPath); remErr != nil && !errors.Is(remErr, os.ErrNotExist) {
							ioErr = true
							errs = append(errs, remErr)
							continue
						}
					}
				}
			} else if !errors.Is(rerr, os.ErrNotExist) {
				ioErr = true
				errs = append(errs, rerr)
				continue
			}
		}
		if e.HadPrevEntry && e.PrevEntry != nil {
			ledger.Entries[e.Harness] = *e.PrevEntry
		} else {
			delete(ledger.Entries, e.Harness)
		}
	}
	if serr := saveGlobalLedger(stateBase, ledger); serr != nil {
		ioErr = true
		errs = append(errs, serr)
	}
	if !ioErr {
		if rerr := os.Remove(txPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			errs = append(errs, rerr)
		}
	}
	return errors.Join(errs...)
}

// InstallGlobalHooks registers user-level KeepNeuro hooks for the requested harnesses with
// symlink checks, atomic writes, exact pre-edit backups, and global ownership tracking.
func InstallGlobalHooks(harnesses []string, explicitBin string) (installed []string, modifiedPaths []string, warnings []string, err error) {
	installed, modifiedPaths, warnings, commitFn, rollbackFn, err := InstallGlobalHooksTransactional(harnesses, explicitBin)
	if err != nil {
		return installed, modifiedPaths, warnings, err
	}
	if cerr := commitFn(); cerr != nil {
		_ = rollbackFn()
		return nil, nil, warnings, cerr
	}
	return installed, modifiedPaths, warnings, nil
}

// InstallGlobalHooksTransactional performs InstallGlobalHooks while holding global-lifecycle.lock
// until the caller invokes either commitFn() or rollbackFn(). On any mid-install error, it rolls
// back all touched targets and ledger entries automatically and releases the lock before returning.
func InstallGlobalHooksTransactional(harnesses []string, explicitBin string) (installed []string, modifiedPaths []string, warnings []string, commitFn func() error, rollbackFn func() error, retErr error) {
	return InstallGlobalHooksTransactionalForProject("", "", "", harnesses, explicitBin)
}

// InstallGlobalHooksTransactionalForProject binds global-hooks-tx.json to the initializing project's
// trust state using a unique per-transaction commitToken so publishing trust.json with that exact token
// acts as the single atomic commit point across project and global state even on re-init of an
// already-trusted repository.
func InstallGlobalHooksTransactionalForProject(projectRoot, projectStateDir, commitToken string, harnesses []string, explicitBin string) (installed []string, modifiedPaths []string, warnings []string, commitFn func() error, rollbackFn func() error, retErr error) {
	noopErr := func() error { return nil }
	if len(harnesses) == 0 {
		harnesses = detectGlobalHarnesses()
	}
	if len(harnesses) == 0 {
		return nil, nil, []string{"no harness detected for --global-hooks; pass --harness claude|codex|antigravity|all"}, noopErr, noopErr, nil
	}
	absBin, err := resolveGlobalBinary(explicitBin)
	if err != nil {
		return nil, nil, nil, noopErr, noopErr, err
	}
	stateBase, err := initGlobalStateBaseFn()
	if err != nil {
		return nil, nil, nil, noopErr, noopErr, err
	}
	if err := os.MkdirAll(stateBase, 0o700); err != nil {
		return nil, nil, nil, noopErr, noopErr, err
	}
	unlock, lerr := workspace.AcquireLock(filepath.Join(stateBase, globalLifecycleLock), 5*time.Second)
	if lerr != nil {
		return nil, nil, nil, noopErr, noopErr, fmt.Errorf("acquire global lifecycle lock: %w", lerr)
	}
	lockReleased := false
	releaseLock := func() {
		if !lockReleased {
			lockReleased = true
			unlock()
		}
	}
	if rerr := recoverInterruptedGlobalHooksTx(stateBase); rerr != nil {
		releaseLock()
		return nil, nil, nil, noopErr, noopErr, fmt.Errorf("recover prior global hooks transaction: %w", rerr)
	}

	ledger, err := loadGlobalLedger(stateBase)
	if err != nil {
		releaseLock()
		return nil, nil, nil, noopErr, noopErr, err
	}

	type globalSnap struct {
		harness      string
		path         string
		existed      bool
		origRaw      []byte
		perm         os.FileMode
		postHash     string
		hadPrevEntry bool
		prevEntry    GlobalOwnershipEntry
		fileWritten  bool
	}
	var touched []globalSnap
	txPath := filepath.Join(stateBase, globalHooksTxFile)
	txRec := globalHooksTxRecord{
		SchemaVersion:   2,
		CommitToken:     strings.TrimSpace(commitToken),
		ProjectRoot:     projectRoot,
		ProjectStateDir: projectStateDir,
	}
	txPersisted := false
	saveTx := func() error {
		b, merr := json.MarshalIndent(txRec, "", "  ")
		if merr != nil {
			return merr
		}
		if werr := workspace.WriteFileAtomic(txPath, append(b, '\n'), 0o600); werr != nil {
			return werr
		}
		txPersisted = true
		return nil
	}

	var finalized bool
	rollbackWrites := func() error {
		defer releaseLock()
		if finalized {
			return nil
		}
		finalized = true
		if len(touched) == 0 {
			if txPersisted {
				_ = os.Remove(txPath)
			}
			return nil
		}
		var errs []error
		ioErr := false
		curLedger, lerr := loadGlobalLedger(stateBase)
		if lerr != nil {
			curLedger = ledger
		}
		for i := len(touched) - 1; i >= 0; i-- {
			s := touched[i]
			if s.fileWritten {
				if cur, rerr := os.ReadFile(s.path); rerr == nil && sha256Bytes(cur) != s.postHash {
					// Intervening external edit detected: never clobber user changes during rollback.
					errs = append(errs, fmt.Errorf("global rollback preserved intervening edit at %q", s.path))
				} else if rerr == nil {
					if s.existed {
						if werr := workspace.WriteFileAtomic(s.path, s.origRaw, s.perm); werr != nil {
							ioErr = true
							errs = append(errs, fmt.Errorf("global rollback restore %q: %w", s.path, werr))
							continue
						}
					} else {
						if remErr := os.Remove(s.path); remErr != nil && !errors.Is(remErr, os.ErrNotExist) {
							ioErr = true
							errs = append(errs, fmt.Errorf("global rollback remove %q: %w", s.path, remErr))
							continue
						}
					}
				} else if !errors.Is(rerr, os.ErrNotExist) {
					ioErr = true
					errs = append(errs, fmt.Errorf("global rollback read %q: %w", s.path, rerr))
					continue
				}
			}
			// Surgically restore ONLY this harness's ownership entry (never clobbering unrelated harnesses).
			if s.hadPrevEntry {
				curLedger.Entries[s.harness] = s.prevEntry
			} else {
				delete(curLedger.Entries, s.harness)
			}
		}
		if serr := saveGlobalLedger(stateBase, curLedger); serr != nil {
			ioErr = true
			errs = append(errs, fmt.Errorf("global rollback save ledger: %w", serr))
		}
		if !ioErr && txPersisted {
			if rerr := os.Remove(txPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("global rollback clear tx: %w", rerr))
			}
		}
		return errors.Join(errs...)
	}
	commitWrites := func() error {
		defer releaseLock()
		if finalized {
			return nil
		}
		if txPersisted {
			txRec.Committed = true
			if serr := saveTx(); serr != nil {
				txRec.Committed = false
				return fmt.Errorf("commit global hooks tx: %w", serr)
			}
			_ = os.Remove(txPath)
		}
		finalized = true
		return nil
	}
	failWithRollback := func(cause error) ([]string, []string, []string, func() error, func() error, error) {
		if rbErr := rollbackWrites(); rbErr != nil {
			cause = errors.Join(cause, rbErr)
		}
		return nil, nil, warnings, noopErr, noopErr, cause
	}

	for _, rawH := range harnesses {
		ch := canonicalHarnessName(rawH)
		if ch == "" {
			return failWithRollback(fmt.Errorf("unknown harness %q", rawH))
		}
		baseDir, targetPath, err := globalHookTargetPath(ch)
		if err != nil {
			return failWithRollback(err)
		}
		if err := checkPathChainNoSymlink(baseDir, targetPath); err != nil {
			return failWithRollback(fmt.Errorf("global hook %s: %w", ch, err))
		}
		var (
			existed bool
			perm    os.FileMode = 0o600
			origRaw []byte
		)
		if fi, serr := initLstatFn(targetPath); serr == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				return failWithRollback(fmt.Errorf("refusing symlink target %q", targetPath))
			}
			existed = true
			perm = fi.Mode().Perm()
			if perm == 0 {
				perm = 0o600
			}
			origRaw, err = os.ReadFile(targetPath)
			if err != nil {
				return failWithRollback(err)
			}
		} else if !errors.Is(serr, os.ErrNotExist) {
			return failWithRollback(serr)
		}

		obj, err := parseJSONObjectBytes(origRaw)
		if err != nil {
			return failWithRollback(fmt.Errorf("parse %s: %w", targetPath, err))
		}

		// Conflict guard: if an existing ledger entry exists and user edited KeepNeuro's own entry, warn and preserve.
		if prev, hasPrev := ledger.Entries[ch]; hasPrev && existed {
			curSnap := extractGlobalKeepNeuroSnapshot(obj, ch)
			if curSnap != "" && prev.EntryHash != "" && curSnap != prev.EntryHash {
				warnings = append(warnings, fmt.Sprintf("preserved user-edited KeepNeuro global hooks in %s", targetPath))
				installed = append(installed, ch)
				continue
			}
		}

		entries := globalHookEntries(ch, absBin)
		if ch == "antigravity" {
			obj[keepNeuroTag] = entries
		} else {
			hooks := ensureMap(obj, "hooks")
			for ev, items := range entries {
				hooks[ev] = upsertGlobalHookItem(hooks[ev], ch, items.([]any)[0].(map[string]any))
			}
		}

		b, err := json.MarshalIndent(obj, "", "  ")
		if err != nil {
			return failWithRollback(err)
		}
		out := append(b, '\n')
		newPostHash := sha256Bytes(out)
		newEntryHash := extractGlobalKeepNeuroSnapshot(obj, ch)

		// Idempotent no-op: avoid touching target file if exact bytes already match (preserves Codex /hooks approval).
		if existed && sha256Bytes(origRaw) == newPostHash {
			if _, hasPrev := ledger.Entries[ch]; !hasPrev {
				txRec.Entries = append(txRec.Entries, globalHooksTxEntry{
					Harness:      ch,
					Path:         targetPath,
					Existed:      true,
					LedgerOnly:   true,
					PostHash:     newPostHash,
					Perm:         uint32(perm),
					HadPrevEntry: false,
				})
				if err := saveTx(); err != nil {
					return failWithRollback(fmt.Errorf("persist global hooks ledger-only tx: %w", err))
				}
				snap := globalSnap{harness: ch, path: targetPath, existed: true, origRaw: origRaw, perm: perm, postHash: newPostHash, hadPrevEntry: false, fileWritten: false}
				touched = append(touched, snap)
				if strings.TrimSpace(projectStateDir) != "" {
					cleanProjState := filepath.Clean(projectStateDir)
					if !slices.Contains(ledger.ProjectStateDirs, cleanProjState) {
						ledger.ProjectStateDirs = append(ledger.ProjectStateDirs, cleanProjState)
						slices.Sort(ledger.ProjectStateDirs)
					}
				}
				ledger.Entries[ch] = GlobalOwnershipEntry{
					Harness: ch, Path: targetPath, Existed: true, Perm: uint32(perm),
					PreHash: "", PostHash: newPostHash, EntryHash: newEntryHash,
					UpdatedAt: time.Now().UTC().Format(time.RFC3339),
				}
				if err := saveGlobalLedger(stateBase, ledger); err != nil {
					return failWithRollback(err)
				}
			} else if strings.TrimSpace(projectStateDir) != "" {
				// Even when global hooks are already installed verbatim, record any additional
				// custom KEEPNEURO_STATE_DIR project state root so future global deinit reconciles it.
				cleanProjState := filepath.Clean(projectStateDir)
				if !slices.Contains(ledger.ProjectStateDirs, cleanProjState) {
					ledger.ProjectStateDirs = append(ledger.ProjectStateDirs, cleanProjState)
					slices.Sort(ledger.ProjectStateDirs)
					if err := saveGlobalLedger(stateBase, ledger); err != nil {
						return failWithRollback(err)
					}
				}
			}
			installed = append(installed, ch)
			continue
		}

		prevEntry, hadPrev := ledger.Entries[ch]
		preHash := ""
		prevExisted := existed
		if hadPrev {
			prevExisted = prevEntry.Existed
			if prevEntry.PreHash != "" && prevEntry.PostHash != "" && existed && sha256Bytes(origRaw) == prevEntry.PostHash {
				preHash = prevEntry.PreHash
			}
		}
		txPreHash := ""
		if existed {
			txPreHash = sha256Bytes(origRaw)
			if preHash == "" && !hadPrev {
				preHash = txPreHash
			}
			bakPath := filepath.Join(stateBase, globalBackupsDir, txPreHash+".bak")
			if err := workspace.WriteFileAtomic(bakPath, origRaw, 0o600); err != nil {
				return failWithRollback(err)
			}
		}

		if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
			return failWithRollback(err)
		}
		var prevEntryCopy *GlobalOwnershipEntry
		if hadPrev {
			cp := prevEntry
			prevEntryCopy = &cp
		}
		txRec.Entries = append(txRec.Entries, globalHooksTxEntry{
			Harness:      ch,
			Path:         targetPath,
			Existed:      existed,
			PreHash:      txPreHash,
			PostHash:     newPostHash,
			Perm:         uint32(perm),
			HadPrevEntry: hadPrev,
			PrevEntry:    prevEntryCopy,
		})
		if err := saveTx(); err != nil {
			return failWithRollback(fmt.Errorf("persist global hooks recovery tx: %w", err))
		}
		// Record touched entry BEFORE mutating ledger so even a first-target write failure rolls back ledger cleanly.
		touched = append(touched, globalSnap{
			harness: ch, path: targetPath, existed: existed, origRaw: origRaw, perm: perm,
			postHash: newPostHash, hadPrevEntry: hadPrev, prevEntry: prevEntry, fileWritten: false,
		})
		if strings.TrimSpace(projectStateDir) != "" {
			cleanProjState := filepath.Clean(projectStateDir)
			if !slices.Contains(ledger.ProjectStateDirs, cleanProjState) {
				ledger.ProjectStateDirs = append(ledger.ProjectStateDirs, cleanProjState)
				slices.Sort(ledger.ProjectStateDirs)
			}
		}
		ledger.Entries[ch] = GlobalOwnershipEntry{
			Harness:   ch,
			Path:      targetPath,
			Existed:   prevExisted,
			Perm:      uint32(perm),
			PreHash:   preHash,
			PostHash:  newPostHash,
			EntryHash: newEntryHash,
			UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		}
		if err := saveGlobalLedger(stateBase, ledger); err != nil {
			return failWithRollback(err)
		}
		// Verify no concurrent external edit occurred since our snapshot before committing.
		if err := verifyGlobalSnapshotUnchanged(targetPath, existed, txPreHash); err != nil {
			return failWithRollback(err)
		}
		if err := globalWriteFileFn(targetPath, out, perm); err != nil {
			return failWithRollback(err)
		}
		touched[len(touched)-1].fileWritten = true
		installed = append(installed, ch)
		modifiedPaths = append(modifiedPaths, targetPath)
	}
	return installed, modifiedPaths, warnings, commitWrites, rollbackWrites, nil
}

// DeinitGlobalHooks previews (apply=false) or removes (apply=true) KeepNeuro-owned user-level global hooks only.
// Preview mode is strictly read-only and never creates state directories or lock files.
func DeinitGlobalHooks(apply bool) (GlobalDeinitReport, error) {
	return DeinitGlobalHooksFiltered(nil, apply)
}

// DeinitGlobalHooksFiltered previews or removes KeepNeuro-owned user-level global hooks,
// optionally restricted to the specified canonical harness names (empty = all owned hooks).
func DeinitGlobalHooksFiltered(filterHarnesses []string, apply bool) (GlobalDeinitReport, error) {
	var allowFilter map[string]bool
	if len(filterHarnesses) > 0 {
		allowFilter = make(map[string]bool, len(filterHarnesses))
		for _, h := range filterHarnesses {
			if ch := canonicalHarnessName(h); ch != "" {
				allowFilter[ch] = true
			}
		}
	}
	stateBase, err := initGlobalStateBaseFn()
	if err != nil {
		return GlobalDeinitReport{}, err
	}
	rep := GlobalDeinitReport{StateBase: stateBase, Applied: apply}
	var unlockGlobal func()
	if apply {
		if _, serr := os.Stat(stateBase); errors.Is(serr, os.ErrNotExist) {
			return rep, nil
		}
		unlock, lerr := workspace.AcquireLock(filepath.Join(stateBase, globalLifecycleLock), 5*time.Second)
		if lerr != nil {
			return rep, fmt.Errorf("acquire global lifecycle lock: %w", lerr)
		}
		unlockGlobal = unlock
		defer func() {
			if unlockGlobal != nil {
				unlockGlobal()
			}
		}()
		if rerr := recoverInterruptedGlobalHooksTx(stateBase); rerr != nil {
			return rep, fmt.Errorf("recover prior global hooks transaction: %w", rerr)
		}
	}
	ledger, err := loadGlobalLedger(stateBase)
	if err != nil {
		return rep, err
	}
	if len(ledger.Entries) == 0 {
		return rep, nil
	}

	keys := make([]string, 0, len(ledger.Entries))
	for k := range ledger.Entries {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	remaining := map[string]GlobalOwnershipEntry{}
	for _, ch := range keys {
		entry := ledger.Entries[ch]
		if allowFilter != nil && !allowFilter[ch] {
			remaining[ch] = entry
			continue
		}
		baseDir, expectedPath, err := globalHookTargetPath(ch)
		if err != nil {
			return rep, err
		}
		targetPath := entry.Path
		if strings.TrimSpace(targetPath) == "" {
			targetPath = expectedPath
		}
		// CODEX_HOME can differ from the one used at install time.
		if ch == "codex" && filepath.Base(targetPath) == filepath.Base(expectedPath) {
			baseDir = filepath.Dir(targetPath)
		}
		if err := checkPathChainNoSymlink(baseDir, targetPath); err != nil {
			return rep, fmt.Errorf("global deinit %s: %w", ch, err)
		}
		raw, rerr := os.ReadFile(targetPath)
		if errors.Is(rerr, os.ErrNotExist) {
			continue
		}
		if rerr != nil {
			return rep, rerr
		}
		origHash := sha256Bytes(raw)
		perm := os.FileMode(0o600)
		if fi, serr := os.Stat(targetPath); serr == nil && fi.Mode().Perm() != 0 {
			perm = fi.Mode().Perm()
		} else if entry.Perm != 0 {
			perm = os.FileMode(entry.Perm) & 0o777
		}
		// Exact restore if file is byte-identical to post-hash and pre-backup is valid.
		if entry.PreHash != "" && entry.PostHash != "" && origHash == entry.PostHash {
			bakPath := filepath.Join(stateBase, globalBackupsDir, entry.PreHash+".bak")
			if bak, berr := os.ReadFile(bakPath); berr == nil && sha256Bytes(bak) == entry.PreHash {
				rep.Planned = append(rep.Planned, "restore "+targetPath)
				if apply {
					if err := verifyGlobalSnapshotUnchanged(targetPath, true, origHash); err != nil {
						return rep, err
					}
					if err := workspace.WriteFileAtomic(targetPath, bak, perm); err != nil {
						return rep, err
					}
					rep.Restored = append(rep.Restored, targetPath)
				}
				continue
			}
		}

		obj, err := parseJSONObjectBytes(raw)
		if err != nil {
			return rep, fmt.Errorf("parse %s: %w", targetPath, err)
		}
		// If user manually edited KeepNeuro's own entry, preserve file, ledger entry, and warn.
		curSnap := extractGlobalKeepNeuroSnapshot(obj, ch)
		if curSnap != "" && entry.EntryHash != "" && curSnap != entry.EntryHash {
			msg := fmt.Sprintf("conflict: preserved user-edited KeepNeuro global hooks in %s", targetPath)
			rep.Warnings = append(rep.Warnings, msg)
			rep.Planned = append(rep.Planned, msg)
			remaining[ch] = entry
			continue
		}

		changed := stripGlobalKeepNeuro(obj, ch)
		if !changed {
			continue
		}
		if len(obj) == 0 && !entry.Existed {
			rep.Planned = append(rep.Planned, "remove "+targetPath)
			if apply {
				if err := verifyGlobalSnapshotUnchanged(targetPath, true, origHash); err != nil {
					return rep, err
				}
				if err := os.Remove(targetPath); err != nil && !errors.Is(err, os.ErrNotExist) {
					return rep, err
				}
				rep.Removed = append(rep.Removed, targetPath)
			}
			continue
		}
		rep.Planned = append(rep.Planned, "clean "+targetPath)
		if apply {
			b, err := json.MarshalIndent(obj, "", "  ")
			if err != nil {
				return rep, err
			}
			if err := verifyGlobalSnapshotUnchanged(targetPath, true, origHash); err != nil {
				return rep, err
			}
			if err := workspace.WriteFileAtomic(targetPath, append(b, '\n'), perm); err != nil {
				return rep, err
			}
			rep.Restored = append(rep.Restored, targetPath)
		}
	}

	if apply {
		var removedHarnesses []string
		for _, ch := range keys {
			if _, stillPresent := remaining[ch]; !stillPresent {
				removedHarnesses = append(removedHarnesses, ch)
			}
		}
		trackedStateDirs := append([]string(nil), ledger.ProjectStateDirs...)
		ledger.Entries = remaining
		if len(remaining) == 0 {
			ledger.ProjectStateDirs = nil
		}
		if err := saveGlobalLedger(stateBase, ledger); err != nil {
			return rep, err
		}
		if len(remaining) == 0 {
			_ = removeAllRetry(filepath.Join(stateBase, globalBackupsDir))
		}
		// Release global-lifecycle.lock BEFORE acquiring per-project lifecycle locks
		// so canonical lock ordering (project lifecycle -> global lifecycle) is never inverted.
		if unlockGlobal != nil {
			unlockGlobal()
			unlockGlobal = nil
		}
		if len(removedHarnesses) > 0 {
			if w := reconcileProjectHookSourcesAfterGlobalDeinit(stateBase, trackedStateDirs, removedHarnesses); len(w) > 0 {
				rep.Warnings = append(rep.Warnings, w...)
			}
		}
	}
	return rep, nil
}

func isGlobalHookStillActive(harness string) bool {
	stateBase, err := initGlobalStateBaseFn()
	if err != nil {
		// Fail closed if state base cannot be resolved so plugin and global hooks do not double-fire.
		return true
	}
	ledger, err := loadGlobalLedger(stateBase)
	if err != nil {
		// Fail closed on unreadable/corrupt global-ownership.json so plugin fallback does not duplicate hooks.
		return true
	}
	_, ok := ledger.Entries[canonicalHarnessName(harness)]
	return ok
}

func reconcileProjectHookSourcesAfterGlobalDeinit(stateBase string, trackedStateDirs []string, removedHarnesses []string) []string {
	var warnings []string
	seenDirs := map[string]bool{}
	var projDirs []string
	addProjDir := func(dir string) {
		clean := filepath.Clean(strings.TrimSpace(dir))
		if clean == "" || clean == "." {
			return
		}
		key := clean
		if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
			key = strings.ToLower(clean)
		}
		if !seenDirs[key] {
			seenDirs[key] = true
			projDirs = append(projDirs, clean)
		}
	}
	for _, d := range trackedStateDirs {
		addProjDir(d)
	}
	projectsDir := filepath.Join(stateBase, "projects")
	if entries, err := os.ReadDir(projectsDir); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				addProjDir(filepath.Join(projectsDir, e.Name()))
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		warnings = append(warnings, fmt.Sprintf("reconcile project hook-sources: read %s: %v", projectsDir, err))
	}
	removedSet := make(map[string]bool, len(removedHarnesses))
	for _, h := range removedHarnesses {
		removedSet[canonicalHarnessName(h)] = true
	}
	claudePlugin := isClaudePluginEnabled()
	// 1. Reconcile machine-local trusted.json hook_sources FIRST (covers all .brain/.local/ project-mode repos,
	// even when zero legacy external projects/<id>/ directories exist).
	if _, regExists, rerr := workspace.LoadTrustedRegistry(stateBase); rerr != nil {
		warnings = append(warnings, fmt.Sprintf("reconcile trusted.json hook_sources: load failed: %v", rerr))
	} else if regExists {
		if uerr := workspace.UpdateTrustedRegistry(stateBase, func(reg *workspace.TrustedRegistry) error {
			for pid, e := range reg.Projects {
				if len(e.HookSources) == 0 {
					continue
				}
				changed := false
				for ch, src := range e.HookSources {
					if src == "global" && removedSet[ch] && !isGlobalHookStillActive(ch) {
						if ch == "claude" && claudePlugin {
							e.HookSources[ch] = "plugin"
						} else {
							delete(e.HookSources, ch)
						}
						changed = true
					}
				}
				if changed {
					reg.Projects[pid] = e
				}
			}
			return nil
		}); uerr != nil {
			warnings = append(warnings, fmt.Sprintf("reconcile trusted.json hook_sources: update failed: %v", uerr))
		}
	}
	if len(projDirs) == 0 {
		return warnings
	}
	// 2. Reconcile external projects/<id>/hook-sources.json files.
	for _, projStateDir := range projDirs {
		if _, _, inRepo := workspace.InferProjectLocalRoot(projStateDir); inRepo {
			continue
		}
		if _, serr := os.Stat(filepath.Join(projStateDir, hookSourcesFile)); errors.Is(serr, os.ErrNotExist) {
			continue
		}
		projID := filepath.Base(projStateDir)
		lockDir := filepath.Join(stateBase, "locks")
		if base, berr := workspace.StateBaseForStateDir(projStateDir); berr == nil && base != "" {
			lockDir = filepath.Join(base, "locks")
		}
		_ = os.MkdirAll(lockDir, 0o700)
		lockPath := filepath.Join(lockDir, "lifecycle-"+projID+".lock")
		unlockProj, lerr := workspace.AcquireLock(lockPath, 2*time.Second)
		if lerr != nil {
			warnings = append(warnings, fmt.Sprintf("reconcile hook-sources for project %s: lock failed: %v", projID, lerr))
			continue
		}
		hs, ok := LoadHookSources(projStateDir)
		if ok && len(hs.Sources) > 0 {
			changed := false
			for ch, src := range hs.Sources {
				if src == "global" && removedSet[ch] && !isGlobalHookStillActive(ch) {
					if ch == "claude" && claudePlugin {
						hs.Sources[ch] = "plugin"
					} else {
						delete(hs.Sources, ch)
					}
					changed = true
				}
			}
			if changed {
				if werr := WriteHookSources(projStateDir, hs.Sources); werr != nil {
					warnings = append(warnings, fmt.Sprintf("reconcile hook-sources for project %s: %v", projID, werr))
				}
			}
		}
		unlockProj()
	}
	return warnings
}

func parseJSONObjectBytes(raw []byte) (map[string]any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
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

func verifyGlobalSnapshotUnchanged(targetPath string, existed bool, preHash string) error {
	cur, err := os.ReadFile(targetPath)
	if errors.Is(err, os.ErrNotExist) {
		if existed {
			return fmt.Errorf("concurrent removal detected in %s; refusing to overwrite", targetPath)
		}
		return nil
	}
	if err != nil {
		return err
	}
	if !existed {
		return fmt.Errorf("concurrent creation detected in %s; refusing to overwrite", targetPath)
	}
	if preHash != "" && sha256Bytes(cur) != preHash {
		return fmt.Errorf("concurrent modification detected in %s; refusing to overwrite", targetPath)
	}
	return nil
}

func stripGlobalKeepNeuro(obj map[string]any, harness string) bool {
	ch := canonicalHarnessName(harness)
	if ch == "antigravity" {
		if _, ok := obj[keepNeuroTag]; ok {
			delete(obj, keepNeuroTag)
			return true
		}
		return false
	}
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
			if isKeepNeuroCommandItem(it, ch) {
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

// hashBytesSHA256 helper alias to guarantee zero unused imports if needed.
var _ = sha256.New
var _ = hex.EncodeToString
