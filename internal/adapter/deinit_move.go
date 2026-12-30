package adapter

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func isHookOrBlockFile(rel string) bool {
	switch rel {
	case ".claude/settings.local.json", ".codex/hooks.json", ".agents/hooks.json", ".codex/config.toml", "AGENTS.md":
		return true
	}
	return false
}

// Keep the existing |post= suffix readable by older versions. An empty PreHash
// alone cannot prove creation: re-init also clears it on a user edit.
func bindManagedFile(marker, abs string, created bool) string {
	id, err := workspace.FileIdentity(abs)
	if err != nil || id == "" {
		return marker
	}
	if created {
		return marker + "|created=" + id
	}
	return marker + "|original=" + id
}

// Editors often replace a file instead of writing in place. A changed identity
// therefore only withholds deletion. Managed hooks and blocks are always
// stripped, so deinit cannot leave commands behind that call a removed tool.
func ownsIntegration(entry workspace.OwnershipEntry, rel, abs string) bool {
	if entry.ManagedBy != keepNeuroTag || entry.Path != rel {
		return false
	}
	marker, _, _ := strings.Cut(entry.BlockMarker, "|post=")
	_, recorded, bound := strings.Cut(marker, "|created=")
	if !bound {
		_, recorded, bound = strings.Cut(marker, "|original=")
	}
	if !bound {
		return true
	}
	id, err := workspace.FileIdentity(abs)
	return err == nil && id != "" && recorded == id
}

func matchesManagedFile(entry workspace.OwnershipEntry, rel, abs, hash string) bool {
	binding := "|original="
	if entry.PreHash == "" {
		binding = "|created="
	}
	marker, post, ok := strings.Cut(entry.BlockMarker, "|post=")
	return ok && hash != "" && post == hash && strings.Contains(marker, binding) && ownsIntegration(entry, rel, abs)
}

// A rename changes ProjectID but preserves the directory and file identities.
// Consult only machine-local metadata. Never inherit trust, runtime state, or
// ownership from paths or hook contents supplied by the project.
type movedOwnership struct {
	dir    string
	ledger workspace.OwnershipLedger
}

func findMovedOwnership(ps workspace.ProjectState, dirID string) movedOwnership {
	reg, ok, err := workspace.LoadTrustedRegistry(ps.StateBase)
	if err != nil || !ok || dirID == "" {
		return movedOwnership{}
	}
	var subdir, projectID string
	for id, prev := range reg.Projects {
		if prev.DirID != dirID || id == ps.ProjectID {
			continue
		}
		if projectID != "" || prev.Revoked || prev.InheritedFrom != "" || prev.SchemaVersion != reg.SchemaVersion ||
			prev.ProjectID != id || prev.ProjectRoot == "" || id != workspace.ProjectID(prev.ProjectRoot) {
			return movedOwnership{}
		}
		switch prev.StateMode {
		case string(workspace.StateModeExternal):
			subdir = "projects"
		case string(workspace.StateModeProject):
			subdir = "meta"
		default:
			return movedOwnership{}
		}
		projectID = id
	}
	if projectID == "" || workspace.VerifyNoSymlinkChain(ps.StateBase, false, subdir, projectID, "ownership.json") != nil {
		return movedOwnership{}
	}
	dir := filepath.Join(ps.StateBase, subdir, projectID)
	if fi, err := os.Lstat(filepath.Join(dir, "ownership.json")); err != nil || !fi.Mode().IsRegular() {
		return movedOwnership{}
	}
	ledger, err := workspace.LoadOwnership(dir)
	if err != nil || ledger.SchemaVersion != 2 {
		return movedOwnership{}
	}
	return movedOwnership{dir: dir, ledger: ledger}
}

// Seed only the entry about to be rewritten. The normal init transaction
// publishes it with the new file identity after the checked atomic write.
func (m movedOwnership) recoverEntry(metaDir string, ledger *workspace.OwnershipLedger, rel, abs, hash string) error {
	entry, ok := m.ledger.Entries[rel]
	if !ok || !matchesManagedFile(entry, rel, abs, hash) {
		return nil
	}
	if entry.PreHash != "" {
		raw, ok := readInitBackup(m.dir, entry.PreHash)
		if !ok {
			return nil
		}
		if _, err := savePreBackupSnapshot(metaDir, ledger, rel, true, raw); err != nil {
			return err
		}
	}
	ledger.Entries[rel] = entry
	return nil
}

func readInitBackup(dir, hash string) ([]byte, bool) {
	if len(hash) != 64 {
		return nil, false
	}
	if _, err := hex.DecodeString(hash); err != nil {
		return nil, false
	}
	name := hash + ".bak"
	if workspace.VerifyNoSymlinkChain(dir, false, initBackupsDir, name) != nil {
		return nil, false
	}
	p := filepath.Join(dir, initBackupsDir, name)
	if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
		return nil, false
	}
	raw, err := os.ReadFile(p)
	return raw, err == nil && sha256Bytes(raw) == hash
}

// An empty action means strip just the managed content and keep the file.
// Only an unedited file with a positive creation record may be unlinked.
func cleanEmptyIntegration(canonRoot, abs string, entry workspace.OwnershipEntry, raw []byte, apply bool) (string, error) {
	hash := sha256Bytes(raw)
	if entry.PreHash != "" || !matchesManagedFile(entry, entry.Path, abs, hash) {
		return "", nil
	}
	if apply {
		root, err := os.OpenRoot(canonRoot)
		if err != nil {
			return "", err
		}
		defer root.Close()
		preserved, err := workspace.RemoveVerifiedFileInRoot(root, canonRoot, entry.Path, hash, int64(len(raw)))
		if err != nil {
			return "", err
		}
		if preserved {
			return "conflict", nil
		}
	}
	return "remove", nil
}
