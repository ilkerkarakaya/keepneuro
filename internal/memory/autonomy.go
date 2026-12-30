package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

// ErrNothingToUndo is returned by UndoLastAuto when no auto-written entries remain.
var ErrNothingToUndo = errors.New("no auto-written memory entry to undo")

// SkipReason explains why an autonomy candidate was rejected by the 6-lock firewall.
type SkipReason struct {
	EventKey string `json:"event_key"`
	Kind     string `json:"kind"`
	Reason   string `json:"reason"`
}

// ProcessResult summarizes auto-written records, all disk-mutated memory paths
// (including reconciled pending/undo files and superseded prior ADRs), and rejected
// candidates for a session batch.
type ProcessResult struct {
	Written []string     `json:"written"`
	Touched []string     `json:"touched,omitempty"`
	Skipped []SkipReason `json:"skipped"`
}

type supersededSnapshot struct {
	RecordID   string `json:"record_id"`
	RelPath    string `json:"rel_path"`
	PreRaw     []byte `json:"pre_raw"`
	PreSHA256  string `json:"pre_sha256,omitempty"`
	PostSHA256 string `json:"post_sha256"`
}

type journalEntry struct {
	SessionID      string               `json:"session_id"`
	Kind           string               `json:"kind"`
	RelPath        string               `json:"rel_path"`
	RecordID       string               `json:"record_id"`
	IdempotencyKey string               `json:"idempotency_key"`
	ContentSHA256  string               `json:"content_sha256,omitempty"`
	CreatedAt      string               `json:"created_at"`
	Superseded     []supersededSnapshot `json:"superseded,omitempty"`
}

type autoJournal struct {
	SchemaVersion int               `json:"schema_version"`
	Revision      uint64            `json:"revision,omitempty"`
	SessionCounts map[string]int    `json:"session_counts"`
	WrittenKeys   map[string]string `json:"written_keys"`
	Pending       *journalEntry     `json:"pending,omitempty"`
	PendingUndo   *journalEntry     `json:"pending_undo,omitempty"`
	Entries       []journalEntry    `json:"entries"`
}

type testKey struct{ session, command, cwd, testID string }
type autoCandidate struct {
	eventKey, session string
	rec               schema.MemoryRecordV2
	body              string
}

var (
	adrLstatFn        = os.Lstat
	turkishFold       = strings.NewReplacer("İ", "i", "I", "i", "ı", "i", "Ö", "o", "ö", "o", "Ü", "u", "ü", "u", "Ş", "s", "ş", "s", "Ç", "c", "ç", "c", "Ğ", "g", "ğ", "g")
	autonomyRegexOnce sync.Once
	quotedRuleRe      *regexp.Regexp
	ruleContextRe     *regexp.Regexp
	temporaryRuleRe   *regexp.Regexp
	ambiguousRuleRe   *regexp.Regexp
	imperativeRuleRe  *regexp.Regexp
	reportedRuleRe    *regexp.Regexp
	textTaskRe        *regexp.Regexp
	intentRe          *regexp.Regexp
	madrNumberedRe    *regexp.Regexp
	scopePhrases      = []string{
		"in this repo", "in this repository", "in this project", "for this repo", "for this project",
		"for this codebase", "in this codebase", "project rule", "repo rule",
		"bu projede", "bu repoda", "bu kod tabaninda", "proje kurali", "repo kurali",
	}
)

func initAutonomyRegexes() {
	autonomyRegexOnce.Do(func() {
		quotedRuleRe = regexp.MustCompile("(?m)[\"“”‘«»`]|~~~|(?:^|[\\s(\\[{])'")
		ruleContextRe = regexp.MustCompile(`^(?:[-+*•]|\d+[.)]) |\b(?:rule|kural|system|sistem|assistant|developer|user)\s*:|^\[(?:system|assistant|developer|user)\]`)
		intentRe = regexp.MustCompile(`\b(?:always|never|must|her zaman|asla|zorunlu)\b`)
		temporaryRuleRe = regexp.MustCompile(`\b(?:today|tonight|tomorrow|temporarily|now|once|until|(?:this|next) (?:time|session|turn|task|run|week|pr|commit|branch|sprint|release)|` +
			`bugun|yarin|simdilik|gecici olarak|su an|tek sefer\w*|bu (?:kez|sefer|defa|oturum|gorev|hafta|teslimat|surum|dal|sprint)\w*)\b`)
		ambiguousRuleRe = regexp.MustCompile(`\b(?:and|or|but|then|maybe|perhaps|never mind|(?:always|never) \w+ing|must (?:we|i|you)|` +
			`ve|veya|ama|ancak|belki|acaba|demiyorum|mi|mu)\b`)
		// A bare imperative can express a standing instruction without a modal.
		// English commands lead with a verb, Turkish commands typically end with one.
		imperativeRuleRe = regexp.MustCompile(`^(?:use|run|keep|avoid|prefer|require|check|validate|verify|format|write|do not) |` +
			` (?:kullan|calistir|yap|et|yaz|uygula|ekle|koru|kacin)(?:ma|me)?$`)
		reportedRuleRe = regexp.MustCompile(`\b(?:says?|said|states?|claims?|thinks?|that|if|when|why|how)\b`)
		// A line that hands over text to work on makes the next line sample text.
		textTaskRe = regexp.MustCompile(`\b(?:translat|summari[sz]|rewrit|rephras|paraphras|proofread|example|sample|following|below|` +
			`cevir|tercume|ozetle|ornek|asagida|su (?:metn|cumle|satir))`)
		madrNumberedRe = regexp.MustCompile(`^\d{3,4}-`)
	})
}

