package workspace

import (
	"context"
	"crypto/hmac"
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
	"strings"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
)

// ErrUntrustedState is returned fail-closed when an in-repo runtime artifact fails
// trust registry, OS file-identity, symlink, WAL/journal, or HMAC verification.
var ErrUntrustedState = errors.New("untrusted or unbound local state")

// ErrSQLiteBindingMismatch indicates a definitive SQLite file-identity mismatch, unbound DB/sidecar,
// or unexpected rollback journal (wrapping ErrUntrustedState while staying distinct from transient
// I/O errors, symlinks/directories, or trust-registry read failures).
var ErrSQLiteBindingMismatch = fmt.Errorf("%w: sqlite file binding mismatch", ErrUntrustedState)

// StateMode identifies where KeepNeuro stores per-project runtime data (SQLite, queues, locks).
type StateMode string

const (
	StateModeProject  StateMode = "project"
	StateModeExternal StateMode = "external"

	trustedRegistrySchemaVersion = 3
	trustedRegistryFile          = "trusted.json"
	trustedRegistryLock          = "trusted.lock"
	maxTrustedRegistryBytes      = 4 << 20 // 4 MiB cap
	silentPruneGrace             = 7 * 24 * time.Hour
	localGitIgnoreBody           = "*\n"
)

// ProjectState describes the resolved runtime and machine-local metadata layout for a project.
type ProjectState struct {
	ProjectRoot string
	ProjectID   string
	BrainDir    string
	Mode        StateMode
	StateDir    string // index.sqlite3, usage.sqlite3, pending-events.jsonl, auto-journal.json, working locks
	MetaDir     string // ownership.json, init-backups/, ingest-tx.json, ingest-backups/, migrate-backups/ (ALWAYS out-of-repo)
	StateBase   string // machine-local base dir holding trusted.json, locks/, global-ownership.json
	CloudReason string // non-empty when cloud-sync or network mount forced external mode
}

// ResolveStateOpts controls ProjectState resolution behavior.
type ResolveStateOpts struct {
	Create        bool // Create StateDir (and .brain/.local/.gitignore in project mode); MetaDir remains lazy in project mode
	PreferProject bool // True ONLY during `kn init` so legacy external projects can migrate to project mode cleanly
}

// TrustedProject stores the machine-local trust anchor and OS file-identity bindings for one project.
type TrustedProject struct {
	SchemaVersion     int               `json:"schema_version"`
	ProjectRoot       string            `json:"project_root"`
	ProjectID         string            `json:"project_id"`
	DirID             string            `json:"dir_id,omitempty"`
	StateMode         string            `json:"state_mode,omitempty"`
	BrainDir          string            `json:"brain_dir,omitempty"`
	DBFileID          string            `json:"db_file_id,omitempty"`
	DBWALFileID       string            `json:"db_wal_file_id,omitempty"`
	DBSHMFileID       string            `json:"db_shm_file_id,omitempty"`
	UsageFileID       string            `json:"usage_file_id,omitempty"`
	UsageWALFileID    string            `json:"usage_wal_file_id,omitempty"`
	UsageSHMFileID    string            `json:"usage_shm_file_id,omitempty"`
	HMACKey           string            `json:"hmac_key,omitempty"`
	JournalMinRev     uint64            `json:"journal_min_rev,omitempty"`
	HookSources       map[string]string `json:"hook_sources,omitempty"`
	TrustedAt         string            `json:"trusted_at"`
	WriteNonce        string            `json:"write_nonce,omitempty"`
	InitTxToken       string            `json:"init_tx_token,omitempty"`
	InheritedFrom     string            `json:"inherited_from,omitempty"`
	Revoked           bool              `json:"revoked,omitempty"`
	LastSeenMissingAt string            `json:"last_seen_missing_at,omitempty"`
}

// TrustedRegistry is the single machine-local registry persisted at <stateBase>/trusted.json (0600).
type TrustedRegistry struct {
	SchemaVersion int                       `json:"schema_version"`
	Projects      map[string]TrustedProject `json:"projects"`
}

// GenerateHMACKey returns a fresh 32-byte cryptographically random hex-encoded secret.
func GenerateHMACKey() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate hmac key: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// ComputeHMAC returns the hex-encoded HMAC-SHA256 over domain + projectID + payload.
func ComputeHMAC(hexKey, domain, projectID string, payload []byte) (string, error) {
	key, err := hex.DecodeString(strings.TrimSpace(hexKey))
	if err != nil || len(key) < 16 {
		return "", errors.New("invalid hmac key")
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(domain))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(projectID))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// VerifyHMAC verifies a hex-encoded HMAC-SHA256 in constant time.
func VerifyHMAC(hexKey, domain, projectID string, payload []byte, macHex string) bool {
	wantHex, err := ComputeHMAC(hexKey, domain, projectID, payload)
	if err != nil {
		return false
	}
	got, err1 := hex.DecodeString(strings.TrimSpace(macHex))
	want, err2 := hex.DecodeString(wantHex)
	if err1 != nil || err2 != nil || len(got) != len(want) {
		return false
	}
	return hmac.Equal(got, want)
}

// IsProjectLocalStateDir reports whether stateDir is the in-repo <canonRoot>/<brainDir>/.local
// directory (or resolves inside canonRoot).
func IsProjectLocalStateDir(stateDir, canonicalRoot string) bool {
	if strings.TrimSpace(stateDir) == "" || strings.TrimSpace(canonicalRoot) == "" {
		return false
	}
	cleanState := filepath.Clean(stateDir)
	cleanRoot := filepath.Clean(canonicalRoot)
	if isWithinPath(cleanRoot, cleanState) {
		return true
	}
	if resolvedRoot, err := ResolveRoot(cleanRoot); err == nil {
		cleanRoot = resolvedRoot
	}
	if isWithinPath(cleanRoot, cleanState) {
		return true
	}
	if infRoot, _, ok := inferProjectLocalRootRaw(cleanState); ok {
		if SameCanonicalRoot(infRoot, cleanRoot) {
			return true
		}
		if resolvedInf, err := ResolveRoot(infRoot); err == nil && SameCanonicalRoot(resolvedInf, cleanRoot) {
			return true
		}
	}
	if resolvedState, err := ResolveRoot(cleanState); err == nil && isWithinPath(cleanRoot, resolvedState) {
		return true
	}
	return false
}

// HookTrustContext holds an immutable, single-hook-invocation verified trust snapshot attached
// to a hook's context.Context so hot-path hook steps (allowHookRegistration, OpenReadOnlyContext,
// telemetry.OpenContext, QueueEventContext) avoid repeating identical ResolveRoot, StateBasePath,
// and trusted.json disk reads while STILL verifying live SQLite/WAL/SHM FileIdentity before sql.Open.
// NEVER stored globally or reused across MCP calls.
type HookTrustContext struct {
	ProjectRoot            string
	ProjectID              string
	BrainDir               string
	StateBase              string
	StateDir               string
	Mode                   StateMode
	Entry                  TrustedProject
	HasEntry               bool
	ChainVerified          bool
	NeedsWorktreeBootstrap bool
}

type hookTrustCtxKey struct{}

// WithHookTrust attaches an immutable per-hook verified trust snapshot to ctx.
func WithHookTrust(ctx context.Context, ht *HookTrustContext) context.Context {
	if ctx == nil || ht == nil {
		return ctx
	}
	return context.WithValue(ctx, hookTrustCtxKey{}, ht)
}

// HookTrustFromContext returns the per-hook verified trust snapshot attached to ctx, if any.
func HookTrustFromContext(ctx context.Context) *HookTrustContext {
	if ctx == nil {
		return nil
	}
	ht, _ := ctx.Value(hookTrustCtxKey{}).(*HookTrustContext)
	return ht
}

func (ht *HookTrustContext) matches(cleanState, canonRoot string) bool {
	if ht == nil || ht.StateDir == "" {
		return false
	}
	if !SameCanonicalRoot(ht.StateDir, cleanState) {
		return false
	}
	if canonRoot != "" && !SameCanonicalRoot(ht.ProjectRoot, canonRoot) {
		return false
	}
	return true
}

// inferProjectLocalRootRaw parses the canonical <root>/.brain/.local or <root>/brain/.local
// directory shape with zero filesystem syscalls.
func inferProjectLocalRootRaw(stateDir string) (root, brainDir string, ok bool) {
	clean := filepath.Clean(strings.TrimSpace(stateDir))
	if clean == "" || clean == "." {
		return "", "", false
	}
	if !strings.EqualFold(filepath.Base(clean), schema.BrainLocalDir) {
		return "", "", false
	}
	brainParent := filepath.Dir(clean)
	bd := filepath.Base(brainParent)
	if !schema.IsBrainDirName(bd) {
		return "", "", false
	}
	root = filepath.Dir(brainParent)
	if root == "" || root == "." || root == brainParent {
		return "", "", false
	}
	if strings.EqualFold(bd, schema.LegacyBrainDir) {
		return root, schema.LegacyBrainDir, true
	}
	return root, schema.DefaultBrainDir, true
}

