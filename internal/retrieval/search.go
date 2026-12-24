package retrieval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

const (
	maxQueryBytes = 4096
	maxQueryTerms = 24
)

// SearchOpts controls strictness, token budgets, read-time freshness, deduplication, and diagnostics.
type SearchOpts struct {
	Query              string
	Strict             bool
	SolvedOnly         bool
	IncludeSuperseded  bool
	CompactHeader      bool
	IncludeEnvelope    bool
	BudgetTokens       int
	MaxHits            int
	StrictFloor        float64
	VerifyFreshness    bool
	SkipIDs            map[string]string
	IncludeDiagnostics bool
}

type queryAnchors struct{ paths, symbols, errors, records []string }

type ftsRow struct {
	passageID                                                int64
	lineStart, lineEnd, page, derived                        int
	filePath, heading, body, fileSHA, kind, recID, recStatus string
	errSigs, evidPaths, evidHashes                           string
	rank                                                     float64
}

// IsComparisonQuery reports whether query explicitly requests a comparison or contradiction check.
func IsComparisonQuery(query string) bool {
	return comparisonCueRe.MatchString(foldText(query))
}

// HasStrictSignal performs a zero-I/O pre-filter reporting whether query contains
// at least one informative token or strong anchor and is not a mechanical edit prompt.
func HasStrictSignal(query string) bool {
	if len(query) > maxQueryBytes {
		query = trimCleanUTF8(query, maxQueryBytes)
	}
	if strings.TrimSpace(query) == "" {
		return false
	}
	terms := capStrings(dedupeStrings(NormalizeTokens(query)), maxQueryTerms)
	anchors := extractAnchors(query)
	if len(terms) == 0 && len(anchors.paths) == 0 && len(anchors.symbols) == 0 && len(anchors.errors) == 0 && len(anchors.records) == 0 {
		return false
	}
	return !isMechanicalEditPrompt(query, anchors)
}

