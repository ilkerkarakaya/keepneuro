package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
	"gopkg.in/yaml.v3"
)

var (
	// ErrRecordNotFound is returned when an exact record ID does not exist.
	ErrRecordNotFound = errors.New("memory record not found")
	// ErrSupersedeCycle is returned when a supersede link would introduce a cycle.
	ErrSupersedeCycle = errors.New("supersede cycle detected")
	// ErrPreconditionFailed is returned when a target record changed on disk before mutation.
	ErrPreconditionFailed = errors.New("record modified concurrently")
)

// SimilarityWarning reports two active memory records exceeding the Jaccard similarity threshold.
type SimilarityWarning struct {
	RecordAID   string  `json:"record_a_id"`
	RecordAPath string  `json:"record_a_path"`
	RecordBID   string  `json:"record_b_id"`
	RecordBPath string  `json:"record_b_path"`
	Similarity  float64 `json:"similarity"`
}

// ValidateSupersedeTarget verifies before creating a replacement record that oldID exists,
// resolves strictly to a non-symlink regular file under brain/memory/, and has valid parseable
// frontmatter or rule metadata so invalid targets fail fast without needing rollback.
func ValidateSupersedeTarget(projectRoot, oldID string) error {
	if strings.TrimSpace(oldID) == "" {
		return errors.New("oldID must not be empty")
	}
	return withMemoryLock(projectRoot, func() error {
		recs, err := LoadRecords(projectRoot)
		if err != nil {
			return err
		}
		for _, r := range recs {
			if r.Record.ID != oldID {
				continue
			}
			abs, err := safeMemoryPath(projectRoot, r.RelPath)
			if err != nil {
				return err
			}
			raw, err := os.ReadFile(abs)
			if err != nil {
				return err
			}
			if schema.IsAnyBrainRulesPath(r.RelPath) {
				for _, b := range parseRuleBlocks(string(raw)) {
					if b.rec.ID == oldID {
						return nil
					}
				}
				return fmt.Errorf("%w: %s", ErrRecordNotFound, oldID)
			}
			if _, _, ok := splitFrontmatter(raw); !ok {
				return fmt.Errorf("record %q: record missing YAML frontmatter", r.RelPath)
			}
			return nil
		}
		return fmt.Errorf("%w: %s", ErrRecordNotFound, oldID)
	})
}

// SupersedeExact marks oldID as superseded by newID after verifying both exact IDs exist
// and no cycle is created. Frontmatter or rule metadata is updated atomically while preserving body verbatim.
func SupersedeExact(projectRoot, oldID, newID string) error {
	return SupersedeExactAt(projectRoot, oldID, newID, time.Now().UTC().Format(time.RFC3339))
}

// renderSupersededMarkdownRecord deterministically produces the exact post-supersede Markdown bytes
// for a frontmatter-backed memory file using updatedAt, allowing callers to pre-compute PostSHA256
// BEFORE mutating disk.
func renderSupersededMarkdownRecord(raw []byte, fallback schema.MemoryRecordV2, newID, updatedAt string) ([]byte, error) {
	fmBytes, tail, ok := splitFrontmatter(raw)
	if !ok {
		return nil, errors.New("record missing YAML frontmatter")
	}
	rec := fallback
	if err := yaml.Unmarshal(fmBytes, &rec); err != nil {
		return nil, err
	}
	rec.Status, rec.SupersededBy, rec.UpdatedAt = "superseded", newID, updatedAt
	updatedFM, err := yaml.Marshal(rec)
	if err != nil {
		return nil, err
	}
	return append(append([]byte("---\n"), updatedFM...), tail...), nil
}

// SupersedeExactAt marks oldID as superseded by newID using the caller-supplied RFC3339 timestamp
// so journal pre-computation and crash-recovery replays produce byte-identical output.
func SupersedeExactAt(projectRoot, oldID, newID, now string) error {
	_, err := SupersedeCheckedAt(projectRoot, oldID, newID, now, "")
	return err
}

