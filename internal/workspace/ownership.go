package workspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"gopkg.in/yaml.v3"
)

// BrainOwnership classifies the ownership state of <root>/brain.
type BrainOwnership string

const (
	OwnershipMissing     BrainOwnership = "missing"
	OwnershipEmpty       BrainOwnership = "empty"
	OwnershipKeepNeuroV2 BrainOwnership = "keepneuro_v2"
	OwnershipKeepNeuroV1 BrainOwnership = "keepneuro_v1"
	OwnershipForeign     BrainOwnership = "foreign"

	ownershipSchemaVersion = 2
	maxOwnershipReadBytes  = 64 << 10 // 64 KiB cap prevents OOM on large foreign files
)

// OwnershipEntry records a KeepNeuro-managed file or managed block in the project.
type OwnershipEntry struct {
	Path        string `json:"path"`
	PreHash     string `json:"pre_hash"`
	Perm        uint32 `json:"perm,omitempty"`
	EntryHash   string `json:"entry_hash,omitempty"`
	ManagedBy   string `json:"managed_by,omitempty"`
	BlockMarker string `json:"block_marker,omitempty"`
	UpdatedAt   string `json:"updated_at"`
}

// OwnershipLedger is persisted at <stateDir>/ownership.json.
type OwnershipLedger struct {
	SchemaVersion int                       `json:"schema_version"`
	Entries       map[string]OwnershipEntry `json:"entries"`
}

// CheckBrainOwnershipAt safely inspects <root>/<dirName>, rejecting symlinks that
// escape root and classifying missing, empty (ignoring OS junk), v2, v1, or foreign.
func CheckBrainOwnershipAt(root, dirName string) (BrainOwnership, error) {
	brainPath, err := security.SafeJoin(root, dirName)
	if err != nil {
		return "", fmt.Errorf("inspect %s dir: %w", dirName, err)
	}
	fi, err := os.Stat(brainPath)
	if errors.Is(err, os.ErrNotExist) {
		return OwnershipMissing, nil
	}
	if err != nil {
		return "", fmt.Errorf("stat %s dir: %w", dirName, err)
	}
	if !fi.IsDir() {
		return OwnershipForeign, nil
	}

	entries, err := os.ReadDir(brainPath)
	if err != nil {
		return "", fmt.Errorf("read %s dir: %w", dirName, err)
	}
	hasContent := false
	for _, e := range entries {
		if !isOSJunkFile(e.Name()) {
			hasContent = true
			break
		}
	}
	if !hasContent {
		return OwnershipEmpty, nil
	}
	if ok, err := hasKeepNeuroV2MarkerAt(root, dirName); err != nil {
		return "", err
	} else if ok {
		return OwnershipKeepNeuroV2, nil
	}
	if ok, err := hasKeepNeuroV1SignatureAt(root, dirName); err != nil {
		return "", err
	} else if ok {
		return OwnershipKeepNeuroV1, nil
	}
	return OwnershipForeign, nil
}

// CheckBrainOwnership resolves ownership across the default ".brain/" directory and
// verified legacy "brain/" installations:
//   - If BOTH ".brain/" and "brain/" are KeepNeuro-managed, returns schema.ErrAmbiguousBrainDir.
//   - If ".brain/" is KeepNeuro-managed or foreign, returns its ownership directly.
//   - If ".brain/" is missing/empty and legacy "brain/" is KeepNeuro-managed, returns legacy ownership.
//   - A foreign non-KeepNeuro "brain/" directory (e.g. a user's own docs/code folder) does NOT
//     block initializing ".brain/".
func CheckBrainOwnership(root string) (BrainOwnership, error) {
	dotOwn, dotErr := CheckBrainOwnershipAt(root, schema.DefaultBrainDir)
	if dotErr != nil {
		return "", dotErr
	}
	dotManaged := dotOwn == OwnershipKeepNeuroV2 || dotOwn == OwnershipKeepNeuroV1

	legOwn, legErr := CheckBrainOwnershipAt(root, schema.LegacyBrainDir)
	if legErr != nil && !dotManaged {
		return "", legErr
	}
	legManaged := legErr == nil && (legOwn == OwnershipKeepNeuroV2 || legOwn == OwnershipKeepNeuroV1)

	if dotManaged && legManaged {
		return "", schema.ErrAmbiguousBrainDir
	}
	if dotManaged || dotOwn == OwnershipForeign {
		return dotOwn, nil
	}
	if legManaged {
		return legOwn, nil
	}
	return dotOwn, nil
}

// ResolveActiveBrainDir returns the active KeepNeuro directory name (".brain" or "brain") and its
// ownership state, failing closed on escaping symlinks or ambiguous dual installations.
func ResolveActiveBrainDir(root string) (string, BrainOwnership, error) {
	dotOwn, dotErr := CheckBrainOwnershipAt(root, schema.DefaultBrainDir)
	if dotErr != nil {
		return "", "", dotErr
	}
	dotManaged := dotOwn == OwnershipKeepNeuroV2 || dotOwn == OwnershipKeepNeuroV1

	legOwn, legErr := CheckBrainOwnershipAt(root, schema.LegacyBrainDir)
	if legErr != nil && !dotManaged {
		return "", "", legErr
	}
	legManaged := legErr == nil && (legOwn == OwnershipKeepNeuroV2 || legOwn == OwnershipKeepNeuroV1)

	if dotManaged && legManaged {
		return "", "", schema.ErrAmbiguousBrainDir
	}
	if dotManaged || dotOwn == OwnershipForeign {
		return schema.DefaultBrainDir, dotOwn, nil
	}
	if legManaged {
		return schema.LegacyBrainDir, legOwn, nil
	}
	return schema.DefaultBrainDir, dotOwn, nil
}

