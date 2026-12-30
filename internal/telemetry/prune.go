package telemetry

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

const (
	pruneMaxTrustBytes = 16 << 10
	pruneFreshLockAge  = 10 * time.Minute
)

// PruneCandidate describes a single orphan project state directory under <stateBase>/projects/.
type PruneCandidate struct {
	ProjectID   string `json:"project_id"`
	StateDir    string `json:"state_dir"`
	ProjectRoot string `json:"project_root,omitempty"`
	Reason      string `json:"reason"`
	Bytes       int64  `json:"bytes"`
	Removed     bool   `json:"removed"`
	rawRoot     string
}

// PruneSkipped describes a state directory intentionally preserved by safety guards.
type PruneSkipped struct {
	ProjectID string `json:"project_id"`
	Reason    string `json:"reason"`
}

// PruneReport summarizes dry-run or applied orphan state cleanup under <stateBase>/projects/.
type PruneReport struct {
	StateBase      string           `json:"state_base"`
	Apply          bool             `json:"apply"`
	Scanned        int              `json:"scanned"`
	ActiveProjects int              `json:"active_projects"`
	Candidates     []PruneCandidate `json:"candidates,omitempty"`
	Skipped        []PruneSkipped   `json:"skipped,omitempty"`
	RemovedCount   int              `json:"removed_count"`
	ReclaimBytes   int64            `json:"reclaim_bytes"`
	ReclaimedBytes int64            `json:"reclaimed_bytes"`
}