// ProcessSessionEvents applies the 6-lock deterministic zero-LLM evidence firewall to
// normalized session events and persists eligible auto memory records under lock.
func ProcessSessionEvents(projectRoot, stateDir string, events []schema.EventV2, cfg schema.Config) (ProcessResult, error) {
	initAutonomyRegexes()
	if strings.TrimSpace(projectRoot) == "" || strings.TrimSpace(stateDir) == "" {
		return ProcessResult{}, errors.New("projectRoot and stateDir must not be empty")
	}
	if cfg.Off || strings.ToLower(strings.TrimSpace(cfg.Autonomy)) != "auto" {
		return ProcessResult{}, nil
	}
	maxAuto := cfg.MaxAutoPerSession
	if maxAuto < 0 {
		maxAuto = 3
	}
	if maxAuto == 0 {
		return ProcessResult{}, nil
	}
	unlock, err := workspace.AcquireLock(filepath.Join(stateDir, "memory-auto.lock"), 2*time.Second)
	if err != nil {
		return ProcessResult{}, err
	}
	defer unlock()
	journal, err := loadJournalForRoot(projectRoot, stateDir)
	if err != nil {
		return ProcessResult{}, err
	}
	recs, err := LoadRecords(projectRoot)
	if err != nil {
		return ProcessResult{}, err
	}
	var res ProcessResult
	touchedSeen := map[string]struct{}{}
	addTouched := func(paths ...string) {
		for _, p := range paths {
			if p == "" {
				continue
			}
			if _, ok := touchedSeen[p]; ok {
				continue
			}
			touchedSeen[p] = struct{}{}
			res.Touched = append(res.Touched, p)
		}
	}
	// Recovery may change memory files. Ordinary replay has no recovery
	// work, so avoid walking and parsing the same tree twice under lock.
	recovering := journal.Pending != nil || journal.PendingUndo != nil
	reconciledAuto, rerr := reconcilePendingAutoJournal(projectRoot, stateDir, &journal, recs)
	addTouched(reconciledAuto...)
	if rerr != nil {
		return res, fmt.Errorf("reconcile pending auto journal: %w", rerr)
	}
	reconciledUndo, uerr := reconcilePendingUndo(projectRoot, stateDir, &journal)
	addTouched(reconciledUndo...)
	if uerr != nil {
		return res, fmt.Errorf("reconcile pending auto undo: %w", uerr)
	}
	if recovering {
		recs, err = LoadRecords(projectRoot)
		if err != nil {
			return res, err
		}
	}
	existingKeys := make(map[string]bool, len(recs))
	for _, r := range recs {
		if r.Record.IdempotencyKey != "" {
			existingKeys[r.Record.IdempotencyKey] = true
		}
	}

	type failState struct {
		edited     []string
		errSummary string
	}
	fails := map[testKey]*failState{}
	skip := func(ek, kind, reason string) { res.Skipped = append(res.Skipped, SkipReason{ek, kind, reason}) }
	commit := func(c autoCandidate) error {
		if err := sanitizeRecord(&c.rec, &c.body); err != nil {
			skip(c.eventKey, c.rec.Kind, "security_blocked")
			return nil
		}
		// If an auto-ADR was reverted back to a previously superseded version (V1 -> V2 -> V1),
		// a different active auto-ADR for the same source path exists on disk. Chain the
		// idempotency key with the currently active ADR ID(s) so the revert writes a fresh active
		// decision and supersedes V2 cleanly, while remaining idempotent on replays of the
		// reverted content.
		if c.rec.Kind == "decision" && len(c.rec.Evidence) >= 1 && c.rec.Evidence[0].Path != "" {
			adrPath := c.rec.Evidence[0].Path
			candEvKey := canonicalEvidenceKey(c.rec.Evidence, c.rec.EvidenceHashes)
			var activeOtherIDs []string
			activeSameKey := ""
			for _, r := range recs {
				if r.Record.Kind != "decision" || r.Record.Autonomy != "auto" {
					continue
				}
				st := strings.ToLower(strings.TrimSpace(r.Record.Status))
				if st != "" && st != "active" {
					continue
				}
				if r.Record.IdempotencyKey == c.rec.IdempotencyKey {
					activeSameKey = r.Record.IdempotencyKey
					break
				}
				if len(r.Record.Evidence) >= 1 && r.Record.Evidence[0].Path == adrPath {
					if r.Record.Title == c.rec.Title && canonicalEvidenceKey(r.Record.Evidence, r.Record.EvidenceHashes) == candEvKey {
						activeSameKey = r.Record.IdempotencyKey
						break
					}
					activeOtherIDs = append(activeOtherIDs, r.Record.ID)
				}
			}
			if activeSameKey != "" {
				c.rec.IdempotencyKey = activeSameKey
			} else if len(activeOtherIDs) > 0 {
				slices.Sort(activeOtherIDs)
				c.rec.IdempotencyKey = sha256Hex(c.rec.IdempotencyKey + "\x00revert_over:" + strings.Join(activeOtherIDs, ","))
			}
		}
		if existingRel := journal.WrittenKeys[c.rec.IdempotencyKey]; existingRel != "" || existingKeys[c.rec.IdempotencyKey] {
			// A prior run may have crashed AFTER committing auto-journal.json and BEFORE updating
			// index.sqlite3 / consuming pending-events.jsonl. Surface the existing record and any
			// superseded prior ADRs in res.Touched so incremental SyncPaths still refreshes them.
			if existingRel != "" {
				addTouched(existingRel)
			}
			for _, e := range journal.Entries {
				if e.IdempotencyKey == c.rec.IdempotencyKey {
					addTouched(e.RelPath)
					for _, snap := range e.Superseded {
						addTouched(snap.RelPath)
					}
				}
			}
			for _, r := range recs {
				if r.Record.IdempotencyKey == c.rec.IdempotencyKey {
					addTouched(r.RelPath)
				}
			}
			skip(c.eventKey, c.rec.Kind, "duplicate_idempotency_key")
			return nil
		}
		if journal.SessionCounts[c.session] >= maxAuto {
			skip(c.eventKey, c.rec.Kind, "session_cap_reached")
			return nil
		}
		now := time.Now().UTC().Format(time.RFC3339)
		c.rec.SchemaVersion = schema.SchemaVersion
		c.rec.Kind = strings.ToLower(strings.TrimSpace(c.rec.Kind))
		c.rec.Status = defaultStr(c.rec.Status, "active")
		c.rec.Autonomy = "auto"
		c.rec.CreatedAt = defaultStr(c.rec.CreatedAt, now)
		c.rec.UpdatedAt = defaultStr(c.rec.UpdatedAt, c.rec.CreatedAt)
		c.rec.ID = defaultStr(c.rec.ID, c.rec.Kind+"-"+sha256Hex(c.rec.IdempotencyKey)[:8])
		populateEvidenceHashes(projectRoot, &c.rec)

		// Pre-compute the exact byte SHA-256 and persist a Write-Ahead Pending intent in
		// auto-journal.json BEFORE mutating brain/memory/ so a crash between disk write and
		// final journal commit preserves original hash, session cap, and order (never
		// treating post-crash user edits as auto-written content).
		var expectedSHA string
		if c.rec.Kind == "rule" {
			ruleRec := c.rec
			text := strings.Join(strings.Fields(defaultStr(c.body, ruleRec.Title)), " ")
			ruleRec.Scope = strings.Join(strings.Fields(ruleRec.Scope), " ")
			ruleRec.Title = strings.Join(strings.Fields(defaultStr(ruleRec.Title, text)), " ")
			block, ferr := formatRuleBlock(ruleRec, text)
			if ferr != nil {
				return ferr
			}
			expectedSHA = sha256Hex(block)
		} else {
			rendered, rerr := renderMarkdownRecord(c.rec, c.body)
			if rerr != nil {
				return rerr
			}
			expectedSHA = sha256Hex(rendered)
		}
		// Pre-snapshot any prior active auto ADRs that will be superseded BEFORE mutating ANY file on disk,
		// so a crash between WriteRecordWithStatus / SupersedeExact and final journal commit can be cleanly
		// reconciled or rolled back without losing prior ADR bytes.
		var plannedSupersede []supersededSnapshot
		if c.rec.Kind == "decision" && len(c.rec.Evidence) >= 1 && c.rec.Evidence[0].Path != "" {
			adrPath := c.rec.Evidence[0].Path
			for _, prev := range recs {
				if prev.Record.Kind != "decision" || prev.Record.Autonomy != "auto" || prev.Record.ID == c.rec.ID {
					continue
				}
				st := strings.ToLower(strings.TrimSpace(prev.Record.Status))
				if st != "" && st != "active" {
					continue
				}
				if len(prev.Record.Evidence) >= 1 && prev.Record.Evidence[0].Path == adrPath {
					absPrev, aerr := safeMemoryPath(projectRoot, prev.RelPath)
					if aerr != nil {
						return aerr
					}
					preRaw, rerr := os.ReadFile(absPrev)
					if rerr != nil {
						return rerr
					}
					expectedPostRaw, perr := renderSupersededMarkdownRecord(preRaw, prev.Record, c.rec.ID, c.rec.CreatedAt)
					if perr != nil {
						return perr
					}
					plannedSupersede = append(plannedSupersede, supersededSnapshot{
						RecordID:   prev.Record.ID,
						RelPath:    prev.RelPath,
						PreRaw:     preRaw,
						PreSHA256:  sha256Hex(string(preRaw)),
						PostSHA256: sha256Hex(string(expectedPostRaw)),
					})
				}
			}
		}

		journal.Pending = &journalEntry{
			SessionID:      c.session,
			Kind:           c.rec.Kind,
			RecordID:       c.rec.ID,
			IdempotencyKey: c.rec.IdempotencyKey,
			ContentSHA256:  expectedSHA,
			CreatedAt:      c.rec.CreatedAt,
			Superseded:     plannedSupersede,
		}
		if perr := saveJournalForRoot(projectRoot, stateDir, journal); perr != nil {
			journal.Pending = nil
			return fmt.Errorf("persist pending auto intent: %w", perr)
		}

		rel, recID, created, werr := WriteRecordWithStatus(projectRoot, c.rec, c.body)
		if werr != nil {
			// Only clear WAL pending intent if we positively verify the record did NOT land on disk;
			// if outcome is uncertain, leave pending intact for next reconciliation.
			if checkRecs, lerr := LoadRecords(projectRoot); lerr == nil {
				landed := false
				for _, r := range checkRecs {
					if r.Record.IdempotencyKey == c.rec.IdempotencyKey {
						landed = true
						break
					}
				}
				if !landed {
					journal.Pending = nil
					_ = saveJournalForRoot(projectRoot, stateDir, journal)
				}
			}
			return werr
		}
		c.rec.ID = recID
		rollbackWrite := func(relPath, writtenSHA string) error {
			if !created {
				return nil
			}
			if c.rec.Kind == "rule" || schema.IsAnyBrainRulesPath(relPath) {
				_, rerr := RemoveRuleByID(projectRoot, recID, writtenSHA)
				return rerr
			}
			if writtenSHA == "" {
				return fmt.Errorf("rollback refused without content digest for %q", relPath)
			}
			return RemoveRecordSafe(projectRoot, relPath, writtenSHA)
		}
		// Always record the pre-write rendered expectedSHA (never re-hashing potentially modified disk bytes).
		contentSHA := expectedSHA
		// Supersede all pre-snapshotted prior active auto decisions anchored to the same ADR path.
		var supersededSnaps []supersededSnapshot
		rollbackSuperseded := func() error {
			var rbErr error
			for i := len(supersededSnaps) - 1; i >= 0; i-- {
				snap := supersededSnaps[i]
				restored, rerr := restoreSupersededSnapshot(projectRoot, snap)
				if rerr != nil {
					rbErr = errors.Join(rbErr, rerr)
					continue
				}
				if restored {
					addTouched(snap.RelPath)
				}
			}
			return rbErr
		}
		for _, snap := range plannedSupersede {
			writtenSHA, serr := SupersedeCheckedAt(projectRoot, snap.RecordID, c.rec.ID, c.rec.CreatedAt, snap.PreSHA256)
			if serr != nil {
				rbErr := errors.Join(rollbackSuperseded(), rollbackWrite(rel, contentSHA))
				addTouched(rel)
				if rbErr == nil {
					// Clean rollback succeeded (new ADR removed, prior ADRs untouched): clear Pending so
					// future runs are not permanently wedged on a concurrent external edit.
					journal.Pending = nil
					_ = saveJournalForRoot(projectRoot, stateDir, journal)
				}
				return errors.Join(serr, rbErr)
			}
			// Keep the exact pre-computed/written post-image SHA (never re-read disk after write,
			// so a concurrent user edit can NEVER be adopted as PostSHA256 and later clobbered by undo).
			if snap.PostSHA256 == "" {
				snap.PostSHA256 = writtenSHA
			} else if writtenSHA != snap.PostSHA256 {
				rbErr := errors.Join(rollbackSuperseded(), rollbackWrite(rel, contentSHA))
				addTouched(rel)
				if rbErr == nil {
					journal.Pending = nil
					_ = saveJournalForRoot(projectRoot, stateDir, journal)
				}
				return errors.Join(fmt.Errorf("supersede hash mismatch for %q", snap.RelPath), rbErr)
			}
			supersededSnaps = append(supersededSnaps, snap)
		}

		journal.Pending = nil
		journal.SessionCounts[c.session]++
		journal.WrittenKeys[c.rec.IdempotencyKey] = rel
		existingKeys[c.rec.IdempotencyKey] = true
		journal.Entries = append(journal.Entries, journalEntry{
			SessionID: c.session, Kind: c.rec.Kind, RelPath: rel, RecordID: c.rec.ID,
			IdempotencyKey: c.rec.IdempotencyKey, ContentSHA256: contentSHA,
			CreatedAt: c.rec.CreatedAt, Superseded: supersededSnaps,
		})
		if serr := saveJournalForRoot(projectRoot, stateDir, journal); serr != nil {
			rbErr := errors.Join(rollbackSuperseded(), rollbackWrite(rel, contentSHA))
			addTouched(rel)
			if rbErr != nil {
				return errors.Join(serr, fmt.Errorf("rollback failed: %w", rbErr))
			}
			return serr
		}
		res.Written = append(res.Written, rel)
		addTouched(rel)
		for _, snap := range supersededSnaps {
			addTouched(snap.RelPath)
		}
		if freshRecs, lerr := LoadRecords(projectRoot); lerr == nil {
			recs = freshRecs
		}
		return nil
	}

	for i, ev := range events {
		sess := defaultStr(ev.SessionID, "default")
		ek := fmt.Sprintf("%s#%d", sess, i)
		nonBrain := filterNonBrain(ev.ChangedPaths)
		for _, p := range nonBrain {
			for k, st := range fails {
				if k.session == sess {
					st.edited = append(st.edited, p)
				}
			}
			if strings.HasSuffix(strings.ToLower(p), ".md") {
				if cand, sr := inspectADRDecision(projectRoot, ek, sess, p); sr != nil {
					res.Skipped = append(res.Skipped, *sr)
				} else if cand != nil {
					if err := commit(*cand); err != nil {
						return res, err
					}
				}
			}
		}

		// Lock 1: Exact fail -> source edit -> pass chain (also matching pass on the same command+cwd
		// when the failing run identified a specific TestName while the passing run only reports the command).
		cmd, cwd, testID := strings.TrimSpace(ev.Command), strings.TrimSpace(ev.Cwd), strings.TrimSpace(ev.TestID)
		st := strings.ToLower(strings.TrimSpace(ev.TestStatus))
		hasID := cmd != "" && cwd != "" && testID != ""
		switch {
		case st == "skip" || st == "skipped" || st == "cancel" || st == "cancelled" || st == "canceled":
			skip(ek, "solved", "test_"+st)
		case hasID && (st == "fail" || (ev.ExitCode != 0 && st != "pass")):
			fails[testKey{sess, cmd, cwd, testID}] = &failState{errSummary: strings.TrimSpace(ev.ErrorSummary)}
		case st == "pass":
			if ev.ExitCode != 0 || !hasID {
				skip(ek, "solved", "invalid_pass_event")
				break
			}
			matchedKeys := []testKey{}
			if _, ok := fails[testKey{sess, cmd, cwd, testID}]; ok {
				matchedKeys = append(matchedKeys, testKey{sess, cmd, cwd, testID})
			} else if testID == cmd {
				for k := range fails {
					if k.session == sess && k.command == cmd && k.cwd == cwd {
						matchedKeys = append(matchedKeys, k)
					}
				}
				slices.SortFunc(matchedKeys, func(a, b testKey) int { return strings.Compare(a.testID, b.testID) })
			}
			if len(matchedKeys) == 0 {
				skip(ek, "solved", "no_matching_fail")
				break
			}
			for _, tk := range matchedKeys {
				fst := fails[tk]
				existingRefs, deletedRefs := filterVerifiedNonIgnoredPaths(projectRoot, fst.edited)
				allRefs := append(append([]string(nil), existingRefs...), deletedRefs...)
				if len(allRefs) == 0 {
					skip(ek, "solved", "no_source_edit")
					continue
				}
				errSum := fst.errSummary
				delete(fails, tk)
				idem := sha256Hex(sess + "\x00" + cmd + "\x00" + cwd + "\x00" + tk.testID + "\x00" + strings.Join(allRefs, ","))
				sigs := []string{tk.testID}
				body := fmt.Sprintf("Verified fail->edit->pass for `%s` (`%s`).", tk.testID, cmd)
				if len(existingRefs) > 0 {
					body += "\nFix refs: " + strings.Join(existingRefs, ", ")
				}
				if len(deletedRefs) > 0 {
					body += "\nDeleted refs: " + strings.Join(deletedRefs, ", ")
				}
				if syms := extractChangedSymbols(projectRoot, existingRefs, 6); len(syms) > 0 {
					body += "\nChanged symbols: " + strings.Join(syms, ", ")
				}
				if errSum != "" {
					sigs = append(sigs, errSum)
					body += "\nObserved failure: " + errSum
				}
				// Only live on-disk paths go into FixRef so recall's evidence_paths existence check
				// and `kn check` symbol_ref never discard or falsely flag fixes that deleted a file.
				if err := commit(autoCandidate{ek, sess, schema.MemoryRecordV2{
					Kind: "solved", Title: "Fixed " + tk.testID, Confidence: "MEDIUM", RootCause: "unverified",
					FixRef: existingRefs, ErrorSignatures: sigs, IdempotencyKey: idem,
				}, body}); err != nil {
					return res, err
				}
			}
		}

		// Lock 2(b): User-confirmed decision paired with actual source diff.
		if strings.EqualFold(ev.EventType, "decision_confirmed") {
			role, prompt := strings.ToLower(strings.TrimSpace(ev.MessageRole)), strings.TrimSpace(ev.Prompt)
			existingRefs, deletedRefs := filterVerifiedNonIgnoredPaths(projectRoot, nonBrain)
			allRefs := append(append([]string(nil), existingRefs...), deletedRefs...)
			switch {
			case role != "user":
				skip(ek, "decision", "non_user_decision")
			case len(allRefs) == 0:
				skip(ek, "decision", "missing_source_diff")
			case prompt == "":
				skip(ek, "decision", "empty_decision")
			default:
				idem := defaultStr(ev.IdempotencyKey, sha256Hex("decision:confirmed\x00"+sess+"\x00"+prompt+"\x00"+strings.Join(allRefs, ",")))
				body := prompt
				if len(deletedRefs) > 0 {
					body += "\nDeleted refs: " + strings.Join(deletedRefs, ", ")
				}
				if err := commit(autoCandidate{ek, sess, schema.MemoryRecordV2{
					Kind: "decision", Title: truncateRunes(strings.Join(strings.Fields(prompt), " "), 72),
					Confidence: "HIGH", FixRef: existingRefs, IdempotencyKey: idem,
				}, body}); err != nil {
					return res, err
				}
			}
			continue
		}

		// Lock 3: Validate explicit user rules both on capture and on queue replay.
		if strings.TrimSpace(ev.Prompt) != "" || strings.TrimSpace(ev.RuleText) != "" {
			if cand, sr := inspectRuleCandidate(ek, sess, ev); sr != nil {
				res.Skipped = append(res.Skipped, *sr)
			} else if cand != nil {
				if err := commit(*cand); err != nil {
					return res, err
				}
			}
		}
	}
	return res, nil
}