func isOSJunkFile(name string) bool {
	switch strings.ToLower(name) {
	case ".ds_store", "thumbs.db", "desktop.ini":
		return true
	default:
		return false
	}
}

func hasKeepNeuroV2MarkerAt(root, dirName string) (bool, error) {
	if _, ok, err := readSafeRegularFile(root, filepath.Join(dirName, ".keepneuro-v2"), false); err != nil || ok {
		return ok, err
	}
	data, ok, err := readSafeRegularFile(root, filepath.Join(dirName, "config.yaml"), true)
	if err != nil || !ok {
		return false, err
	}
	var top map[string]any
	if err := yaml.Unmarshal(data, &top); err != nil {
		return false, nil
	}
	return schema.IsKeepNeuroConfigMap(top), nil
}

func hasKeepNeuroV1SignatureAt(root, dirName string) (bool, error) {
	for _, rel := range []string{
		filepath.Join(dirName, "sources.index.json"),
		filepath.Join(dirName, "wiki", "log.md"),
		filepath.Join(dirName, ".cache", "dispatch-plan.json"),
	} {
		if _, ok, err := readSafeRegularFile(root, rel, false); err != nil || ok {
			return ok, err
		}
	}
	data, ok, err := readSafeRegularFile(root, filepath.Join(dirName, "memory", "MEMORY.md"), true)
	if err != nil || !ok || len(data) == 0 {
		return false, err
	}
	content := strings.ToLower(string(data))
	return strings.Contains(content, "#") || strings.Contains(content, "[[") || strings.Contains(content, "keepneuro"), nil
}

func readSafeRegularFile(root, rel string, readBody bool) ([]byte, bool, error) {
	if parent := filepath.Dir(rel); parent != "." {
		safeParent, err := security.SafeJoin(root, parent)
		if err != nil {
			return nil, false, err
		}
		pfi, err := os.Stat(safeParent)
		if errors.Is(err, os.ErrNotExist) || (err == nil && !pfi.IsDir()) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
	}
	p, err := security.SafeJoin(root, rel)
	if err != nil {
		return nil, false, err
	}
	fi, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil || !fi.Mode().IsRegular() {
		return nil, false, err
	}
	if !readBody {
		return nil, true, nil
	}
	if fi.Size() > maxOwnershipReadBytes {
		return nil, false, nil
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxOwnershipReadBytes+1))
	if err != nil || len(data) > maxOwnershipReadBytes {
		return nil, false, err
	}
	return data, true, nil
}

// LoadOwnership loads <stateDir>/ownership.json, returning an empty v2 ledger if missing.
func LoadOwnership(stateDir string) (OwnershipLedger, error) {
	if strings.TrimSpace(stateDir) == "" {
		return OwnershipLedger{}, errors.New("stateDir must not be empty")
	}
	ledger := OwnershipLedger{SchemaVersion: ownershipSchemaVersion, Entries: map[string]OwnershipEntry{}}
	data, err := os.ReadFile(filepath.Join(stateDir, "ownership.json"))
	if errors.Is(err, os.ErrNotExist) {
		return ledger, nil
	}
	if err != nil {
		return OwnershipLedger{}, fmt.Errorf("read ownership ledger: %w", err)
	}
	if err := json.Unmarshal(data, &ledger); err != nil {
		return OwnershipLedger{}, fmt.Errorf("parse ownership ledger: %w", err)
	}
	if ledger.SchemaVersion == 0 {
		ledger.SchemaVersion = ownershipSchemaVersion
	}
	if ledger.Entries == nil {
		ledger.Entries = map[string]OwnershipEntry{}
	}
	return ledger, nil
}

// RecordOwnership records filePath and preHash in <stateDir>/ownership.json.
func RecordOwnership(stateDir, filePath, preHash string) error {
	return RecordOwnershipEntry(stateDir, OwnershipEntry{Path: filePath, PreHash: preHash, ManagedBy: "keepneuro"})
}

// RecordOwnershipEntry atomically upserts entry into <stateDir>/ownership.json (0600).
func RecordOwnershipEntry(stateDir string, entry OwnershipEntry) error {
	if strings.TrimSpace(stateDir) == "" {
		return errors.New("stateDir must not be empty")
	}
	if strings.TrimSpace(entry.Path) == "" {
		return errors.New("ownership entry path must not be empty")
	}
	unlock, err := AcquireLock(filepath.Join(stateDir, "ownership.lock"), 2*time.Second)
	if err != nil {
		return fmt.Errorf("acquire ownership lock: %w", err)
	}
	defer unlock()

	ledger, err := LoadOwnership(stateDir)
	if err != nil {
		return err
	}
	if entry.UpdatedAt == "" {
		entry.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	ledger.SchemaVersion = ownershipSchemaVersion
	ledger.Entries[entry.Path] = entry
	return saveOwnership(stateDir, ledger)
}

// RemoveOwnership removes filePath from <stateDir>/ownership.json atomically.
func RemoveOwnership(stateDir, filePath string) error {
	if strings.TrimSpace(stateDir) == "" {
		return errors.New("stateDir must not be empty")
	}
	unlock, err := AcquireLock(filepath.Join(stateDir, "ownership.lock"), 2*time.Second)
	if err != nil {
		return fmt.Errorf("acquire ownership lock: %w", err)
	}
	defer unlock()

	ledger, err := LoadOwnership(stateDir)
	if err != nil {
		return err
	}
	delete(ledger.Entries, filePath)
	return saveOwnership(stateDir, ledger)
}

func saveOwnership(stateDir string, ledger OwnershipLedger) error {
	data, err := json.MarshalIndent(ledger, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal ownership ledger: %w", err)
	}
	return WriteFileAtomic(filepath.Join(stateDir, "ownership.json"), append(data, '\n'), 0o600)
}
