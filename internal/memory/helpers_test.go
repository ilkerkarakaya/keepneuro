package memory

import (
	"errors"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
)

// Shorter call forms used only by the tests of this package.

// AppendRule applies fail-closed sanitization and idempotently appends a structured rule to rules.md.
func AppendRule(projectRoot, ruleText, scope, autonomy, idempotencyKey string) (string, error) {
	if strings.TrimSpace(ruleText) == "" {
		return "", errors.New("rule text must not be empty")
	}
	return WriteRecord(projectRoot, schema.MemoryRecordV2{
		Kind: "rule", Title: strings.TrimSpace(ruleText), Scope: strings.TrimSpace(scope),
		Autonomy: strings.TrimSpace(autonomy), IdempotencyKey: strings.TrimSpace(idempotencyKey),
	}, "")
}

func loadJournal(stateDir string) (autoJournal, error) {
	return loadJournalForRoot("", stateDir)
}

func saveJournal(stateDir string, j autoJournal) error {
	return saveJournalForRoot("", stateDir, j)
}

func undoAutoRule(projectRoot, absPath string, entry journalEntry) (bool, error) {
	var removed bool
	err := withMemoryLock(projectRoot, func() error {
		var rerr error
		removed, rerr = removeRuleBlockLocked(absPath, entry.RecordID, entry.IdempotencyKey, entry.ContentSHA256, true)
		return rerr
	})
	return removed, err
}
