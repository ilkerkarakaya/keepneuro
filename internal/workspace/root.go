package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ilkerkarakaya/keepneuro/internal/security"
)

const (
	trustSchemaVersion  = 2
	maxParentWalkDepth  = 32
	worktreeRevokedFile = "revoked.json"
)

// rootUserHomeDirFn is injectable for hermetic tests (never mutates real $HOME).
var (
	rootUserHomeDirMu sync.RWMutex
	rootUserHomeDirFn = os.UserHomeDir
)

func getRootUserHomeDirFn() func() (string, error) {
	rootUserHomeDirMu.RLock()
	fn := rootUserHomeDirFn
	rootUserHomeDirMu.RUnlock()
	return fn
}

// SetUserHomeDirFuncForTest overrides os.UserHomeDir for workspace root discovery tests.
func SetUserHomeDirFuncForTest(fn func() (string, error)) func() {
	rootUserHomeDirMu.Lock()
	prev := rootUserHomeDirFn
	if fn == nil {
		rootUserHomeDirFn = os.UserHomeDir
	} else {
		rootUserHomeDirFn = fn
	}
	rootUserHomeDirMu.Unlock()
	return func() {
		rootUserHomeDirMu.Lock()
		rootUserHomeDirFn = prev
		rootUserHomeDirMu.Unlock()
	}
}

type trustRecord struct {
	SchemaVersion int    `json:"schema_version"`
	ProjectRoot   string `json:"project_root"`
	ProjectID     string `json:"project_id"`
	TrustedAt     string `json:"trusted_at"`
	InitTxToken   string `json:"init_tx_token,omitempty"`
	Revoked       bool   `json:"revoked,omitempty"`
}

// ResolveRoot resolves dir to an absolute, symlink-evaluated, Windows 8.3-expanded
// canonical directory path.
func ResolveRoot(dir string) (string, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" || strings.ContainsRune(trimmed, 0) {
		return "", errors.New("workspace root must be a non-empty valid path")
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", fmt.Errorf("resolve absolute root: %w", err)
	}
	resolved, err := security.EvalLinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolve symlinks for root: %w", err)
	}
	expanded, err := expandLongPath(resolved)
	if err != nil {
		return "", fmt.Errorf("expand long path for root: %w", err)
	}
	clean := filepath.Clean(expanded)
	fi, err := os.Stat(clean)
	if err != nil {
		return "", fmt.Errorf("stat workspace root: %w", err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("workspace root %q is not a directory", clean)
	}
	return clean, nil
}

// ProjectID returns a deterministic 16-character lowercase hex identifier for canonicalRoot.
// On macOS case-sensitive APFS volumes, path casing is preserved under a domain-separated prefix
// ("cs:") so mixed-case and all-lowercase sibling projects can NEVER collide with each other or
// with a pre-existing v2.4.2 legacy ID, while seamlessly reusing any pre-existing v2.4.2 legacy
// trust directory whose trust.json records the exact same case-sensitive ProjectRoot.
func ProjectID(canonicalRoot string) string {
	goos := runtime.GOOS
	if goos == "darwin" && !IsPathCaseInsensitive(canonicalRoot) {
		exactID := projectIDCaseSensitiveDarwin(canonicalRoot)
		legacyID := projectIDForOS(canonicalRoot, "darwin")
		if hasExactLegacyTrust(canonicalRoot, exactID, legacyID) {
			return legacyID
		}
		return exactID
	}
	return projectIDForOS(canonicalRoot, goos)
}

func projectIDCaseSensitiveDarwin(canonicalRoot string) string {
	clean := filepath.Clean(strings.TrimSpace(canonicalRoot))
	sum := sha256.Sum256([]byte("cs:" + clean))
	return hex.EncodeToString(sum[:8])
}

func hasExactLegacyTrust(canonicalRoot, exactID, legacyID string) bool {
	base, err := StateBasePath(strings.TrimSpace(os.Getenv("KEEPNEURO_STATE_DIR")))
	if err != nil || strings.TrimSpace(base) == "" {
		return false
	}
	// Preserve a stable ID across v2.5.0 -> v2.6.0 migration on case-sensitive APFS:
	// if trusted.json already registered exactID or legacyID for canonicalRoot, honor it directly.
	if reg, exists, rerr := LoadTrustedRegistry(base); rerr == nil && exists {
		if e, ok := reg.Projects[exactID]; ok && filepath.Clean(e.ProjectRoot) == filepath.Clean(canonicalRoot) {
			return false
		}
		if e, ok := reg.Projects[legacyID]; ok && filepath.Clean(e.ProjectRoot) == filepath.Clean(canonicalRoot) {
			return true
		}
	}
	if _, serr := os.Lstat(filepath.Join(base, "projects", exactID, "trust.json")); serr == nil {
		return false
	}
	// Check both legacy trust.json and legacy revoked.json so an upgraded case-sensitive APFS
	// worktree whose v2.4.2 state directory contains only revoked.json keeps its revocation!
	for _, fname := range []string{"trust.json", worktreeRevokedFile} {
		legacyFile := filepath.Join(base, "projects", legacyID, fname)
		lfi, err := os.Lstat(legacyFile)
		if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
			continue
		}
		data, err := os.ReadFile(legacyFile)
		if err != nil {
			continue
		}
		var rec trustRecord
		if err := json.Unmarshal(data, &rec); err != nil {
			continue
		}
		if rec.SchemaVersion == trustSchemaVersion &&
			rec.ProjectID == legacyID &&
			filepath.Clean(rec.ProjectRoot) == filepath.Clean(canonicalRoot) {
			return true
		}
	}
	return false
}

