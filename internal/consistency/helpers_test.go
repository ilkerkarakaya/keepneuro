package consistency

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

// Shorter call forms used only by the tests of this package.

// ApplyIngestBatch accepts EITHER a legacy single IngestApplyPayload object OR a batch
// IngestBatchApplyPayload ({"schema_version":2,"items":[...]}).
func ApplyIngestBatch(projectRoot string, payload []byte) ([]string, error) {
	return ApplyIngestBatchLocked(projectRoot, "", payload)
}

// ApplyIngestBatchLocked executes ApplyIngestBatch serialized by canonical lock order
// (project lifecycle.lock -> <stateDir>/ingest.lock) with a project-bound durable recovery
// journal (<stateDir>/ingest-tx.json), explicit commit boundary, post-hash guarded rollback,
// and surfaced rollback errors.
func ApplyIngestBatchLocked(projectRoot, stateDir string, payload []byte) ([]string, error) {
	detailed, err := ApplyIngestBatchLockedDetailed(projectRoot, stateDir, payload)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(detailed))
	for i, t := range detailed {
		out[i] = t.AbsPath
	}
	return out, nil
}

// ApplyIngestBatchLockedDetailed acquires project lifecycle.lock, runs ApplyIngestBatchPreLockedDetailed,
// and returns each written target along with its exact plan-time SHA-256 digest.
func ApplyIngestBatchLockedDetailed(projectRoot, stateDir string, payload []byte) ([]AppliedIngestTarget, error) {
	resolvedRoot, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve project root: %w", err)
	}
	if strings.TrimSpace(stateDir) != "" {
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			return nil, fmt.Errorf("create ingest state dir: %w", err)
		}
		unlockLife, lerr := workspace.AcquireProjectLifecycleLock(stateDir, resolvedRoot)
		if lerr != nil {
			return nil, fmt.Errorf("acquire project lifecycle lock: %w", lerr)
		}
		defer unlockLife()
	}
	return ApplyIngestBatchPreLockedDetailed(resolvedRoot, stateDir, payload)
}

// ApplyIngestBatchPreLockedDetailed executes ApplyIngestBatch while the caller already holds
// project lifecycle.lock (for example, `kn ingest --apply` keeping lifecycle.lock held across
// both wiki file publication and incremental index verification against concurrent `deinit`).
func ApplyIngestBatchPreLockedDetailed(projectRoot, stateDir string, payload []byte) ([]AppliedIngestTarget, error) {
	return ApplyIngestWithReplacement(projectRoot, stateDir, payload, "")
}

// ApplyIngestResult validates evidence + brain/wiki containment + fail-closed sanitization, then writes atomically.
func ApplyIngestResult(projectRoot string, payload []byte) (string, error) {
	applied, err := ApplyIngestResultDetailed(projectRoot, payload)
	if err != nil {
		return "", err
	}
	return applied.AbsPath, nil
}

// ApplyIngestResultDetailed validates evidence + brain/wiki containment + fail-closed sanitization,
// writes the wiki file atomically, and returns its exact plan-time written SHA-256.
func ApplyIngestResultDetailed(projectRoot string, payload []byte) (AppliedIngestTarget, error) {
	var envelope struct {
		Items json.RawMessage `json:"items"`
	}
	if json.Unmarshal(payload, &envelope) != nil || envelope.Items != nil {
		return AppliedIngestTarget{}, errors.New("expected a single ingest item")
	}
	written, err := ApplyIngestBatchPreLockedDetailed(projectRoot, "", payload)
	if err != nil {
		return AppliedIngestTarget{}, err
	}
	return written[0], nil
}

// PrepareDeepPackage builds an LLM-free bounded JSON package of up to 3 candidate pairs (<= 1500 tokens).
func PrepareDeepPackage(ctx context.Context, store *index.Store, maxPairs, maxTokens int) (DeepPackage, error) {
	return PrepareDeepPackageWithOverlay(ctx, store, maxPairs, maxTokens, nil)
}