// Search executes bilingual FTS5 retrieval with strict abstention, read-time freshness,
// fail-closed security filtering, and hard token-budget packing.
func Search(ctx context.Context, store *index.Store, opts SearchOpts) (schema.RecallResultV2, error) {
	if store == nil || store.DB() == nil {
		return schema.RecallResultV2{}, errors.New("retrieval: nil index store")
	}
	rawQuery := opts.Query
	query := rawQuery
	if len(query) > maxQueryBytes {
		query = trimCleanUTF8(query, maxQueryBytes)
	}
	// Evaluate secret presence on BOTH the full raw query (before 4096-byte truncation)
	// and the truncated query BEFORE any early return (e.g. negative budget_exhausted)
	// so neither CLI `kn recall --json` nor MCP `kn_recall` can ever echo secret material.
	queryHasSecret := security.ContainsSecret(rawQuery) || (query != rawQuery && security.ContainsSecret(query))
	safeResQuery := query
	if queryHasSecret {
		safeResQuery = "[REDACTED]"
	}
	if opts.BudgetTokens < 0 {
		return schema.RecallResultV2{
			SchemaVersion: schema.SchemaVersion,
			Query:         safeResQuery,
			Strict:        opts.Strict,
			Abstained:     true,
			Reason:        "budget_exhausted",
		}, nil
	}
	budget, maxHits, floor := opts.BudgetTokens, opts.MaxHits, opts.StrictFloor
	if budget == 0 {
		budget = 600
		if opts.Strict {
			budget = schema.DefaultConfig().TokenBudgetTurn
		}
	} else {
		maxBudget := 2000
		if opts.Strict {
			maxBudget = 400
		}
		if budget > maxBudget {
			budget = maxBudget
		}
	}
	if maxHits <= 0 {
		maxHits = 8
		if opts.Strict {
			maxHits = 3
		}
	}
	if floor <= 0 {
		floor = 0.25
	}
	verifyFresh := opts.VerifyFreshness || opts.Strict
	res := schema.RecallResultV2{SchemaVersion: schema.SchemaVersion, Query: safeResQuery, Strict: opts.Strict, BudgetTokens: budget}

	terms := capStrings(dedupeStrings(NormalizeTokens(query)), maxQueryTerms)
	anchors := extractAnchors(query)
	if opts.SolvedOnly {
		if normKeys := index.ErrorSignatureAnchorKeys(query); len(normKeys) > 0 {
			anchors.errors = dedupeStrings(append(anchors.errors, normKeys...))
		}
	}
	if len(terms) == 0 && len(anchors.paths) == 0 && len(anchors.symbols) == 0 && len(anchors.errors) == 0 && len(anchors.records) == 0 {
		res.Abstained, res.Reason = true, "no_informative_terms"
		return res, nil
	}
	if opts.Strict && isMechanicalEditPrompt(query, anchors) {
		res.Abstained, res.Reason = true, "mechanical_edit"
		return res, nil
	}

	totalDocs, err := store.CachedPassageCount(ctx)
	if err != nil {
		return res, err
	}
	if totalDocs == 0 {
		res.Abstained, res.Reason = true, "empty_index"
		if opts.IncludeDiagnostics && !queryHasSecret && len(terms) > 0 {
			res.UnmatchedTerms = terms
		}
		return res, nil
	}

	termDF := make(map[string]int, len(terms))
	if opts.IncludeDiagnostics {
		var unmatched []string
		for _, t := range terms {
			df, err := queryTermDF(ctx, store, t)
			if err != nil {
				return res, err
			}
			termDF[t] = df
			if df == 0 && !queryHasSecret && !security.ContainsSecret(t) {
				unmatched = append(unmatched, t)
			}
		}
		if len(unmatched) > 0 {
			res.UnmatchedTerms = unmatched
		}
	}

	// DB-verified recordScoped: validate hyphenated record anchors against indexed file_anchors
	// (or canonical tracking prefixes like ADR/RFC/CVE/INC/BUG/DEC/SOL) so version/port tokens
	// like node-20, gpt-54, or port-8080 never cause false abstention.
	if len(anchors.records) > 0 {
		anchors.records = verifyRecordAnchors(ctx, store, anchors.records)
	}

	candLimit := max(maxHits*8, 32)
	excludeInactive := !opts.IncludeSuperseded
	rawRows, err := fetchCandidates(ctx, store, terms, anchors, excludeInactive, opts.SolvedOnly, candLimit)
	if err != nil {
		return res, err
	}
	if len(rawRows) == 0 {
		res.Abstained, res.Reason = true, "no_matches"
		if opts.Strict {
			res.Reason = "below_strict_floor"
		}
		return res, nil
	}

	nonPathTerms := terms
	if len(anchors.paths) > 0 {
		nonPathTerms = capStrings(dedupeStrings(NormalizeTokens(pathAnchorRe.ReplaceAllString(query, " "))), maxQueryTerms)
	}

	rowWords := make([]map[string]bool, len(rawRows))
	for i, r := range rawRows {
		rowWords[i] = foldWordsSet(r.filePath + " " + r.heading + " " + r.body + " " + r.errSigs + " " + r.evidPaths)
	}
	if !opts.IncludeDiagnostics {
		if err := populateLazyTermDF(ctx, store, terms, rowWords, opts.Strict, termDF); err != nil {
			return res, err
		}
	}

	type scoredRow struct {
		row        ftsRow
		score      float64
		recPrimary bool
		recMatch   bool
	}
	errSigKeyCache := map[string]map[string]bool{}
	var scored []scoredRow
	for i, r := range rawRows {
		sc, confirmed, recPrimary, recMatch := scoreCandidate(r, rowWords[i], terms, nonPathTerms, termDF, totalDocs, anchors, opts.Strict, errSigKeyCache)
		if opts.Strict && (sc < floor || !confirmed) {
			continue
		}
		scored = append(scored, scoredRow{row: r, score: math.Round(sc*10000) / 10000, recPrimary: recPrimary, recMatch: recMatch})
	}
	// On strict queries explicitly citing record ID(s) (e.g. ADR-010, BUG-104, INC-418) without a
	// cross-source comparison or extra file path, keep only matching record passages (preferring primary
	// record_id/path/heading matches, and abstaining cleanly if the cited record does not exist).
	recordScoped := opts.Strict && len(anchors.records) > 0 && len(anchors.paths) == 0 && !comparisonCueRe.MatchString(foldText(query))
	if recordScoped {
		filtered := scored[:0]
		for _, sc := range scored {
			if sc.recPrimary {
				filtered = append(filtered, sc)
			}
		}
		scored = filtered
	}
	sort.Slice(scored, func(i, j int) bool {
		a, b := scored[i], scored[j]
		if a.score != b.score {
			return a.score > b.score
		}
		if a.row.derived != b.row.derived {
			return a.row.derived > b.row.derived
		}
		if a.row.filePath != b.row.filePath {
			return a.row.filePath < b.row.filePath
		}
		return a.row.lineStart < b.row.lineStart
	})

	var rootHandle *os.Root
	var ignoreMatcher *workspace.IgnoreMatcher
	var ignoreLoadFailed bool
	if verifyFresh && len(scored) > 0 {
		if rh, err := os.OpenRoot(store.CanonicalRoot()); err == nil {
			rootHandle = rh
			defer rootHandle.Close()
		}
		if im, err := workspace.NewIgnoreMatcherForRoot(rootHandle, store.CanonicalRoot(), nil); err == nil {
			ignoreMatcher = im
		} else {
			ignoreLoadFailed = true
		}
	}

	candCap := max(maxHits*2, 6)
	perFileCap := 0
	if opts.Strict && maxHits >= 2 && !recordScoped {
		perFileCap = 2
	}
	type fileVerifyResult struct {
		fresh    bool
		ignored  bool
		tooLarge bool
	}
	var verifiedCands []schema.RecallHitV2
	freshCache := map[string]fileVerifyResult{}
	evidItemCache := map[string]evidVerifyStatus{}
	evidFreshCache := map[string]evidVerifyStatus{}
	evidPathCache, liveFallbackReason := map[string]bool{}, map[string]string{}
	legacyPreV25DB := store.SchemaVersion() == "" || index.CompareSchemaVersion(store.SchemaVersion(), "2.5") < 0
	perFileCount := map[string]int{}
	rejected, staleEvidence, missingEvHash, invalidEvHash, verifySizeLimit, excludedIgnore, skippedDedup, liveFallbacks := 0, 0, 0, 0, 0, 0, 0, 0
	for _, sc := range scored {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		if len(verifiedCands) >= candCap {
			break
		}
		r := sc.row
		if perFileCap > 0 && perFileCount[r.filePath] >= perFileCap {
			continue
		}
		recID := deriveRecordID(r)
		if opts.SkipIDs != nil && opts.SkipIDs[recID] == r.fileSHA {
			skippedDedup++
			continue
		}
		if excludeInactive && extract.IsInactiveStatus(r.recStatus) {
			continue
		}
		if legacyPreV25DB {
			// Pre-v2.5 read-only indexes may contain legacy unredacted code, structured, Markdown,
			// or split rules.md passages. Fail closed across CLI, hooks, and MCP until schema >= 2.5
			// sync re-extracts the index cleanly.
			rejected++
			continue
		}
		hitVerified := verifyFresh
		if verifyFresh {
			if ignoreLoadFailed {
				excludedIgnore++
				continue
			}
			// Always verify via verifyFileFresh -> OpenNonIgnoredRegularFile before evaluating
			// ignore rules so nested `.gitignore` negations (e.g. `!keep.md` under `/docs/private/**`)
			// are loaded lazily via EnsureDirFromRoot instead of prematurely rejected by root rules.
			fileCacheKey := "raw\x00" + r.filePath + "\x00" + r.fileSHA
			fv, ok := freshCache[fileCacheKey]
			if !ok {
				fresh, ignoredOnOpen, tooLargeOnOpen := verifyFileFresh(rootHandle, store.CanonicalRoot(), r.filePath, r.fileSHA, ignoreMatcher)
				fv = fileVerifyResult{fresh: fresh, ignored: ignoredOnOpen, tooLarge: tooLargeOnOpen}
				freshCache[fileCacheKey] = fv
			}
			if fv.ignored {
				excludedIgnore++
				continue
			}
			if fv.tooLarge {
				verifySizeLimit++
				continue
			}
			if !fv.fresh {
				recordLiveReason := func(reason string) {
					switch reason {
					case "invalid_evidence_hash":
						invalidEvHash++
					case "missing_evidence_hash":
						missingEvHash++
					case "stale_evidence":
						staleEvidence++
					case "excluded_ignore":
						excludedIgnore++
					case "verify_size_limit":
						verifySizeLimit++
					default:
						rejected++
					}
				}
				if r.derived == 0 {
					if prevReason, tried := liveFallbackReason[r.filePath]; tried {
						recordLiveReason(prevReason)
						continue
					}
					if liveFallbacks < 2 {
						liveFallbacks++
						if hit, ok, liveReason := extractFreshSourceHit(rootHandle, store.CanonicalRoot(), ignoreMatcher, evidItemCache, r, terms, nonPathTerms, termDF, totalDocs, anchors, opts.Strict, recordScoped, excludeInactive, floor, opts.SkipIDs); ok {
							liveFallbackReason[r.filePath] = ""
							verifiedCands = append(verifiedCands, hit)
							perFileCount[r.filePath]++
							continue
						} else {
							liveFallbackReason[r.filePath] = liveReason
							recordLiveReason(liveReason)
							continue
						}
					}
				}
				rejected++
				continue
			}
			evComplete := true
			if strings.TrimSpace(r.evidPaths) != "" || strings.TrimSpace(r.evidHashes) != "" {
				var evInvalid bool
				evComplete, evInvalid = hasCompleteEvidenceHashes(r.evidPaths, r.evidHashes)
				if evInvalid {
					invalidEvHash++
					continue
				}
				if !evComplete {
					if opts.Strict {
						missingEvHash++
						continue
					}
					hitVerified = false
				}
			}
			// When evComplete && r.evidHashes != "", verifyEvidenceHashesFresh already opens every
			// required evidence file through OpenNonIgnoredRegularFile (ignore, symlink, size cap,
			// and live SHA-256), avoiding redundant double file opens on the hot recall path.
			if strings.TrimSpace(r.evidPaths) != "" && (!evComplete || strings.TrimSpace(r.evidHashes) == "") {
				evPathsOK, seenEP := evidPathCache[fileCacheKey]
				if !seenEP {
					evPathsOK = verifyEvidencePathsExistAndAllowed(rootHandle, store.CanonicalRoot(), ignoreMatcher, r.evidPaths)
					evidPathCache[fileCacheKey] = evPathsOK
				}
				if !evPathsOK {
					staleEvidence++
					continue
				}
			}
			if strings.TrimSpace(r.evidHashes) != "" {
				evOut, seen := evidFreshCache[r.filePath]
				if !seen {
					evOut = verifyEvidenceHashesFresh(rootHandle, store.CanonicalRoot(), ignoreMatcher, evidItemCache, r.evidHashes)
					evidFreshCache[r.filePath] = evOut
				}
				if evOut != evidVerifyMatch {
					switch evOut {
					case evidVerifyTooLarge:
						verifySizeLimit++
					case evidVerifyIgnored:
						excludedIgnore++
					default:
						staleEvidence++
					}
					continue
				}
			}
		}
		if schema.IsAnyBrainRulesPath(r.filePath) {
			filteredBody, newStart, newEnd, keep, ruleReason, ruleVerified := filterRuleBlocksForRecall(r.body, r.lineStart, r.lineEnd, opts.Strict, excludeInactive, verifyFresh, rootHandle, store.CanonicalRoot(), ignoreMatcher, evidItemCache)
			if !keep {
				switch ruleReason {
				case "invalid_evidence_hash":
					invalidEvHash++
				case "missing_evidence_hash":
					missingEvHash++
				case "verify_size_limit":
					verifySizeLimit++
				case "excluded_ignore":
					excludedIgnore++
				case "stale_evidence":
					staleEvidence++
				default:
					rejected++
				}
				continue
			}
			r.body = filteredBody
			r.lineStart = newStart
			r.lineEnd = newEnd
			if !ruleVerified {
				hitVerified = false
			}
		}
		cleanID, blkID, _ := security.SanitizeText(recID)
		cleanPath, blkP, _ := security.SanitizeText(r.filePath)
		cleanHead, blkH, _ := security.SanitizeText(r.heading)
		cleanBody, blkB, _ := security.SanitizeText(r.body)
		if blkID || blkP || blkH || blkB {
			rejected++
			continue
		}
		if cleanBody != "" {
			normBody := strings.ReplaceAll(strings.ReplaceAll(cleanBody, "\r\n", "\n"), "\r", "\n")
			if strings.Join(extract.SanitizeLinesForPath(r.filePath, strings.Split(normBody, "\n")), "\n") != normBody {
				rejected++
				continue
			}
		}
		title := cleanHead
		if title == "" {
			title = path.Base(cleanPath)
		}
		verifiedCands = append(verifiedCands, schema.RecallHitV2{
			RecordID: cleanID, RecordSHA: r.fileSHA, Kind: r.kind, Status: extract.CanonicalStatus(r.recStatus), Title: title, Path: cleanPath,
			Heading: cleanHead, LineStart: r.lineStart, LineEnd: r.lineEnd, Page: r.page,
			Snippet: cleanBody, Score: sc.score, Verified: hitVerified,
		})
		perFileCount[r.filePath]++
	}

	if opts.Strict && !opts.SolvedOnly && len(verifiedCands) >= 2 && verifiedCands[0].Score >= 1.2 && !IsComparisonQuery(query) {
		// Confidence-adaptive pruning BEFORE packing so a lone high-signal hit receives the full turn budget
		// and Turn 2..N re-searches preserve identical pruning consistency.
		pruned := verifiedCands[:1]
		topScore := verifiedCands[0].Score
		for _, c := range verifiedCands[1:] {
			if c.Score >= 0.35 && topScore/max(c.Score, 0.001) < 3.5 {
				pruned = append(pruned, c)
			}
		}
		verifiedCands = pruned
	}

	windowTerms := append(append([]string(nil), terms...), anchors.symbols...)
	windowTerms = append(windowTerms, anchors.errors...)
	windowTerms = append(windowTerms, anchors.records...)
	withEnvelope := opts.Strict || opts.IncludeEnvelope
	packed, used := PackHitsWithOptions(verifiedCands, windowTerms, budget, maxHits, opts.SkipIDs, withEnvelope, opts.CompactHeader, opts.Strict && !recordScoped)
	if len(packed) == 0 {
		res.Abstained, res.Reason = true, "no_matches"
		totalDropped := excludedIgnore + invalidEvHash + missingEvHash + verifySizeLimit + staleEvidence + rejected + skippedDedup
		switch {
		case len(verifiedCands) > 0 && budget < minimumEnvelopeBudget(withEnvelope, opts.CompactHeader):
			res.Reason = "budget_exhausted"
		case excludedIgnore > 0 && excludedIgnore == totalDropped:
			res.Reason = "excluded_ignore"
		case invalidEvHash > 0 && invalidEvHash == totalDropped:
			res.Reason = "invalid_evidence_hash"
		case missingEvHash > 0 && missingEvHash == totalDropped:
			res.Reason = "missing_evidence_hash"
		case verifySizeLimit > 0 && verifySizeLimit == totalDropped:
			res.Reason = "verify_size_limit"
		case staleEvidence > 0 && staleEvidence == totalDropped:
			res.Reason = "stale_evidence"
		case totalDropped > 0:
			res.Reason = "stale_or_deduped"
		case opts.Strict:
			res.Reason = "below_strict_floor"
		}
		return res, nil
	}
	res.Hits, res.UsedTokens = packed, used
	return res, nil
}