// UndoLastAuto reverts the most recent auto-written memory file or auto rule block
// recorded in <stateDir>/auto-journal.json. Already-deleted entries are popped without wedging;
// user-modified or non-auto targets are refused cleanly.
func UndoLastAuto(projectRoot, stateDir string) (string, error) {
	rel, _, err := UndoLastAutoWithPaths(projectRoot, stateDir)
	return rel, err
}

// UndoLastAutoWithPaths reverts the most recent auto-written memory entry using durable
// write-ahead undo intent (`pending_undo`) and returns both the undone record path and all
// project-relative paths mutated by the undo (including restored superseded ADRs) so callers
// can incrementally re-sync every affected file.
func UndoLastAutoWithPaths(projectRoot, stateDir string) (string, []string, error) {
	if strings.TrimSpace(projectRoot) == "" || strings.TrimSpace(stateDir) == "" {
		return "", nil, errors.New("projectRoot and stateDir must not be empty")
	}
	unlock, err := workspace.AcquireLock(filepath.Join(stateDir, "memory-auto.lock"), 2*time.Second)
	if err != nil {
		return "", nil, err
	}
	defer unlock()
	journal, err := loadJournalForRoot(projectRoot, stateDir)
	if err != nil {
		return "", nil, err
	}
	recs, lerr := LoadRecords(projectRoot)
	if lerr != nil {
		return "", nil, lerr
	}
	reconciledAuto, rerr := reconcilePendingAutoJournal(projectRoot, stateDir, &journal, recs)
	mergeAffected := func(extra ...string) []string {
		seen := map[string]struct{}{}
		var out []string
		for _, list := range [][]string{reconciledAuto, extra} {
			for _, p := range list {
				if p == "" {
					continue
				}
				if _, ok := seen[p]; ok {
					continue
				}
				seen[p] = struct{}{}
				out = append(out, p)
			}
		}
		return out
	}
	if rerr != nil {
		return "", mergeAffected(), fmt.Errorf("reconcile pending auto journal: %w", rerr)
	}
	if journal.PendingUndo != nil {
		pu := *journal.PendingUndo
		affected, rerr := executeDurableUndo(projectRoot, stateDir, &journal, pu)
		if rerr != nil {
			if canAbortUnstartedPendingUndo(projectRoot, pu) {
				journal.PendingUndo = nil
				_ = saveJournalForRoot(projectRoot, stateDir, journal)
			}
			return "", mergeAffected(affected...), fmt.Errorf("resume pending auto undo: %w", rerr)
		}
		return pu.RelPath, mergeAffected(affected...), nil
	}
	popLast := func(last journalEntry) error {
		journal.Entries = journal.Entries[:len(journal.Entries)-1]
		delete(journal.WrittenKeys, last.IdempotencyKey)
		if journal.SessionCounts[last.SessionID] > 0 {
			journal.SessionCounts[last.SessionID]--
		}
		return saveJournalForRoot(projectRoot, stateDir, journal)
	}

	for len(journal.Entries) > 0 {
		last := journal.Entries[len(journal.Entries)-1]
		abs, err := safeMemoryPath(projectRoot, last.RelPath)
		if err != nil {
			return "", mergeAffected(), err
		}
		if last.Kind == "rule" || schema.IsAnyBrainRulesPath(last.RelPath) {
			// Hold memory.lock continuously across inspect -> PendingUndo -> rule removal so a
			// concurrent `kn supersede` / `kn remember` can never interleave and leave PendingUndo stuck.
			var (
				rulePresent bool
				affected    []string
			)
			if cerr := withMemoryLock(projectRoot, func() error {
				rawRules, rerr := os.ReadFile(abs)
				if errors.Is(rerr, os.ErrNotExist) {
					return nil
				}
				if rerr != nil {
					return rerr
				}
				content := string(rawRules)
				blocks := parseRuleBlocks(content)
				for i := len(blocks) - 1; i >= 0; i-- {
					b := blocks[i]
					if (last.RecordID == "" || b.rec.ID != last.RecordID) &&
						(last.IdempotencyKey == "" || b.rec.IdempotencyKey != last.IdempotencyKey) {
						continue
					}
					if b.rec.Autonomy != "auto" ||
						(last.RecordID != "" && b.rec.ID != last.RecordID) ||
						(last.ContentSHA256 != "" && sha256Hex(content[b.start:b.end]) != last.ContentSHA256) {
						return fmt.Errorf("refusing to remove modified or mismatched rule %q", b.rec.ID)
					}
					rulePresent = true
					break
				}
				if !rulePresent {
					// If rules.md still references this rule's ID/idempotency key (e.g. a corrupted or unclosed
					// kn-rule block that parseRuleBlocks skipped), refuse cleanly instead of treating the rule
					// as absent and silently advancing undo to an earlier rule.
					if (last.RecordID != "" && strings.Contains(content, last.RecordID)) ||
						(last.IdempotencyKey != "" && strings.Contains(content, last.IdempotencyKey)) {
						return fmt.Errorf("refusing to undo corrupted or unparseable rule %q", defaultStr(last.RecordID, last.IdempotencyKey))
					}
					return nil
				}
				undoEntry := last
				journal.PendingUndo = &undoEntry
				if serr := saveJournalForRoot(projectRoot, stateDir, journal); serr != nil {
					journal.PendingUndo = nil
					return fmt.Errorf("persist pending rule undo intent: %w", serr)
				}
				var uerr error
				affected, uerr = executeDurableUndoLocked(projectRoot, stateDir, &journal, undoEntry)
				return uerr
			}); cerr != nil {
				return "", mergeAffected(affected...), cerr
			}
			if !rulePresent {
				if serr := popLast(last); serr != nil {
					return "", mergeAffected(), serr
				}
				continue
			}
			return last.RelPath, mergeAffected(affected...), nil
		}

		// Non-rule ADR undo: hold memory.lock continuously across pre-validation -> PendingUndo ->
		// prior ADR restore -> new ADR removal (canonical lock order: memory-auto.lock -> memory.lock)
		// so a concurrent `kn supersede` can never race between validation and execution or leave PendingUndo stuck.
		var (
			skipStaleEntry bool
			affected       []string
		)
		if merr := withMemoryLock(projectRoot, func() error {
			raw, rerr := os.ReadFile(abs)
			if errors.Is(rerr, os.ErrNotExist) {
				if len(last.Superseded) == 0 {
					skipStaleEntry = true
					return nil
				}
				// Prior ADRs may still be superseded; pre-validate all before persisting pending_undo.
				if verr := validateSupersededSnapshotsForUndo(projectRoot, last); verr != nil {
					return verr
				}
				undoEntry := last
				journal.PendingUndo = &undoEntry
				if serr := saveJournalForRoot(projectRoot, stateDir, journal); serr != nil {
					journal.PendingUndo = nil
					return fmt.Errorf("persist pending undo intent: %w", serr)
				}
				var uerr error
				affected, uerr = executeDurableUndoLocked(projectRoot, stateDir, &journal, undoEntry)
				return uerr
			} else if rerr != nil {
				return rerr
			}
			rec, _, perr := parseFrontmatterRecord(raw)
			if perr != nil {
				return perr
			}
			if rec.Autonomy != "auto" || (last.RecordID != "" && rec.ID != last.RecordID) ||
				(last.ContentSHA256 != "" && sha256Hex(string(raw)) != last.ContentSHA256) {
				return fmt.Errorf("refusing to undo modified or non-auto record %q", last.RelPath)
			}
			if verr := validateSupersededSnapshotsForUndo(projectRoot, last); verr != nil {
				return verr
			}
			// Persist durable pending_undo intent BEFORE touching files on disk.
			undoEntry := last
			journal.PendingUndo = &undoEntry
			if serr := saveJournalForRoot(projectRoot, stateDir, journal); serr != nil {
				journal.PendingUndo = nil
				return fmt.Errorf("persist pending undo intent: %w", serr)
			}
			var uerr error
			affected, uerr = executeDurableUndoLocked(projectRoot, stateDir, &journal, undoEntry)
			return uerr
		}); merr != nil {
			return "", mergeAffected(affected...), merr
		}
		if skipStaleEntry {
			if serr := popLast(last); serr != nil {
				return "", mergeAffected(), serr
			}
			continue
		}
		return last.RelPath, mergeAffected(affected...), nil
	}
	return "", mergeAffected(), ErrNothingToUndo
}

func validateSupersededSnapshotsForUndo(projectRoot string, target journalEntry) error {
	for _, snap := range target.Superseded {
		if snap.RelPath == "" || len(snap.PreRaw) == 0 {
			return fmt.Errorf("incomplete superseded snapshot for %q", target.RelPath)
		}
		oldAbs, aerr := safeMemoryPath(projectRoot, snap.RelPath)
		if aerr != nil {
			return fmt.Errorf("invalid superseded path %q: %w", snap.RelPath, aerr)
		}
		curOld, rerr := os.ReadFile(oldAbs)
		if rerr != nil {
			return fmt.Errorf("cannot read superseded record %q before undo: %w", snap.RelPath, rerr)
		}
		curSHA := sha256Hex(string(curOld))
		preSHA := snap.PreSHA256
		if preSHA == "" {
			preSHA = sha256Hex(string(snap.PreRaw))
		}
		if curSHA != preSHA && (snap.PostSHA256 == "" || curSHA != snap.PostSHA256) {
			return fmt.Errorf("refusing to undo %q: superseded record %q was modified after supersede", target.RelPath, snap.RelPath)
		}
	}
	return nil
}

