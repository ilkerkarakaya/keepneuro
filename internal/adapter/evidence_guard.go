package adapter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/retrieval"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/telemetry"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
	"gopkg.in/yaml.v3"
)

const (
	maxGuardVerifyBytes = 4 * 1024 * 1024
	maxGuardTitleRunes  = 64
	maxGuardNoticeToks  = 60
)

type guardCandidate struct {
	recID      string
	recPath    string
	recHead    []byte
	kind       string
	editedPath string
	isSolved   bool
}

// checkEditedEvidenceGuard checks whether any edited canonical relative file path
// has diverged on disk from a SHA-256 hash pinned in an active memory record's
// evidence_hashes map. It uses indexed file_anchors prefiltering for O(log N) skips
// on unrelated edits, checks all matching edited paths in multi-file patches, skips
// already-guarded records before choosing (preventing starvation), enforces a <=60-token
// notice ceiling, and shares the session token budget and watchdog gate.
// Intended ONLY for Claude Code and Codex CLI PostToolUse write tools (never Antigravity).
func checkEditedEvidenceGuard(ctx context.Context, h hookCtx, sessionID string, editedPaths []string) string {
	if ctx.Err() != nil || h.cfg.Off || strings.TrimSpace(sessionID) == "" || len(editedPaths) == 0 {
		return ""
	}
	normEdited := make([]string, 0, len(editedPaths))
	seenEdit := make(map[string]bool, len(editedPaths))
	var brainDir string
	for _, raw := range editedPaths {
		p := cleanCanonicalRel(raw)
		if p == "" || seenEdit[p] {
			continue
		}
		// Ordinary edits cannot be below either memory directory. Only
		// resolve ownership for a potential match, once per multi-file edit.
		if schema.IsAnyBrainPath(p) {
			if brainDir == "" {
				brainDir = schema.ActiveBrainDirOrDefault(h.canonRoot)
			}
			if schema.IsBrainPathFor(p, brainDir) {
				continue
			}
		}
		seenEdit[p] = true
		normEdited = append(normEdited, p)
	}
	if len(normEdited) == 0 {
		return ""
	}

	idx, err := index.OpenReadOnlyContext(ctx, h.stateDir, h.canonRoot)
	if err != nil {
		return ""
	}
	defer idx.Close()
	if !index.SchemaAtLeast(idx.SchemaVersion(), 2, 4) {
		return ""
	}

	// Drive the lookup from indexed file_anchors(kind='path') JOIN files(path) so unrelated
	// edits never scan the files table even in 10k+ file repositories.
	ph := make([]string, len(normEdited))
	qArgs := make([]any, len(normEdited))
	for i, ep := range normEdited {
		ph[i] = "?"
		qArgs[i] = strings.ToLower(ep)
	}
	querySQL := `
		SELECT DISTINCT f.path, f.kind, f.record_id, f.evidence_hashes, f.sha256
		FROM file_anchors fa
		JOIN files f ON f.path = fa.file_path
		WHERE fa.kind = 'path'
		  AND fa.key IN (` + strings.Join(ph, ",") + `)
		  AND f.derived = 1
		  AND f.evidence_hashes != ''
		  AND lower(f.record_status) NOT IN ('superseded', 'deprecated')
		ORDER BY CASE WHEN lower(f.kind) = 'solved' OR lower(f.path) LIKE '.brain/memory/solved/%' OR lower(f.path) LIKE 'brain/memory/solved/%' THEN 0 ELSE 1 END ASC, f.path ASC`
	rows, err := idx.DB().QueryContext(ctx, querySQL, qArgs...)
	if err != nil {
		return ""
	}
	type pinnedRow struct {
		path, kind, recID, evidHashes, recSHA string
	}
	var pinned []pinnedRow
	for rows.Next() {
		var r pinnedRow
		if rows.Scan(&r.path, &r.kind, &r.recID, &r.evidHashes, &r.recSHA) == nil {
			pinned = append(pinned, r)
		}
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil || len(pinned) == 0 {
		return ""
	}

	// Collect ALL exact canonical path matches across all edited paths (never break before hash checks).
	type matchItem struct {
		row         pinnedRow
		editedPath  string
		expectedSHA string
		isSolved    bool
	}
	caseInsensitive := workspace.IsPathCaseInsensitive(h.canonRoot)
	var matches []matchItem
	for _, r := range pinned {
		var hashes map[string]string
		if json.Unmarshal([]byte(r.evidHashes), &hashes) != nil || len(hashes) == 0 {
			continue
		}
		// Skip records with malformed/sentinel digests (e.g., "__invalid__") so PostToolUse
		// never emits false drift warnings on unchanged files.
		allValid := true
		for _, v := range hashes {
			if !isValidGuardSHA256Hex(v) {
				allValid = false
				break
			}
		}
		if !allValid {
			continue
		}
		isSolved := strings.EqualFold(strings.TrimSpace(r.kind), "solved") ||
			schema.IsAnyBrainSolvedPath(r.path)
		for _, ep := range normEdited {
			if sha, ok := lookupExactEvidenceHash(hashes, ep, caseInsensitive); ok && isValidGuardSHA256Hex(sha) {
				matches = append(matches, matchItem{
					row:         r,
					editedPath:  ep,
					expectedSHA: sha,
					isSolved:    isSolved,
				})
			}
		}
	}
	if len(matches) == 0 {
		return ""
	}

	rootHandle, err := os.OpenRoot(h.canonRoot)
	if err != nil {
		return ""
	}
	defer rootHandle.Close()
	ignoreMatcher, err := workspace.NewIgnoreMatcherForRoot(rootHandle, h.canonRoot, nil)
	if err != nil {
		return ""
	}

	type cachedEvDigest struct {
		readable  bool
		canonical string
		raw       string
		isBin     bool
	}
	type cachedRecHash struct {
		sha  string
		head []byte
	}
	recDisk := make(map[string]cachedRecHash, len(pinned))
	evDigests := make(map[string]cachedEvDigest, len(normEdited))
	seenRec := map[string]bool{}
	var drifted []guardCandidate
	for _, m := range matches {
		recID := strings.TrimSpace(m.row.recID)
		if recID == "" {
			recID = m.row.path
		}
		if seenRec[recID] {
			continue
		}
		// Fail-closed freshness & active-ignore verification on the pinned memory record itself
		// in a single FD-bound open so ignore, hash, and fallback frontmatter title always come
		// from the exact same verified byte stream (zero second open / zero TOCTOU).
		if m.row.recSHA == "" {
			continue
		}
		curRec, recCached := recDisk[m.row.path]
		if !recCached {
			sha, head := hashAndPeekFileUnderRoot(rootHandle, h.canonRoot, m.row.path, ignoreMatcher, 4096)
			curRec = cachedRecHash{sha: sha, head: head}
			recDisk[m.row.path] = curRec
		}
		if curRec.sha == "" || !strings.EqualFold(curRec.sha, m.row.recSHA) {
			continue
		}
		dig, cached := evDigests[m.editedPath]
		if !cached {
			canon, raw, isBin, herr := workspace.HashEvidenceFileWithMatcher(rootHandle, h.canonRoot, m.editedPath, maxGuardVerifyBytes, ignoreMatcher)
			dig = cachedEvDigest{readable: herr == nil, canonical: canon, raw: raw, isBin: isBin}
			evDigests[m.editedPath] = dig
		}
		// Distinguish unreadable/symlink/oversized files from genuine content drift (zero false injections).
		if !dig.readable {
			continue
		}
		exp := strings.ToLower(strings.TrimSpace(m.expectedSHA))
		if dig.raw == exp || (!dig.isBin && dig.canonical == exp) {
			continue
		}
		seenRec[recID] = true
		drifted = append(drifted, guardCandidate{
			recID:      recID,
			recPath:    m.row.path,
			recHead:    curRec.head,
			kind:       m.row.kind,
			editedPath: m.editedPath,
			isSolved:   m.isSolved,
		})
	}
	if len(drifted) == 0 || ctx.Err() != nil {
		return ""
	}

	usage, err := telemetry.OpenContext(ctx, h.stateDir)
	if err != nil {
		return ""
	}
	defer func() {
		if usage != nil {
			_ = usage.Close()
		}
	}()

	// Check session dedup BEFORE picking one candidate so already-guarded files never starve
	// newly drifted files in multi-file patches.
	rem, delivered, _, _, err := usage.SessionSnapshotFull(ctx, sessionID, "", h.cfg.TokenBudgetSession)
	if err != nil || rem <= 0 {
		return ""
	}
	var chosen *guardCandidate
	for i := range drifted {
		guardID := "guard:" + drifted[i].recID
		if delivered[guardID] != "" {
			continue
		}
		chosen = &drifted[i]
		break
	}
	if chosen == nil || ctx.Err() != nil {
		return ""
	}

	title := resolveVerifiedRecordHeading(ctx, idx, chosen.recPath, chosen.recHead)
	notice := formatEvidenceGuardNotice(*chosen, title)
	if notice == "" {
		return ""
	}
	toks := retrieval.EstimateTokens(notice)
	if toks <= 0 {
		toks = 1
	}
	if toks > rem {
		return ""
	}

	guardID := "guard:" + chosen.recID
	cands := []telemetry.DeliveredItem{{
		RecordID:  guardID,
		RecordSHA: "1",
		Tokens:    toks,
		Path:      chosen.editedPath,
	}}
	if ctx.Err() != nil {
		return ""
	}
	if h.gate != nil {
		admitted, prep, rerr := usage.PrepareReserveWithOverhead(ctx, sessionID, guardID, cands, 0, h.cfg.TokenBudgetSession)
		if rerr != nil || len(admitted) == 0 || prep == nil {
			if prep != nil {
				prep.Rollback()
			}
			return ""
		}
		if !h.gate.stageCommit(&hookPendingCommit{
			usage:    usage,
			prepared: prep,
			meta: lateWriteMeta{
				stateDir:  h.stateDir,
				sessionID: sessionID,
				turnKey:   guardID,
				admitted:  admitted,
			},
		}) {
			usage = nil
			return ""
		}
		usage = nil
		return notice
	}
	admitted, rerr := usage.ReserveAndRecordWithOverhead(ctx, sessionID, guardID, cands, 0, h.cfg.TokenBudgetSession)
	if rerr != nil || len(admitted) == 0 {
		return ""
	}
	return notice
}

func cleanCanonicalRel(raw string) string {
	// Use filepath.ToSlash and preserve leading/trailing whitespace so POSIX literal backslashes
	// and space-prefixed paths never collide in PostToolUse evidence checks.
	if raw == "" {
		return ""
	}
	p := path.Clean(filepath.ToSlash(raw))
	if p == "" || p == "." || strings.HasPrefix(p, "..") || strings.HasPrefix(p, "/") {
		return ""
	}
	return p
}

func lookupExactEvidenceHash(hashes map[string]string, relPath string, caseInsensitive bool) (string, bool) {
	if sha, ok := hashes[relPath]; ok {
		return strings.TrimSpace(sha), true
	}
	for k, v := range hashes {
		ck := cleanCanonicalRel(k)
		if ck == relPath || (caseInsensitive && strings.EqualFold(ck, relPath)) {
			return strings.TrimSpace(v), true
		}
	}
	return "", false
}

func hashAndPeekFileUnderRoot(root *os.Root, canonRoot, relPath string, matcher *workspace.IgnoreMatcher, maxPeek int) (string, []byte) {
	if root == nil || relPath == "" || strings.ContainsRune(relPath, 0) {
		return "", nil
	}
	_, f, _, err := workspace.OpenNonIgnoredRegularFile(root, canonRoot, relPath, maxGuardVerifyBytes, matcher)
	if err != nil {
		return "", nil
	}
	defer f.Close()
	h := sha256.New()
	var head []byte
	buf := make([]byte, 4096)
	var total int64
	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > maxGuardVerifyBytes {
				return "", nil
			}
			_, _ = h.Write(buf[:n])
			if len(head) < maxPeek {
				need := maxPeek - len(head)
				if need > n {
					need = n
				}
				head = append(head, buf[:need]...)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", nil
		}
	}
	return hex.EncodeToString(h.Sum(nil)), head
}