// InferProjectLocalRoot checks whether stateDir has the canonical in-repo shape
// <canonRoot>/.brain/.local or <canonRoot>/brain/.local and returns (canonRoot, brainDir, true).
func InferProjectLocalRoot(stateDir string) (canonRoot, brainDir string, ok bool) {
	root, bd, ok := inferProjectLocalRootRaw(stateDir)
	if !ok {
		return "", "", false
	}
	if resolved, err := ResolveRoot(root); err == nil {
		root = resolved
	}
	return root, bd, true
}

// StateBaseForStateDir derives the owning machine-local <stateBase> directory for stateDir.
// For external state dirs (<stateBase>/projects/<id>), returns <stateBase>; otherwise resolves
// StateBasePath(KEEPNEURO_STATE_DIR).
func StateBaseForStateDir(stateDir string) (string, error) {
	clean := filepath.Clean(strings.TrimSpace(stateDir))
	if clean != "" && clean != "." {
		parent := filepath.Dir(clean)
		if strings.EqualFold(filepath.Base(parent), "projects") {
			base := filepath.Dir(parent)
			if base != "" && base != parent {
				return base, nil
			}
		}
		if strings.EqualFold(filepath.Base(parent), "meta") {
			base := filepath.Dir(parent)
			if base != "" && base != parent {
				return base, nil
			}
		}
	}
	return StateBasePath(strings.TrimSpace(os.Getenv("KEEPNEURO_STATE_DIR")))
}

// LoadTrustedRegistry reads <stateBase>/trusted.json (rejecting symlinks and oversized files).
// Returns (emptyReg, false, nil) if the file does not yet exist.
func LoadTrustedRegistry(stateBase string) (TrustedRegistry, bool, error) {
	reg := TrustedRegistry{SchemaVersion: trustedRegistrySchemaVersion, Projects: map[string]TrustedProject{}}
	if strings.TrimSpace(stateBase) == "" {
		return reg, false, errors.New("stateBase must not be empty")
	}
	p := filepath.Join(filepath.Clean(stateBase), trustedRegistryFile)
	lfi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return reg, false, nil
	}
	if err != nil {
		return reg, false, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return reg, false, fmt.Errorf("%w: trusted registry %q must be a regular non-symlink file", ErrSymlinkPath, p)
	}
	if lfi.Size() > maxTrustedRegistryBytes {
		return reg, false, fmt.Errorf("trusted registry %q exceeds %d-byte limit", p, maxTrustedRegistryBytes)
	}
	f, err := os.OpenFile(p, openRegularReadFlags, 0)
	if err != nil {
		return reg, false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(lfi, fi) {
		if err != nil {
			return reg, false, err
		}
		return reg, false, fmt.Errorf("trusted registry identity changed at %q", p)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxTrustedRegistryBytes+1))
	if err != nil {
		return reg, false, err
	}
	if int64(len(raw)) > maxTrustedRegistryBytes {
		return reg, false, fmt.Errorf("trusted registry %q exceeds %d-byte limit", p, maxTrustedRegistryBytes)
	}
	if err := json.Unmarshal(raw, &reg); err != nil {
		return TrustedRegistry{SchemaVersion: trustedRegistrySchemaVersion, Projects: map[string]TrustedProject{}}, false, fmt.Errorf("parse trusted registry: %w", err)
	}
	if reg.SchemaVersion != trustedRegistrySchemaVersion {
		return TrustedRegistry{SchemaVersion: trustedRegistrySchemaVersion, Projects: map[string]TrustedProject{}}, false, fmt.Errorf("unsupported trusted registry schema_version %d", reg.SchemaVersion)
	}
	if reg.Projects == nil {
		reg.Projects = map[string]TrustedProject{}
	}
	return reg, true, nil
}

// UpdateTrustedRegistry performs a locked read-modify-write on <stateBase>/trusted.json.
// trusted.lock is a leaf lock: callers MUST NOT acquire any other lock inside mutate.
func UpdateTrustedRegistry(stateBase string, mutate func(reg *TrustedRegistry) error) error {
	if strings.TrimSpace(stateBase) == "" {
		return errors.New("stateBase must not be empty")
	}
	cleanBase := filepath.Clean(stateBase)
	if err := os.MkdirAll(cleanBase, 0o700); err != nil {
		return fmt.Errorf("create state base dir: %w", err)
	}
	unlock, err := AcquireLock(filepath.Join(cleanBase, trustedRegistryLock), 3*time.Second)
	if err != nil {
		return fmt.Errorf("acquire trusted registry lock: %w", err)
	}
	defer unlock()

	reg, _, err := LoadTrustedRegistry(cleanBase)
	if err != nil {
		return err
	}
	reg.SchemaVersion = trustedRegistrySchemaVersion
	if reg.Projects == nil {
		reg.Projects = map[string]TrustedProject{}
	}
	if err := mutate(&reg); err != nil {
		return err
	}
	data, err := json.MarshalIndent(reg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal trusted registry: %w", err)
	}
	data = append(data, '\n')
	if len(data) > maxTrustedRegistryBytes {
		return fmt.Errorf("trusted registry exceeds %d byte cap (%d bytes); run 'kn doctor --prune --apply'", maxTrustedRegistryBytes, len(data))
	}
	return WriteFileAtomic(filepath.Join(cleanBase, trustedRegistryFile), data, 0o600)
}

func (reg TrustedRegistry) lookupEntry(canonicalRoot string) (TrustedProject, string, bool) {
	if len(reg.Projects) == 0 || strings.TrimSpace(canonicalRoot) == "" {
		return TrustedProject{}, "", false
	}
	pid := ProjectID(canonicalRoot)
	if e, ok := reg.Projects[pid]; ok && entryMatchesRoot(e, canonicalRoot, pid) {
		return e, pid, true
	}
	// On macOS case-sensitive APFS, check exact case-sensitive and legacy IDs cleanly.
	if runtime.GOOS == "darwin" {
		for _, candID := range []string{projectIDCaseSensitiveDarwin(canonicalRoot), projectIDForOS(canonicalRoot, "darwin")} {
			if candID == pid {
				continue
			}
			if e, ok := reg.Projects[candID]; ok && entryMatchesRoot(e, canonicalRoot, candID) {
				return e, candID, true
			}
		}
	}
	return TrustedProject{}, "", false
}

func entryMatchesRoot(e TrustedProject, canonicalRoot, expectedID string) bool {
	if e.SchemaVersion != trustedRegistrySchemaVersion {
		return false
	}
	if strings.TrimSpace(e.ProjectRoot) == "" || e.ProjectID != expectedID {
		return false
	}
	return SameCanonicalRoot(e.ProjectRoot, canonicalRoot)
}

func entryDirIDValid(e TrustedProject, canonicalRoot string) bool {
	if strings.TrimSpace(e.DirID) == "" {
		return false
	}
	liveID, err := FileIdentity(canonicalRoot)
	return err == nil && liveID != "" && liveID == e.DirID
}

// optionalFileIdentity returns FileIdentity(path) when path exists, ("", nil) strictly when
// os.ErrNotExist, and fails closed on any I/O, permission, or symlink/reparse-point error so
// registry updates never silently overwrite valid SQLite file-identity bindings with "".
func optionalFileIdentity(path string) (string, error) {
	id, err := FileIdentity(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read file identity %q: %w", filepath.Base(path), err)
	}
	return id, nil
}

// isRegistryEntryTrusted checks whether e represents an active, non-revoked trust grant
// for canonicalRoot (verifying DirID and, for inherited worktrees, main-repo live trust).
func isRegistryEntryTrusted(reg TrustedRegistry, stateBase string, e TrustedProject, canonicalRoot string) bool {
	if e.Revoked {
		return false
	}
	if !entryDirIDValid(e, canonicalRoot) {
		return false
	}
	if e.InheritedFrom != "" {
		// Inherited worktree trust remains tethered to its verified main repo's direct trust.
		_, mainRoot, isWT, ok := ResolveVerifiedGitCommonDir(canonicalRoot)
		if !ok || !isWT {
			return false
		}
		if mainEntry, _, mok := reg.lookupEntry(mainRoot); mok {
			return mainEntry.ProjectID == e.InheritedFrom &&
				!mainEntry.Revoked &&
				mainEntry.InheritedFrom == "" &&
				entryDirIDValid(mainEntry, mainRoot)
		}
		// Main repo might still be on legacy v2.5.0 trust.json.
		mainLegacyDir := filepath.Join(stateBase, "projects", ProjectID(mainRoot))
		return ProjectID(mainRoot) == e.InheritedFrom && isDirectLegacyTrusted(mainLegacyDir, mainRoot)
	}
	return true
}