func executeDurableUndo(projectRoot, stateDir string, journal *autoJournal, target journalEntry) ([]string, error) {
	var affected []string
	err := withMemoryLock(projectRoot, func() error {
		var uerr error
		affected, uerr = executeDurableUndoLocked(projectRoot, stateDir, journal, target)
		return uerr
	})
	return affected, err
}

// executeDurableUndoLocked executes a durable undo while the caller holds both memory-auto.lock and memory.lock.
func executeDurableUndoLocked(projectRoot, stateDir string, journal *autoJournal, target journalEntry) ([]string, error) {
	var affected []string
	seen := map[string]bool{}
	addAffected := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			affected = append(affected, p)
		}
	}

	if target.Kind == "rule" || schema.IsAnyBrainRulesPath(target.RelPath) {
		abs, aerr := safeMemoryPath(projectRoot, target.RelPath)
		if aerr != nil {
			return nil, aerr
		}
		if _, uerr := removeRuleBlockLocked(abs, target.RecordID, target.IdempotencyKey, target.ContentSHA256, true); uerr != nil {
			return nil, uerr
		}
		addAffected(target.RelPath)
	} else {
		// Step 0 (read-only pre-check): validate BOTH the new auto ADR (if still on disk) AND every
		// superseded prior ADR BEFORE mutating a single file so an intervening modification can never
		// leave partial restores or a stuck PendingUndo.
		var targetAbs string
		var targetExists bool
		if target.RelPath != "" {
			var aerr error
			targetAbs, aerr = safeMemoryPath(projectRoot, target.RelPath)
			if aerr != nil {
				return nil, aerr
			}
			raw, rerr := os.ReadFile(targetAbs)
			if rerr == nil {
				if target.ContentSHA256 != "" && sha256Hex(string(raw)) != target.ContentSHA256 {
					return nil, fmt.Errorf("refusing to remove modified record %q during pending undo", target.RelPath)
				}
				targetExists = true
			} else if !errors.Is(rerr, os.ErrNotExist) {
				return nil, rerr
			}
		}
		if verr := validateSupersededSnapshotsForUndo(projectRoot, target); verr != nil {
			return nil, verr
		}

		// Step 1: Restore all superseded prior ADRs first (idempotent across crash retries),
		// re-verifying PostSHA256 immediately before overwriting so intervening edits are never clobbered.
		for _, snap := range target.Superseded {
			oldAbs, aerr := safeMemoryPath(projectRoot, snap.RelPath)
			if aerr != nil {
				return affected, fmt.Errorf("invalid superseded path %q: %w", snap.RelPath, aerr)
			}
			curOld, rerr := os.ReadFile(oldAbs)
			if rerr != nil {
				return affected, fmt.Errorf("read superseded record %q during undo: %w", snap.RelPath, rerr)
			}
			curSHA := sha256Hex(string(curOld))
			preSHA := snap.PreSHA256
			if preSHA == "" {
				preSHA = sha256Hex(string(snap.PreRaw))
			}
			if curSHA != preSHA {
				if snap.PostSHA256 == "" || curSHA != snap.PostSHA256 {
					return affected, fmt.Errorf("refusing to overwrite modified superseded record %q during undo", snap.RelPath)
				}
				expectedPost := snap.PostSHA256
				relSnap := snap.RelPath
				if werr := workspace.WriteFileAtomicIfMatch(oldAbs, snap.PreRaw, existingFilePerm(oldAbs), func() error {
					recheckAbs, serr := safeMemoryPath(projectRoot, relSnap)
					if serr != nil {
						return fmt.Errorf("re-verify superseded path %q before rename: %w", relSnap, serr)
					}
					latest, lerr := os.ReadFile(recheckAbs)
					if lerr != nil {
						return fmt.Errorf("re-verify superseded record %q before rename: %w", relSnap, lerr)
					}
					if sha256Hex(string(latest)) != expectedPost {
						return fmt.Errorf("refusing to overwrite modified superseded record %q during undo", relSnap)
					}
					return nil
				}); werr != nil {
					return affected, fmt.Errorf("restore superseded record %q: %w", snap.RelPath, werr)
				}
			}
			addAffected(snap.RelPath)
		}

		// Step 2: Remove the new auto ADR via quarantine-rename + SHA-256 verification so an
		// intervening atomic-replace edit after Step 0 is preserved rather than deleted.
		if target.RelPath != "" {
			if targetExists {
				if rmErr := removeRecordFileLocked(projectRoot, target.RelPath, target.ContentSHA256); rmErr != nil {
					return affected, rmErr
				}
			}
			addAffected(target.RelPath)
		}
	}

	// Step 3: Commit journal pop & clear PendingUndo.
	if n := len(journal.Entries); n > 0 && journal.Entries[n-1].IdempotencyKey == target.IdempotencyKey && journal.Entries[n-1].RelPath == target.RelPath {
		journal.Entries = journal.Entries[:n-1]
	} else {
		for i := len(journal.Entries) - 1; i >= 0; i-- {
			if journal.Entries[i].IdempotencyKey == target.IdempotencyKey && journal.Entries[i].RelPath == target.RelPath {
				journal.Entries = append(journal.Entries[:i], journal.Entries[i+1:]...)
				break
			}
		}
	}
	delete(journal.WrittenKeys, target.IdempotencyKey)
	if journal.SessionCounts[target.SessionID] > 0 {
		journal.SessionCounts[target.SessionID]--
	}
	journal.PendingUndo = nil
	if serr := saveJournalForRoot(projectRoot, stateDir, *journal); serr != nil {
		return affected, serr
	}
	return affected, nil
}

func reconcilePendingUndo(projectRoot, stateDir string, journal *autoJournal) ([]string, error) {
	if journal == nil || journal.PendingUndo == nil {
		return nil, nil
	}
	target := *journal.PendingUndo
	affected, err := executeDurableUndo(projectRoot, stateDir, journal, target)
	if err == nil {
		return affected, nil
	}
	// If the process crashed right after persisting PendingUndo BEFORE executing any disk
	// mutations, and a subsequent `kn supersede` or clean edit modified the target record,
	// abort and clear the obsolete unstarted PendingUndo so queued syncs are never deadlocked.
	if canAbortUnstartedPendingUndo(projectRoot, target) {
		journal.PendingUndo = nil
		return affected, saveJournalForRoot(projectRoot, stateDir, *journal)
	}
	return affected, err
}