func resolveVerifiedRecordHeading(ctx context.Context, idx *index.Store, recPath string, verifiedHead []byte) string {
	var heading string
	_ = idx.DB().QueryRowContext(ctx, `SELECT heading FROM passages WHERE file_path = ? ORDER BY line_start ASC LIMIT 1`, recPath).Scan(&heading)
	heading = strings.TrimSpace(strings.TrimLeft(heading, "# "))
	if i := strings.LastIndex(heading, ">"); i >= 0 {
		heading = strings.TrimSpace(heading[i+1:])
	}
	if heading != "" || len(verifiedHead) == 0 {
		return heading
	}
	// Fallback to YAML frontmatter title extracted ONLY from the exact verified byte stream
	// hashed during the single FD-bound freshness check (never re-opens the file).
	lines := strings.Split(strings.ReplaceAll(string(verifiedHead), "\r\n", "\n"), "\n")
	if len(lines) >= 3 && strings.TrimSpace(lines[0]) == "---" {
		for i := 1; i < len(lines); i++ {
			if t := strings.TrimSpace(lines[i]); t == "---" || t == "..." {
				var fm struct {
					Title string `yaml:"title"`
				}
				if yaml.Unmarshal([]byte(strings.Join(lines[1:i], "\n")), &fm) == nil {
					return strings.TrimSpace(fm.Title)
				}
				break
			}
		}
	}
	return ""
}