// LookupTrustedEntry reads <stateBase>/trusted.json and returns the matching entry for canonicalRoot
// (even if revoked; callers check entry.Revoked).
func LookupTrustedEntry(stateBase, canonicalRoot string) (TrustedProject, bool, error) {
	reg, exists, err := LoadTrustedRegistry(stateBase)
	if err != nil {
		return TrustedProject{}, false, err
	}
	if !exists {
		return TrustedProject{}, false, nil
	}
	e, _, ok := reg.lookupEntry(canonicalRoot)
	return e, ok, nil
}

// EnsureProjectLocalDir safely validates and creates <canonRoot>/<brainDir>/.local/ (0700)
// and writes .gitignore ("*\n") strictly via kernel-bound os.OpenRoot (rejecting symlinks).
func EnsureProjectLocalDir(canonRoot, brainDir string) (string, error) {
	if strings.TrimSpace(canonRoot) == "" {
		return "", errors.New("canonical root must not be empty")
	}
	bd := schema.DefaultBrainDir
	if strings.EqualFold(strings.TrimSpace(brainDir), schema.LegacyBrainDir) {
		bd = schema.LegacyBrainDir
	}
	rh, err := os.OpenRoot(canonRoot)
	if err != nil {
		return "", fmt.Errorf("open project root for local state: %w", err)
	}
	defer rh.Close()

	brainRoot, _, closeBrain, err := OpenDirUnderRoot(rh, bd, true)
	if err != nil {
		return "", fmt.Errorf("ensure %s directory: %w", bd, err)
	}
	defer closeBrain()

	lfi, lerr := brainRoot.Lstat(schema.BrainLocalDir)
	if errors.Is(lerr, os.ErrNotExist) {
		perm := os.FileMode(0o700)
		if mkErr := brainRoot.Mkdir(schema.BrainLocalDir, perm); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return "", fmt.Errorf("create %s/%s: %w", bd, schema.BrainLocalDir, mkErr)
		}
		lfi, lerr = brainRoot.Lstat(schema.BrainLocalDir)
	}
	if lerr != nil {
		return "", fmt.Errorf("stat %s/%s: %w", bd, schema.BrainLocalDir, lerr)
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: %s/%s must not be a symlink", ErrSymlinkPath, bd, schema.BrainLocalDir)
	}
	if !lfi.IsDir() {
		return "", fmt.Errorf("%s/%s must be a directory", bd, schema.BrainLocalDir)
	}
	localRoot, oerr := brainRoot.OpenRoot(schema.BrainLocalDir)
	if oerr != nil {
		return "", fmt.Errorf("open %s/%s: %w", bd, schema.BrainLocalDir, oerr)
	}
	defer localRoot.Close()
	ofi, serr := localRoot.Stat(".")
	if serr != nil || !ofi.IsDir() || !os.SameFile(lfi, ofi) {
		return "", fmt.Errorf("%w: %s/%s identity changed", ErrSymlinkPath, bd, schema.BrainLocalDir)
	}

	// Ensure .brain/.local/.gitignore contains "*" so Git, rg, fd, and IDEs ignore local state automatically.
	giLFI, giErr := localRoot.Lstat(".gitignore")
	if errors.Is(giErr, os.ErrNotExist) {
		if werr := WriteFileAtomicInRoot(rh, canonRoot, bd+"/"+schema.BrainLocalDir+"/.gitignore", []byte(localGitIgnoreBody), 0o644, true, ""); werr != nil && !errors.Is(werr, os.ErrExist) {
			return "", fmt.Errorf("write %s/%s/.gitignore: %w", bd, schema.BrainLocalDir, werr)
		}
	} else if giErr != nil {
		return "", fmt.Errorf("stat %s/%s/.gitignore: %w", bd, schema.BrainLocalDir, giErr)
	} else if giLFI.Mode()&os.ModeSymlink != 0 || !giLFI.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %s/%s/.gitignore must be a regular non-symlink file", ErrSymlinkPath, bd, schema.BrainLocalDir)
	} else {
		// An emptied or edited file would expose the index to Git. Add the rule
		// back at the end and keep the user's own lines.
		cur, rerr := localRoot.ReadFile(".gitignore")
		if rerr != nil {
			return "", fmt.Errorf("read %s/%s/.gitignore: %w", bd, schema.BrainLocalDir, rerr)
		}
		ignoresAll := false
		for line := range strings.Lines(string(cur)) {
			line = strings.TrimRight(line, " \t\r\n")
			ignoresAll = line == "*" || (ignoresAll && (!strings.HasPrefix(line, "!") || line == "!.gitignore"))
		}
		if !ignoresAll {
			next := string(cur)
			if next != "" && !strings.HasSuffix(next, "\n") {
				next += "\n"
			}
			sum := sha256.Sum256(cur)
			if werr := WriteFileAtomicInRoot(rh, canonRoot, bd+"/"+schema.BrainLocalDir+"/.gitignore", []byte(next+localGitIgnoreBody), 0o644, false, hex.EncodeToString(sum[:])); werr != nil {
				return "", fmt.Errorf("repair %s/%s/.gitignore: %w", bd, schema.BrainLocalDir, werr)
			}
		}
	}
	return filepath.Join(canonRoot, bd, schema.BrainLocalDir), nil
}

// ResolveProjectState resolves the authoritative StateMode, StateDir, MetaDir, and StateBase
// for canonicalRoot by the documented precedence rules.
func ResolveProjectState(canonicalRoot, envStateDir, cfgStateMode string, opts ResolveStateOpts) (ProjectState, error) {
	if strings.TrimSpace(canonicalRoot) == "" {
		return ProjectState{}, errors.New("canonical root must not be empty")
	}
	canonRoot, err := ResolveRoot(canonicalRoot)
	if err != nil {
		return ProjectState{}, err
	}
	brainDir, berr := schema.ResolveBrainDir(canonRoot)
	if berr != nil {
		// Propagate ambiguous dual-brain error fail-closed; otherwise fall back to default.
		if errors.Is(berr, schema.ErrAmbiguousBrainDir) {
			return ProjectState{}, berr
		}
		brainDir = schema.DefaultBrainDir
	}
	envOverride := strings.TrimSpace(envStateDir)
	if envOverride == "" {
		envOverride = strings.TrimSpace(os.Getenv("KEEPNEURO_STATE_DIR"))
	}
	stateBase, err := StateBasePath(envOverride)
	if err != nil {
		return ProjectState{}, err
	}
	pid := ProjectID(canonRoot)
	extDir := filepath.Join(stateBase, "projects", pid)
	metaDir := filepath.Join(stateBase, "meta", pid)
	projLocalDir := filepath.Join(canonRoot, brainDir, schema.BrainLocalDir)

	ps := ProjectState{
		ProjectRoot: canonRoot,
		ProjectID:   pid,
		BrainDir:    brainDir,
		StateBase:   stateBase,
	}

	makeExternal := func(reason string) (ProjectState, error) {
		targetResolved, serr := evalExistingAncestors(extDir)
		if serr != nil {
			return ProjectState{}, fmt.Errorf("resolve external state dir: %w", serr)
		}
		if isWithinPath(canonRoot, stateBase) || isWithinPath(canonRoot, targetResolved) {
			return ProjectState{}, fmt.Errorf("state directory %q must not resolve inside project root %q", targetResolved, canonRoot)
		}
		ps.Mode = StateModeExternal
		ps.StateDir = targetResolved
		ps.MetaDir = targetResolved
		ps.CloudReason = reason
		if opts.Create {
			if mkErr := os.MkdirAll(targetResolved, 0o700); mkErr != nil {
				return ProjectState{}, fmt.Errorf("create external state dir: %w", mkErr)
			}
		}
		return ps, nil
	}

	makeProject := func() (ProjectState, error) {
		// The trust registry holds machine-local keys and must not end up in the
		// repository, for example when the project root is the home directory.
		if opts.PreferProject && isWithinPath(canonRoot, stateBase) {
			return ProjectState{}, fmt.Errorf("KeepNeuro's machine-local data folder %q is inside the project root %q; choose a project folder that does not contain it, or set KEEPNEURO_STATE_DIR to a folder outside the project", stateBase, canonRoot)
		}
		ps.Mode = StateModeProject
		ps.StateDir = projLocalDir
		ps.MetaDir = metaDir
		if opts.Create {
			localDir, lerr := EnsureProjectLocalDir(canonRoot, brainDir)
			if lerr != nil {
				return ProjectState{}, lerr
			}
			ps.StateDir = localDir
		}
		return ps, nil
	}

	// 1. Explicit KEEPNEURO_STATE_DIR always forces external isolation (benchmark / CI / sandbox).
	if envOverride != "" {
		return makeExternal("")
	}

	normCfgMode := strings.ToLower(strings.TrimSpace(cfgStateMode))

	// 2. For non-init commands, preserve an already-registered project's mode (zero silent migration).
	if !opts.PreferProject {
		if reg, exists, rerr := LoadTrustedRegistry(stateBase); rerr == nil && exists {
			if entry, _, ok := reg.lookupEntry(canonRoot); ok {
				if entry.BrainDir == schema.LegacyBrainDir || entry.BrainDir == schema.DefaultBrainDir {
					ps.BrainDir = entry.BrainDir
					projLocalDir = filepath.Join(canonRoot, ps.BrainDir, schema.BrainLocalDir)
				}
				if entry.StateMode == string(StateModeExternal) {
					return makeExternal("")
				}
				if entry.StateMode == string(StateModeProject) {
					return makeProject()
				}
			}
			// Linked worktree inheriting mode from trusted main repo before its own first bootstrap.
			if _, mainRoot, isWT, ok := ResolveVerifiedGitCommonDir(canonRoot); ok && isWT {
				if mainEntry, _, mok := reg.lookupEntry(mainRoot); mok && !mainEntry.Revoked && mainEntry.InheritedFrom == "" {
					if mainEntry.StateMode == string(StateModeExternal) {
						return makeExternal("")
					}
					if mainEntry.StateMode == string(StateModeProject) {
						if cloudReason := DetectExternalStorageReason(canonRoot); cloudReason != "" {
							return makeExternal(cloudReason)
						}
						return makeProject()
					}
				}
			}
		}
		// Legacy v2.5.0 fallback: if projects/<id>/trust.json exists on disk, stay external until `kn init`.
		if _, ok := readValidLegacyTrustRecord(extDir, canonRoot); ok {
			return makeExternal("")
		}
		if _, mainRoot, isWT, ok := ResolveVerifiedGitCommonDir(canonRoot); ok && isWT {
			mainExt := filepath.Join(stateBase, "projects", ProjectID(mainRoot))
			if isDirectLegacyTrusted(mainExt, mainRoot) {
				return makeExternal("")
			}
		}
	}

	// 3. Explicit config.yaml state_mode: external.
	if normCfgMode == string(StateModeExternal) {
		return makeExternal("")
	}

	// 4. Auto-detect cloud-synced folders & network mounts -> force external to prevent WAL corruption.
	if cloudReason := DetectExternalStorageReason(canonRoot); cloudReason != "" {
		return makeExternal(cloudReason)
	}

	// 5. Default v2.6.0 mode: project-local (.brain/.local/).
	return makeProject()
}