func canAbortUnstartedPendingUndo(projectRoot string, target journalEntry) bool {
	if target.RelPath == "" || target.ContentSHA256 == "" {
		return false
	}
	var abortable bool
	_ = withMemoryLock(projectRoot, func() error {
		abs, aerr := safeMemoryPath(projectRoot, target.RelPath)
		if aerr != nil {
			return nil
		}
		raw, rerr := os.ReadFile(abs)
		targetMissing := errors.Is(rerr, os.ErrNotExist)
		if rerr != nil && !targetMissing {
			return nil
		}
		if target.Kind == "rule" || schema.IsAnyBrainRulesPath(target.RelPath) {
			if targetMissing {
				return nil
			}
			// Only abort if the rule block is STILL cleanly parseable (not corrupted/unclosed)
			// and its content SHA changed (e.g. superseded by `kn supersede`).
			content := string(raw)
			for _, b := range parseRuleBlocks(content) {
				if (target.RecordID != "" && b.rec.ID == target.RecordID) ||
					(target.IdempotencyKey != "" && b.rec.IdempotencyKey == target.IdempotencyKey) {
					if sha256Hex(content[b.start:b.end]) != target.ContentSHA256 {
						abortable = true
					}
					return nil
				}
			}
			return nil
		}
		// Non-rule ADR: if an intervening edit, supersede, or deletion changed either target
		// OR a prior superseded ADR, no future retry of this PendingUndo can ever match the
		// pre-crash digests (even if an earlier prior ADR was already restored before the crash).
		// Clearing PendingUndo preserves all user edits and any already-restored prior ADR
		// without permanently deadlocking queued syncs.
		targetChanged := !targetMissing && sha256Hex(string(raw)) != target.ContentSHA256
		anySupersededModified := false
		for _, snap := range target.Superseded {
			if snap.RelPath == "" || len(snap.PreRaw) == 0 || snap.PostSHA256 == "" {
				return nil
			}
			oldAbs, serr := safeMemoryPath(projectRoot, snap.RelPath)
			if serr != nil {
				return nil
			}
			curOld, orerr := os.ReadFile(oldAbs)
			if errors.Is(orerr, os.ErrNotExist) {
				anySupersededModified = true
				continue
			}
			if orerr != nil {
				return nil
			}
			curSHA := sha256Hex(string(curOld))
			preSHA := snap.PreSHA256
			if preSHA == "" {
				preSHA = sha256Hex(string(snap.PreRaw))
			}
			if curSHA != preSHA && curSHA != snap.PostSHA256 {
				anySupersededModified = true
			}
		}
		if targetChanged || anySupersededModified {
			abortable = true
		}
		return nil
	})
	return abortable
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

var errConcurrentSnapshotEdit = errors.New("superseded snapshot modified concurrently")

// restoreSupersededSnapshot atomically restores snap.RelPath to snap.PreRaw under memory.lock
// ONLY if the on-disk file still matches snap.PostSHA256 immediately before rename.
// Returns (true, nil) if restored, (false, nil) if missing, already at PreSHA256, or edited by
// another writer (preserving user edits safely without deadlocking), or (false, err) on I/O errors.
func restoreSupersededSnapshot(projectRoot string, snap supersededSnapshot) (bool, error) {
	if snap.RelPath == "" || len(snap.PreRaw) == 0 || snap.PostSHA256 == "" {
		return false, nil
	}
	expectedPost := snap.PostSHA256
	preSHA := snap.PreSHA256
	if preSHA == "" {
		preSHA = sha256Hex(string(snap.PreRaw))
	}
	var restored bool
	err := withMemoryLock(projectRoot, func() error {
		absPrev, aerr := safeMemoryPath(projectRoot, snap.RelPath)
		if aerr != nil {
			return aerr
		}
		curRaw, rerr := os.ReadFile(absPrev)
		if errors.Is(rerr, os.ErrNotExist) {
			return nil
		}
		if rerr != nil {
			return rerr
		}
		curSHA := sha256Hex(string(curRaw))
		if curSHA == preSHA || curSHA != expectedPost {
			return nil
		}
		perm := existingFilePerm(absPrev)
		werr := workspace.WriteFileAtomicIfMatch(absPrev, snap.PreRaw, perm, func() error {
			recheckAbs, serr := safeMemoryPath(projectRoot, snap.RelPath)
			if serr != nil {
				return serr
			}
			latest, lerr := os.ReadFile(recheckAbs)
			if errors.Is(lerr, os.ErrNotExist) {
				return errConcurrentSnapshotEdit
			}
			if lerr != nil {
				return lerr
			}
			if sha256Hex(string(latest)) != expectedPost {
				return errConcurrentSnapshotEdit
			}
			return nil
		})
		if errors.Is(werr, errConcurrentSnapshotEdit) {
			return nil
		}
		if werr != nil {
			return werr
		}
		restored = true
		return nil
	})
	return restored, err
}

// reconcilePendingAutoJournal promotes a write-ahead pending auto intent whose record reached
// disk before a crash (completing or recording any planned ADR supersede snapshots), or restores
// any partially superseded prior ADR and clears pending if the new write never landed.
// Returns all project-relative memory paths landed, superseded, or restored on disk.
func reconcilePendingAutoJournal(projectRoot, stateDir string, journal *autoJournal, recs []StoredRecord) ([]string, error) {
	if journal == nil || journal.Pending == nil {
		return nil, nil
	}
	if journal.WrittenKeys == nil {
		journal.WrittenKeys = map[string]string{}
	}
	if journal.SessionCounts == nil {
		journal.SessionCounts = map[string]int{}
	}
	pending := *journal.Pending
	key := strings.TrimSpace(pending.IdempotencyKey)
	var affected []string
	seenAffected := map[string]struct{}{}
	addAffected := func(p string) {
		if p == "" {
			return
		}
		if _, ok := seenAffected[p]; ok {
			return
		}
		seenAffected[p] = struct{}{}
		affected = append(affected, p)
	}
	landed := false
	if key != "" && journal.WrittenKeys[key] == "" {
		// LoadRecords leaves out a note with a merge conflict or a broken header,
		// and a user can edit its ownership fields. The note is still the newest
		// one, so keep its journal entry. Undo then refuses to touch it.
		loaded := slices.ContainsFunc(recs, func(r StoredRecord) bool {
			return strings.EqualFold(strings.TrimSpace(r.Record.Autonomy), "auto") && strings.TrimSpace(r.Record.IdempotencyKey) == key
		})
		if !loaded {
			rel, err := findPendingNote(projectRoot, pending)
			if err != nil {
				return affected, err
			}
			if rel != "" {
				if len(pending.Superseded) > 0 {
					return affected, fmt.Errorf("automatic note %q was edited or has a merge conflict; repair it, then retry", rel)
				}
				recs = []StoredRecord{{RelPath: rel, Record: schema.MemoryRecordV2{
					ID: pending.RecordID, Kind: pending.Kind, Autonomy: "auto", IdempotencyKey: key,
				}}}
			}
		}
		for _, r := range recs {
			if !strings.EqualFold(strings.TrimSpace(r.Record.Autonomy), "auto") {
				continue
			}
			if strings.TrimSpace(r.Record.IdempotencyKey) != key {
				continue
			}
			landed = true
			addAffected(r.RelPath)
			entry := pending
			entry.RelPath = r.RelPath
			if entry.RecordID == "" {
				entry.RecordID = r.Record.ID
			}
			if entry.Kind == "" {
				entry.Kind = r.Record.Kind
			}
			// Reconcile planned prior ADR supersessions so every superseded ADR has an accurate PostSHA256.
			var reconciled []supersededSnapshot
			for _, snap := range entry.Superseded {
				if snap.RelPath == "" || len(snap.PreRaw) == 0 {
					continue
				}
				absPrev, aerr := safeMemoryPath(projectRoot, snap.RelPath)
				if aerr != nil {
					return affected, aerr
				}
				curRaw, rerr := os.ReadFile(absPrev)
				if errors.Is(rerr, os.ErrNotExist) {
					// Prior ADR was deleted or moved after crash; record a non-matching sentinel
					// PostSHA256 so reconciliation completes without deadlocking future queued syncs
					// while undo still refuses safely.
					if snap.PostSHA256 == "" {
						snap.PostSHA256 = "__post_crash_missing__"
					}
					reconciled = append(reconciled, snap)
					continue
				}
				if rerr != nil {
					return affected, rerr
				}
				preSHA := snap.PreSHA256
				if preSHA == "" {
					preSHA = sha256Hex(string(snap.PreRaw))
					snap.PreSHA256 = preSHA
				}
				curSHA := sha256Hex(string(curRaw))
				if curSHA == preSHA {
					// Crash happened after writing new ADR but before superseding this prior ADR: complete deterministically.
					writtenSHA, serr := SupersedeCheckedAt(projectRoot, snap.RecordID, entry.RecordID, entry.CreatedAt, preSHA)
					if errors.Is(serr, ErrPreconditionFailed) {
						if snap.PostSHA256 == "" {
							snap.PostSHA256 = "__post_crash_modified__"
						}
						reconciled = append(reconciled, snap)
						continue
					}
					if serr != nil {
						return affected, serr
					}
					if snap.PostSHA256 != "" && writtenSHA != snap.PostSHA256 {
						return affected, fmt.Errorf("reconcile supersede hash mismatch for %q", snap.RelPath)
					}
					snap.PostSHA256 = writtenSHA
					addAffected(snap.RelPath)
					reconciled = append(reconciled, snap)
				} else if snap.PostSHA256 != "" && curSHA == snap.PostSHA256 {
					// Crash happened after superseding and file is still byte-identical to expected post-image.
					addAffected(snap.RelPath)
					reconciled = append(reconciled, snap)
				} else {
					// User modified the prior ADR after crash: NEVER adopt curSHA as trusted PostSHA256!
					// Preserve expected PostSHA256 (or a non-matching sentinel if legacy empty) so undo refuses safely.
					if snap.PostSHA256 == "" {
						snap.PostSHA256 = "__post_crash_modified__"
					}
					reconciled = append(reconciled, snap)
				}
			}
			entry.Superseded = reconciled
			journal.WrittenKeys[key] = r.RelPath
			if entry.SessionID != "" {
				journal.SessionCounts[entry.SessionID]++
			}
			journal.Entries = append(journal.Entries, entry)
			break
		}
	}
	if !landed && len(pending.Superseded) > 0 {
		for _, snap := range pending.Superseded {
			restored, rerr := restoreSupersededSnapshot(projectRoot, snap)
			if rerr != nil {
				return affected, fmt.Errorf("rollback superseded record %q: %w", snap.RelPath, rerr)
			}
			if restored {
				addAffected(snap.RelPath)
			}
		}
	}
	journal.Pending = nil
	return affected, saveJournalForRoot(projectRoot, stateDir, *journal)
}

// findPendingNote returns the memory file that still carries the key or the ID
// of a pending automatic note, even if the file cannot be parsed.
func findPendingNote(projectRoot string, pending journalEntry) (string, error) {
	brainDir, err := schema.ResolveBrainDir(projectRoot)
	if err != nil {
		return "", err
	}
	owns := func(raw []byte) bool {
		if bytes.Contains(raw, []byte(pending.IdempotencyKey)) {
			return true
		}
		for line := range strings.Lines(string(raw)) {
			if id, ok := strings.CutPrefix(line, "id:"); ok && pending.RecordID != "" && strings.Trim(id, " \t\r\n\"'") == pending.RecordID {
				return true
			}
		}
		return false
	}
	rels := []string{schema.BrainRulesRel(brainDir)}
	if pending.Kind != "rule" {
		rels = nil
		for _, dirRel := range []string{schema.BrainDecisionsRel(brainDir), schema.BrainSolvedRel(brainDir)} {
			dirAbs, err := safeMemoryDirPath(projectRoot, dirRel)
			if err != nil {
				return "", err
			}
			entries, err := os.ReadDir(dirAbs)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
			for _, ent := range entries {
				if ent.Type().IsRegular() && strings.HasSuffix(strings.ToLower(ent.Name()), ".md") {
					rels = append(rels, dirRel+"/"+ent.Name())
				}
			}
		}
	}
	for _, rel := range rels {
		abs, err := safeMemoryPath(projectRoot, rel)
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(abs)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if owns(raw) {
			return rel, nil
		}
	}
	return "", nil
}

func filterVerifiedNonIgnoredPaths(projectRoot string, paths []string) (existingOut, deletedOut []string) {
	uniq := uniqueSorted(paths)
	if len(uniq) == 0 {
		return nil, nil
	}
	canonRoot, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		return nil, nil
	}
	rh, err := os.OpenRoot(canonRoot)
	if err != nil {
		return nil, nil
	}
	defer rh.Close()
	matcher, err := workspace.NewIgnoreMatcherForRoot(rh, canonRoot, nil)
	if err != nil {
		return nil, nil
	}
	seenExisting := make(map[string]bool, len(uniq))
	seenDeleted := make(map[string]bool, len(uniq))
	for _, p := range uniq {
		clean, ok := normalizeRelPath(p)
		if !ok || isBrainPath(clean) {
			continue
		}
		exactRel, f, _, oerr := workspace.OpenNonIgnoredRegularFile(rh, canonRoot, clean, 0, matcher)
		if oerr == nil {
			_ = f.Close()
			if exactRel != "" && !isBrainPath(exactRel) && !seenExisting[exactRel] {
				seenExisting[exactRel] = true
				existingOut = append(existingOut, exactRel)
			}
			continue
		}
		// Missing files are allowed ONLY when positively verified as a previously tracked regular
		// file in Git HEAD (preventing fabricated never-existent paths from forging memory records),
		// with full non-symlink, Windows existing-ancestor 8.3 expansion, and ignore enforcement.
		if !errors.Is(oerr, os.ErrNotExist) || hasSymlinkSegment(canonRoot, clean) {
			continue
		}
		candidates := []string{clean}
		if runtime.GOOS == "windows" {
			if expanded, eok := expandMissingPathAncestors(canonRoot, clean); eok && expanded != clean {
				candidates = append(candidates, expanded)
			}
		}
		blocked := false
		for _, cand := range candidates {
			if isBrainPath(cand) || isPathBlockedByPolicy(matcher, cand) {
				blocked = true
				break
			}
		}
		if blocked {
			continue
		}
		verifiedDeleted := ""
		for _, cand := range candidates {
			if wasRegularFileInGitHead(canonRoot, cand) {
				verifiedDeleted = cand
				break
			}
		}
		if verifiedDeleted == "" {
			continue
		}
		if !seenDeleted[verifiedDeleted] {
			seenDeleted[verifiedDeleted] = true
			deletedOut = append(deletedOut, verifiedDeleted)
		}
	}
	slices.Sort(existingOut)
	slices.Sort(deletedOut)
	return existingOut, deletedOut
}

func expandMissingPathAncestors(canonRoot, clean string) (string, bool) {
	dir := path.Dir(clean)
	tail := []string{path.Base(clean)}
	for dir != "" && dir != "." && dir != "/" {
		abs := filepath.Join(canonRoot, filepath.FromSlash(dir))
		if _, err := os.Lstat(abs); err == nil {
			expDir, eerr := workspace.ExpandExistingPathInRoot(canonRoot, dir)
			if eerr != nil {
				return "", false
			}
			parts := append([]string{expDir}, tail...)
			for i, j := 1, len(parts)-1; i < j; i, j = i+1, j-1 {
				parts[i], parts[j] = parts[j], parts[i]
			}
			return path.Clean(strings.Join(parts, "/")), true
		}
		tail = append(tail, path.Base(dir))
		dir = path.Dir(dir)
	}
	return clean, true
}

func isPathBlockedByPolicy(matcher *workspace.IgnoreMatcher, clean string) bool {
	segs := strings.Split(clean, "/")
	prefix := ""
	for i, seg := range segs {
		if strings.EqualFold(seg, ".git") {
			return true
		}
		if i < len(segs)-1 {
			if prefix == "" {
				prefix = seg
			} else {
				prefix += "/" + seg
			}
			if matcher.EnsurePath(prefix+"/.probe") != nil || matcher.MatchDirForDescent(prefix) {
				return true
			}
		}
	}
	return matcher.EnsurePath(clean) != nil || matcher.Match(clean, false)
}

func wasRegularFileInGitHead(canonRoot, rel string) bool {
	if _, _, _, ok := workspace.ResolveVerifiedGitCommonDir(canonRoot); !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := workspace.OfflineGitCommand(ctx, canonRoot, "ls-tree", "-z", "HEAD", "--", rel).Output()
	if err != nil || len(out) == 0 {
		return false
	}
	for _, rec := range strings.Split(string(out), "\x00") {
		if rec == "" {
			continue
		}
		meta, pathPart, ok := strings.Cut(rec, "\t")
		if !ok || pathPart != rel {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) >= 2 && (fields[0] == "100644" || fields[0] == "100755") && fields[1] == "blob" {
			return true
		}
	}
	return false
}