func deriveRecordID(r ftsRow) string {
	if r.recID != "" {
		return r.recID
	}
	if r.lineStart > 0 && r.lineEnd >= r.lineStart {
		return fmt.Sprintf("%s:L%d-L%d", r.filePath, r.lineStart, r.lineEnd)
	}
	if r.page > 0 {
		return fmt.Sprintf("%s#p%d", r.filePath, r.page)
	}
	return r.filePath
}

func queryTermDF(ctx context.Context, store *index.Store, term string) (int, error) {
	clause := ftsClause(ExpandQueryVariants(term))
	if clause == "" {
		return 0, nil
	}
	var df int
	if err := store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM passages_fts WHERE passages_fts MATCH ?`, clause).Scan(&df); err != nil {
		return 0, fmt.Errorf("term df %q: %w", term, err)
	}
	return df, nil
}

func populateLazyTermDF(ctx context.Context, store *index.Store, terms []string, rowWords []map[string]bool, strict bool, termDF map[string]int) error {
	var parts []string
	var args []any
	for _, t := range terms {
		if strict && (len(t) < 3 || genericCodeWords[t] || isASCIIDigits(t)) {
			continue
		}
		vs := ExpandQueryVariants(t)
		present := false
		for _, ws := range rowWords {
			if setMatchesAny(ws, vs) {
				present = true
				break
			}
		}
		if !present {
			continue
		}
		clause := ftsClause(vs)
		if clause == "" {
			continue
		}
		parts = append(parts, `SELECT ?, COUNT(*) FROM passages_fts WHERE passages_fts MATCH ?`)
		args = append(args, t, clause)
	}
	if len(parts) == 0 {
		return nil
	}
	rows, err := store.DB().QueryContext(ctx, strings.Join(parts, ` UNION ALL `), args...)
	if err != nil {
		return fmt.Errorf("lazy term df: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var term string
		var df int
		if err := rows.Scan(&term, &df); err != nil {
			return err
		}
		termDF[term] = df
	}
	return rows.Err()
}

func fetchCandidates(ctx context.Context, store *index.Store, terms []string, anchors queryAnchors, strict, solvedOnly bool, limit int) ([]ftsRow, error) {
	ftsRows, err := queryFTS(ctx, store, buildMatchQuery(terms, anchors), strict, solvedOnly, limit)
	if err != nil {
		return nil, err
	}
	directRows, err := queryDirectAnchors(ctx, store, anchors, strict, solvedOnly, limit)
	if err != nil {
		return nil, err
	}
	if len(directRows) == 0 {
		return ftsRows, nil
	}
	seen := make(map[int64]bool, len(ftsRows)+len(directRows))
	out := make([]ftsRow, 0, len(ftsRows)+len(directRows))
	for _, r := range ftsRows {
		seen[r.passageID] = true
		out = append(out, r)
	}
	for _, r := range directRows {
		if !seen[r.passageID] {
			seen[r.passageID] = true
			out = append(out, r)
		}
	}
	return out, nil
}

func queryFTS(ctx context.Context, store *index.Store, matchExpr string, strict, solvedOnly bool, limit int) ([]ftsRow, error) {
	if matchExpr == "" {
		return nil, nil
	}
	excl, solved := 0, 0
	if strict {
		excl = 1
	}
	if solvedOnly {
		solved = 1
	}
	hasBM25F := index.SchemaAtLeast(store.SchemaVersion(), 2, 3)
	bm25Expr := `bm25(passages_fts, 2.5, 2.0, 1.0, 3.0)`
	if !hasBM25F {
		bm25Expr = `bm25(passages_fts)`
	}
	evidHashCol := `'' AS evidence_hashes`
	if index.SchemaAtLeast(store.SchemaVersion(), 2, 4) {
		evidHashCol = `f.evidence_hashes`
	}
	rows, err := store.DB().QueryContext(ctx, `
		SELECT p.id, p.file_path, p.heading, p.body, p.line_start, p.line_end, p.page,
		       p.file_sha, p.derived, f.kind, f.record_id, f.record_status, f.error_signatures, f.evidence_paths, `+evidHashCol+`,
		       `+bm25Expr+` AS rank
		FROM passages_fts JOIN passages p ON p.id = passages_fts.rowid JOIN files f ON f.path = p.file_path
		WHERE passages_fts MATCH ?
		  AND f.sha256 != '' AND p.file_sha = f.sha256
		  AND (? = 0 OR lower(f.record_status) NOT IN ('superseded', 'deprecated'))
		  AND (? = 0 OR lower(f.kind) = 'solved' OR lower(p.file_path) LIKE '.brain/memory/solved/%' OR lower(p.file_path) LIKE 'brain/memory/solved/%')
		ORDER BY rank ASC LIMIT ?`, matchExpr, excl, solved, limit)
	if err != nil {
		return nil, fmt.Errorf("fts query: %w", err)
	}
	defer rows.Close()
	return scanFTSRows(rows)
}

var canonicalRecordPrefixes = map[string]bool{
	"adr": true, "rfc": true, "cve": true, "inc": true, "bug": true,
	"dec": true, "sol": true, "jira": true, "epic": true, "issue": true, "ticket": true,
}

func verifyRecordAnchors(ctx context.Context, store *index.Store, candidates []string) []string {
	hasAnchors := index.SchemaAtLeast(store.SchemaVersion(), 2, 3)
	var verified []string
	for _, rec := range candidates {
		low := strings.ToLower(rec)
		pref := low
		if dash := strings.IndexByte(low, '-'); dash > 0 {
			pref = low[:dash]
		}
		if canonicalRecordPrefixes[pref] {
			verified = append(verified, low)
			continue
		}
		if !hasAnchors {
			continue
		}
		// Match ONLY exact indexed primary record IDs (never broad prefix like "node" from node-18 matching node-20).
		var hit int
		err := store.DB().QueryRowContext(ctx,
			`SELECT 1 FROM file_anchors WHERE kind = 'record' AND key = ? LIMIT 1`,
			low).Scan(&hit)
		if err == nil && hit == 1 {
			verified = append(verified, low)
		}
	}
	return verified
}

func queryDirectAnchors(ctx context.Context, store *index.Store, anchors queryAnchors, strict, solvedOnly bool, limit int) ([]ftsRow, error) {
	if len(anchors.errors) == 0 && len(anchors.symbols) == 0 && len(anchors.paths) == 0 && len(anchors.records) == 0 {
		return nil, nil
	}
	hasAnchors := index.SchemaAtLeast(store.SchemaVersion(), 2, 3)
	evidHashCol := `'' AS evidence_hashes`
	if index.SchemaAtLeast(store.SchemaVersion(), 2, 4) {
		evidHashCol = `f.evidence_hashes`
	}
	var unions []string
	var args []any
	addIn := func(sqlPrefix string, vals []string) {
		if len(vals) == 0 {
			return
		}
		ph := make([]string, len(vals))
		for i, v := range vals {
			ph[i] = "?"
			args = append(args, strings.ToLower(v))
		}
		unions = append(unions, sqlPrefix+"("+strings.Join(ph, ",")+")")
	}

	if hasAnchors {
		errKeys := make([]string, 0, len(anchors.errors)+len(anchors.symbols))
		errKeys = append(errKeys, anchors.errors...)
		errKeys = append(errKeys, anchors.symbols...)
		addIn(`SELECT file_path FROM file_anchors WHERE kind = 'error' AND key IN `, errKeys)
		addIn(`SELECT file_path FROM file_anchors WHERE kind = 'record' AND key IN `, anchors.records)
	}
	if len(anchors.symbols) > 0 {
		ph := make([]string, len(anchors.symbols))
		for i, s := range anchors.symbols {
			ph[i] = "?"
			args = append(args, s)
		}
		unions = append(unions, `SELECT file_path FROM symbols WHERE name COLLATE NOCASE IN (`+strings.Join(ph, ",")+`)`)
	}
	if hasAnchors && len(anchors.paths) > 0 {
		pathKeys := make([]string, 0, len(anchors.paths)*2)
		for _, ap := range anchors.paths {
			clean := strings.ToLower(strings.Trim(strings.ReplaceAll(ap, `\`, "/"), "/"))
			if clean == "" {
				continue
			}
			pathKeys = append(pathKeys, clean)
			if base := path.Base(clean); base != "" && base != clean {
				pathKeys = append(pathKeys, base)
			}
		}
		addIn(`SELECT file_path FROM file_anchors WHERE kind = 'path' AND key IN `, dedupeStrings(pathKeys))
	} else if !hasAnchors && len(anchors.records) > 0 {
		addIn(`SELECT path AS file_path FROM files WHERE LOWER(record_id) IN `, anchors.records)
	}
	if len(unions) == 0 {
		return nil, nil
	}

	excl, solved := 0, 0
	if strict {
		excl = 1
	}
	if solvedOnly {
		solved = 1
	}
	args = append(args, excl, solved)

	orderPrefix := ""
	if len(anchors.records) > 0 {
		ph := make([]string, len(anchors.records))
		for i, rec := range anchors.records {
			ph[i] = "?"
			args = append(args, strings.ToLower(rec))
		}
		orderPrefix = `CASE WHEN LOWER(f.record_id) IN (` + strings.Join(ph, ",") + `) THEN 0 ELSE 1 END ASC, `
	}
	args = append(args, max(limit, 32))

	q := `WITH matched_files(file_path) AS (` + strings.Join(unions, " UNION ") + `)
	      SELECT p.id, p.file_path, p.heading, p.body, p.line_start, p.line_end, p.page,
	             p.file_sha, p.derived, f.kind, f.record_id, f.record_status, f.error_signatures, f.evidence_paths, ` + evidHashCol + `,
	             -1.0 AS rank
	      FROM matched_files m
	      JOIN files f ON f.path = m.file_path
	      JOIN passages p ON p.file_path = f.path
	      WHERE f.sha256 != '' AND p.file_sha = f.sha256
	        AND (? = 0 OR lower(f.record_status) NOT IN ('superseded', 'deprecated'))
	        AND (? = 0 OR lower(f.kind) = 'solved' OR lower(p.file_path) LIKE 'brain/memory/solved/%')
	      ORDER BY ` + orderPrefix + `p.derived DESC, p.file_path ASC, p.line_start ASC LIMIT ?`
	rows, err := store.DB().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("direct anchor query: %w", err)
	}
	defer rows.Close()
	return scanFTSRows(rows)
}

func scanFTSRows(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) ([]ftsRow, error) {
	var out []ftsRow
	for rows.Next() {
		var r ftsRow
		if err := rows.Scan(&r.passageID, &r.filePath, &r.heading, &r.body, &r.lineStart, &r.lineEnd, &r.page,
			&r.fileSHA, &r.derived, &r.kind, &r.recID, &r.recStatus, &r.errSigs, &r.evidPaths, &r.evidHashes, &r.rank); err != nil {
			return nil, fmt.Errorf("scan fts hit: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func scoreCandidate(r ftsRow, fullWords map[string]bool, terms, nonPathTerms []string, termDF map[string]int, totalDocs int, anchors queryAnchors, strict bool, errSigCache map[string]map[string]bool) (float64, bool, bool, bool) {
	rawText := r.filePath + " " + r.heading + " " + r.body + " " + r.errSigs + " " + r.evidPaths
	headWords := foldWordsSet(r.heading)
	rawFold := foldText(rawText)
	bodyFold := foldText(r.heading + " " + r.body + " " + r.errSigs + " " + r.evidPaths)

	symHit, errHit, recPrimaryHit, recBodyHit := false, false, false, false
	for _, s := range anchors.symbols {
		if fullWords[s] || containsIdent(rawFold, s) {
			symHit = true
			break
		}
	}
	for _, e := range anchors.errors {
		if strings.HasPrefix(e, index.ErrorSigAnchorPrefix) {
			if matchesNormalizedErrorSigCached(r.filePath, r.errSigs, e, errSigCache) {
				errHit = true
				break
			}
			continue
		}
		if fullWords[e] || containsIdent(rawFold, e) {
			errHit = true
			break
		}
	}
	for _, rec := range anchors.records {
		if r.recID != "" && containsExactRecordID(r.recID, rec) {
			recPrimaryHit = true
			break
		}
		// Do not promote a file whose explicit frontmatter record_id belongs to a different record.
		hasForeignRecID := r.recID != "" && len(extractRecordIDs(r.recID)) > 0
		if !hasForeignRecID && (containsExactRecordID(r.filePath, rec) || headingStartsWithRecordID(r.heading, rec)) {
			recPrimaryHit = true
			break
		}
		if containsExactRecordID(r.body, rec) || containsExactRecordID(r.heading, rec) {
			recBodyHit = true
		}
	}

	lowPath, base := strings.ToLower(r.filePath), path.Base(strings.ToLower(r.filePath))
	pathHit := false
	for _, ap := range anchors.paths {
		if lowPath == ap || strings.HasSuffix(lowPath, "/"+ap) || base == ap {
			pathHit = true
			break
		}
		if r.derived == 1 && (matchesEvidencePath(r.evidPaths, ap) || containsPathRef(bodyFold, ap)) {
			pathHit = true
			break
		}
	}

	effTerms, matchWords := terms, fullWords
	if strict && len(anchors.paths) > 0 && !symHit && !errHit {
		effTerms = nonPathTerms
		if r.derived == 0 {
			matchWords = foldWordsSet(r.heading + " " + r.body)
		}
	}

	matched, distinctive, headHit := 0, 0, false
	for _, t := range effTerms {
		vs := ExpandQueryVariants(t)
		if setMatchesAny(matchWords, vs) {
			matched++
			isGeneric := strict && (len(t) < 3 || genericCodeWords[t] || isASCIIDigits(t))
			if !isGeneric {
				if df := termDF[t]; df > 0 && (totalDocs <= 4 || float64(df)/float64(totalDocs) <= 0.5) {
					distinctive++
				}
			}
			headHit = headHit || setMatchesAny(headWords, vs)
		}
	}

	effPathHit := pathHit
	if strict && r.derived == 0 && pathHit {
		// Naming a source file path alone must not boost that file's own raw source code;
		// path anchors boost derived memory records or genuine multi-term/error/symbol queries.
		effPathHit = symHit || errHit || distinctive >= 2
	}

	bm25Abs, cov := max(0.0, -r.rank), 0.0
	if len(effTerms) > 0 {
		cov = min(1.0, float64(matched)/float64(min(len(effTerms), 4)))
	}
	score := 0.35*(bm25Abs/(bm25Abs+3.0)) + 0.45*cov
	for _, b := range []struct {
		on bool
		w  float64
	}{{recPrimaryHit, 0.55}, {recBodyHit && !recPrimaryHit, 0.25}, {effPathHit, 0.35}, {symHit, 0.30}, {errHit, 0.30}, {r.derived == 1, 0.12}, {headHit, 0.08}} {
		if b.on {
			score += b.w
		}
	}
	confirmed := recPrimaryHit || (!strict && recBodyHit) || effPathHit || symHit || errHit ||
		distinctive >= 2 ||
		(!strict && matched >= 2 && distinctive >= 1) ||
		(len(effTerms) == 1 && distinctive >= 1 && len(effTerms[0]) >= 8 && (r.derived == 1 || headHit))
	return score, confirmed, recPrimaryHit, recPrimaryHit || recBodyHit
}

func matchesEvidencePath(evidPaths, anchorPath string) bool {
	if evidPaths == "" {
		return false
	}
	for _, line := range strings.Split(evidPaths, "\n") {
		p := strings.ToLower(filepath.ToSlash(strings.TrimSuffix(line, "\r")))
		if p == "" {
			continue
		}
		if p == anchorPath || strings.HasSuffix(p, "/"+anchorPath) || path.Base(p) == anchorPath {
			return true
		}
	}
	return false
}

func containsPathRef(bodyFold, anchorPath string) bool {
	return strings.Contains(strings.ReplaceAll(bodyFold, `\`, "/"), foldText(anchorPath))
}

const maxVerifyFileBytes = 4 * 1024 * 1024 // 4 MiB hot-path cap so oversized binaries/PDFs never blow 250ms watchdog

func verifyFileFresh(root *os.Root, canonRoot, relPath, expectedSHA string, ignoreMatcher *workspace.IgnoreMatcher) (fresh bool, ignored bool, tooLarge bool) {
	if root == nil || expectedSHA == "" || strings.ContainsRune(relPath, 0) {
		return false, false, false
	}
	_, f, _, err := workspace.OpenNonIgnoredRegularFile(root, canonRoot, relPath, maxVerifyFileBytes, ignoreMatcher)
	if err != nil {
		if errors.Is(err, workspace.ErrIgnoredPath) {
			return false, true, false
		}
		if errors.Is(err, workspace.ErrFileTooLarge) {
			return false, false, true
		}
		if ignoreMatcher != nil && (ignoreMatcher.EnsurePath(relPath) != nil || ignoreMatcher.Match(relPath, false)) {
			return false, true, false
		}
		return false, false, false
	}
	defer f.Close()
	// A pre-upgrade index can contain conflicted passages with a matching SHA.
	if schema.IsAnyBrainMemoryPath(relPath) || schema.IsAnyBrainWikiPath(relPath) {
		data, readErr := io.ReadAll(io.LimitReader(f, maxVerifyFileBytes+1))
		if readErr != nil || len(data) > maxVerifyFileBytes || extract.HasMergeConflict(data) {
			return false, false, len(data) > maxVerifyFileBytes
		}
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:]) == expectedSHA, false, false
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxVerifyFileBytes+1))
	if err != nil {
		return false, false, false
	}
	if n > maxVerifyFileBytes {
		return false, false, true
	}
	return hex.EncodeToString(h.Sum(nil)) == expectedSHA, false, false
}

func isValidSHA256Hex(s string) bool {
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

type evidVerifyStatus int

const (
	evidVerifyMatch evidVerifyStatus = iota
	evidVerifyStale
	evidVerifyTooLarge
	evidVerifyIgnored
)

func verifyEvidenceHashesFresh(root *os.Root, canonRoot string, ignoreMatcher *workspace.IgnoreMatcher, evidCache map[string]evidVerifyStatus, rawJSON string) evidVerifyStatus {
	if strings.TrimSpace(rawJSON) == "" {
		return evidVerifyMatch
	}
	var hashes map[string]string
	if err := json.Unmarshal([]byte(rawJSON), &hashes); err != nil || len(hashes) == 0 {
		return evidVerifyStale
	}
	for evPath, expectedSHA := range hashes {
		clean := path.Clean(filepath.ToSlash(evPath))
		if evPath == "" || clean == "" || clean == "." || strings.HasPrefix(clean, "..") || strings.HasPrefix(clean, "/") || !isValidSHA256Hex(expectedSHA) {
			return evidVerifyStale
		}
		cacheKey := "ev\x00" + clean + "\x00" + expectedSHA
		st, ok := evidCache[cacheKey]
		if !ok {
			wst, werr := workspace.VerifyEvidenceFileDetailed(root, canonRoot, clean, expectedSHA, maxVerifyFileBytes, ignoreMatcher)
			switch {
			case wst == workspace.EvidenceMatch:
				st = evidVerifyMatch
			case errors.Is(werr, workspace.ErrFileTooLarge):
				st = evidVerifyTooLarge
			case errors.Is(werr, workspace.ErrIgnoredPath):
				st = evidVerifyIgnored
			default:
				st = evidVerifyStale
			}
			evidCache[cacheKey] = st
		}
		if st != evidVerifyMatch {
			return st
		}
	}
	return evidVerifyMatch
}

func verifyEvidencePathsExistAndAllowed(root *os.Root, canonRoot string, ignoreMatcher *workspace.IgnoreMatcher, evidPaths string) bool {
	if root == nil {
		return false
	}
	for _, raw := range strings.Split(evidPaths, "\n") {
		raw = strings.TrimSuffix(raw, "\r")
		if raw == "" {
			continue
		}
		clean := path.Clean(filepath.ToSlash(raw))
		if clean == "" || clean == "." || strings.HasPrefix(clean, "..") || strings.HasPrefix(clean, "/") ||
			(len(clean) >= 2 && clean[1] == ':') || filepath.IsAbs(raw) || strings.ContainsRune(raw, 0) {
			return false
		}
		_, f, _, err := workspace.OpenNonIgnoredRegularFile(root, canonRoot, clean, 0, ignoreMatcher)
		if err != nil {
			return false
		}
		_ = f.Close()
	}
	return true
}

func hasCompleteEvidenceHashes(evidPaths, evidHashesJSON string) (complete bool, invalid bool) {
	var required []string
	for _, raw := range strings.Split(evidPaths, "\n") {
		raw = strings.TrimSuffix(raw, "\r")
		if raw == "" {
			continue
		}
		clean := path.Clean(filepath.ToSlash(raw))
		if clean == "" || clean == "." || strings.HasPrefix(clean, "..") || strings.HasPrefix(clean, "/") ||
			(len(clean) >= 2 && clean[1] == ':') || filepath.IsAbs(raw) || strings.ContainsRune(raw, 0) {
			return false, true
		}
		required = append(required, clean)
	}
	trimmedJSON := strings.TrimSpace(evidHashesJSON)
	if trimmedJSON == "" {
		return len(required) == 0, false
	}
	var hashes map[string]string
	if err := json.Unmarshal([]byte(trimmedJSON), &hashes); err != nil || len(hashes) == 0 {
		return false, true
	}
	normHashes := make(map[string]string, len(hashes))
	for k, v := range hashes {
		if k == "" {
			return false, true
		}
		clean := path.Clean(filepath.ToSlash(k))
		if clean == "" || clean == "." || strings.HasPrefix(clean, "..") || strings.HasPrefix(clean, "/") || !isValidSHA256Hex(v) {
			return false, true
		}
		normHashes[clean] = v
	}
	for _, req := range required {
		if !isValidSHA256Hex(normHashes[req]) {
			return false, true
		}
	}
	return true, false
}

const maxLiveFallbackBytes = 256 * 1024

func extractFreshSourceHit(root *os.Root, canonRoot string, ignoreMatcher *workspace.IgnoreMatcher, evidItemCache map[string]evidVerifyStatus, orig ftsRow, terms, nonPathTerms []string, termDF map[string]int, totalDocs int, anchors queryAnchors, strict, recordScoped, excludeInactive bool, floor float64, skipIDs map[string]string) (schema.RecallHitV2, bool, string) {
	if root == nil || orig.derived != 0 || strings.ContainsRune(orig.filePath, 0) {
		return schema.RecallHitV2{}, false, ""
	}
	switch strings.ToLower(path.Ext(orig.filePath)) {
	case ".pdf", ".docx":
		return schema.RecallHitV2{}, false, ""
	}
	_, f, _, err := workspace.OpenNonIgnoredRegularFile(root, canonRoot, orig.filePath, maxLiveFallbackBytes, ignoreMatcher)
	if err != nil {
		if errors.Is(err, workspace.ErrIgnoredPath) {
			return schema.RecallHitV2{}, false, "excluded_ignore"
		}
		if errors.Is(err, workspace.ErrFileTooLarge) {
			return schema.RecallHitV2{}, false, "verify_size_limit"
		}
		return schema.RecallHitV2{}, false, ""
	}
	data, readErr := io.ReadAll(io.LimitReader(f, maxLiveFallbackBytes+1))
	_ = f.Close()
	if readErr != nil || len(data) > maxLiveFallbackBytes {
		return schema.RecallHitV2{}, false, ""
	}
	sum := sha256.Sum256(data)
	liveSHA := hex.EncodeToString(sum[:])
	fe, extErr := extract.ExtractBytes(orig.filePath, data)
	if extErr != nil && len(fe.Passages) == 0 {
		return schema.RecallHitV2{}, false, ""
	}
	if excludeInactive && isLiveDocSuperseded(fe.Frontmatter, fe.DocStatus) {
		return schema.RecallHitV2{}, false, ""
	}
	// Verify any frontmatter evidence paths and evidence_hashes on live-reloaded Markdown files
	// identically to the indexed fresh path so incomplete, drifted, missing, malformed, or ignored
	// evidence can never be returned as Verified=true on live fallback, preserving abstention reasons.
	hitVerified := true
	if len(fe.Frontmatter) > 0 {
		evList, evHashesJSON := index.ExtractEvidenceMeta(fe.Frontmatter)
		evPathsJoined := strings.Join(evList, "\n")
		if strings.TrimSpace(evPathsJoined) != "" || strings.TrimSpace(evHashesJSON) != "" {
			evComplete, evInvalid := hasCompleteEvidenceHashes(evPathsJoined, evHashesJSON)
			if evInvalid {
				return schema.RecallHitV2{}, false, "invalid_evidence_hash"
			}
			if !evComplete {
				if strict {
					return schema.RecallHitV2{}, false, "missing_evidence_hash"
				}
				hitVerified = false
			}
			if strings.TrimSpace(evPathsJoined) != "" && (!evComplete || strings.TrimSpace(evHashesJSON) == "") {
				if !verifyEvidencePathsExistAndAllowed(root, canonRoot, ignoreMatcher, evPathsJoined) {
					return schema.RecallHitV2{}, false, "stale_evidence"
				}
			}
			if strings.TrimSpace(evHashesJSON) != "" {
				switch verifyEvidenceHashesFresh(root, canonRoot, ignoreMatcher, evidItemCache, evHashesJSON) {
				case evidVerifyMatch:
				case evidVerifyTooLarge:
					return schema.RecallHitV2{}, false, "verify_size_limit"
				case evidVerifyIgnored:
					return schema.RecallHitV2{}, false, "excluded_ignore"
				default:
					return schema.RecallHitV2{}, false, "stale_evidence"
				}
			}
		}
	}

	liveRecordID := ""
	for k, v := range fe.Frontmatter {
		if strings.EqualFold(k, "id") && v != nil {
			if s := strings.TrimSpace(fmt.Sprint(v)); s != "" && s != "<nil>" {
				liveRecordID = s
			}
			break
		}
	}

	liveStatus := ""
	for k, v := range fe.Frontmatter {
		if strings.EqualFold(k, "status") && v != nil {
			if s := extract.CanonicalStatus(fmt.Sprint(v)); s != "" && s != "<nil>" {
				if extract.StatusConflictSeverity(s) > extract.StatusConflictSeverity(liveStatus) || liveStatus == "" {
					liveStatus = s
				}
			}
		}
	}
	if docSt := extract.CanonicalStatus(fe.DocStatus); docSt != "" {
		if liveStatus == "" || extract.StatusConflictSeverity(docSt) > extract.StatusConflictSeverity(liveStatus) {
			liveStatus = docSt
		}
	}

	var bestHit schema.RecallHitV2
	bestScore := -1.0
	for _, p := range fe.Passages {
		candRow := ftsRow{
			filePath:  orig.filePath,
			heading:   p.HeadingPath,
			body:      p.Text,
			lineStart: p.LineStart,
			lineEnd:   p.LineEnd,
			page:      p.Page,
			fileSHA:   liveSHA,
			derived:   0,
			kind:      fe.Kind,
			recID:     liveRecordID,
			rank:      -1.0,
		}
		words := foldWordsSet(candRow.filePath + " " + candRow.heading + " " + candRow.body + " " + candRow.recID)
		sc, confirmed, recPrimary, _ := scoreCandidate(candRow, words, terms, nonPathTerms, termDF, totalDocs, anchors, strict, nil)
		if strict && (sc < floor || !confirmed) {
			continue
		}
		if recordScoped && !recPrimary {
			continue
		}
		if sc <= bestScore {
			continue
		}
		recID := deriveRecordID(candRow)
		if skipIDs != nil && skipIDs[recID] == liveSHA {
			continue
		}
		cleanID, blkID, _ := security.SanitizeText(recID)
		cleanPath, blkP, _ := security.SanitizeText(candRow.filePath)
		cleanHead, blkH, _ := security.SanitizeText(candRow.heading)
		cleanBody, blkB, _ := security.SanitizeText(candRow.body)
		if blkID || blkP || blkH || blkB {
			continue
		}
		title := cleanHead
		if title == "" {
			title = path.Base(cleanPath)
		}
		bestScore = sc
		bestHit = schema.RecallHitV2{
			RecordID: cleanID, RecordSHA: liveSHA, Kind: candRow.kind, Status: liveStatus, Title: title, Path: cleanPath,
			Heading: cleanHead, LineStart: candRow.lineStart, LineEnd: candRow.lineEnd, Page: candRow.page,
			Snippet: cleanBody, Score: math.Round(sc*10000) / 10000, Verified: hitVerified,
		}
	}
	return bestHit, bestScore >= 0, ""
}

var ruleBlockRecallRe = regexp.MustCompile(`(?s)<!-- kn-rule:start (\{[^\r\n]*\}) -->\r?\n(.*?)\r?\n<!-- kn-rule:end -->`)

func isLiveDocSuperseded(fm map[string]any, docStatus string) bool {
	for k, v := range fm {
		if strings.EqualFold(k, "status") && v != nil {
			if extract.IsInactiveStatus(fmt.Sprint(v)) {
				return true
			}
		}
	}
	return extract.IsInactiveStatus(docStatus)
}

func filterRuleBlocksForRecall(body string, origStart, origEnd int, strict, excludeInactive, verifyFresh bool, root *os.Root, canonRoot string, ignoreMatcher *workspace.IgnoreMatcher, evidCache map[string]evidVerifyStatus) (string, int, int, bool, string, bool) {
	hasRuleMarker := strings.Contains(body, "<!-- kn-rule:start ") || strings.Contains(body, "kn-rule:end") || strings.Contains(body, "kn-rule:start")
	matches := ruleBlockRecallRe.FindAllStringSubmatchIndex(body, -1)
	if len(matches) == 0 {
		if hasRuleMarker || (strict && verifyFresh) {
			// Unclosed, split, legacy chunk-split, or malformed rule blocks in rules.md must fail closed.
			return "", origStart, origEnd, false, "rejected", false
		}
		return body, origStart, origEnd, true, "", verifyFresh
	}
	var kept []string
	firstKeptLine, lastKeptLine := 0, 0
	reason := "rejected"
	allVerified := verifyFresh
	for _, m := range matches {
		var rec schema.MemoryRecordV2
		if json.Unmarshal([]byte(body[m[2]:m[3]]), &rec) != nil {
			continue
		}
		if excludeInactive && extract.IsInactiveStatus(rec.Status) {
			continue
		}
		if verifyFresh {
			seenPaths := map[string]bool{}
			var reqPaths []string
			invalidHash := false
			addReqPath := func(raw string) (string, bool) {
				if raw == "" {
					return "", false
				}
				clean := path.Clean(filepath.ToSlash(raw))
				if clean == "" || clean == "." || strings.HasPrefix(clean, "..") || strings.HasPrefix(clean, "/") ||
					(len(clean) >= 2 && clean[1] == ':') || filepath.IsAbs(raw) || strings.ContainsRune(raw, 0) {
					invalidHash = true
					return "", false
				}
				if !seenPaths[clean] {
					seenPaths[clean] = true
					reqPaths = append(reqPaths, clean)
				}
				return clean, true
			}
			hashes := map[string]string{}
			for k, v := range rec.EvidenceHashes {
				clean, ok := addReqPath(k)
				if !ok || !isValidSHA256Hex(v) {
					invalidHash = true
					break
				}
				lowV := strings.ToLower(strings.TrimSpace(v))
				if prev, exists := hashes[clean]; exists && prev != lowV {
					invalidHash = true
					break
				}
				hashes[clean] = lowV
			}
			for _, ev := range rec.Evidence {
				if invalidHash {
					break
				}
				clean, ok := addReqPath(ev.Path)
				if !ok {
					if strings.TrimSpace(ev.Path) != "" || strings.TrimSpace(ev.SHA256) != "" {
						invalidHash = true
					}
					continue
				}
				if s := strings.TrimSpace(ev.SHA256); s != "" {
					if !isValidSHA256Hex(s) {
						invalidHash = true
						break
					}
					lowS := strings.ToLower(s)
					if prev, exists := hashes[clean]; exists && prev != lowS {
						invalidHash = true
						break
					}
					hashes[clean] = lowS
				}
			}
			for _, fp := range rec.FixRef {
				if invalidHash {
					break
				}
				addReqPath(fp)
			}
			if invalidHash {
				reason = "invalid_evidence_hash"
				continue
			}
			if len(reqPaths) > 0 {
				if len(hashes) == 0 {
					if strict {
						reason = "missing_evidence_hash"
						continue
					}
					allVerified = false
					if !verifyEvidencePathsExistAndAllowed(root, canonRoot, ignoreMatcher, strings.Join(reqPaths, "\n")) {
						reason = "stale_evidence"
						continue
					}
				} else {
					partial := false
					for _, req := range reqPaths {
						if !isValidSHA256Hex(hashes[req]) {
							partial = true
							break
						}
					}
					if partial {
						reason = "invalid_evidence_hash"
						continue
					}
					b, err := json.Marshal(hashes)
					if err != nil {
						reason = "invalid_evidence_hash"
						continue
					}
					evSt := verifyEvidenceHashesFresh(root, canonRoot, ignoreMatcher, evidCache, string(b))
					if evSt != evidVerifyMatch {
						switch evSt {
						case evidVerifyTooLarge:
							reason = "verify_size_limit"
						case evidVerifyIgnored:
							reason = "excluded_ignore"
						default:
							reason = "stale_evidence"
						}
						continue
					}
				}
			}
		}
		rawInner := body[m[4]:m[5]]
		trimmedInner := strings.TrimSpace(rawInner)
		if trimmedInner == "" {
			continue
		}
		if origStart > 0 {
			innerOffset := m[4] + strings.Index(rawInner, trimmedInner)
			lineStart := origStart + strings.Count(body[:innerOffset], "\n")
			lineEnd := lineStart + strings.Count(trimmedInner, "\n")
			if firstKeptLine == 0 || lineStart < firstKeptLine {
				firstKeptLine = lineStart
			}
			if lineEnd > lastKeptLine {
				lastKeptLine = lineEnd
			}
		}
		kept = append(kept, trimmedInner)
	}
	if len(kept) == 0 {
		return "", origStart, origEnd, false, reason, false
	}
	if firstKeptLine > 0 && lastKeptLine >= firstKeptLine {
		return strings.Join(kept, "\n"), firstKeptLine, lastKeptLine, true, "", allVerified
	}
	return strings.Join(kept, "\n"), origStart, origEnd, true, "", allVerified
}

var (
	pathAnchorRe     = regexp.MustCompile(`(?i)(?:[a-z0-9_.-]+/[a-z0-9_./-]+|\b[a-z0-9_.-]+\.(?:go|md|markdown|yaml|yml|json|toml|mod|sum|cfg|ini|conf|xml|csv|ts|tsx|js|jsx|py|ps1|psm1|rs|java|kt|cs|c|cc|cpp|h|hpp|sh|tf|pdf|docx|txt|sql|env)\b|\b(?:Dockerfile|Makefile)\b)`)
	errorAnchorRe    = regexp.MustCompile(`\b(?:Err[A-Z][A-Za-z0-9_]+|ERR_[A-Z0-9_]{2,}|SQLITE_[A-Z_]+|(?i:HTTP\s*[45]\d{2}|status\s+[45]\d{2}|exit\s+(?:code\s+)?[1-9]\d*)|EPERM|ENOENT|EACCES|EBUSY|EEXIST|ENOTDIR|EISDIR|EINVAL|EMFILE|EPIPE|ECONNREFUSED|ECONNRESET|ETIMEDOUT|EADDRINUSE)\b`)
	recordAnchorRe   = regexp.MustCompile(`(?i)[a-z]{2,8}-[0-9]{2,6}(?:-[0-9]{1,6})?`)
	symAnchorRe      = regexp.MustCompile(`\b(?:[A-Za-z][A-Za-z0-9_]*[a-z][0-9]*[A-Z][A-Za-z0-9_]*|[a-z][0-9]*[A-Z][A-Za-z0-9_]*|[A-Za-z][A-Za-z0-9]*(?:_[A-Za-z0-9]+)+|[A-Za-z_][A-Za-z0-9_]*\.[A-Za-z_][A-Za-z0-9_]+)\b`)
	mechanicalEditRe = regexp.MustCompile(`\b(?:gofmt|goimports|prettier|eslint|black|ruff|rustfmt|clang-format|lint|linter|format|reformat|beautify|prettify|indent|reindent|bicimlendir)\b|\b(?:rename|yeniden\s+adlandir)\s+(?:this\s+|the\s+)?(?:var|variable|ident|identifier|symbol|param|parameter|field|degisken)\b|\b(?:sort|order|organize|remove\s+unused)\s+(?:the\s+)?(?:imports?|includes?|usings?)\b|\b(?:fix|correct|remove|clean|strip|duzelt)\s+(?:a\s+|the\s+|this\s+|all\s+)?(?:typo|typos|spelling|whitespace|trailing\s+spaces?|spaces?|indentation|formatting|yazim\s+hatasi)\b|\b(?:yazim\s+hatas\w*|bosluk\w*|girinti\w*|satir\s+son\w*)\s+(?:duzelt|temizle|sil|duzenle)\b`)
	directReadRe     = regexp.MustCompile(`^\s*(?:please\s+)?(?:read|open|inspect|cat|view|show)\b.*\bdirectly\b|\bdosyas\w*\s+(?:dogrudan\s+)?(?:oku|ac|goster)\b|\bdogrudan\s+(?:oku|ac|goster)\b|^\s*(?:lutfen\s+)?(?:'?[a-z]{1,4}\s+)?(?:oku|ac|goster)\b`)
	directTestRunRe  = regexp.MustCompile(`^\s*(?:please\s+)?(?:run|execute)\s+(?:the\s+)?(?:[a-z0-9_./:-]+\s+){0,4}(?:go\s+|python\s+|rust\s+|node\s+|regression\s+)?(?:unit\s+|integration\s+)?tests?\b|^\s*(?:please\s+)?(?:run|execute)\s+(?:go\s+test|pytest|vitest|jest|cargo\s+test|npm\s+test)\b|^\s*(?:lutfen\s+)?(?:[a-z0-9_./:-]+\s+){0,4}(?:birim\s+)?test(?:ini|lerini|leri)?\s+(?:calistir|kos)\b`)
	knowledgeCueRe   = regexp.MustCompile(`\b(?:why|how|what|explain|decision|policy|rule|bug|error|fail|failed|failure|crash|broken|issue|behavior|architecture|reason|history|constraint|invariant|solved|workaround|regression|neden|nasil|nedir|acikla|karar|politika|kural|hata|sorun|mimari|cozum)\b`)
	comparisonCueRe  = regexp.MustCompile(`\b(?:compare|comparison|versus|vs|contradict|contradicts|contradiction|discrepancy|mismatch|inconsistent|karsilastir|celiski|celisiyor|uyusmazlik)\b`)
	nonRecordPrefix  = map[string]bool{"UTF": true, "ISO": true, "SHA": true, "AES": true, "RSA": true, "MD": true, "HTTP": true, "TLS": true, "ASCII": true, "IEC": true, "IEEE": true, "ANSI": true}
)

func isMechanicalEditPrompt(raw string, anchors queryAnchors) bool {
	if len(anchors.errors) > 0 || strings.Contains(raw, "?") {
		return false
	}
	nonPathRaw := pathAnchorRe.ReplaceAllString(raw, " ")
	if len(extractRecordIDs(nonPathRaw)) > 0 {
		return false
	}
	nonPathClean := strings.NewReplacer("`", " ", `"`, " ").Replace(nonPathRaw)
	nonPathFold := foldText(nonPathClean)
	if comparisonCueRe.MatchString(nonPathFold) {
		return false
	}
	// Strip "regression test(s)" before checking knowledgeCueRe so "Run regression tests." is treated
	// as a pure test execution imperative rather than a regression-investigation question.
	cueSubject := strings.ReplaceAll(strings.ReplaceAll(nonPathFold, "regression tests", "tests"), "regression test", "test")
	if knowledgeCueRe.MatchString(cueSubject) {
		return false
	}
	folded := foldText(raw)
	if mechanicalEditRe.MatchString(folded) {
		return true
	}
	if len(anchors.paths) > 0 && directReadRe.MatchString(nonPathFold) {
		return true
	}
	return directTestRunRe.MatchString(nonPathFold)
}

func extractRecordIDs(raw string) []string {
	idxs := recordAnchorRe.FindAllStringIndex(raw, -1)
	if len(idxs) == 0 {
		return nil
	}
	var out []string
	for _, span := range idxs {
		s, e := span[0], span[1]
		if s > 0 && (isASCIIAlphaNumByte(raw[s-1]) || raw[s-1] == '-') {
			continue
		}
		if e < len(raw) && (isASCIIAlphaNumByte(raw[e]) || (raw[e] == '-' && e+1 < len(raw) && raw[e+1] >= '0' && raw[e+1] <= '9')) {
			continue
		}
		tok := raw[s:e]
		dash := strings.IndexByte(tok, '-')
		if dash <= 0 {
			continue
		}
		if nonRecordPrefix[strings.ToUpper(tok[:dash])] {
			continue
		}
		out = append(out, strings.ToLower(tok))
	}
	return dedupeStrings(out)
}

func headingStartsWithRecordID(heading, recID string) bool {
	if heading == "" || recID == "" {
		return false
	}
	lowRec := strings.ToLower(recID)
	for _, seg := range strings.Split(heading, ">") {
		s := strings.ToLower(strings.TrimSpace(strings.TrimLeft(seg, "# ")))
		if !strings.HasPrefix(s, lowRec) {
			continue
		}
		end := len(lowRec)
		if end == len(s) || (!isASCIIAlphaNumByte(s[end]) && !(s[end] == '-' && end+1 < len(s) && s[end+1] >= '0' && s[end+1] <= '9')) {
			return true
		}
	}
	return false
}

func extractAnchors(raw string) queryAnchors {
	var a queryAnchors
	for _, m := range pathAnchorRe.FindAllString(raw, -1) {
		if p := strings.TrimPrefix(strings.ToLower(strings.Trim(strings.ReplaceAll(m, `\`, "/"), `"'.,;:!?()[]`)), "./"); p != "" {
			a.paths = append(a.paths, p)
		}
	}
	for _, m := range errorAnchorRe.FindAllString(raw, -1) {
		if f := foldText(strings.TrimSpace(m)); f != "" {
			a.errors = append(a.errors, f)
		}
	}
	a.records = extractRecordIDs(raw)
	for _, m := range symAnchorRe.FindAllString(raw, -1) {
		if !pathAnchorRe.MatchString(m) {
			if f, _ := foldRunes([]rune(m)); len(f) >= 4 {
				a.symbols = append(a.symbols, f)
				a.symbols = append(a.symbols, expandSymbolCaseVariants(m)...)
			}
		}
	}
	return queryAnchors{dedupeStrings(a.paths), dedupeStrings(a.symbols), dedupeStrings(a.errors), a.records}
}

// expandSymbolCaseVariants generates deterministic snake_case <-> camelCase lookup keys
// strictly for symbol anchors (never inflating general FTS term DF queries).
func expandSymbolCaseVariants(raw string) []string {
	var out []string
	if strings.ContainsRune(raw, '_') {
		joined := strings.ReplaceAll(strings.ToLower(raw), "_", "")
		if len(joined) >= 4 {
			out = append(out, joined)
		}
		return out
	}
	parts := splitIdentifierRun([]rune(raw))
	if len(parts) >= 2 {
		segs := make([]string, 0, len(parts))
		for _, p := range parts {
			if f, _ := foldRunes(p); f != "" {
				segs = append(segs, f)
			}
		}
		if len(segs) >= 2 {
			snake := strings.Join(segs, "_")
			if len(snake) >= 4 {
				out = append(out, snake)
			}
		}
	}
	return out
}

// containsExactRecordID matches a hyphenated record ID (e.g. "adr-010", "cve-2024-1234") case-insensitively
// while preserving leading zeros and rejecting prefix/superstring false matches ("adr-0100", "adr-10", "cve-2024" inside "cve-2024-1234").
func containsExactRecordID(text, recID string) bool {
	if text == "" || recID == "" {
		return false
	}
	hay := strings.ToLower(text)
	needle := strings.ToLower(recID)
	offset := 0
	for {
		idx := strings.Index(hay[offset:], needle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(needle)
		leftOK := start == 0 || (!isASCIIAlphaNumByte(hay[start-1]) && hay[start-1] != '-')
		rightOK := end == len(hay) || (!isASCIIAlphaNumByte(hay[end]) && !(hay[end] == '-' && end+1 < len(hay) && hay[end+1] >= '0' && hay[end+1] <= '9'))
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

func isASCIIAlphaNumByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func ftsClause(toks []string) string {
	var parts []string
	for _, t := range dedupeStrings(toks) {
		if t == "" {
			continue
		}
		esc := strings.ReplaceAll(t, `"`, `""`)
		if len(t) >= 4 && isASCIIAlpha(t) {
			parts = append(parts, `"`+esc+`"*`)
		} else {
			parts = append(parts, `"`+esc+`"`)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}

func buildMatchQuery(terms []string, anchors queryAnchors) string {
	var all []string
	for _, t := range terms {
		all = append(all, ExpandQueryVariants(t)...)
	}
	addAnchorTokens := func(list []string) {
		for _, raw := range list {
			forEachIdentRun(raw, func(run []rune) {
				if whole, _ := foldRunes(run); len(whole) >= 2 && isASCIIAlphaNum(whole) {
					all = append(all, whole)
				}
				for _, p := range splitIdentifierRun(run) {
					if f, _ := foldRunes(p); len(f) >= 2 && isASCIIAlphaNum(f) {
						all = append(all, f)
					}
				}
			})
		}
	}
	addAnchorTokens(anchors.paths)
	addAnchorTokens(anchors.symbols)
	for _, e := range anchors.errors {
		if !strings.HasPrefix(e, index.ErrorSigAnchorPrefix) {
			addAnchorTokens([]string{e})
		}
	}
	addAnchorTokens(anchors.records)
	return ftsClause(all)
}

func matchesNormalizedErrorSigCached(filePath, errSigs, targetKey string, cache map[string]map[string]bool) bool {
	if strings.TrimSpace(errSigs) == "" || targetKey == "" {
		return false
	}
	if cache != nil {
		if keySet, ok := cache[filePath]; ok {
			return keySet[targetKey]
		}
	}
	keySet := map[string]bool{}
	for _, k := range index.ErrorSignatureAnchorKeys(errSigs) {
		keySet[k] = true
	}
	if cache != nil {
		cache[filePath] = keySet
	}
	return keySet[targetKey]
}

func foldWordsSet(text string) map[string]bool {
	set := map[string]bool{}
	forEachIdentRun(text, func(run []rune) {
		if whole, _ := foldRunes(run); whole != "" {
			set[whole] = true
		}
		for _, p := range splitIdentifierRun(run) {
			if f, _ := foldRunes(p); f != "" {
				set[f] = true
			}
		}
	})
	return set
}

func setMatchesAny(words map[string]bool, variants []string) bool {
	for _, v := range variants {
		if words[v] {
			return true
		}
		if len(v) >= 4 && isASCIIAlpha(v) {
			for w := range words {
				if strings.HasPrefix(w, v) {
					return true
				}
			}
		}
	}
	return false
}

func containsIdent(haystack, needle string) bool {
	h, n := foldText(haystack), foldText(needle)
	if n == "" {
		return false
	}
	isIdent := func(b byte) bool { return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' }
	for off := 0; off < len(h); {
		idx := strings.Index(h[off:], n)
		if idx < 0 {
			return false
		}
		start, end := off+idx, off+idx+len(n)
		if (start == 0 || !isIdent(h[start-1])) && (end == len(h) || !isIdent(h[end])) {
			return true
		}
		off = start + 1
	}
	return false
}

func isASCIIAlphaNum(s string) bool {
	for i := 0; i < len(s); i++ {
		if !((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= '0' && s[i] <= '9')) {
			return false
		}
	}
	return len(s) > 0
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func capStrings(in []string, n int) []string {
	if len(in) > n {
		return in[:n]
	}
	return in
}