// VerifyNoSymlinkChain verifies that root and every relative path segment under root
// exist (up to the first missing leaf when allowMissingLeaf is true) without traversing
// any symlink or reparse point.
func VerifyNoSymlinkChain(root string, allowMissingLeaf bool, segments ...string) error {
	cur := filepath.Clean(root)
	if lfi, err := os.Lstat(cur); err != nil {
		return err
	} else if lfi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %q", ErrSymlinkPath, cur)
	}
	for i, seg := range segments {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		lfi, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			if allowMissingLeaf && i == len(segments)-1 {
				return nil
			}
			return err
		}
		if err != nil {
			return err
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %q", ErrSymlinkPath, cur)
		}
	}
	return nil
}

// ResolveHookProject performs single-pass StateDir + Trust + HookSources resolution for an
// ALREADY-canonical project root during a short-lived hook invocation, eliminating redundant
// ResolveRoot, StateBasePath, trusted.json, and DirID kernel calls while preserving every
// fail-closed trust and symlink check.
func ResolveHookProject(canonRoot, envStateDir, cfgStateMode string) (ProjectState, *HookTrustContext, bool) {
	if strings.TrimSpace(canonRoot) == "" {
		return ProjectState{}, nil, false
	}
	envOverride := strings.TrimSpace(envStateDir)
	if envOverride == "" {
		envOverride = strings.TrimSpace(os.Getenv("KEEPNEURO_STATE_DIR"))
	}
	stateBase, err := StateBasePath(envOverride)
	if err != nil {
		return ProjectState{}, nil, false
	}
	pid := ProjectID(canonRoot)
	extDir := filepath.Join(stateBase, "projects", pid)
	metaDir := filepath.Join(stateBase, "meta", pid)

	checkExternal := func() (ProjectState, *HookTrustContext, bool) {
		targetResolved, serr := evalExistingAncestors(extDir)
		if serr != nil || isWithinPath(canonRoot, stateBase) || isWithinPath(canonRoot, targetResolved) {
			return ProjectState{}, nil, false
		}
		ps := ProjectState{
			ProjectRoot: canonRoot,
			ProjectID:   pid,
			BrainDir:    schema.DefaultBrainDir,
			Mode:        StateModeExternal,
			StateDir:    targetResolved,
			MetaDir:     targetResolved,
			StateBase:   stateBase,
		}
		// Fast path: external trust.json is authoritative when present on disk (single read).
		trustPath := filepath.Join(targetResolved, "trust.json")
		if _, lerr := os.Lstat(trustPath); lerr == nil {
			rec, ok := readValidLegacyTrustRecord(targetResolved, canonRoot)
			if !ok || rec.Revoked {
				return ProjectState{}, nil, false
			}
			return ps, &HookTrustContext{
				ProjectRoot: canonRoot,
				ProjectID:   pid,
				BrainDir:    ps.BrainDir,
				StateBase:   stateBase,
				StateDir:    targetResolved,
				Mode:        StateModeExternal,
			}, true
		} else if !errors.Is(lerr, os.ErrNotExist) {
			return ProjectState{}, nil, false
		}
		if !isTrustedCanonical(targetResolved, canonRoot) {
			return ProjectState{}, nil, false
		}
		return ps, &HookTrustContext{
			ProjectRoot: canonRoot,
			ProjectID:   pid,
			BrainDir:    ps.BrainDir,
			StateBase:   stateBase,
			StateDir:    targetResolved,
			Mode:        StateModeExternal,
		}, true
	}

	// 1. Explicit KEEPNEURO_STATE_DIR always forces external isolation.
	if envOverride != "" {
		return checkExternal()
	}

	// 2. Single read of machine-local trusted.json covers direct project/external entries & worktrees.
	reg, exists, rerr := LoadTrustedRegistry(stateBase)
	if rerr != nil {
		return ProjectState{}, nil, false
	}
	if exists {
		if entry, _, ok := reg.lookupEntry(canonRoot); ok {
			if !isRegistryEntryTrusted(reg, stateBase, entry, canonRoot) {
				return ProjectState{}, nil, false
			}
			if entry.StateMode == string(StateModeExternal) {
				return checkExternal()
			}
			if entry.StateMode == string(StateModeProject) {
				bd := entry.BrainDir
				if bd != schema.LegacyBrainDir {
					bd = schema.DefaultBrainDir
				}
				localDir := filepath.Join(canonRoot, bd, schema.BrainLocalDir)
				chainErr := VerifyNoSymlinkChain(canonRoot, false, bd, schema.BrainLocalDir)
				if errors.Is(chainErr, ErrSymlinkPath) {
					return ProjectState{}, nil, false
				}
				chainOK := chainErr == nil
				ps := ProjectState{
					ProjectRoot: canonRoot,
					ProjectID:   pid,
					BrainDir:    bd,
					Mode:        StateModeProject,
					StateDir:    localDir,
					MetaDir:     metaDir,
					StateBase:   stateBase,
				}
				return ps, &HookTrustContext{
					ProjectRoot:   canonRoot,
					ProjectID:     pid,
					BrainDir:      bd,
					StateBase:     stateBase,
					StateDir:      localDir,
					Mode:          StateModeProject,
					Entry:         entry,
					HasEntry:      true,
					ChainVerified: chainOK,
				}, true
			}
		}
		// Linked Git worktree inheriting trust from trusted main repo before its first bootstrap.
		if _, mainRoot, isWT, wtOK := ResolveVerifiedGitCommonDir(canonRoot); wtOK && isWT {
			if mainEntry, _, mok := reg.lookupEntry(mainRoot); mok && !mainEntry.Revoked && mainEntry.InheritedFrom == "" && entryDirIDValid(mainEntry, mainRoot) {
				if mainEntry.StateMode == string(StateModeExternal) || strings.EqualFold(strings.TrimSpace(cfgStateMode), string(StateModeExternal)) || DetectExternalStorageReason(canonRoot) != "" {
					return checkExternal()
				}
				if mainEntry.StateMode == string(StateModeProject) {
					bd := mainEntry.BrainDir
					if bd != schema.LegacyBrainDir {
						bd = schema.DefaultBrainDir
					}
					localDir := filepath.Join(canonRoot, bd, schema.BrainLocalDir)
					if IsWorktreeRevoked(localDir, canonRoot) {
						return ProjectState{}, nil, false
					}
					ps := ProjectState{
						ProjectRoot: canonRoot,
						ProjectID:   pid,
						BrainDir:    bd,
						Mode:        StateModeProject,
						StateDir:    localDir,
						MetaDir:     metaDir,
						StateBase:   stateBase,
					}
					return ps, &HookTrustContext{
						ProjectRoot:            canonRoot,
						ProjectID:              pid,
						BrainDir:               bd,
						StateBase:              stateBase,
						StateDir:               localDir,
						Mode:                   StateModeProject,
						NeedsWorktreeBootstrap: true,
					}, true
				}
			}
		}
	}

	// 3. Legacy v2.5.0 external trust.json fallback.
	return checkExternal()
}