func computeWrittenSHA(projectRoot, rel, kind, recordID, idemKey string) (string, error) {
	abs, err := safeMemoryPath(projectRoot, rel)
	if err != nil {
		return "", err
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return "", err
	}
	if kind != "rule" && !schema.IsAnyBrainRulesPath(rel) {
		return sha256Hex(string(raw)), nil
	}
	content := string(raw)
	blocks := parseRuleBlocks(content)
	for i := len(blocks) - 1; i >= 0; i-- {
		if (recordID != "" && blocks[i].rec.ID == recordID) || (idemKey != "" && blocks[i].rec.IdempotencyKey == idemKey) {
			return sha256Hex(content[blocks[i].start:blocks[i].end]), nil
		}
	}
	return "", fmt.Errorf("written rule block %q not found", recordID)
}

func inspectADRDecision(projectRoot, ek, sess, relPath string) (*autoCandidate, *SkipReason) {
	cleanRel, ok := normalizeRelPath(relPath)
	if !ok || isBrainPath(cleanRel) {
		return nil, &SkipReason{ek, "decision", "unsafe_adr_path"}
	}
	if hasSymlinkSegment(projectRoot, cleanRel) {
		return nil, &SkipReason{ek, "decision", "unsafe_adr_path"}
	}
	abs, err := security.SafeJoin(projectRoot, cleanRel)
	if err != nil {
		return nil, &SkipReason{ek, "decision", "unsafe_adr_path"}
	}
	lfi, err := adrLstatFn(abs)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil || lfi.Mode()&os.ModeSymlink != 0 {
		return nil, &SkipReason{ek, "decision", "unsafe_adr_path"}
	}
	if !lfi.Mode().IsRegular() {
		return nil, nil
	}
	if rootAbs, rerr := security.SafeJoin(projectRoot, "."); rerr == nil {
		if relResolved, rerr2 := filepath.Rel(rootAbs, abs); rerr2 != nil || isBrainPath(relResolved) {
			return nil, &SkipReason{ek, "decision", "unsafe_adr_path"}
		}
	}
	canonRoot, rerr := workspace.ResolveRoot(projectRoot)
	if rerr != nil {
		return nil, &SkipReason{ek, "decision", "unsafe_adr_path"}
	}
	rh, oerr := os.OpenRoot(canonRoot)
	if oerr != nil {
		return nil, &SkipReason{ek, "decision", "unsafe_adr_path"}
	}
	defer rh.Close()
	matcher, merr := workspace.NewIgnoreMatcherForRoot(rh, canonRoot, nil)
	if merr != nil {
		return nil, &SkipReason{ek, "decision", "ignored_adr_path"}
	}
	exactRel, raw, err := workspace.ReadNonIgnoredRegularFile(rh, canonRoot, cleanRel, extract.MaxDecompressedBytes, matcher)
	if err != nil {
		if errors.Is(err, workspace.ErrIgnoredPath) {
			return nil, &SkipReason{ek, "decision", "ignored_adr_path"}
		}
		if errors.Is(err, workspace.ErrSymlinkPath) {
			return nil, &SkipReason{ek, "decision", "unsafe_adr_path"}
		}
		return nil, nil
	}
	cleanRel = exactRel
	if _, blocked, _ := security.SanitizeText(string(raw)); blocked {
		return nil, &SkipReason{ek, "decision", "security_blocked"}
	}
	canonSHA, _, _ := workspace.HashEvidenceBytes(cleanRel, raw)
	redactADRMarkdown := func(text string) (string, bool) {
		norm := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
		tableSafe := strings.Join(extract.SanitizeLines(extract.SanitizeMarkdownTableLines(strings.Split(norm, "\n"))), "\n")
		clean, blocked, _ := security.SanitizeText(tableSafe)
		if blocked {
			return "", false
		}
		// Preserve leading indentation on line 1 so CommonMark indented code blocks
		// (e.g. `    Status: Accepted`) are not stripped before MADR parsing.
		return clean, true
	}
	_, tail, hasFM := splitFrontmatter(raw)
	fe, extErr := extract.ExtractBytes(cleanRel, raw)
	// Never let BOM-prefixed, unclosed, or malformed YAML frontmatter fall through to the
	// frontmatter-less MADR fallback (which would bypass source evidence_hashes validation).
	if hasFM || len(fe.Frontmatter) > 0 || startsWithFrontmatterOpen(raw) {
		if !hasFM {
			if eh, ok := fe.Frontmatter["evidence_hashes"].(string); ok && eh == "__invalid_yaml__" {
				return nil, &SkipReason{ek, "decision", "invalid_evidence_frontmatter"}
			}
			return nil, &SkipReason{ek, "decision", "invalid_frontmatter"}
		}
		if extErr != nil || len(fe.Frontmatter) == 0 {
			return nil, nil
		}
		if eh, ok := fe.Frontmatter["evidence_hashes"].(string); ok && eh == "__invalid_yaml__" {
			return nil, &SkipReason{ek, "decision", "invalid_evidence_frontmatter"}
		}
		fmStringCI := func(target string) string {
			for k, v := range fe.Frontmatter {
				if strings.EqualFold(k, target) && v != nil {
					if s, ok := v.(string); ok {
						return s
					}
					return fmt.Sprint(v)
				}
			}
			return ""
		}
		rawStatus := strings.TrimSpace(fmStringCI("status"))
		if rawStatus == "" {
			return nil, nil
		}
		if st := extract.CanonicalStatus(rawStatus); st != "accepted" {
			return nil, &SkipReason{ek, "decision", "adr_status_" + st}
		}
		if docSt := extract.CanonicalStatus(fe.DocStatus); docSt != "" && docSt != "accepted" && docSt != "active" {
			return nil, &SkipReason{ek, "decision", "adr_status_" + docSt}
		}
		rawTitle := strings.TrimSpace(fmStringCI("title"))
		safeTitle := ""
		if rawTitle != "" {
			var titleOK bool
			safeTitle, titleOK = redactADRMarkdown(rawTitle)
			if !titleOK {
				return nil, &SkipReason{ek, "decision", "security_blocked"}
			}
			safeTitle = strings.Join(strings.Fields(safeTitle), " ")
			if strings.Contains(safeTitle, "[REDACTED]") {
				safeTitle = strings.TrimSpace(strings.ReplaceAll(safeTitle, "[REDACTED]", ""))
			}
			safeTitle = truncateRunes(safeTitle, 120)
		}
		stemFallback := strings.TrimSuffix(filepath.Base(cleanRel), filepath.Ext(cleanRel))
		title := defaultStr(safeTitle, stemFallback)
		rawScope := strings.TrimSpace(fmStringCI("scope"))
		safeScope := ""
		if rawScope != "" {
			cleanScope, blocked, _ := security.SanitizeText(rawScope)
			if blocked {
				return nil, &SkipReason{ek, "decision", "security_blocked"}
			}
			safeScope = strings.TrimSpace(cleanScope)
		}
		fixRef, evidence, evidHashes, evOK := extractSourceADREvidence(fe.Frontmatter, cleanRel, canonSHA)
		if !evOK {
			return nil, &SkipReason{ek, "decision", "invalid_evidence_frontmatter"}
		}
		bodyTail := strings.TrimSpace(string(tail))
		if strings.HasPrefix(bodyTail, "---") {
			bodyTail = strings.TrimPrefix(bodyTail, "---")
		} else if strings.HasPrefix(bodyTail, "...") {
			bodyTail = strings.TrimPrefix(bodyTail, "...")
		}
		safeTail, safeOK := redactADRMarkdown(strings.TrimSpace(bodyTail))
		if !safeOK {
			return nil, &SkipReason{ek, "decision", "security_blocked"}
		}
		body := truncateRunes(strings.TrimSpace(safeTail), 500)
		return &autoCandidate{ek, sess, schema.MemoryRecordV2{
			Kind: "decision", Title: title, Confidence: "HIGH", Scope: safeScope,
			FixRef: fixRef, Evidence: evidence, EvidenceHashes: evidHashes,
			IdempotencyKey: sha256Hex("decision:adr\x00" + cleanRel + "\x00" + title + "\x00" + canonSHA + "\x00" + canonicalEvidenceKey(evidence, evidHashes)),
		}, body}, nil
	}
	// Fallback: frontmatter-less MADR / Nygard ADR files (strictly restricted to ADR paths/filenames).
	if !isADRFilePath(cleanRel) {
		return nil, nil
	}
	safeRaw, safeOK := redactADRMarkdown(string(raw))
	if !safeOK {
		return nil, &SkipReason{ek, "decision", "security_blocked"}
	}
	status, title, body, found := parseMADRDocument(safeRaw, cleanRel)
	if !found {
		return nil, nil
	}
	if status != "accepted" {
		return nil, &SkipReason{ek, "decision", "adr_status_" + status}
	}
	return &autoCandidate{ek, sess, schema.MemoryRecordV2{
		Kind: "decision", Title: title, Confidence: "HIGH",
		FixRef: []string{cleanRel}, Evidence: []schema.EvidenceV2{{Path: cleanRel, SHA256: canonSHA}},
		EvidenceHashes: map[string]string{cleanRel: canonSHA},
		IdempotencyKey: sha256Hex("decision:adr\x00" + cleanRel + "\x00" + title + "\x00" + canonSHA),
	}, body}, nil
}

// extractSourceADREvidence merges any source ADR frontmatter evidence/fix_ref/evidence_hashes
// with the ADR's own canonical path+SHA, failing closed on malformed, null, traversal, or
// conflicting hash entries so auto-promoted ADR records never drop pinned source evidence.
func extractSourceADREvidence(fm map[string]any, cleanRel, canonSHA string) ([]string, []schema.EvidenceV2, map[string]string, bool) {
	evidHashes := map[string]string{cleanRel: canonSHA}
	fixRef := []string{cleanRel}
	seenFixRef := map[string]bool{cleanRel: true}
	evidByPath := map[string]schema.EvidenceV2{cleanRel: {Path: cleanRel, SHA256: canonSHA}}
	evidOrder := []string{cleanRel}

	addPath := func(rawPath, rawSHA string) (string, bool) {
		clean, ok := normalizeRelPath(rawPath)
		if !ok {
			return "", false
		}
		if rawSHA != "" {
			if !isHexSHA256(rawSHA) {
				return "", false
			}
			rawSHA = strings.ToLower(strings.TrimSpace(rawSHA))
		}
		if clean == cleanRel {
			if rawSHA != "" && rawSHA != canonSHA {
				return "", false
			}
			return clean, true
		}
		if prev, exists := evidHashes[clean]; exists && rawSHA != "" && prev != rawSHA {
			return "", false
		}
		if rawSHA != "" {
			evidHashes[clean] = rawSHA
		}
		if ev, seen := evidByPath[clean]; !seen {
			evidOrder = append(evidOrder, clean)
			evidByPath[clean] = schema.EvidenceV2{Path: clean, SHA256: rawSHA}
		} else if rawSHA != "" {
			ev.SHA256 = rawSHA
			evidByPath[clean] = ev
		}
		return clean, true
	}

	hasSourceEH := false
	if rawEH, exists := fm["evidence_hashes"]; exists {
		hasSourceEH = true
		eh, ok := rawEH.(map[string]any)
		if !ok || len(eh) == 0 {
			return nil, nil, nil, false
		}
		keys := make([]string, 0, len(eh))
		for k := range eh {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			v := eh[k]
			sha, ok := v.(string)
			if !ok || !isHexSHA256(sha) {
				return nil, nil, nil, false
			}
			if _, ok := addPath(k, sha); !ok {
				return nil, nil, nil, false
			}
		}
	}

	if rawEv, exists := fm["evidence"]; exists {
		var items []any
		switch s := rawEv.(type) {
		case []any:
			items = s
		case []string:
			items = make([]any, len(s))
			for i, v := range s {
				items[i] = v
			}
		default:
			return nil, nil, nil, false
		}
		for _, it := range items {
			switch v := it.(type) {
			case string:
				if _, ok := addPath(v, ""); !ok {
					return nil, nil, nil, false
				}
			case map[string]any:
				var pVal, shaVal string
				hasPath, hasSHA := false, false
				for mk, mv := range v {
					switch strings.ToLower(strings.TrimSpace(mk)) {
					case "path":
						s, ok := mv.(string)
						if !ok || strings.TrimSpace(s) == "" {
							return nil, nil, nil, false
						}
						if hasPath && s != pVal {
							return nil, nil, nil, false
						}
						pVal, hasPath = s, true
					case "sha256":
						s, ok := mv.(string)
						if !ok || !isHexSHA256(s) {
							return nil, nil, nil, false
						}
						normSHA := strings.ToLower(strings.TrimSpace(s))
						if hasSHA && normSHA != shaVal {
							return nil, nil, nil, false
						}
						shaVal, hasSHA = normSHA, true
						hasSourceEH = true
					}
				}
				if !hasPath {
					return nil, nil, nil, false
				}
				if _, ok := addPath(pVal, shaVal); !ok {
					return nil, nil, nil, false
				}
			default:
				return nil, nil, nil, false
			}
		}
	}

	for _, key := range []string{"evidence_paths", "fix_ref"} {
		rawVal, exists := fm[key]
		if !exists {
			continue
		}
		var paths []string
		switch v := rawVal.(type) {
		case string:
			paths = []string{v}
		case []string:
			paths = v
		case []any:
			for _, it := range v {
				s, ok := it.(string)
				if !ok {
					return nil, nil, nil, false
				}
				paths = append(paths, s)
			}
		default:
			return nil, nil, nil, false
		}
		for _, p := range paths {
			clean, ok := addPath(p, "")
			if !ok {
				return nil, nil, nil, false
			}
			if key == "fix_ref" && !seenFixRef[clean] {
				seenFixRef[clean] = true
				fixRef = append(fixRef, clean)
			}
		}
	}

	// Enforce 1-to-1 parity with retrieval's hasCompleteEvidenceHashes: if the source ADR
	// declared any evidence_hashes or per-entry sha256, EVERY source evidence path must already
	// have a valid hash — never let populateEvidenceHashes auto-fill a partial hash map.
	if hasSourceEH {
		for _, p := range evidOrder {
			if p == cleanRel {
				continue
			}
			if !isHexSHA256(evidHashes[p]) {
				return nil, nil, nil, false
			}
		}
	}

	evidence := make([]schema.EvidenceV2, 0, len(evidOrder))
	for _, p := range evidOrder {
		ev := evidByPath[p]
		if sha, ok := evidHashes[p]; ok {
			ev.SHA256 = sha
		}
		evidence = append(evidence, ev)
	}
	return fixRef, evidence, evidHashes, true
}