// SupersedeCheckedAt atomically marks oldID as superseded by newID using timestamp now,
// refusing to mutate if expectedPreSHA is non-empty and the current file digest no longer matches.
// Returns the exact SHA-256 of the bytes written by KeepNeuro (never re-reading disk after write).
func SupersedeCheckedAt(projectRoot, oldID, newID, now, expectedPreSHA string) (string, error) {
	if oldID == "" || newID == "" || oldID == newID {
		return "", errors.New("oldID and newID must be non-empty and distinct")
	}
	if strings.TrimSpace(now) == "" {
		now = time.Now().UTC().Format(time.RFC3339)
	}
	var writtenSHA string
	err := withMemoryLock(projectRoot, func() error {
		recs, err := LoadRecords(projectRoot)
		if err != nil {
			return err
		}
		byID := make(map[string]StoredRecord, len(recs))
		for _, r := range recs {
			if r.Record.ID != "" {
				byID[r.Record.ID] = r
			}
		}
		oldRec, okOld := byID[oldID]
		if !okOld {
			return fmt.Errorf("%w: %s", ErrRecordNotFound, oldID)
		}
		if _, okNew := byID[newID]; !okNew {
			return fmt.Errorf("%w: %s", ErrRecordNotFound, newID)
		}
		for cur, steps := newID, 0; cur != "" && steps <= len(byID); steps++ {
			if cur == oldID {
				return fmt.Errorf("%w: %s -> %s", ErrSupersedeCycle, oldID, newID)
			}
			cur = byID[cur].Record.SupersededBy
		}
		abs, err := safeMemoryPath(projectRoot, oldRec.RelPath)
		if err != nil {
			return err
		}
		perm := existingFilePerm(abs)
		if schema.IsAnyBrainRulesPath(oldRec.RelPath) {
			raw, err := os.ReadFile(abs)
			if err != nil {
				return err
			}
			if expectedPreSHA != "" && sha256Hex(string(raw)) != expectedPreSHA {
				return fmt.Errorf("%w: %s", ErrPreconditionFailed, oldRec.RelPath)
			}
			content := string(raw)
			for _, b := range parseRuleBlocks(content) {
				if b.rec.ID != oldID {
					continue
				}
				b.rec.Status, b.rec.SupersededBy, b.rec.UpdatedAt = "superseded", newID, now
				meta, err := json.Marshal(b.rec)
				if err != nil {
					return err
				}
				next := content[:b.metaStart] + string(meta) + content[b.metaEnd:]
				if err := workspace.WriteFileAtomic(abs, []byte(next), perm); err != nil {
					return err
				}
				writtenSHA = sha256Hex(next)
				return nil
			}
			return fmt.Errorf("%w: %s", ErrRecordNotFound, oldID)
		}
		raw, err := os.ReadFile(abs)
		if err != nil {
			return err
		}
		if expectedPreSHA != "" && sha256Hex(string(raw)) != expectedPreSHA {
			return fmt.Errorf("%w: %s", ErrPreconditionFailed, oldRec.RelPath)
		}
		rendered, err := renderSupersededMarkdownRecord(raw, oldRec.Record, newID, now)
		if err != nil {
			return fmt.Errorf("record %q: %w", oldRec.RelPath, err)
		}
		if err := workspace.WriteFileAtomic(abs, rendered, perm); err != nil {
			return err
		}
		writtenSHA = sha256Hex(string(rendered))
		return nil
	})
	return writtenSHA, err
}

// FindSimilarWarnings computes token Jaccard similarity across active brain/memory/ records
// and returns warnings for pairs at or above threshold (default 0.65). Read-only; never mutates.
func FindSimilarWarnings(projectRoot string, threshold float64) ([]SimilarityWarning, error) {
	if threshold <= 0 {
		threshold = 0.65
	}
	recs, err := LoadRecords(projectRoot)
	if err != nil {
		return nil, err
	}
	var active []StoredRecord
	var sets []map[string]struct{}
	for _, r := range recs {
		if st := strings.ToLower(strings.TrimSpace(r.Record.Status)); st == "" || st == "active" {
			active = append(active, r)
			sets = append(sets, tokenizeSet(r.Record.Title+" "+r.Body))
		}
	}
	var out []SimilarityWarning
	for i := 0; i < len(active); i++ {
		for j := i + 1; j < len(active); j++ {
			if sim := jaccard(sets[i], sets[j]); sim >= threshold {
				out = append(out, SimilarityWarning{active[i].Record.ID, active[i].RelPath, active[j].Record.ID, active[j].RelPath, sim})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Similarity != out[j].Similarity {
			return out[i].Similarity > out[j].Similarity
		}
		return out[i].RecordAID+out[i].RecordBID < out[j].RecordAID+out[j].RecordBID
	})
	return out, nil
}

func tokenizeSet(s string) map[string]struct{} {
	set := map[string]struct{}{}
	for _, tok := range strings.FieldsFunc(foldRuleText(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if len(tok) >= 2 {
			set[tok] = struct{}{}
		}
	}
	return set
}

func jaccard(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for k := range a {
		if _, ok := b[k]; ok {
			inter++
		}
	}
	return float64(inter) / float64(len(a)+len(b)-inter)
}