func isValidGuardSHA256Hex(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func formatEvidenceGuardNotice(c guardCandidate, title string) string {
	cleanID, blkID, _ := security.SanitizeText(c.recID)
	cleanPath, blkP, _ := security.SanitizeText(c.editedPath)
	cleanRecPath, blkRP, _ := security.SanitizeText(c.recPath)
	if blkID || blkP || blkRP || strings.TrimSpace(cleanID) == "" || strings.TrimSpace(cleanPath) == "" {
		return ""
	}
	cleanID = strings.Join(strings.Fields(cleanID), " ")
	cleanPath = strings.Join(strings.Fields(cleanPath), " ")
	cleanRecPath = strings.Join(strings.Fields(cleanRecPath), " ")
	cleanTitle := ""
	if strings.TrimSpace(title) != "" {
		if ct, blkT, _ := security.SanitizeText(title); !blkT {
			cleanTitle = truncateStringRunes(strings.Join(strings.Fields(ct), " "), maxGuardTitleRunes)
		}
	}
	label := "Drift"
	action := "Evidence changed"
	if c.isSolved {
		label = "Fix-Guard"
		action = "Pinned fix modified"
	}
	var notice string
	if cleanTitle != "" {
		notice = fmt.Sprintf("[KeepNeuro %s | %s | %s] %s (%s). See %s.", label, cleanID, cleanPath, action, cleanTitle, cleanRecPath)
	} else {
		notice = fmt.Sprintf("[KeepNeuro %s | %s | %s] %s. See %s.", label, cleanID, cleanPath, action, cleanRecPath)
	}
	// Hard <=60-token ceiling on the rendered notice (even with 200+ char filenames or IDs).
	if retrieval.EstimateTokens(notice) > maxGuardNoticeToks {
		notice = fmt.Sprintf("[KeepNeuro %s | %s | %s] %s. See %s.", label, cleanID, cleanPath, action, cleanRecPath)
	}
	if retrieval.EstimateTokens(notice) > maxGuardNoticeToks {
		shortID := truncateStringRunes(cleanID, 24)
		shortBase := truncateStringRunes(path.Base(cleanPath), 32)
		notice = fmt.Sprintf("[KeepNeuro %s | %s] %s (%s).", label, shortID, action, shortBase)
	}
	if retrieval.EstimateTokens(notice) > maxGuardNoticeToks {
		rs := []rune(notice)
		for len(rs) > 16 && retrieval.EstimateTokens(string(rs)+"...") > maxGuardNoticeToks {
			rs = rs[:len(rs)-8]
		}
		notice = strings.TrimSpace(string(rs)) + "..."
	}
	if retrieval.EstimateTokens(notice) > maxGuardNoticeToks {
		return ""
	}
	return notice
}