func canonicalEvidenceKey(evidence []schema.EvidenceV2, evidHashes map[string]string) string {
	parts := make([]string, 0, len(evidence)+len(evidHashes))
	for _, ev := range evidence {
		parts = append(parts, "e:"+ev.Path+"="+ev.SHA256)
	}
	keys := make([]string, 0, len(evidHashes))
	for k := range evidHashes {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		parts = append(parts, "h:"+k+"="+evidHashes[k])
	}
	return strings.Join(parts, "\n")
}

func isADRFilePath(cleanRel string) bool {
	initAutonomyRegexes()
	low := strings.ToLower(cleanRel)
	base := path.Base(low)
	if strings.HasPrefix(base, "adr-") || strings.HasPrefix(base, "adr_") {
		return true
	}
	for _, seg := range strings.Split(path.Dir(low), "/") {
		if seg == "adr" || seg == "adrs" || seg == "decisions" {
			return true
		}
	}
	return strings.HasPrefix(low, "docs/") && madrNumberedRe.MatchString(base)
}

func parseMADRDocument(content, cleanRel string) (status, title, body string, found bool) {
	status, title, found = extract.ParseMADRStatus(content)
	if !found {
		return "", "", "", false
	}
	title = defaultStr(title, strings.TrimSuffix(filepath.Base(cleanRel), filepath.Ext(cleanRel)))
	return status, title, truncateRunes(strings.TrimSpace(content), 500), true
}

func extractChangedSymbols(projectRoot string, fixRefs []string, maxSyms int) []string {
	if maxSyms <= 0 || len(fixRefs) == 0 {
		return nil
	}
	rootHandle, err := os.OpenRoot(projectRoot)
	if err != nil {
		return nil
	}
	defer rootHandle.Close()
	matcher, merr := workspace.NewIgnoreMatcherForRoot(rootHandle, projectRoot, fixRefs)
	if merr != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	const maxBytes = 256 * 1024
	for _, rel := range fixRefs {
		if len(out) >= maxSyms {
			break
		}
		clean, ok := normalizeRelPath(rel)
		if !ok || isBrainPath(clean) {
			continue
		}
		baseLow := strings.ToLower(path.Base(clean))
		if (baseLow == ".env" || strings.HasPrefix(baseLow, ".env.") || strings.HasSuffix(baseLow, ".env")) &&
			baseLow != ".env.example" && baseLow != ".env.sample" && baseLow != ".env.template" {
			continue
		}
		if matcher.EnsurePath(clean) != nil || matcher.Match(clean, false) {
			continue
		}
		exactRel, data, rerr := workspace.ReadNonIgnoredRegularFile(rootHandle, projectRoot, clean, maxBytes, matcher)
		if rerr != nil {
			continue
		}
		fe, eerr := extract.ExtractBytes(exactRel, data)
		if eerr != nil && len(fe.Symbols) == 0 {
			continue
		}
		for _, sym := range fe.Symbols {
			name := strings.TrimSpace(sym.Name)
			if name == "" || seen[name] || security.ContainsSecret(name) {
				continue
			}
			if _, blk, _ := security.SanitizeText(name); blk {
				continue
			}
			seen[name] = true
			out = append(out, name)
			if len(out) >= maxSyms {
				break
			}
		}
	}
	return out
}

func hasSymlinkSegment(root, cleanRel string) bool {
	cur := root
	for _, seg := range strings.Split(cleanRel, "/") {
		cur = filepath.Join(cur, seg)
		if fi, err := adrLstatFn(cur); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// isRuleDirective checks one whitespace-normalized body. The prefix supplies
// project scope, so an introductory scope phrase is optional.
func isRuleDirective(body string) bool {
	s := strings.TrimRight(foldRuleText(body), ".!")
	scoped := false
	for _, phrase := range scopePhrases {
		if hasPrefixWordPhrase(s, phrase) {
			s = strings.TrimLeft(s[len(phrase):], ", ")
			scoped = true
			break
		}
	}
	// A period inside a name like context.Context is not a sentence break.
	if len(strings.Fields(s)) < 2 || strings.ContainsAny(s, ",:;!") || strings.Contains(s, ". ") ||
		ruleContextRe.MatchString(s) || temporaryRuleRe.MatchString(s) || ambiguousRuleRe.MatchString(s) {
		return false
	}
	intents := intentRe.FindAllStringIndex(s, 2)
	switch len(intents) {
	case 0:
		return imperativeRuleRe.MatchString(s)
	case 1:
		if strings.HasSuffix(s, " zorunlu") {
			return true
		}
		// Reject a marker alone or buried in an unrelated introduction.
		start, end := intents[0][0], intents[0][1]
		if end == len(s) || s[end] != ' ' {
			return false
		}
		if start == 0 || scoped {
			return true
		}
		// "Tests must pass" names a subject first. Turkish places the marker
		// before a final verb. Anything else may only report what others do.
		if s[start:end] == "must" {
			return len(strings.Fields(s[:start])) <= 4 && !reportedRuleRe.MatchString(s[:start])
		}
		return s[start:end] != "always" && s[start:end] != "never" && imperativeRuleRe.MatchString(s)
	default:
		return false
	}
}

// extractRuleSentence returns the single safe rule or a skip reason. Validate
// the complete text before extracting anything that can enter the queue.
func extractRuleSentence(prompt string) (string, string) {
	const ambiguous = "ambiguous_rule_prompt"
	if len([]rune(prompt)) > 300 || strings.ContainsAny(prompt, "?？") {
		return "", ambiguous
	}
	initAutonomyRegexes()
	if quotedRuleRe.MatchString(prompt) {
		return "", "quoted_text"
	}
	var sentence string
	for _, line := range strings.Split(prompt, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, ">") {
			continue
		}
		label, body, found := strings.Cut(line, ":")
		label = strings.TrimRight(label, " \t")
		if !found || (!strings.EqualFold(label, "rule") && !strings.EqualFold(label, "kural")) {
			// Allow unrelated context on other lines, but never a second
			// instruction, role label, inline rule, or embedded list item.
			fold := foldRuleText(strings.Join(strings.Fields(trim), " "))
			if textTaskRe.MatchString(fold) || intentRe.MatchString(fold) || hasScope(fold) || ruleContextRe.MatchString(fold) ||
				temporaryRuleRe.MatchString(fold) || imperativeRuleRe.MatchString(strings.TrimRight(fold, ".!")) || strings.HasSuffix(trim, ":") {
				return "", ambiguous
			}
			continue
		}
		body = strings.Join(strings.Fields(body), " ")
		if sentence != "" || !isRuleDirective(body) {
			return "", ambiguous
		}
		sentence = label + ": " + body
	}
	if sentence == "" {
		return "", ""
	}
	// Never truncate a directive into a different one or retain a partial secret.
	if len([]rune(sentence)) > 240 {
		return "", ambiguous
	}
	if clean, blocked, _ := security.SanitizeText(prompt); blocked || clean != prompt || hasRuleDelimiter(sentence) {
		return "", "security_blocked"
	}
	return sentence, ""
}

// ExtractRuleCandidate returns only the explicit user rule eligible for queuing.
func ExtractRuleCandidate(prompt string) string {
	if !strings.Contains(prompt, ":") {
		return ""
	}
	sentence, _ := extractRuleSentence(prompt)
	return sentence
}

func inspectRuleCandidate(ek, sess string, ev schema.EventV2) (*autoCandidate, *SkipReason) {
	raw := ev.Prompt
	if !strings.EqualFold(strings.TrimSpace(ev.MessageRole), "user") {
		return nil, &SkipReason{ek, "rule", "non_user_message"}
	}
	switch strings.ToLower(strings.TrimSpace(ev.EventType)) {
	case "", "user_prompt", "user_message", "user_rule_candidate":
	default:
		return nil, &SkipReason{ek, "rule", "non_user_message"}
	}
	if strings.TrimSpace(raw) == "" {
		// A queued candidate is already one sentence. Never mine a new
		// candidate from a legacy or malformed multi-line queue entry.
		raw = ev.RuleText
		if strings.ContainsAny(raw, "\r\n") {
			return nil, &SkipReason{ek, "rule", "ambiguous_rule_prompt"}
		}
	}
	sentence, reason := extractRuleSentence(raw)
	if reason != "" {
		return nil, &SkipReason{ek, "rule", reason}
	}
	if sentence == "" {
		return nil, nil
	}
	idem := defaultStr(ev.IdempotencyKey, sha256Hex("rule\x00"+foldRuleText(sentence)))
	return &autoCandidate{ek, sess, schema.MemoryRecordV2{Kind: "rule", Title: sentence, Scope: "project", IdempotencyKey: idem}, ""}, nil
}

func foldRuleText(s string) string { return strings.ToLower(turkishFold.Replace(s)) }

func isRuleWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b >= 0x80
}

func hasPrefixWordPhrase(s, phrase string) bool {
	if !strings.HasPrefix(s, phrase) {
		return false
	}
	if len(s) == len(phrase) {
		return true
	}
	return !isRuleWordByte(s[len(phrase)])
}