// SameCanonicalRoot reports whether a and b refer to the same canonical path.
// On macOS, verifies true filesystem identity via os.SameFile when both paths exist on disk
// (preventing case-sensitive APFS collisions while keeping zero-syscall speed on Linux/Windows).
func SameCanonicalRoot(a, b string) bool {
	goos := runtime.GOOS
	if goos == "darwin" {
		if strings.TrimSpace(a) != "" && strings.TrimSpace(b) != "" {
			fiA, errA := os.Stat(a)
			fiB, errB := os.Stat(b)
			if errA == nil && errB == nil {
				return os.SameFile(fiA, fiB)
			}
		}
		if !IsPathCaseInsensitive(a) {
			return normalizeCanonicalForOS(a, "linux") == normalizeCanonicalForOS(b, "linux")
		}
	}
	return normalizeCanonicalForOS(a, goos) == normalizeCanonicalForOS(b, goos)
}

func projectIDForOS(canonicalRoot, goos string) string {
	sum := sha256.Sum256([]byte(normalizeCanonicalForOS(canonicalRoot, goos)))
	return hex.EncodeToString(sum[:8])
}

func normalizeCanonicalForOS(p, goos string) string {
	norm := strings.TrimSpace(p)
	if goos == "windows" {
		norm = strings.ReplaceAll(norm, `\`, "/")
	}
	if norm != "" {
		if goos == "windows" && strings.HasPrefix(norm, "//") {
			norm = "/" + path.Clean(norm[1:])
		} else {
			norm = path.Clean(norm)
		}
	}
	if goos == "windows" || goos == "darwin" {
		norm = foldCaseForOS(norm, goos)
	}
	return norm
}

var darwinLatinDecomp = map[rune]string{
	'À': "a\u0300", 'à': "a\u0300", 'Á': "a\u0301", 'á': "a\u0301",
	'Â': "a\u0302", 'â': "a\u0302", 'Ã': "a\u0303", 'ã': "a\u0303",
	'Ä': "a\u0308", 'ä': "a\u0308", 'Å': "a\u030a", 'å': "a\u030a",
	'Ç': "c\u0327", 'ç': "c\u0327",
	'È': "e\u0300", 'è': "e\u0300", 'É': "e\u0301", 'é': "e\u0301",
	'Ê': "e\u0302", 'ê': "e\u0302", 'Ë': "e\u0308", 'ë': "e\u0308",
	'Ğ': "g\u0306", 'ğ': "g\u0306",
	'Ì': "i\u0300", 'ì': "i\u0300", 'Í': "i\u0301", 'í': "i\u0301",
	'Î': "i\u0302", 'î': "i\u0302", 'Ï': "i\u0308", 'ï': "i\u0308",
	'Ñ': "n\u0303", 'ñ': "n\u0303",
	'Ò': "o\u0300", 'ò': "o\u0300", 'Ó': "o\u0301", 'ó': "o\u0301",
	'Ô': "o\u0302", 'ô': "o\u0302", 'Õ': "o\u0303", 'õ': "o\u0303",
	'Ö': "o\u0308", 'ö': "o\u0308",
	'Ş': "s\u0327", 'ş': "s\u0327",
	'Ù': "u\u0300", 'ù': "u\u0300", 'Ú': "u\u0301", 'ú': "u\u0301",
	'Û': "u\u0302", 'û': "u\u0302", 'Ü': "u\u0308", 'ü': "u\u0308",
	'Ý': "y\u0301", 'ý': "y\u0301", 'Ÿ': "y\u0308", 'ÿ': "y\u0308",
}

// foldCaseForOS applies full Unicode lowercase folding preserving U+0130 ('İ' -> "i\u0307")
// distinct from ASCII 'I'/'i', and canonical NFD folding for Latin/Turkish diacritics on darwin.
func foldCaseForOS(s, goos string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\u0130' {
			b.WriteString("i\u0307")
			continue
		}
		if goos == "darwin" {
			if dec, ok := darwinLatinDecomp[r]; ok {
				b.WriteString(dec)
				continue
			}
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// StateBasePath resolves the user-private KeepNeuro state base directory WITHOUT creating it.
func StateBasePath(override string) (string, error) {
	base := strings.TrimSpace(override)
	var err error
	if base == "" {
		base, err = defaultStateBaseDir(runtime.GOOS, os.Getenv, getRootUserHomeDirFn(), os.UserCacheDir)
		if err != nil {
			return "", err
		}
	}
	baseAbs, err := filepath.Abs(base)
	if err != nil {
		return "", fmt.Errorf("resolve state base dir: %w", err)
	}
	baseResolved, err := evalExistingAncestors(baseAbs)
	if err != nil {
		return "", fmt.Errorf("resolve state base links: %w", err)
	}
	return baseResolved, nil
}

// StateDirPath resolves the user-private out-of-repo state directory for canonicalRoot
// WITHOUT creating it on disk, failing closed if it falls anywhere inside canonicalRoot.
// Use this prior to IsTrusted checks so untrusted directories leave zero empty state folders.
func StateDirPath(canonicalRoot, override string) (string, error) {
	if strings.TrimSpace(canonicalRoot) == "" {
		return "", errors.New("canonical root must not be empty")
	}
	absRoot, err := filepath.Abs(canonicalRoot)
	if err != nil {
		return "", fmt.Errorf("resolve canonical root: %w", err)
	}
	canonRoot, err := evalExistingAncestors(absRoot)
	if err != nil {
		return "", fmt.Errorf("resolve canonical root links: %w", err)
	}

	baseResolved, err := StateBasePath(override)
	if err != nil {
		return "", err
	}
	targetAbs := filepath.Join(baseResolved, "projects", ProjectID(canonRoot))
	targetResolved, err := evalExistingAncestors(targetAbs)
	if err != nil {
		return "", fmt.Errorf("resolve state target links: %w", err)
	}
	if isWithinPath(canonRoot, baseResolved) || isWithinPath(canonRoot, targetResolved) {
		return "", fmt.Errorf("state directory %q must not resolve inside project root %q", targetResolved, canonRoot)
	}
	return targetResolved, nil
}

// StateDir resolves and creates the user-private out-of-repo state directory for canonicalRoot.
// It fails closed if the resolved state path falls anywhere inside canonicalRoot.
func StateDir(canonicalRoot, override string) (string, error) {
	targetResolved, err := StateDirPath(canonicalRoot, override)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(targetResolved, 0o700); err != nil {
		return "", fmt.Errorf("create state dir: %w", err)
	}
	return targetResolved, nil
}

func defaultStateBaseDir(goos string, getenv func(string) string, userHomeDir, userCacheDir func() (string, error)) (string, error) {
	switch goos {
	case "windows":
		if local := strings.TrimSpace(getenv("LOCALAPPDATA")); local != "" {
			return filepath.Join(local, "keepneuro"), nil
		}
		cache, err := userCacheDir()
		if err != nil {
			return "", fmt.Errorf("resolve windows local data dir: %w", err)
		}
		return filepath.Join(cache, "keepneuro"), nil
	case "darwin":
		home, err := userHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve macOS home dir: %w", err)
		}
		return filepath.Join(home, "Library", "Application Support", "keepneuro"), nil
	default:
		if xdg := strings.TrimSpace(getenv("XDG_DATA_HOME")); xdg != "" {
			return filepath.Join(xdg, "keepneuro"), nil
		}
		home, err := userHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve user home dir: %w", err)
		}
		return filepath.Join(home, ".local", "share", "keepneuro"), nil
	}
}

// WriteTrust atomically persists the project trust record at <stateDir>/trust.json (0600),
// atomically transitioning any revoked worktree state in a single rename.
func WriteTrust(stateDir, canonicalRoot string) error {
	return WriteTrustWithToken(stateDir, canonicalRoot, "")
}

// WriteTrustWithToken atomically persists trust for canonicalRoot with an optional commit token.
// For in-repo project-local stateDirs (<root>/.brain/.local), trust is stored EXCLUSIVELY in
// machine-local <stateBase>/trusted.json (NEVER inside the repository). For external stateDirs,
// trust is written to <stateDir>/trust.json and mirrored in <stateBase>/trusted.json when under projects/<id>.
func WriteTrustWithToken(stateDir, canonicalRoot, txToken string) error {
	if strings.TrimSpace(stateDir) == "" || strings.TrimSpace(canonicalRoot) == "" {
		return errors.New("stateDir and canonicalRoot must not be empty")
	}
	canonRoot := filepath.Clean(canonicalRoot)
	if resolved, err := ResolveRoot(canonRoot); err == nil {
		canonRoot = resolved
	}
	if IsProjectLocalStateDir(stateDir, canonRoot) {
		stateBase, err := StateBaseForStateDir(stateDir)
		if err != nil {
			return err
		}
		_, brainDir, ok := InferProjectLocalRoot(stateDir)
		if !ok {
			return fmt.Errorf("%w: invalid in-repo stateDir %q", ErrUntrustedState, stateDir)
		}
		_, err = WriteTrustedProject(WriteTrustedProjectParams{
			StateBase:      stateBase,
			ProjectRoot:    canonRoot,
			StateMode:      StateModeProject,
			BrainDir:       brainDir,
			StateDir:       stateDir,
			InitTxToken:    txToken,
			PreserveHMAC:   true,
			PreserveMinRev: true,
		})
		return err
	}
	rec := trustRecord{
		SchemaVersion: trustSchemaVersion,
		ProjectRoot:   filepath.Clean(canonRoot),
		ProjectID:     ProjectID(canonRoot),
		TrustedAt:     time.Now().UTC().Format(time.RFC3339),
		InitTxToken:   strings.TrimSpace(txToken),
		Revoked:       false,
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal trust record: %w", err)
	}
	if err := WriteFileAtomic(filepath.Join(stateDir, "trust.json"), append(data, '\n'), 0o600); err != nil {
		return err
	}
	// Best-effort cleanup of any legacy pre-v2.4.3 revoked.json after trust.json is atomically committed.
	_ = os.Remove(filepath.Join(stateDir, worktreeRevokedFile))
	// Mirror external projects/<id> trust into <stateBase>/trusted.json for unified discovery & revocation.
	cleanState := filepath.Clean(stateDir)
	if strings.EqualFold(filepath.Base(filepath.Dir(cleanState)), "projects") {
		if base := filepath.Dir(filepath.Dir(cleanState)); base != "" && base != filepath.Dir(cleanState) {
			_, _ = WriteTrustedProject(WriteTrustedProjectParams{
				StateBase:      base,
				ProjectRoot:    canonRoot,
				StateMode:      StateModeExternal,
				StateDir:       cleanState,
				InitTxToken:    txToken,
				PreserveHMAC:   true,
				PreserveMinRev: true,
			})
		}
	}
	return nil
}

func readValidLegacyTrustRecord(stateDir, canonicalRoot string) (trustRecord, bool) {
	if strings.TrimSpace(stateDir) == "" || strings.TrimSpace(canonicalRoot) == "" {
		return trustRecord{}, false
	}
	trustPath := filepath.Join(stateDir, "trust.json")
	lfi, err := os.Lstat(trustPath)
	if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return trustRecord{}, false
	}
	data, err := os.ReadFile(trustPath)
	if err != nil {
		return trustRecord{}, false
	}
	var rec trustRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return trustRecord{}, false
	}
	if rec.SchemaVersion != trustSchemaVersion ||
		strings.TrimSpace(rec.ProjectRoot) == "" ||
		!SameCanonicalRoot(rec.ProjectRoot, canonicalRoot) ||
		rec.ProjectID != ProjectID(canonicalRoot) {
		return trustRecord{}, false
	}
	return rec, true
}

func readValidTrustRecord(stateDir, canonicalRoot string) (trustRecord, bool) {
	return readValidLegacyTrustRecord(stateDir, canonicalRoot)
}

// TrustMatchesToken reports whether trust for canonicalRoot is valid and non-revoked
// AND carries the exact non-empty commit token written by a specific Init transaction.
func TrustMatchesToken(stateDir, canonicalRoot, txToken string) bool {
	tok := strings.TrimSpace(txToken)
	if tok == "" {
		return false
	}
	canonRoot := filepath.Clean(strings.TrimSpace(canonicalRoot))
	if resolved, err := ResolveRoot(canonRoot); err == nil {
		canonRoot = resolved
	}
	if IsProjectLocalStateDir(stateDir, canonRoot) {
		stateBase, err := StateBaseForStateDir(stateDir)
		if err != nil {
			return false
		}
		reg, exists, err := LoadTrustedRegistry(stateBase)
		if err != nil || !exists {
			return false
		}
		e, _, ok := reg.lookupEntry(canonRoot)
		return ok && isRegistryEntryTrusted(reg, stateBase, e, canonRoot) && e.InitTxToken == tok
	}
	if rec, ok := readValidLegacyTrustRecord(stateDir, canonRoot); ok {
		return !rec.Revoked && rec.InitTxToken == tok
	}
	if stateBase, err := StateBaseForStateDir(stateDir); err == nil {
		if reg, exists, rerr := LoadTrustedRegistry(stateBase); rerr == nil && exists {
			if e, _, ok := reg.lookupEntry(canonRoot); ok && isRegistryEntryTrusted(reg, stateBase, e, canonRoot) {
				return e.InitTxToken == tok
			}
		}
	}
	return false
}

// WriteWorktreeRevoked atomically records an explicit opt-out for a deinitialized linked Git worktree
// in machine-local trusted.json (and external <stateDir>/trust.json when external) so inherited
// main-repo trust never re-enables hooks.
func WriteWorktreeRevoked(stateDir, canonicalRoot string) error {
	if strings.TrimSpace(stateDir) == "" || strings.TrimSpace(canonicalRoot) == "" {
		return errors.New("stateDir and canonicalRoot must not be empty")
	}
	canonRoot := filepath.Clean(canonicalRoot)
	if resolved, err := ResolveRoot(canonRoot); err == nil {
		canonRoot = resolved
	}
	pid := ProjectID(canonRoot)
	dirID, _ := FileIdentity(canonRoot)
	inRepo := IsProjectLocalStateDir(stateDir, canonRoot)
	cleanState := filepath.Clean(stateDir)
	isProjectsChild := strings.EqualFold(filepath.Base(filepath.Dir(cleanState)), "projects")

	if inRepo || isProjectsChild {
		stateBase, err := StateBaseForStateDir(cleanState)
		if err != nil {
			return err
		}
		if err := UpdateTrustedRegistry(stateBase, func(reg *TrustedRegistry) error {
			mode := string(StateModeExternal)
			if inRepo {
				mode = string(StateModeProject)
			}
			reg.Projects[pid] = TrustedProject{
				SchemaVersion: trustedRegistrySchemaVersion,
				ProjectRoot:   canonRoot,
				ProjectID:     pid,
				DirID:         dirID,
				StateMode:     mode,
				TrustedAt:     time.Now().UTC().Format(time.RFC3339),
				Revoked:       true,
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if inRepo {
		return nil
	}
	rec := trustRecord{
		SchemaVersion: trustSchemaVersion,
		ProjectRoot:   canonRoot,
		ProjectID:     pid,
		TrustedAt:     time.Now().UTC().Format(time.RFC3339),
		Revoked:       true,
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal worktree revoke record: %w", err)
	}
	if err := WriteFileAtomic(filepath.Join(stateDir, "trust.json"), append(data, '\n'), 0o600); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(stateDir, worktreeRevokedFile))
	return nil
}

// ClearWorktreeRevoked removes any legacy worktree revocation marker file from stateDir.
func ClearWorktreeRevoked(stateDir string) error {
	if strings.TrimSpace(stateDir) == "" {
		return nil
	}
	if err := os.Remove(filepath.Join(stateDir, worktreeRevokedFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// IsWorktreeRevoked reports whether canonicalRoot has an explicit worktree revocation state.
// Checks machine-local trusted.json first (failing closed on corrupt/symlinked registry),
// then external trust.json / legacy revoked.json when stateDir is out-of-repo.
func IsWorktreeRevoked(stateDir, canonicalRoot string) bool {
	if strings.TrimSpace(stateDir) == "" || strings.TrimSpace(canonicalRoot) == "" {
		return false
	}
	canonRoot := filepath.Clean(canonicalRoot)
	if resolved, err := ResolveRoot(canonRoot); err == nil {
		canonRoot = resolved
	}
	inRepo := IsProjectLocalStateDir(stateDir, canonRoot)
	cleanState := filepath.Clean(stateDir)
	isProjectsChild := strings.EqualFold(filepath.Base(filepath.Dir(cleanState)), "projects")

	if inRepo || isProjectsChild {
		if stateBase, err := StateBaseForStateDir(cleanState); err == nil {
			reg, exists, rerr := LoadTrustedRegistry(stateBase)
			if rerr != nil {
				// Fail closed on corrupt or symlinked trusted.json.
				return true
			}
			if exists {
				if e, _, ok := reg.lookupEntry(canonRoot); ok {
					if e.Revoked {
						return true
					}
					if inRepo {
						return false
					}
				}
			}
		}
		if inRepo {
			// Before 2.6 the marker was written to the external state directory.
			// Honor it until an explicit `kn init` registers this worktree.
			stateBase, err := StateBaseForStateDir(cleanState)
			if err != nil {
				return true
			}
			id := ProjectID(canonRoot)
			return checkLegacyRevokedFile(filepath.Join(stateBase, "projects", id, worktreeRevokedFile), canonRoot, id)
		}
	}

	trustPath := filepath.Join(stateDir, "trust.json")
	if _, lerr := os.Lstat(trustPath); lerr == nil {
		rec, ok := readValidLegacyTrustRecord(stateDir, canonRoot)
		if !ok {
			// Fail closed: corrupt, mismatched, or symlinked trust.json must block inheritance.
			return true
		}
		return rec.Revoked
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return true
	}

	revPath := filepath.Join(stateDir, worktreeRevokedFile)
	if checkLegacyRevokedFile(revPath, canonRoot, ProjectID(canonRoot)) {
		return true
	}
	// On macOS case-sensitive APFS upgrades from v2.4.2, if the domain-separated stateDir has
	// no trust.json/revoked.json yet, also inspect the v2.4.2 legacy directory for a revoked.json
	// (failing closed on corrupt/unreadable/symlinked markers) so revocation can never be lost.
	if runtime.GOOS == "darwin" && !IsPathCaseInsensitive(canonRoot) {
		projectsDir := filepath.Dir(filepath.Clean(stateDir))
		if strings.EqualFold(filepath.Base(projectsDir), "projects") {
			legacyID := projectIDForOS(canonRoot, "darwin")
			legacyRev := filepath.Join(projectsDir, legacyID, worktreeRevokedFile)
			if checkLegacyRevokedFile(legacyRev, canonRoot, legacyID) {
				return true
			}
		}
	}
	return false
}

func checkLegacyRevokedFile(revPath, canonicalRoot, expectedID string) bool {
	lfi, err := os.Lstat(revPath)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return true
	}
	data, err := os.ReadFile(revPath)
	if err != nil {
		return true
	}
	var rec trustRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return true
	}
	if rec.SchemaVersion != trustSchemaVersion ||
		strings.TrimSpace(rec.ProjectRoot) == "" ||
		rec.ProjectID != expectedID {
		return true
	}
	return SameCanonicalRoot(rec.ProjectRoot, canonicalRoot)
}

// FindTrustedAncestor walks upward from startDir (at most 32 levels) to locate the nearest
// trusted KeepNeuro project root without creating any directories or touching SQLite.
func FindTrustedAncestor(startDir, stateDirOverride string) (canonRoot, stateDir string, ok bool) {
	canonRoot, stateDir, _, ok = FindTrustedAncestorForHook(startDir, stateDirOverride)
	return canonRoot, stateDir, ok
}

// FindTrustedAncestorForHook is like FindTrustedAncestor and also returns the verified per-hook
// HookTrustContext snapshot so parent-walk hooks skip duplicate trusted.json and DirID reads.
func FindTrustedAncestorForHook(startDir, stateDirOverride string) (canonRoot, stateDir string, ht *HookTrustContext, ok bool) {
	if strings.TrimSpace(startDir) == "" {
		return "", "", nil, false
	}
	startCanon, err := ResolveRoot(startDir)
	if err != nil {
		return "", "", nil, false
	}
	return FindTrustedAncestorCanonicalForHook(startCanon, stateDirOverride)
}

// FindTrustedAncestorCanonicalForHook is like FindTrustedAncestorForHook for callers that have
// already resolved startCanon via ResolveRoot, avoiding a duplicate EvalSymlinks walk.
func FindTrustedAncestorCanonicalForHook(startCanon, stateDirOverride string) (canonRoot, stateDir string, ht *HookTrustContext, ok bool) {
	if strings.TrimSpace(startCanon) == "" {
		return "", "", nil, false
	}
	baseResolved, err := StateBasePath(stateDirOverride)
	if err != nil {
		return "", "", nil, false
	}
	reg, regExists, regErr := LoadTrustedRegistry(baseResolved)
	if regErr != nil {
		// Fail closed on corrupt/symlinked trusted.json.
		return "", "", nil, false
	}
	projectsDir := filepath.Join(baseResolved, "projects")
	checkedProjectsDir := false
	hasProjectsDirVal := false
	hasProjectsDir := func() bool {
		if !checkedProjectsDir {
			checkedProjectsDir = true
			if pfi, perr := os.Stat(projectsDir); perr == nil && pfi.IsDir() {
				hasProjectsDirVal = true
			}
		}
		return hasProjectsDirVal
	}
	if !regExists && !hasProjectsDir() {
		return "", "", nil, false
	}
	var homeCanon string
	if h, herr := getRootUserHomeDirFn()(); herr == nil && strings.TrimSpace(h) != "" {
		homeClean := filepath.Clean(h)
		if isWithinPath(homeClean, startCanon) {
			if hc, rerr := ResolveRoot(homeClean); rerr == nil {
				homeCanon = hc
			} else {
				homeCanon = homeClean
			}
		} else {
			homeCanon = homeClean
		}
	}
	forceExternal := strings.TrimSpace(stateDirOverride) != ""
	cur := startCanon
	for depth := 0; depth < maxParentWalkDepth; depth++ {
		if isFilesystemOrUNCRoot(cur) {
			return "", "", nil, false
		}
		if homeCanon != "" && SameCanonicalRoot(cur, homeCanon) {
			return "", "", nil, false
		}
		pid := ProjectID(cur)
		extSD := filepath.Join(projectsDir, pid)
		// 1. Check machine-local trusted.json first (O(1) in-memory map lookup).
		if regExists {
			if entry, _, found := reg.lookupEntry(cur); found {
				if isRegistryEntryTrusted(reg, baseResolved, entry, cur) {
					if entry.StateMode == string(StateModeProject) && !forceExternal {
						bd := entry.BrainDir
						if bd != "brain" {
							bd = ".brain"
						}
						localSD := filepath.Join(cur, bd, ".local")
						chainErr := VerifyNoSymlinkChain(cur, false, bd, ".local")
						if errors.Is(chainErr, ErrSymlinkPath) {
							return "", "", nil, false
						}
						chainOK := chainErr == nil
						return cur, localSD, &HookTrustContext{
							ProjectRoot:   cur,
							ProjectID:     pid,
							BrainDir:      bd,
							StateBase:     baseResolved,
							StateDir:      localSD,
							Mode:          StateModeProject,
							Entry:         entry,
							HasEntry:      true,
							ChainVerified: chainOK,
						}, true
					}
					if !isWithinPath(cur, baseResolved) && !isWithinPath(cur, extSD) {
						// For external mode, if an external trust.json exists on disk in corrupt state, fail closed.
						if _, lerr := os.Lstat(filepath.Join(extSD, "trust.json")); lerr == nil {
							if rec, rok := readValidLegacyTrustRecord(extSD, cur); !rok || rec.Revoked {
								return "", "", nil, false
							}
						}
						return cur, extSD, &HookTrustContext{
							ProjectRoot: cur,
							ProjectID:   pid,
							BrainDir:    ".brain",
							StateBase:   baseResolved,
							StateDir:    extSD,
							Mode:        StateModeExternal,
						}, true
					}
				}
				// Entry exists in registry but is revoked or DirID mismatched -> fail closed at this boundary.
				return "", "", nil, false
			}
			// Check linked Git worktree inheriting trust from a trusted main repository in trusted.json
			// ONLY when cur/.git is a regular file (avoids redundant stat/read on normal subdirectories).
			gitFI, gitErr := os.Lstat(filepath.Join(cur, ".git"))
			if gitErr == nil && gitFI.Mode().IsRegular() {
				if _, mainRoot, isWT, wtOK := ResolveVerifiedGitCommonDir(cur); wtOK && isWT {
					if mainEntry, _, mok := reg.lookupEntry(mainRoot); mok && !mainEntry.Revoked && mainEntry.InheritedFrom == "" && entryDirIDValid(mainEntry, mainRoot) {
						// Ensure this worktree isn't revoked via legacy external trust/revoked files either.
						if !hasProjectsDir() || !IsWorktreeRevoked(extSD, cur) {
							if mainEntry.StateMode == string(StateModeProject) && !forceExternal && DetectExternalStorageReason(cur) == "" {
								bd := mainEntry.BrainDir
								if bd != "brain" {
									bd = ".brain"
								}
								localSD := filepath.Join(cur, bd, ".local")
								return cur, localSD, &HookTrustContext{
									ProjectRoot:            cur,
									ProjectID:              pid,
									BrainDir:               bd,
									StateBase:              baseResolved,
									StateDir:               localSD,
									Mode:                   StateModeProject,
									NeedsWorktreeBootstrap: true,
								}, true
							}
							if !isWithinPath(cur, baseResolved) && !isWithinPath(cur, extSD) {
								return cur, extSD, &HookTrustContext{
									ProjectRoot: cur,
									ProjectID:   pid,
									BrainDir:    ".brain",
									StateBase:   baseResolved,
									StateDir:    extSD,
									Mode:        StateModeExternal,
								}, true
							}
						}
					}
				}
			}
			// 2. Legacy v2.5.0 fallback: direct external trust.json (or worktree inheriting legacy main repo)
			// without reloading trusted.json per subdirectory.
			if hasProjectsDir() && !isWithinPath(cur, baseResolved) && !isWithinPath(cur, extSD) {
				trustPath := filepath.Join(extSD, "trust.json")
				if _, lerr := os.Lstat(trustPath); lerr == nil {
					if rec, rok := readValidLegacyTrustRecord(extSD, cur); rok && !rec.Revoked {
						return cur, extSD, &HookTrustContext{
							ProjectRoot: cur,
							ProjectID:   pid,
							BrainDir:    ".brain",
							StateBase:   baseResolved,
							StateDir:    extSD,
							Mode:        StateModeExternal,
						}, true
					}
					return "", "", nil, false
				}
				if gitErr == nil && gitFI.Mode().IsRegular() && !IsWorktreeRevoked(extSD, cur) && isTrustedGitWorktree(extSD, cur) {
					return cur, extSD, &HookTrustContext{
						ProjectRoot: cur,
						ProjectID:   pid,
						BrainDir:    ".brain",
						StateBase:   baseResolved,
						StateDir:    extSD,
						Mode:        StateModeExternal,
					}, true
				}
			}
			// Never cross an untrusted .git boundary (dir, regular worktree file, symlink, or special file).
			if gitErr == nil {
				return "", "", nil, false
			}
		} else {
			// No trusted.json on machine: legacy v2.5.0 fallback only.
			if hasProjectsDir() && !isWithinPath(cur, baseResolved) && !isWithinPath(cur, extSD) {
				if isTrustedCanonical(extSD, cur) {
					return cur, extSD, &HookTrustContext{
						ProjectRoot: cur,
						ProjectID:   pid,
						BrainDir:    ".brain",
						StateBase:   baseResolved,
						StateDir:    extSD,
						Mode:        StateModeExternal,
					}, true
				}
			}
			if _, gerr := os.Lstat(filepath.Join(cur, ".git")); gerr == nil {
				return "", "", nil, false
			}
		}
		// Never cross an untrusted non-Git project that owns a .brain/ or brain/ directory (e.g., deinitialized repo).
		for _, bd := range []string{".brain", "brain"} {
			if bfi, berr := os.Lstat(filepath.Join(cur, bd)); berr == nil && (bfi.IsDir() || bfi.Mode()&os.ModeSymlink != 0) {
				return "", "", nil, false
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", "", nil, false
		}
		cur = parent
	}
	return "", "", nil, false
}

func isFilesystemOrUNCRoot(p string) bool {
	clean := filepath.Clean(p)
	if clean == "" || clean == "." {
		return true
	}
	if filepath.Dir(clean) == clean {
		return true
	}
	// On Windows, UNC share root \\server\share has VolumeName == clean.
	if vol := filepath.VolumeName(clean); vol != "" {
		rest := strings.TrimLeft(clean[len(vol):], `/\`)
		if rest == "" {
			return true
		}
	}
	return false
}

// IsTrusted returns true only when canonicalRoot is NOT revoked AND either trusted in
// machine-local trusted.json (verifying DirID) / external trust.json OR canonicalRoot is a
// verified Git worktree bidirectionally linked to an already-trusted main repository.
func IsTrusted(stateDir, canonicalRoot string) bool {
	if strings.TrimSpace(stateDir) == "" || strings.TrimSpace(canonicalRoot) == "" {
		return false
	}
	canonRoot := filepath.Clean(canonicalRoot)
	if resolved, err := ResolveRoot(canonRoot); err == nil {
		canonRoot = resolved
	}
	return isTrustedCanonical(stateDir, canonRoot)
}

func isTrustedCanonical(stateDir, canonRoot string) bool {
	// Single-pass fast path for in-repo project mode (reads trusted.json once instead of twice).
	if IsProjectLocalStateDir(stateDir, canonRoot) {
		stateBase, err := StateBaseForStateDir(stateDir)
		if err != nil {
			return false
		}
		reg, exists, err := LoadTrustedRegistry(stateBase)
		if err != nil {
			return false
		}
		if exists {
			if e, _, ok := reg.lookupEntry(canonRoot); ok {
				if e.Revoked {
					return false
				}
				return isRegistryEntryTrusted(reg, stateBase, e, canonRoot)
			}
		}
		return isTrustedGitWorktree(stateDir, canonRoot)
	}
	// Fast path for external mode: trust.json on disk is authoritative when present (single read).
	trustPath := filepath.Join(stateDir, "trust.json")
	if _, lerr := os.Lstat(trustPath); lerr == nil {
		rec, ok := readValidLegacyTrustRecord(stateDir, canonRoot)
		return ok && !rec.Revoked
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return false
	}
	if IsWorktreeRevoked(stateDir, canonRoot) {
		return false
	}
	if isDirectTrusted(stateDir, canonRoot) {
		return true
	}
	return isTrustedGitWorktree(stateDir, canonRoot)
}

func isDirectLegacyTrusted(stateDir, canonicalRoot string) bool {
	rec, ok := readValidLegacyTrustRecord(stateDir, canonicalRoot)
	return ok && !rec.Revoked
}

func isDirectTrusted(stateDir, canonicalRoot string) bool {
	if IsProjectLocalStateDir(stateDir, canonicalRoot) {
		stateBase, err := StateBaseForStateDir(stateDir)
		if err != nil {
			return false
		}
		reg, exists, err := LoadTrustedRegistry(stateBase)
		if err != nil || !exists {
			return false
		}
		e, _, ok := reg.lookupEntry(canonicalRoot)
		return ok && isRegistryEntryTrusted(reg, stateBase, e, canonicalRoot)
	}
	// External stateDir: if trust.json exists on disk, it is authoritative (fail closed if corrupt).
	trustPath := filepath.Join(stateDir, "trust.json")
	if _, lerr := os.Lstat(trustPath); lerr == nil {
		return isDirectLegacyTrusted(stateDir, canonicalRoot)
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return false
	}
	// If external trust.json is absent, check trusted.json ONLY for projects/<id> external entries.
	cleanState := filepath.Clean(stateDir)
	if strings.EqualFold(filepath.Base(filepath.Dir(cleanState)), "projects") {
		if base := filepath.Dir(filepath.Dir(cleanState)); base != "" && base != filepath.Dir(cleanState) {
			if reg, exists, err := LoadTrustedRegistry(base); err == nil && exists {
				if e, _, ok := reg.lookupEntry(canonicalRoot); ok && e.StateMode == string(StateModeExternal) {
					return isRegistryEntryTrusted(reg, base, e, canonicalRoot)
				}
			}
		}
	}
	return false
}

// ResolveVerifiedGitCommonDir returns the canonical Git common directory (.git),
// owning main repository root, and whether canonicalRoot is a linked worktree.
// For linked worktrees it verifies ALL three anchors to prevent spoofing:
//  1. <canonicalRoot>/.git is a regular non-symlink file with "gitdir: <wtGitDir>"
//  2. <wtGitDir>/commondir resolves to <mainRepo>/.git AND <wtGitDir> is a direct
//     non-symlink child directory inside <mainRepo>/.git/worktrees/
//  3. <wtGitDir>/gitdir points back to <canonicalRoot>/.git.
func ResolveVerifiedGitCommonDir(canonicalRoot string) (commonGitDir, mainRoot string, isWorktree, ok bool) {
	if strings.TrimSpace(canonicalRoot) == "" {
		return "", "", false, false
	}
	dotGit := filepath.Join(canonicalRoot, ".git")
	fi, err := os.Lstat(dotGit)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 {
		return "", "", false, false
	}
	if fi.IsDir() {
		canonGit, rerr := ResolveRoot(dotGit)
		if rerr != nil {
			return "", "", false, false
		}
		return canonGit, canonicalRoot, false, true
	}
	if !fi.Mode().IsRegular() || fi.Size() > 4096 {
		return "", "", false, false
	}
	raw, err := readSmallRegularNonBlock(dotGit, fi, 4096)
	if err != nil {
		return "", "", false, false
	}
	line := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(strings.ToLower(line), "gitdir:") {
		return "", "", false, false
	}
	wtGitDir := strings.TrimSpace(line[len("gitdir:"):])
	if wtGitDir == "" {
		return "", "", false, false
	}
	if !filepath.IsAbs(wtGitDir) {
		wtGitDir = filepath.Join(canonicalRoot, wtGitDir)
	}
	wtGitDir, err = ResolveRoot(wtGitDir)
	if err != nil {
		return "", "", false, false
	}
	// Resolve commondir -> main repo's .git directory.
	commonFile := filepath.Join(wtGitDir, "commondir")
	cfi, err := os.Lstat(commonFile)
	if err != nil || cfi.Mode()&os.ModeSymlink != 0 || !cfi.Mode().IsRegular() || cfi.Size() > 4096 {
		return "", "", false, false
	}
	commonRaw, err := readSmallRegularNonBlock(commonFile, cfi, 4096)
	if err != nil {
		return "", "", false, false
	}
	commonDir := strings.TrimSpace(string(commonRaw))
	if commonDir == "" {
		return "", "", false, false
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(wtGitDir, commonDir)
	}
	commonDir, err = ResolveRoot(commonDir)
	if err != nil || !strings.EqualFold(filepath.Base(commonDir), ".git") {
		return "", "", false, false
	}
	// Verify wtGitDir is genuinely registered inside <commonDir>/worktrees/<name> (non-symlink),
	// so an untrusted repository cannot fabricate its own metadata directory pointing at a trusted repo.
	worktreesRoot := filepath.Join(commonDir, "worktrees")
	if wfi, werr := os.Lstat(worktreesRoot); werr != nil || wfi.Mode()&os.ModeSymlink != 0 || !wfi.IsDir() {
		return "", "", false, false
	}
	wtName := filepath.Base(wtGitDir)
	expectedWT := filepath.Join(worktreesRoot, wtName)
	if efi, eerr := os.Lstat(expectedWT); eerr != nil || efi.Mode()&os.ModeSymlink != 0 || !efi.IsDir() {
		return "", "", false, false
	}
	resolvedExpectedWT, err := ResolveRoot(expectedWT)
	if err != nil || !SameCanonicalRoot(resolvedExpectedWT, wtGitDir) {
		return "", "", false, false
	}
	// Verify bidirectional gitdir pointer inside <commonDir>/worktrees/<name>/gitdir.
	backFile := filepath.Join(wtGitDir, "gitdir")
	bfi, err := os.Lstat(backFile)
	if err != nil || bfi.Mode()&os.ModeSymlink != 0 || !bfi.Mode().IsRegular() || bfi.Size() > 4096 {
		return "", "", false, false
	}
	backRaw, err := readSmallRegularNonBlock(backFile, bfi, 4096)
	if err != nil {
		return "", "", false, false
	}
	backPath := strings.TrimSpace(string(backRaw))
	if !filepath.IsAbs(backPath) {
		backPath = filepath.Join(wtGitDir, backPath)
	}
	if !strings.EqualFold(filepath.Base(filepath.Clean(backPath)), ".git") {
		return "", "", false, false
	}
	backParent, err := ResolveRoot(filepath.Dir(backPath))
	if err != nil || !SameCanonicalRoot(backParent, canonicalRoot) {
		return "", "", false, false
	}
	ownerRoot, err := ResolveRoot(filepath.Dir(commonDir))
	if err != nil || SameCanonicalRoot(ownerRoot, canonicalRoot) {
		return "", "", false, false
	}
	return commonDir, ownerRoot, true, true
}

func isTrustedGitWorktree(stateDir, canonicalRoot string) bool {
	if strings.TrimSpace(stateDir) == "" || strings.TrimSpace(canonicalRoot) == "" {
		return false
	}
	if IsWorktreeRevoked(stateDir, canonicalRoot) {
		return false
	}
	_, mainRoot, isWT, ok := ResolveVerifiedGitCommonDir(canonicalRoot)
	if !ok || !isWT {
		return false
	}
	// 1. Check machine-local trusted.json for direct (non-inherited, non-revoked) trust on mainRoot.
	// If trusted.json is unreadable or already records mainRoot, it is authoritative (never fall
	// back to legacy trust.json when an authoritative trusted.json entry is revoked or invalid).
	if stateBase, err := StateBaseForStateDir(stateDir); err == nil {
		reg, exists, rerr := LoadTrustedRegistry(stateBase)
		if rerr != nil {
			return false
		}
		if exists {
			if mainEntry, _, mok := reg.lookupEntry(mainRoot); mok {
				if mainEntry.Revoked || mainEntry.InheritedFrom != "" || !entryDirIDValid(mainEntry, mainRoot) {
					return false
				}
				// If main repo is external and has a corrupt local trust.json, fail closed.
				if mainEntry.StateMode == string(StateModeExternal) {
					mainExt := filepath.Join(stateBase, "projects", ProjectID(mainRoot))
					if _, lerr := os.Lstat(filepath.Join(mainExt, "trust.json")); lerr == nil {
						return isDirectLegacyTrusted(mainExt, mainRoot)
					}
				}
				return true
			}
		}
		mainExt := filepath.Join(stateBase, "projects", ProjectID(mainRoot))
		if isDirectLegacyTrusted(mainExt, mainRoot) {
			return true
		}
	}
	// 2. Fallback for arbitrary external state bases passed directly in tests (<base>/projects/<id>).
	projectsDir := filepath.Dir(filepath.Clean(stateDir))
	if !strings.EqualFold(filepath.Base(projectsDir), "projects") {
		return false
	}
	mainStateDir := filepath.Join(projectsDir, ProjectID(mainRoot))
	return isDirectLegacyTrusted(mainStateDir, mainRoot)
}

func evalExistingAncestors(p string) (string, error) {
	cur := filepath.Clean(p)
	var tail []string
	for {
		if resolved, err := security.EvalLinks(cur); err == nil {
			if expanded, expErr := expandLongPath(resolved); expErr == nil {
				resolved = expanded
			}
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		} else if _, lerr := os.Lstat(cur); lerr == nil {
			return "", fmt.Errorf("unresolved link at %q: %w", cur, err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(p), nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isWithinPath(base, target string) bool {
	b, t := filepath.Clean(base), filepath.Clean(target)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		b, t = foldCaseForOS(b, runtime.GOOS), foldCaseForOS(t, runtime.GOOS)
	}
	if filepath.VolumeName(b) != filepath.VolumeName(t) {
		return false
	}
	rel, err := filepath.Rel(b, t)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}