// PruneOrphanStates scans <stateBase>/projects/ for verified orphan project state directories
// whose project_root no longer exists on an accessible volume, or empty orphan directories.
// When apply is false (default), it performs a strictly read-only dry-run preview.
// Active locks, symlinks, worktree revocations, ingest/auto recovery journals, quarantined
// corrupt databases, and unreachable volumes are always preserved.
func PruneOrphanStates(stateBaseOverride string, apply bool) (PruneReport, error) {
	override := strings.TrimSpace(stateBaseOverride)
	if override == "" {
		override = strings.TrimSpace(os.Getenv("KEEPNEURO_STATE_DIR"))
	}
	stateBase, err := workspace.StateBasePath(override)
	if err != nil {
		return PruneReport{}, err
	}
	rep := PruneReport{StateBase: stateBase, Apply: apply}
	if apply {
		unlock, lerr := workspace.AcquireLock(filepath.Join(stateBase, "prune.lock"), 3*time.Second)
		if lerr != nil {
			return PruneReport{}, fmt.Errorf("acquire prune lock: %w", lerr)
		}
		defer unlock()
	}

	now := time.Now()
	// 1. Scan legacy/external <stateBase>/projects/ directories.
	projectsDir := filepath.Join(stateBase, "projects")
	pfi, err := os.Lstat(projectsDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return PruneReport{}, fmt.Errorf("stat projects state dir: %w", err)
	}
	if err == nil {
		if pfi.Mode()&os.ModeSymlink != 0 || !pfi.IsDir() {
			return PruneReport{}, fmt.Errorf("refusing non-directory or symlink projects state dir: %s", projectsDir)
		}
		entries, rerr := os.ReadDir(projectsDir)
		if rerr != nil {
			return PruneReport{}, fmt.Errorf("read projects state dir: %w", rerr)
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, ent := range entries {
			rep.Scanned++
			id := ent.Name()
			entryDir := filepath.Join(projectsDir, id)
			efi, lerr := os.Lstat(entryDir)
			if lerr != nil {
				rep.Skipped = append(rep.Skipped, PruneSkipped{ProjectID: id, Reason: "stat_error"})
				continue
			}
			if efi.Mode()&os.ModeSymlink != 0 || !efi.IsDir() {
				rep.Skipped = append(rep.Skipped, PruneSkipped{ProjectID: id, Reason: "symlink_or_non_dir"})
				continue
			}

			cand, skipReason, isActive := classifyStateDir(entryDir, id, now)
			if isActive {
				rep.ActiveProjects++
				continue
			}
			if skipReason != "" {
				rep.Skipped = append(rep.Skipped, PruneSkipped{ProjectID: id, Reason: skipReason})
				continue
			}

			cand.Bytes = dirBytesSafe(entryDir)
			rep.ReclaimBytes += cand.Bytes
			if apply {
				lifeLockPath := filepath.Join(stateBase, "locks", "lifecycle-"+id+".lock")
				unlockLife, lkErr := workspace.AcquireLock(lifeLockPath, 25*time.Millisecond)
				if lkErr != nil {
					rep.Skipped = append(rep.Skipped, PruneSkipped{ProjectID: id, Reason: "active_lock"})
					continue
				}
				reCand, reSkip, reActive := classifyStateDir(entryDir, id, time.Now())
				if reActive || reSkip != "" || !canSafelyDeleteCandidate(reCand) {
					unlockLife()
					reason := reSkip
					if reason == "" {
						reason = "recheck_blocked"
					}
					rep.Skipped = append(rep.Skipped, PruneSkipped{ProjectID: id, Reason: reason})
					continue
				}
				if remErr := os.RemoveAll(entryDir); remErr != nil {
					unlockLife()
					rep.Skipped = append(rep.Skipped, PruneSkipped{ProjectID: id, Reason: "remove_error"})
					continue
				}
				_ = workspace.RemoveTrustedProjectEntry(stateBase, reCand.rawRoot)
				unlockLife()
				cand.Removed = true
				rep.RemovedCount++
				rep.ReclaimedBytes += cand.Bytes
			}
			rep.Candidates = append(rep.Candidates, cand)
		}
	}

	// 2. Scan machine-local trusted.json + <stateBase>/meta/<id>/ for project-mode orphan records.
	if reg, exists, rerr := workspace.LoadTrustedRegistry(stateBase); rerr == nil && exists && len(reg.Projects) > 0 {
		ids := make([]string, 0, len(reg.Projects))
		for pid := range reg.Projects {
			ids = append(ids, pid)
		}
		sort.Strings(ids)
		for _, pid := range ids {
			e := reg.Projects[pid]
			if e.StateMode != string(workspace.StateModeProject) {
				continue
			}
			rep.Scanned++
			if e.Revoked {
				rep.Skipped = append(rep.Skipped, PruneSkipped{ProjectID: pid, Reason: "worktree_revocation_protected"})
				continue
			}
			root := filepath.Clean(strings.TrimSpace(e.ProjectRoot))
			if root == "" || root == "." {
				rep.Skipped = append(rep.Skipped, PruneSkipped{ProjectID: pid, Reason: "invalid_trust_record"})
				continue
			}
			if !workspace.IsVolumeAccessible(root) {
				rep.Skipped = append(rep.Skipped, PruneSkipped{ProjectID: pid, Reason: "volume_unavailable"})
				continue
			}
			if _, serr := os.Stat(root); serr == nil {
				rep.ActiveProjects++
				continue
			} else if !errors.Is(serr, os.ErrNotExist) {
				rep.Skipped = append(rep.Skipped, PruneSkipped{ProjectID: pid, Reason: "root_stat_error"})
				continue
			}
			metaDir := filepath.Join(stateBase, "meta", pid)
			if mfi, merr := os.Lstat(metaDir); merr == nil {
				if mfi.Mode()&os.ModeSymlink != 0 || !mfi.IsDir() {
					rep.Skipped = append(rep.Skipped, PruneSkipped{ProjectID: pid, Reason: "symlink_or_non_dir"})
					continue
				}
				if skip := checkMetaDirProtection(metaDir, now); skip != "" {
					rep.Skipped = append(rep.Skipped, PruneSkipped{ProjectID: pid, Reason: skip})
					continue
				}
			}
			cand := PruneCandidate{
				ProjectID:   pid,
				StateDir:    metaDir,
				ProjectRoot: sanitizeDoctorText(root),
				Reason:      "missing_root",
				rawRoot:     root,
			}
			if _, merr := os.Lstat(metaDir); merr == nil {
				cand.Bytes = dirBytesSafe(metaDir)
			}
			rep.ReclaimBytes += cand.Bytes
			if apply {
				// Serialize per-project prune strictly under lifecycle-<pid>.lock BEFORE trusted.lock
				// so a concurrently initializing project can never lose its metaDir or trust entry.
				lifeLockPath := filepath.Join(stateBase, "locks", "lifecycle-"+pid+".lock")
				unlockLife, lerr := workspace.AcquireLock(lifeLockPath, 25*time.Millisecond)
				if lerr != nil {
					rep.Skipped = append(rep.Skipped, PruneSkipped{ProjectID: pid, Reason: "active_lock"})
					continue
				}
				if !workspace.IsVolumeAccessible(root) {
					unlockLife()
					rep.Skipped = append(rep.Skipped, PruneSkipped{ProjectID: pid, Reason: "recheck_blocked"})
					continue
				}
				if _, serr := os.Stat(root); !errors.Is(serr, os.ErrNotExist) {
					unlockLife()
					rep.Skipped = append(rep.Skipped, PruneSkipped{ProjectID: pid, Reason: "recheck_blocked"})
					continue
				}
				if _, merr := os.Lstat(metaDir); merr == nil {
					if skip := checkMetaDirProtection(metaDir, now); skip != "" {
						unlockLife()
						rep.Skipped = append(rep.Skipped, PruneSkipped{ProjectID: pid, Reason: skip})
						continue
					}
				}
				removedEntry := false
				uerr := workspace.UpdateTrustedRegistry(stateBase, func(live *workspace.TrustedRegistry) error {
					cur, ok := live.Projects[pid]
					if !ok || cur.Revoked || cur.StateMode != string(workspace.StateModeProject) {
						return nil
					}
					if !workspace.SameCanonicalRoot(cur.ProjectRoot, root) || !workspace.IsVolumeAccessible(cur.ProjectRoot) {
						return nil
					}
					if _, serr := os.Stat(cur.ProjectRoot); !errors.Is(serr, os.ErrNotExist) {
						return nil
					}
					delete(live.Projects, pid)
					removedEntry = true
					return nil
				})
				if uerr != nil {
					unlockLife()
					rep.Skipped = append(rep.Skipped, PruneSkipped{ProjectID: pid, Reason: "remove_error"})
					continue
				}
				if removedEntry {
					if _, merr := os.Lstat(metaDir); merr == nil {
						if remErr := os.RemoveAll(metaDir); remErr != nil {
							unlockLife()
							rep.Skipped = append(rep.Skipped, PruneSkipped{ProjectID: pid, Reason: "remove_error"})
							continue
						}
					}
					cand.Removed = true
					rep.RemovedCount++
					rep.ReclaimedBytes += cand.Bytes
				}
				unlockLife()
			}
			rep.Candidates = append(rep.Candidates, cand)
		}
	}
	return rep, nil
}

func checkMetaDirProtection(metaDir string, now time.Time) string {
	children, err := os.ReadDir(metaDir)
	if err != nil {
		return "read_error"
	}
	for _, ch := range children {
		if ch.Type()&os.ModeSymlink != 0 {
			return "contains_symlink"
		}
		low := strings.ToLower(ch.Name())
		switch {
		case low == "ingest-tx.json":
			return "ingest_recovery_protected"
		case low == "migrate-backups":
			return "migrate_backups_protected"
		case strings.Contains(low, ".corrupt-"):
			return "corrupt_quarantine_protected"
		case strings.HasSuffix(low, ".lock"):
			if info, ierr := ch.Info(); ierr != nil || now.Sub(info.ModTime()) < pruneFreshLockAge {
				return "active_lock"
			}
		}
	}
	return ""
}

func classifyStateDir(entryDir, id string, now time.Time) (PruneCandidate, string, bool) {
	children, err := os.ReadDir(entryDir)
	if err != nil {
		return PruneCandidate{}, "read_error", false
	}
	hasTrust := false
	hasNonLockArtifact := false
	for _, ch := range children {
		name := ch.Name()
		low := strings.ToLower(name)
		if ch.Type()&os.ModeSymlink != 0 {
			return PruneCandidate{}, "contains_symlink", false
		}
		switch {
		case low == "revoked.json", low == "worktree-revoked.json":
			return PruneCandidate{}, "worktree_revocation_protected", false
		case low == "ingest-tx.json":
			return PruneCandidate{}, "ingest_recovery_protected", false
		case low == "auto-journal.json":
			return PruneCandidate{}, "auto_journal_protected", false
		case strings.Contains(low, ".corrupt-"):
			return PruneCandidate{}, "corrupt_quarantine_protected", false
		case strings.HasSuffix(low, ".lock"):
			if info, ierr := ch.Info(); ierr != nil || now.Sub(info.ModTime()) < pruneFreshLockAge {
				return PruneCandidate{}, "active_lock", false
			}
		case low == "trust.json":
			hasTrust = true
			hasNonLockArtifact = true
		default:
			hasNonLockArtifact = true
		}
	}

	if !hasTrust {
		if hasNonLockArtifact {
			return PruneCandidate{}, "untrusted_state_preserved", false
		}
		return PruneCandidate{
			ProjectID: id,
			StateDir:  entryDir,
			Reason:    "empty_orphan",
		}, "", false
	}

	trustPath := filepath.Join(entryDir, "trust.json")
	tfi, err := os.Lstat(trustPath)
	if err != nil || tfi.Mode()&os.ModeSymlink != 0 || !tfi.Mode().IsRegular() || tfi.Size() > pruneMaxTrustBytes {
		return PruneCandidate{}, "invalid_trust_record", false
	}
	raw, err := os.ReadFile(trustPath)
	if err != nil {
		return PruneCandidate{}, "invalid_trust_record", false
	}
	var tr struct {
		SchemaVersion int    `json:"schema_version"`
		ProjectRoot   string `json:"project_root"`
		ProjectID     string `json:"project_id"`
		Revoked       bool   `json:"revoked"`
	}
	if err := json.Unmarshal(raw, &tr); err != nil || strings.TrimSpace(tr.ProjectRoot) == "" {
		return PruneCandidate{}, "invalid_trust_record", false
	}
	if tr.Revoked {
		return PruneCandidate{}, "worktree_revocation_protected", false
	}
	if tr.ProjectID != "" && !strings.EqualFold(strings.TrimSpace(tr.ProjectID), id) {
		return PruneCandidate{}, "project_id_mismatch", false
	}
	root := filepath.Clean(tr.ProjectRoot)
	if !isVolumeAccessible(root) {
		return PruneCandidate{}, "volume_unavailable", false
	}
	if _, serr := os.Stat(root); serr == nil {
		return PruneCandidate{}, "", true
	} else if !errors.Is(serr, os.ErrNotExist) {
		return PruneCandidate{}, "root_stat_error", false
	}
	return PruneCandidate{
		ProjectID:   id,
		StateDir:    entryDir,
		ProjectRoot: sanitizeDoctorText(root),
		Reason:      "missing_root",
		rawRoot:     root,
	}, "", false
}

func canSafelyDeleteCandidate(c PruneCandidate) bool {
	efi, err := os.Lstat(c.StateDir)
	if err != nil || efi.Mode()&os.ModeSymlink != 0 || !efi.IsDir() {
		return false
	}
	if c.Reason == "missing_root" {
		checkRoot := c.rawRoot
		if checkRoot == "" {
			checkRoot = c.ProjectRoot
		}
		if checkRoot == "" || !isVolumeAccessible(checkRoot) {
			return false
		}
		if _, serr := os.Stat(checkRoot); !errors.Is(serr, os.ErrNotExist) {
			return false
		}
	}
	return true
}

func isVolumeAccessible(path string) bool {
	return workspace.IsVolumeAccessible(path)
}

func dirBytesSafe(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			if info, ierr := d.Info(); ierr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}