func hasWordPhrase(s, phrase string) bool {
	if phrase == "" {
		return false
	}
	for off := 0; off <= len(s)-len(phrase); {
		idx := strings.Index(s[off:], phrase)
		if idx < 0 {
			return false
		}
		start := off + idx
		end := start + len(phrase)
		leftOK := start == 0 || !isRuleWordByte(s[start-1])
		rightOK := end == len(s) || !isRuleWordByte(s[end])
		if leftOK && rightOK {
			return true
		}
		off = start + 1
	}
	return false
}

func hasScope(folded string) bool {
	for _, p := range scopePhrases {
		if hasWordPhrase(folded, p) {
			return true
		}
	}
	return false
}

const autoJournalHMACDomain = "auto-journal-v1"

type signedJournalEnvelope struct {
	AuthVersion int             `json:"auth_version"`
	MAC         string          `json:"mac"`
	Payload     json.RawMessage `json:"payload"`
}

func readAndVerifyJournalPayload(projectRoot, stateDir string) ([]byte, bool, error) {
	jPath := filepath.Join(stateDir, "auto-journal.json")
	lfi, lerr := os.Lstat(jPath)
	if errors.Is(lerr, os.ErrNotExist) {
		return nil, false, nil
	}
	if lerr != nil {
		return nil, false, lerr
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%w: auto-journal.json must be a regular non-symlink file", workspace.ErrUntrustedState)
	}
	data, err := os.ReadFile(jPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	hmacKey, projID, hmacRequired, kerr := workspace.ProjectHMACKey(stateDir, projectRoot)
	if hmacRequired && kerr != nil {
		return nil, false, kerr
	}
	var env signedJournalEnvelope
	if json.Unmarshal(data, &env) == nil && env.AuthVersion == 1 && len(env.Payload) > 0 {
		if hmacRequired && !workspace.VerifyHMAC(hmacKey, autoJournalHMACDomain, projID, env.Payload, env.MAC) {
			return nil, false, fmt.Errorf("%w: auto-journal.json HMAC verification failed", workspace.ErrUntrustedState)
		}
		return env.Payload, true, nil
	}
	if hmacRequired {
		return nil, false, fmt.Errorf("%w: unsigned auto-journal.json rejected in project mode", workspace.ErrUntrustedState)
	}
	return data, true, nil
}

func loadJournal(stateDir string) (autoJournal, error) {
	return loadJournalForRoot("", stateDir)
}

func loadJournalForRoot(projectRoot, stateDir string) (autoJournal, error) {
	j := autoJournal{SchemaVersion: schema.SchemaVersion, SessionCounts: map[string]int{}, WrittenKeys: map[string]string{}}
	payload, exists, err := readAndVerifyJournalPayload(projectRoot, stateDir)
	if err != nil {
		return j, err
	}
	if !exists {
		if minRev, merr := workspace.ProjectJournalMinRev(stateDir, projectRoot); merr == nil && minRev > 0 {
			return j, fmt.Errorf("%w: auto-journal.json missing while journal_min_rev=%d", workspace.ErrUntrustedState, minRev)
		}
		return j, nil
	}
	if err := json.Unmarshal(payload, &j); err != nil {
		return j, fmt.Errorf("parse auto-journal.json: %w", err)
	}
	if minRev, merr := workspace.ProjectJournalMinRev(stateDir, projectRoot); merr != nil {
		return j, merr
	} else if minRev > 0 && j.Revision < minRev {
		return j, fmt.Errorf("%w: auto-journal.json revision rollback (%d < %d)", workspace.ErrUntrustedState, j.Revision, minRev)
	}
	if j.SessionCounts == nil {
		j.SessionCounts = map[string]int{}
	}
	if j.WrittenKeys == nil {
		j.WrittenKeys = map[string]string{}
	}
	return j, nil
}

func existingJournalRevision(projectRoot, stateDir string) uint64 {
	payload, exists, err := readAndVerifyJournalPayload(projectRoot, stateDir)
	if err != nil || !exists {
		return 0
	}
	var hdr struct {
		Revision uint64 `json:"revision"`
	}
	if err := json.Unmarshal(payload, &hdr); err != nil {
		return 0
	}
	return hdr.Revision
}

func saveJournal(stateDir string, j autoJournal) error {
	return saveJournalForRoot("", stateDir, j)
}

// InspectSignedJournal checks <stateDir>/auto-journal.json for projectRoot.
// Returns (true, nil) when a valid signed journal passes HMAC and revision checks;
// (false, nil) ONLY when the journal is absent or definitively invalid/tampered (unsigned in
// project mode, HMAC mismatch, corrupt JSON, or rolled-back revision);
// (false, err) on genuine I/O, non-regular/symlink, or trust-registry read errors so callers
// fail closed rather than deleting a healthy journal or resetting journal_min_rev.
func InspectSignedJournal(projectRoot, stateDir string) (bool, error) {
	jPath := filepath.Join(stateDir, "auto-journal.json")
	lfi, lerr := os.Lstat(jPath)
	if errors.Is(lerr, os.ErrNotExist) {
		return false, nil
	}
	if lerr != nil {
		return false, fmt.Errorf("stat auto-journal.json: %w", lerr)
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return false, fmt.Errorf("%w: auto-journal.json must be a regular non-symlink file", workspace.ErrUntrustedState)
	}
	data, rerr := os.ReadFile(jPath)
	if errors.Is(rerr, os.ErrNotExist) {
		return false, nil
	}
	if rerr != nil {
		return false, fmt.Errorf("read auto-journal.json: %w", rerr)
	}
	hmacKey, projID, hmacRequired, kerr := workspace.ProjectHMACKey(stateDir, projectRoot)
	if hmacRequired && kerr != nil {
		return false, kerr
	}
	minRev, merr := workspace.ProjectJournalMinRev(stateDir, projectRoot)
	if merr != nil {
		return false, merr
	}
	var payload []byte
	var env signedJournalEnvelope
	if json.Unmarshal(data, &env) == nil && env.AuthVersion == 1 && len(env.Payload) > 0 {
		if hmacRequired && !workspace.VerifyHMAC(hmacKey, autoJournalHMACDomain, projID, env.Payload, env.MAC) {
			return false, nil
		}
		payload = env.Payload
	} else {
		if hmacRequired {
			return false, nil
		}
		payload = data
	}
	var j autoJournal
	if json.Unmarshal(payload, &j) != nil {
		return false, nil
	}
	if minRev > 0 && j.Revision < minRev {
		return false, nil
	}
	return true, nil
}

func saveJournalForRoot(projectRoot, stateDir string, j autoJournal) error {
	j.SchemaVersion = schema.SchemaVersion
	// Strictly monotonic revision prevents ABA hash collisions on auto_journal_sig and blocks
	// replay of older signed journals in project mode via trusted.json's journal_min_rev floor.
	nextRev := j.Revision
	if diskRev := existingJournalRevision(projectRoot, stateDir); diskRev > nextRev {
		nextRev = diskRev
	}
	hmacKey, projID, hmacRequired, kerr := workspace.ProjectHMACKey(stateDir, projectRoot)
	if hmacRequired && kerr != nil {
		return kerr
	}
	if hmacRequired {
		if minRev, merr := workspace.ProjectJournalMinRev(stateDir, projectRoot); merr != nil {
			return merr
		} else if minRev > nextRev {
			nextRev = minRev
		}
	}
	j.Revision = nextRev + 1
	payload, err := json.Marshal(j)
	if err != nil {
		return err
	}
	out := append(payload, '\n')
	if hmacRequired {
		mac, merr := workspace.ComputeHMAC(hmacKey, autoJournalHMACDomain, projID, payload)
		if merr != nil {
			return merr
		}
		envBytes, eerr := json.Marshal(signedJournalEnvelope{
			AuthVersion: 1,
			MAC:         mac,
			Payload:     json.RawMessage(payload),
		})
		if eerr != nil {
			return eerr
		}
		out = append(envBytes, '\n')
	}
	jPath := filepath.Join(stateDir, "auto-journal.json")
	// Capture pre-write journal bytes so if AdvanceProjectJournalMinRev fails in project mode,
	// disk auto-journal.json is atomically restored to the prior revision (staying in sync with
	// both trusted.json and the caller's Markdown rollback).
	var prevRaw []byte
	prevExisted := false
	if hmacRequired {
		b, rerr := os.ReadFile(jPath)
		if rerr == nil {
			prevRaw = b
			prevExisted = true
		} else if !errors.Is(rerr, os.ErrNotExist) {
			return fmt.Errorf("snapshot auto-journal.json before write: %w", rerr)
		}
	}
	if err := workspace.WriteFileAtomic(jPath, out, 0o600); err != nil {
		return err
	}
	if hmacRequired {
		if aerr := workspace.AdvanceProjectJournalMinRev(stateDir, projectRoot, j.Revision); aerr != nil {
			if prevExisted {
				if rbErr := workspace.WriteFileAtomic(jPath, prevRaw, 0o600); rbErr != nil {
					return errors.Join(aerr, fmt.Errorf("rollback auto-journal.json: %w", rbErr))
				}
			} else {
				if rbErr := os.Remove(jPath); rbErr != nil && !errors.Is(rbErr, os.ErrNotExist) {
					return errors.Join(aerr, fmt.Errorf("rollback remove auto-journal.json: %w", rbErr))
				}
			}
			return aerr
		}
	}
	return nil
}

// MigrateAutoJournal validates a legacy external auto-journal.json, re-signs it with hmacKey
// into dstStateDir, and returns the persisted journal revision so trusted.json can initialize
// journal_min_rev cleanly. No-op (returns 0, nil) if no legacy auto-journal.json exists.
func MigrateAutoJournal(srcStateDir, dstStateDir, hmacKey, projectID string) (uint64, error) {
	srcPath := filepath.Join(filepath.Clean(srcStateDir), "auto-journal.json")
	lfi, err := os.Lstat(srcPath)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return 0, fmt.Errorf("%w: legacy auto-journal.json must be a regular non-symlink file", workspace.ErrUntrustedState)
	}
	raw, err := os.ReadFile(srcPath)
	if err != nil {
		return 0, err
	}
	payload := raw
	var env signedJournalEnvelope
	if json.Unmarshal(raw, &env) == nil && env.AuthVersion == 1 && len(env.Payload) > 0 {
		payload = env.Payload
	}
	var j autoJournal
	if err := json.Unmarshal(payload, &j); err != nil {
		return 0, fmt.Errorf("parse legacy auto-journal.json: %w", err)
	}
	j.SchemaVersion = schema.SchemaVersion
	if j.SessionCounts == nil {
		j.SessionCounts = map[string]int{}
	}
	if j.WrittenKeys == nil {
		j.WrittenKeys = map[string]string{}
	}
	if j.Revision == 0 {
		j.Revision = 1
	}
	normPayload, err := json.Marshal(j)
	if err != nil {
		return 0, err
	}
	mac, err := workspace.ComputeHMAC(hmacKey, autoJournalHMACDomain, projectID, normPayload)
	if err != nil {
		return 0, err
	}
	out, err := json.Marshal(signedJournalEnvelope{
		AuthVersion: 1,
		MAC:         mac,
		Payload:     json.RawMessage(normPayload),
	})
	if err != nil {
		return 0, err
	}
	if err := workspace.WriteFileAtomic(filepath.Join(filepath.Clean(dstStateDir), "auto-journal.json"), append(out, '\n'), 0o600); err != nil {
		return 0, err
	}
	return j.Revision, nil
}

func filterNonBrain(paths []string) []string {
	var out []string
	for _, p := range paths {
		if clean, ok := normalizeRelPath(p); ok && !isBrainPath(clean) {
			out = append(out, clean)
		}
	}
	return out
}

func uniqueSorted(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return slices.Compact(out)
}

func truncateRunes(s string, maxLen int) string {
	if r := []rune(s); len(r) > maxLen {
		return strings.TrimSpace(string(r[:maxLen]))
	}
	return s
}