// VerifySQLiteBeforeOpen enforces fail-closed pre-sql.Open verification for index.sqlite3 and
// usage.sqlite3. For in-repo .brain/.local/ state directories, it verifies:
//   - symlink-free path chain from project root to DB and sidecars,
//   - valid non-revoked trust record in machine-local trusted.json (including main-repo trust for worktrees),
//   - live project root OS DirID == trusted.json dir_id,
//   - unconditional rejection of rollback -journal sidecars,
//   - exact OS FileIdentity match on existing DB and non-empty/bound -wal/-shm sidecars,
//   - rejection of unbound -shm when index WAL is absent/empty.
//
// For external state directories or temporary staged-check directories outside canonicalRoot,
// it rejects symlinks on the DB and sidecars without requiring trusted.json file-ID binding.
func VerifySQLiteBeforeOpen(stateDir, canonicalRoot, baseName string, allowCreate bool) error {
	return VerifySQLiteBeforeOpenContext(context.Background(), stateDir, canonicalRoot, baseName, allowCreate)
}

// VerifySQLiteBeforeOpenContext is like VerifySQLiteBeforeOpen but may reuse an immutable
// per-hook HookTrustContext on ctx to skip duplicate trusted.json and ResolveRoot walks
// while STILL verifying live os.Lstat and live OS FileIdentity on DB/-wal/-shm before sql.Open.
func VerifySQLiteBeforeOpenContext(ctx context.Context, stateDir, canonicalRoot, baseName string, allowCreate bool) error {
	cleanState := filepath.Clean(strings.TrimSpace(stateDir))
	if cleanState == "" || cleanState == "." {
		return errors.New("stateDir must not be empty")
	}
	dbPath := filepath.Join(cleanState, baseName)

	verifyExternalRegular := func() error {
		dbExists := false
		for _, ext := range []string{"", "-wal", "-shm", "-journal"} {
			p := dbPath + ext
			if lfi, err := os.Lstat(p); err == nil {
				if lfi.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("%w: symlink rejected at %s", ErrUntrustedState, baseName+ext)
				}
				if !lfi.Mode().IsRegular() {
					return fmt.Errorf("%w: non-regular sqlite path %s", ErrUntrustedState, baseName+ext)
				}
				if ext == "" {
					dbExists = true
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if !allowCreate && !dbExists {
			return os.ErrNotExist
		}
		return nil
	}

	verifyInRepoEntry := func(entry TrustedProject) error {
		// Reject rollback -journal sidecar unconditionally (symlink, regular, or special file).
		if lfi, jerr := os.Lstat(dbPath + "-journal"); jerr == nil {
			if lfi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("%w: symlink rejected at %s-journal", ErrUntrustedState, baseName)
			}
			if !lfi.Mode().IsRegular() {
				return fmt.Errorf("%w: non-regular rollback journal %s-journal", ErrUntrustedState, baseName)
			}
			return fmt.Errorf("%w: unexpected rollback journal %s-journal", ErrSQLiteBindingMismatch, baseName)
		} else if !errors.Is(jerr, os.ErrNotExist) {
			return jerr
		}

		var wantDBID, wantWALID, wantSHMID string
		switch baseName {
		case "index.sqlite3":
			wantDBID = entry.DBFileID
			wantWALID = entry.DBWALFileID
			wantSHMID = entry.DBSHMFileID
		case "usage.sqlite3":
			wantDBID = entry.UsageFileID
			wantWALID = entry.UsageWALFileID
			wantSHMID = entry.UsageSHMFileID
		default:
			return fmt.Errorf("%w: unrecognized sqlite database %q", ErrUntrustedState, baseName)
		}

		// Single-syscall regular-file + OS FileIdentity checks (zero duplicate Lstat + CreateFile).
		// Preserve raw OS I/O errors (e.g. sharing violation, EACCES) distinct from binding mismatches.
		liveDBID, _, dbExists, err := regularFileIdentity(dbPath)
		if err != nil {
			if errors.Is(err, ErrUntrustedState) {
				return fmt.Errorf("%s: %w", baseName, err)
			}
			return fmt.Errorf("stat %s: %w", baseName, err)
		}
		liveWALID, walSize, walExists, err := regularFileIdentity(dbPath + "-wal")
		if err != nil {
			if errors.Is(err, ErrUntrustedState) {
				return fmt.Errorf("%s-wal: %w", baseName, err)
			}
			return fmt.Errorf("stat %s-wal: %w", baseName, err)
		}
		liveSHMID, _, shmExists, err := regularFileIdentity(dbPath + "-shm")
		if err != nil {
			if errors.Is(err, ErrUntrustedState) {
				return fmt.Errorf("%s-shm: %w", baseName, err)
			}
			return fmt.Errorf("stat %s-shm: %w", baseName, err)
		}

		if !dbExists {
			if !allowCreate {
				return os.ErrNotExist
			}
			if walExists {
				return fmt.Errorf("%w: orphaned %s-wal without main database", ErrSQLiteBindingMismatch, baseName)
			}
			if shmExists {
				return fmt.Errorf("%w: orphaned %s-shm without main database", ErrSQLiteBindingMismatch, baseName)
			}
			return nil
		}
		if wantDBID == "" {
			return fmt.Errorf("%w: pre-existing %s has no machine file-identity binding", ErrSQLiteBindingMismatch, baseName)
		}
		if liveDBID != wantDBID {
			return fmt.Errorf("%w: %s file identity mismatch", ErrSQLiteBindingMismatch, baseName)
		}
		if walExists && (walSize > 0 || wantWALID != "") {
			if wantWALID == "" {
				return fmt.Errorf("%w: unbound %s-wal file rejected", ErrSQLiteBindingMismatch, baseName)
			}
			if liveWALID != wantWALID {
				return fmt.Errorf("%w: %s-wal file identity mismatch", ErrSQLiteBindingMismatch, baseName)
			}
		}
		if shmExists {
			if wantSHMID != "" {
				if liveSHMID != wantSHMID {
					return fmt.Errorf("%w: %s-shm file identity mismatch", ErrSQLiteBindingMismatch, baseName)
				}
			} else if baseName == "index.sqlite3" && (!walExists || walSize == 0) {
				return fmt.Errorf("%w: unexpected %s-shm without active WAL", ErrSQLiteBindingMismatch, baseName)
			}
		}
		return nil
	}

	ht := HookTrustFromContext(ctx)
	if ht != nil && ht.matches(cleanState, canonicalRoot) {
		if ht.Mode != StateModeProject {
			return verifyExternalRegular()
		}
		if !ht.ChainVerified {
			if err := VerifyNoSymlinkChain(ht.ProjectRoot, false, ht.BrainDir, schema.BrainLocalDir); err != nil {
				if errors.Is(err, os.ErrNotExist) && !allowCreate {
					return os.ErrNotExist
				}
				return fmt.Errorf("%w: %v", ErrUntrustedState, err)
			}
		}
		if ht.HasEntry {
			return verifyInRepoEntry(ht.Entry)
		}
		entry, err := loadVerifiedProjectEntry(cleanState, ht.ProjectRoot)
		if err != nil {
			return err
		}
		return verifyInRepoEntry(entry)
	}

	// Detect in-repo stateDir (either explicit canonicalRoot or inferred <root>/.brain/.local).
	// Normalize both canonicalRoot and symlinked/8.3-shortened stateDir ancestors (e.g. macOS
	// /var -> /private/var or Windows RUNNER~1 -> runneradmin) so in-repo DBs NEVER bypass verification.
	canonRoot := strings.TrimSpace(canonicalRoot)
	var brainDir string
	inRepo := false
	if canonRoot != "" {
		if resolved, rerr := ResolveRoot(canonRoot); rerr == nil {
			canonRoot = resolved
		}
		if isWithinPath(canonRoot, cleanState) || IsProjectLocalStateDir(cleanState, canonRoot) {
			inRepo = true
			infRoot, infBrain, infOK := inferProjectLocalRootRaw(cleanState)
			if !infOK {
				return fmt.Errorf("%w: invalid in-repo state directory %q", ErrUntrustedState, cleanState)
			}
			if !SameCanonicalRoot(infRoot, canonRoot) {
				if resolvedInf, rerr := ResolveRoot(infRoot); rerr != nil || !SameCanonicalRoot(resolvedInf, canonRoot) {
					return fmt.Errorf("%w: invalid in-repo state directory %q", ErrUntrustedState, cleanState)
				}
			}
			brainDir = infBrain
			cleanState = filepath.Join(canonRoot, brainDir, schema.BrainLocalDir)
			dbPath = filepath.Join(cleanState, baseName)
		}
	} else if infRoot, infBrain, infOK := InferProjectLocalRoot(cleanState); infOK {
		inRepo = true
		canonRoot = infRoot
		brainDir = infBrain
		cleanState = filepath.Join(canonRoot, brainDir, schema.BrainLocalDir)
		dbPath = filepath.Join(cleanState, baseName)
	}

	if !inRepo {
		return verifyExternalRegular()
	}

	// Verify symlink-free chain: <canonRoot> -> <brainDir> -> .local
	if err := VerifyNoSymlinkChain(canonRoot, false, brainDir, schema.BrainLocalDir); err != nil {
		if errors.Is(err, os.ErrNotExist) && !allowCreate {
			return os.ErrNotExist
		}
		return fmt.Errorf("%w: %v", ErrUntrustedState, err)
	}
	entry, err := loadVerifiedProjectEntry(cleanState, canonRoot)
	if err != nil {
		return err
	}
	return verifyInRepoEntry(entry)
}

func loadVerifiedProjectEntry(cleanState, canonRoot string) (TrustedProject, error) {
	stateBase, err := StateBaseForStateDir(cleanState)
	if err != nil {
		return TrustedProject{}, fmt.Errorf("%w: resolve state base: %v", ErrUntrustedState, err)
	}
	reg, exists, err := LoadTrustedRegistry(stateBase)
	if err != nil || !exists {
		return TrustedProject{}, fmt.Errorf("%w: machine trust registry missing or unreadable", ErrUntrustedState)
	}
	entry, _, ok := reg.lookupEntry(canonRoot)
	if !ok || !isRegistryEntryTrusted(reg, stateBase, entry, canonRoot) {
		return TrustedProject{}, fmt.Errorf("%w: project not trusted or directory identity changed", ErrUntrustedState)
	}
	if entry.StateMode != string(StateModeProject) {
		return TrustedProject{}, fmt.Errorf("%w: project trust record is not in project state_mode", ErrUntrustedState)
	}
	return entry, nil
}

// BindSQLiteFileIDs records the current OS FileIdentity of baseName (and its -wal/-shm sidecars if present)
// in <stateBase>/trusted.json under trusted.lock (leaf lock). No-op for non-in-repo stateDirs or when unchanged.
func BindSQLiteFileIDs(stateDir, canonicalRoot, baseName string) error {
	cleanState := filepath.Clean(strings.TrimSpace(stateDir))
	canonRoot := strings.TrimSpace(canonicalRoot)
	if canonRoot == "" {
		var ok bool
		canonRoot, _, ok = InferProjectLocalRoot(cleanState)
		if !ok {
			return nil
		}
	} else {
		if resolved, err := ResolveRoot(canonRoot); err == nil {
			canonRoot = resolved
		}
		if !IsProjectLocalStateDir(cleanState, canonRoot) {
			return nil
		}
	}

	dbPath := filepath.Join(cleanState, baseName)
	dbID, err := FileIdentity(dbPath)
	if err != nil {
		return err
	}
	walID, err := optionalFileIdentity(dbPath + "-wal")
	if err != nil {
		return err
	}
	shmID, err := optionalFileIdentity(dbPath + "-shm")
	if err != nil {
		return err
	}
	stateBase, err := StateBaseForStateDir(cleanState)
	if err != nil {
		return err
	}
	// Fast-path: avoid acquiring trusted.lock or rewriting trusted.json when bindings already match.
	if reg, exists, rerr := LoadTrustedRegistry(stateBase); rerr == nil && exists {
		if e, _, ok := reg.lookupEntry(canonRoot); ok && !e.Revoked {
			switch baseName {
			case "index.sqlite3":
				if e.DBFileID == dbID && e.DBWALFileID == walID && e.DBSHMFileID == shmID {
					return nil
				}
			case "usage.sqlite3":
				if e.UsageFileID == dbID && e.UsageWALFileID == walID && e.UsageSHMFileID == shmID {
					return nil
				}
			}
		}
	}
	return UpdateTrustedRegistry(stateBase, func(reg *TrustedRegistry) error {
		e, pid, ok := reg.lookupEntry(canonRoot)
		if !ok || e.Revoked {
			return nil
		}
		switch baseName {
		case "index.sqlite3":
			e.DBFileID = dbID
			e.DBWALFileID = walID
			e.DBSHMFileID = shmID
		case "usage.sqlite3":
			e.UsageFileID = dbID
			e.UsageWALFileID = walID
			e.UsageSHMFileID = shmID
		}
		reg.Projects[pid] = e
		return nil
	})
}

// ClearIndexWALBinding clears db_wal_file_id/db_shm_file_id in trusted.json after a verified busy==0
// wal_checkpoint(TRUNCATE) + close of index.sqlite3 ONLY when the corresponding sidecar file is
// confirmed absent (os.ErrNotExist). Non-ErrNotExist Lstat errors fail closed without erasing bindings.
func ClearIndexWALBinding(stateDir, canonicalRoot string) error {
	cleanState := filepath.Clean(strings.TrimSpace(stateDir))
	if strings.TrimSpace(canonicalRoot) == "" || !IsProjectLocalStateDir(cleanState, canonicalRoot) {
		return nil
	}
	_, walErr := os.Lstat(filepath.Join(cleanState, "index.sqlite3-wal"))
	if walErr != nil && !errors.Is(walErr, os.ErrNotExist) {
		return fmt.Errorf("stat index.sqlite3-wal: %w", walErr)
	}
	_, shmErr := os.Lstat(filepath.Join(cleanState, "index.sqlite3-shm"))
	if shmErr != nil && !errors.Is(shmErr, os.ErrNotExist) {
		return fmt.Errorf("stat index.sqlite3-shm: %w", shmErr)
	}
	walAbsent := errors.Is(walErr, os.ErrNotExist)
	shmAbsent := errors.Is(shmErr, os.ErrNotExist)
	if !walAbsent && !shmAbsent {
		return nil
	}
	stateBase, err := StateBaseForStateDir(cleanState)
	if err != nil {
		return err
	}
	return UpdateTrustedRegistry(stateBase, func(reg *TrustedRegistry) error {
		e, pid, ok := reg.lookupEntry(canonicalRoot)
		if !ok || e.Revoked {
			return nil
		}
		if walAbsent {
			e.DBWALFileID = ""
		}
		if shmAbsent {
			e.DBSHMFileID = ""
		}
		reg.Projects[pid] = e
		return nil
	})
}

// ProjectHMACKey returns the project's machine-local HMAC key, projectID, and whether
// HMAC authentication is mandatory (true in in-repo project mode, false in external mode).
func ProjectHMACKey(stateDir, canonicalRoot string) (keyHex, projectID string, required bool, err error) {
	return ProjectHMACKeyContext(context.Background(), stateDir, canonicalRoot)
}

// ProjectHMACKeyContext is like ProjectHMACKey but reuses an immutable per-hook HookTrustContext
// on ctx when matching stateDir, avoiding a redundant trusted.json disk read on PostToolUse hooks.
func ProjectHMACKeyContext(ctx context.Context, stateDir, canonicalRoot string) (keyHex, projectID string, required bool, err error) {
	cleanState := filepath.Clean(strings.TrimSpace(stateDir))
	if cleanState == "" || cleanState == "." {
		return "", "", false, nil
	}
	if ht := HookTrustFromContext(ctx); ht != nil && ht.matches(cleanState, canonicalRoot) {
		if ht.Mode != StateModeProject {
			return "", "", false, nil
		}
		if ht.HasEntry && len(ht.Entry.HMACKey) >= 32 {
			return ht.Entry.HMACKey, ht.ProjectID, true, nil
		}
	}
	canon := strings.TrimSpace(canonicalRoot)
	inRepo := false
	if canon != "" {
		if resolved, rerr := ResolveRoot(canon); rerr == nil {
			canon = resolved
		}
		inRepo = isWithinPath(canon, cleanState)
	} else if infRoot, _, ok := InferProjectLocalRoot(cleanState); ok {
		canon = infRoot
		inRepo = true
	}
	if !inRepo {
		return "", "", false, nil
	}
	stateBase, err := StateBaseForStateDir(cleanState)
	if err != nil {
		return "", "", true, fmt.Errorf("%w: %v", ErrUntrustedState, err)
	}
	reg, exists, err := LoadTrustedRegistry(stateBase)
	if err != nil || !exists {
		return "", "", true, fmt.Errorf("%w: trust registry unavailable", ErrUntrustedState)
	}
	entry, pid, ok := reg.lookupEntry(canon)
	if !ok || !isRegistryEntryTrusted(reg, stateBase, entry, canon) || len(entry.HMACKey) < 32 {
		return "", "", true, fmt.Errorf("%w: missing valid machine hmac key", ErrUntrustedState)
	}
	return entry.HMACKey, pid, true, nil
}

// ProjectJournalMinRev returns the monotonic anti-rollback floor for auto-journal.json
// stored in machine-local trusted.json (0 when not in project mode).
func ProjectJournalMinRev(stateDir, canonicalRoot string) (uint64, error) {
	cleanState := filepath.Clean(strings.TrimSpace(stateDir))
	canon := strings.TrimSpace(canonicalRoot)
	if canon == "" {
		var ok bool
		canon, _, ok = InferProjectLocalRoot(cleanState)
		if !ok {
			return 0, nil
		}
	} else if !isWithinPath(canon, cleanState) {
		return 0, nil
	}
	stateBase, err := StateBaseForStateDir(cleanState)
	if err != nil {
		return 0, err
	}
	reg, exists, err := LoadTrustedRegistry(stateBase)
	if err != nil || !exists {
		return 0, ErrUntrustedState
	}
	entry, _, ok := reg.lookupEntry(canon)
	if !ok || !isRegistryEntryTrusted(reg, stateBase, entry, canon) {
		return 0, ErrUntrustedState
	}
	return entry.JournalMinRev, nil
}

// AdvanceProjectJournalMinRev monotonically advances journal_min_rev in trusted.json
// for in-repo project mode so an attacker cannot replay an older signed auto-journal.json.
func AdvanceProjectJournalMinRev(stateDir, canonicalRoot string, rev uint64) error {
	cleanState := filepath.Clean(strings.TrimSpace(stateDir))
	canon := strings.TrimSpace(canonicalRoot)
	if canon == "" {
		var ok bool
		canon, _, ok = InferProjectLocalRoot(cleanState)
		if !ok {
			return nil
		}
	} else {
		if resolved, err := ResolveRoot(canon); err == nil {
			canon = resolved
		}
		if !isWithinPath(canon, cleanState) {
			return nil
		}
	}
	stateBase, err := StateBaseForStateDir(cleanState)
	if err != nil {
		return err
	}
	return UpdateTrustedRegistry(stateBase, func(reg *TrustedRegistry) error {
		e, pid, ok := reg.lookupEntry(canon)
		if !ok || e.Revoked {
			return ErrUntrustedState
		}
		if rev > e.JournalMinRev {
			e.JournalMinRev = rev
			reg.Projects[pid] = e
		}
		return nil
	})
}

// WriteTrustedProjectParams configures a single-project atomic upsert into trusted.json.
type WriteTrustedProjectParams struct {
	StateBase      string
	ProjectRoot    string
	StateMode      StateMode
	BrainDir       string
	StateDir       string // used to snapshot current DB/WAL FileIDs when present
	InitTxToken    string
	HookSources    map[string]string
	InheritedFrom  string
	HMACKey        string // optional pre-generated HMAC key (e.g. used during legacy migration before commit)
	MinJournalRev  uint64 // optional anti-rollback journal floor (e.g. from migrated auto-journal.json)
	PreserveHMAC   bool
	PreserveMinRev bool
}

// WriteTrustedProject atomically publishes or updates a single project entry in <stateBase>/trusted.json
// under trusted.lock without touching any other project's entry.
func WriteTrustedProject(p WriteTrustedProjectParams) (TrustedProject, error) {
	if strings.TrimSpace(p.StateBase) == "" || strings.TrimSpace(p.ProjectRoot) == "" {
		return TrustedProject{}, errors.New("stateBase and projectRoot must not be empty")
	}
	canonRoot, err := ResolveRoot(p.ProjectRoot)
	if err != nil {
		return TrustedProject{}, err
	}
	dirID, err := FileIdentity(canonRoot)
	if err != nil {
		return TrustedProject{}, fmt.Errorf("read project root identity: %w", err)
	}
	pid := ProjectID(canonRoot)
	brainDir := schema.DefaultBrainDir
	if strings.EqualFold(strings.TrimSpace(p.BrainDir), schema.LegacyBrainDir) {
		brainDir = schema.LegacyBrainDir
	}
	mode := p.StateMode
	if mode != StateModeProject && mode != StateModeExternal {
		mode = StateModeProject
	}

	var dbID, dbWALID, dbSHMID, usageID, usageWALID, usageSHMID string
	if strings.TrimSpace(p.StateDir) != "" && mode == StateModeProject {
		var ierr error
		if dbID, ierr = optionalFileIdentity(filepath.Join(p.StateDir, "index.sqlite3")); ierr != nil {
			return TrustedProject{}, ierr
		}
		if dbWALID, ierr = optionalFileIdentity(filepath.Join(p.StateDir, "index.sqlite3-wal")); ierr != nil {
			return TrustedProject{}, ierr
		}
		if dbSHMID, ierr = optionalFileIdentity(filepath.Join(p.StateDir, "index.sqlite3-shm")); ierr != nil {
			return TrustedProject{}, ierr
		}
		if usageID, ierr = optionalFileIdentity(filepath.Join(p.StateDir, "usage.sqlite3")); ierr != nil {
			return TrustedProject{}, ierr
		}
		if usageWALID, ierr = optionalFileIdentity(filepath.Join(p.StateDir, "usage.sqlite3-wal")); ierr != nil {
			return TrustedProject{}, ierr
		}
		if usageSHMID, ierr = optionalFileIdentity(filepath.Join(p.StateDir, "usage.sqlite3-shm")); ierr != nil {
			return TrustedProject{}, ierr
		}
	}

	var nonceRaw [16]byte
	if _, nerr := rand.Read(nonceRaw[:]); nerr != nil {
		return TrustedProject{}, fmt.Errorf("generate trust write nonce: %w", nerr)
	}
	writeNonce := hex.EncodeToString(nonceRaw[:])

	var saved TrustedProject
	err = UpdateTrustedRegistry(p.StateBase, func(reg *TrustedRegistry) error {
		prev, existed := reg.Projects[pid]
		hmacKey := strings.TrimSpace(p.HMACKey)
		if hmacKey == "" {
			if p.PreserveHMAC && existed && len(prev.HMACKey) >= 32 {
				hmacKey = prev.HMACKey
			} else {
				var kerr error
				hmacKey, kerr = GenerateHMACKey()
				if kerr != nil {
					return kerr
				}
			}
		}
		var minRev uint64
		if p.PreserveMinRev && existed {
			minRev = prev.JournalMinRev
		}
		if p.MinJournalRev > minRev {
			minRev = p.MinJournalRev
		}
		var hs map[string]string
		if len(p.HookSources) > 0 {
			hs = make(map[string]string, len(p.HookSources))
			for k, v := range p.HookSources {
				hs[k] = v
			}
		} else if existed && len(prev.HookSources) > 0 {
			hs = make(map[string]string, len(prev.HookSources))
			for k, v := range prev.HookSources {
				hs[k] = v
			}
		}
		entry := TrustedProject{
			SchemaVersion:  trustedRegistrySchemaVersion,
			ProjectRoot:    filepath.Clean(canonRoot),
			ProjectID:      pid,
			DirID:          dirID,
			StateMode:      string(mode),
			BrainDir:       brainDir,
			DBFileID:       dbID,
			DBWALFileID:    dbWALID,
			DBSHMFileID:    dbSHMID,
			UsageFileID:    usageID,
			UsageWALFileID: usageWALID,
			UsageSHMFileID: usageSHMID,
			HMACKey:        hmacKey,
			JournalMinRev:  minRev,
			HookSources:    hs,
			TrustedAt:      time.Now().UTC().Format(time.RFC3339),
			WriteNonce:     writeNonce,
			InitTxToken:    strings.TrimSpace(p.InitTxToken),
			InheritedFrom:  strings.TrimSpace(p.InheritedFrom),
			Revoked:        false,
		}
		reg.Projects[pid] = entry
		saved = entry
		return nil
	})
	return saved, err
}

// RestoreTrustedProjectEntry surgically restores or deletes a single project's entry in
// <stateBase>/trusted.json during Init rollback using strict compare-and-swap on expectedNonce:
// never resurrects an externally deleted entry and never clobbers a newer commit or empty nonce.
func RestoreTrustedProjectEntry(stateBase, projectID, expectedNonce string, prev *TrustedProject) error {
	wantNonce := strings.TrimSpace(expectedNonce)
	if strings.TrimSpace(stateBase) == "" || strings.TrimSpace(projectID) == "" || wantNonce == "" {
		return nil
	}
	return UpdateTrustedRegistry(stateBase, func(reg *TrustedRegistry) error {
		cur, exists := reg.Projects[projectID]
		if !exists || cur.WriteNonce != wantNonce {
			return nil
		}
		if prev == nil {
			delete(reg.Projects, projectID)
		} else {
			reg.Projects[projectID] = *prev
		}
		return nil
	})
}

// RemoveTrustedProjectEntry deletes a single project's entry from <stateBase>/trusted.json.
func RemoveTrustedProjectEntry(stateBase, canonicalRoot string) error {
	if strings.TrimSpace(stateBase) == "" || strings.TrimSpace(canonicalRoot) == "" {
		return nil
	}
	pid := ProjectID(canonicalRoot)
	return UpdateTrustedRegistry(stateBase, func(reg *TrustedRegistry) error {
		if e, ok := reg.Projects[pid]; ok && entryMatchesRoot(e, canonicalRoot, pid) {
			delete(reg.Projects, pid)
		}
		return nil
	})
}

// WriteTrustedHookSources updates ONLY hook_sources for canonicalRoot in <stateBase>/trusted.json
// when an entry exists (keeping external-mode hook-sources.json compatibility cleanly separate).
func WriteTrustedHookSources(stateBase, canonicalRoot string, sources map[string]string) error {
	if strings.TrimSpace(stateBase) == "" || strings.TrimSpace(canonicalRoot) == "" {
		return nil
	}
	return UpdateTrustedRegistry(stateBase, func(reg *TrustedRegistry) error {
		e, pid, ok := reg.lookupEntry(canonicalRoot)
		if !ok {
			return nil
		}
		clean := make(map[string]string, len(sources))
		for k, v := range sources {
			clean[k] = v
		}
		e.HookSources = clean
		reg.Projects[pid] = e
		return nil
	})
}

// LoadTrustedHookSources reads hook_sources for canonicalRoot directly from <stateBase>/trusted.json.
func LoadTrustedHookSources(stateBase, canonicalRoot string) (map[string]string, bool) {
	if strings.TrimSpace(stateBase) == "" || strings.TrimSpace(canonicalRoot) == "" {
		return nil, false
	}
	reg, exists, err := LoadTrustedRegistry(stateBase)
	if err != nil || !exists {
		return nil, false
	}
	e, _, ok := reg.lookupEntry(canonicalRoot)
	if !ok || len(e.HookSources) == 0 {
		return nil, false
	}
	out := make(map[string]string, len(e.HookSources))
	for k, v := range e.HookSources {
		out[k] = v
	}
	return out, true
}

// PruneTrustedRegistrySilent safely prunes entries in <stateBase>/trusted.json (and their
// empty/safe machine-local <stateBase>/meta/<id>/ dirs) ONLY when ALL 3 guards hold:
//  1. project_root returns explicit os.ErrNotExist (never EACCES/EIO),
//  2. IsVolumeAccessible(project_root) is true (never offline USB/NAS/UNC),
//  3. Missing has been observed across >= 7 days (two-observation grace period).
//
// Revoked worktrees and meta directories containing ingest-tx.json, .corrupt- files,
// migrate-backups/, or active locks are NEVER pruned.
func PruneTrustedRegistrySilent(stateBaseOverride string, now time.Time) (int, error) {
	override := strings.TrimSpace(stateBaseOverride)
	if override == "" {
		override = strings.TrimSpace(os.Getenv("KEEPNEURO_STATE_DIR"))
	}
	stateBase, err := StateBasePath(override)
	if err != nil || strings.TrimSpace(stateBase) == "" {
		return 0, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	// Phase 1 (unlocked read): identify timestamp updates vs deletion-eligible candidates.
	reg, exists, err := LoadTrustedRegistry(stateBase)
	if err != nil || !exists || len(reg.Projects) == 0 {
		return 0, err
	}
	needsTimestampUpdate := false
	var deleteCandidates []TrustedProject
	for _, e := range reg.Projects {
		if e.Revoked || strings.TrimSpace(e.ProjectRoot) == "" {
			continue
		}
		if !IsVolumeAccessible(e.ProjectRoot) {
			continue
		}
		_, serr := os.Stat(e.ProjectRoot)
		if serr == nil {
			if e.LastSeenMissingAt != "" {
				needsTimestampUpdate = true
			}
			continue
		}
		if !errors.Is(serr, os.ErrNotExist) {
			continue
		}
		if strings.TrimSpace(e.LastSeenMissingAt) == "" {
			needsTimestampUpdate = true
			continue
		}
		firstSeen, perr := time.Parse(time.RFC3339, e.LastSeenMissingAt)
		if perr != nil {
			needsTimestampUpdate = true
			continue
		}
		if now.Sub(firstSeen) >= silentPruneGrace {
			deleteCandidates = append(deleteCandidates, e)
		}
	}
	if !needsTimestampUpdate && len(deleteCandidates) == 0 {
		return 0, nil
	}

	// Phase 2a: record first-missing timestamps and clear recovered ones under leaf trusted.lock.
	if needsTimestampUpdate {
		if uerr := UpdateTrustedRegistry(stateBase, func(live *TrustedRegistry) error {
			for pid, e := range live.Projects {
				if e.Revoked || strings.TrimSpace(e.ProjectRoot) == "" || !IsVolumeAccessible(e.ProjectRoot) {
					continue
				}
				_, serr := os.Stat(e.ProjectRoot)
				if serr == nil {
					if e.LastSeenMissingAt != "" {
						e.LastSeenMissingAt = ""
						live.Projects[pid] = e
					}
					continue
				}
				if !errors.Is(serr, os.ErrNotExist) {
					continue
				}
				if strings.TrimSpace(e.LastSeenMissingAt) == "" {
					e.LastSeenMissingAt = now.UTC().Format(time.RFC3339)
					live.Projects[pid] = e
				} else if _, perr := time.Parse(time.RFC3339, e.LastSeenMissingAt); perr != nil {
					e.LastSeenMissingAt = now.UTC().Format(time.RFC3339)
					live.Projects[pid] = e
				}
			}
			return nil
		}); uerr != nil {
			return 0, uerr
		}
	}

	// Phase 2b: prune expired entries strictly under per-project lifecycle-<id>.lock FIRST
	// (respecting canonical lock order lifecycle -> trusted.lock) so a concurrently initializing
	// project can NEVER lose its meta/<id>/ or trusted.json entry.
	pruned := 0
	for _, cand := range deleteCandidates {
		pid := cand.ProjectID
		lockPath := filepath.Join(stateBase, "locks", "lifecycle-"+pid+".lock")
		unlockLife, lerr := AcquireLock(lockPath, 25*time.Millisecond)
		if lerr != nil {
			continue // active Init/Deinit holds lifecycle lock; skip safely
		}
		metaDir := filepath.Join(stateBase, "meta", pid)
		removedEntry := false
		uerr := UpdateTrustedRegistry(stateBase, func(live *TrustedRegistry) error {
			e, ok := live.Projects[pid]
			if !ok || e.Revoked || strings.TrimSpace(e.ProjectRoot) == "" {
				return nil
			}
			if !IsVolumeAccessible(e.ProjectRoot) {
				return nil
			}
			if _, serr := os.Stat(e.ProjectRoot); !errors.Is(serr, os.ErrNotExist) {
				if serr == nil && e.LastSeenMissingAt != "" {
					e.LastSeenMissingAt = ""
					live.Projects[pid] = e
				}
				return nil
			}
			firstSeen, perr := time.Parse(time.RFC3339, e.LastSeenMissingAt)
			if perr != nil || now.Sub(firstSeen) < silentPruneGrace {
				return nil
			}
			if !isMetaDirSafeToPrune(metaDir, now) {
				return nil
			}
			delete(live.Projects, pid)
			removedEntry = true
			return nil
		})
		if uerr == nil && removedEntry {
			_ = os.RemoveAll(metaDir)
			pruned++
		}
		unlockLife()
	}
	return pruned, nil
}

func isMetaDirSafeToPrune(metaDir string, now time.Time) bool {
	lfi, err := os.Lstat(metaDir)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir() {
		return false
	}
	entries, err := os.ReadDir(metaDir)
	if err != nil {
		return false
	}
	for _, ent := range entries {
		if ent.Type()&os.ModeSymlink != 0 {
			return false
		}
		low := strings.ToLower(ent.Name())
		switch {
		case low == "ingest-tx.json", low == "migrate-backups", strings.Contains(low, ".corrupt-"):
			return false
		case strings.HasSuffix(low, ".lock"):
			if info, ierr := ent.Info(); ierr != nil || now.Sub(info.ModTime()) < 10*time.Minute {
				return false
			}
		}
	}
	return true
}
