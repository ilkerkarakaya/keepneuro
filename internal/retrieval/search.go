package retrieval

import (
	"bytes"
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
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/ilkerkarakaya/keepneuro/internal/consistency"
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

// mentions keeps the record-like IDs that a saved note can answer. If the query
// names a ticket (ZEBRA-4417, adr-10), versions such as node-20 are left out.
// records keeps only the IDs that verifyRecordAnchors accepted. names groups the
// spellings of each two-part capitalized name in symbols, foreign holds the ones that
// foreignNames rejected.
type queryAnchors struct {
	paths, symbols, errors, records, mentions []string
	ticketed                                  bool
	phrase                                    string // folded words of the query, for headingInQuery
	names                                     [][]string
	parts                                     []string // part numbers such as LM5164
	foreign                                   map[string]bool
}

type ftsRow struct {
	passageID                                                int64
	lineStart, lineEnd, page, derived                        int
	filePath, heading, body, fileSHA, kind, recID, recStatus string
	errSigs, evidPaths, evidHashes                           string
	rank                                                     float64
	definition                                               bool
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

	queryTerms := dedupeStrings(NormalizeTokens(query))
	terms := capStrings(queryTerms, maxQueryTerms)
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
	if opts.Strict {
		anchors.foreign = foreignNames(ctx, store, anchors.names)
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
		row      ftsRow
		score    float64
		recMatch bool
	}
	// Prefer source for topical queries only. Keep exact lookups (including
	// symbols defined in tests) and solved-error matching on their usual scores.
	unscoped := len(anchors.paths)+len(anchors.errors)+len(anchors.records) == 0
	preferSource := unscoped && len(anchors.symbols) == 0 && !opts.SolvedOnly && !hasTestIntent(queryTerms)
	rankScore := func(filePath string, score float64) float64 {
		if preferSource && IsTestPath(filePath) {
			// Apply only after confirmation, preserving eligibility at the floor.
			score = max(0, score-0.15)
			if opts.Strict {
				score = max(floor, score)
			}
		}
		return math.Round(score*10000) / 10000
	}
	errSigKeyCache := map[string]map[string]bool{}
	var scored []scoredRow
	for i, r := range rawRows {
		sc, confirmed, recMatch := scoreCandidate(r, rowWords[i], terms, nonPathTerms, termDF, totalDocs, anchors, opts.Strict, errSigKeyCache)
		if opts.Strict && (sc < floor || !confirmed) {
			continue
		}
		// Rank an indexed declaration ahead of incidental references only after
		// confirmation. An explicit path, error or record retains its own priority.
		if r.definition && unscoped {
			sc += 0.20
		}
		scored = append(scored, scoredRow{row: r, score: rankScore(r.filePath, sc), recMatch: recMatch})
	}
	// On strict queries explicitly citing record ID(s) (e.g. ADR-010, BUG-104, INC-418) without a
	// cross-source comparison or extra file path, keep only matching record passages (preferring primary
	// record_id/path/heading matches, keeping own memory records that mention the ID, and
	// abstaining cleanly if the cited record does not exist).
	recordScoped := opts.Strict && len(anchors.records) > 0 && len(anchors.paths) == 0 && !comparisonCueRe.MatchString(foldText(query))
	if recordScoped {
		filtered := scored[:0]
		for _, sc := range scored {
			if sc.recMatch {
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
	evidItemCache := newEvidenceChecks(opts.Strict)
	evidFreshCache := map[string]evidVerifyStatus{}
	evidPathCache, liveFallbackReason := map[string]bool{}, map[string]string{}
	legacyPreV25DB := store.SchemaVersion() == "" || index.CompareSchemaVersion(store.SchemaVersion(), "2.5") < 0
	perFileCount, citations := map[string]int{}, map[string]*extract.Citations{}
	// Only notes with verified evidence reach the value check, so the size of
	// these files already passed the limits of evidItemCache.
	cited := &citedFiles{open: func(rel string) (io.ReadCloser, error) {
		_, f, _, err := workspace.OpenNonIgnoredRegularFile(rootHandle, store.CanonicalRoot(), rel, extract.MaxDecompressedBytes, ignoreMatcher)
		return f, err
	}}
	if verifyFresh && !ignoreLoadFailed && !legacyPreV25DB {
		// Opening files one by one dominates a cold lookup on Windows. Check the
		// distinct files that the loop below reaches first at the same time. It
		// still applies every rule in rank order and verifies any other file itself.
		var paths, shas []string
		planned, taken := map[string]int{}, 0
		for _, sc := range scored {
			r := sc.row
			if taken >= candCap {
				break
			}
			if (perFileCap > 0 && planned[r.filePath] >= perFileCap) || (excludeInactive && extract.IsInactiveStatus(r.recStatus)) ||
				(opts.SkipIDs != nil && opts.SkipIDs[deriveRecordID(r)] == r.fileSHA) {
				continue
			}
			if planned[r.filePath] == 0 {
				paths, shas = append(paths, r.filePath), append(shas, r.fileSHA)
			}
			planned[r.filePath]++
			taken++
		}
		if len(paths) > 1 {
			results := make([]fileVerifyResult, len(paths))
			var wg sync.WaitGroup
			for i := range paths {
				wg.Go(func() {
					fresh, ignored, tooLarge := verifyFileFresh(rootHandle, store.CanonicalRoot(), paths[i], shas[i], smallFileBytes, ignoreMatcher)
					results[i] = fileVerifyResult{fresh: fresh, ignored: ignored, tooLarge: tooLarge}
				})
			}
			wg.Wait()
			for i := range paths {
				if !results[i].tooLarge { // the loop below decides about large files in rank order
					freshCache["raw\x00"+paths[i]+"\x00"+shas[i]] = results[i]
				}
			}
		}
	}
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
				fresh, ignoredOnOpen, tooLargeOnOpen := verifyFileFresh(rootHandle, store.CanonicalRoot(), r.filePath, r.fileSHA, evidItemCache.limit(rootHandle, r.filePath), ignoreMatcher)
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
							hit.Score = rankScore(r.filePath, hit.Score)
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
		var unsupported []string
		if r.evidHashes != "" && schema.IsAnyBrainWikiPath(r.filePath) && extract.StatesValues(cleanBody) {
			if citations[r.filePath] == nil {
				if _, raw, err := workspace.ReadNonIgnoredRegularFile(rootHandle, store.CanonicalRoot(), r.filePath, smallFileBytes, ignoreMatcher); err == nil {
					citations[r.filePath] = consistency.NoteCitations(ctx, store.DB(), cited.lines, raw)
				}
			}
			if c := citations[r.filePath]; c != nil {
				unsupported = c.Unsupported("# " + cleanHead + "\n" + cleanBody)
			}
		}
		verifiedCands = append(verifiedCands, schema.RecallHitV2{
			RecordID: cleanID, RecordSHA: r.fileSHA, Kind: r.kind, Status: extract.CanonicalStatus(r.recStatus), Title: title, Path: cleanPath,
			Heading: cleanHead, LineStart: r.lineStart, LineEnd: r.lineEnd, Page: r.page,
			Unreadable: r.page > 0 && extract.HasLostGlyph(cleanBody), UnsupportedValues: unsupported,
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
	windowTerms = append(windowTerms, partNumbers(query)...)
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

// hasTestIntent uses the already folded and stemmed query terms, including
// cues beyond the FTS term cap. Substrings like "latest" and "inspect" do not count.
func hasTestIntent(terms []string) bool {
	for _, term := range terms {
		switch term {
		case "test", "tests", "testing", "testdata", "fixture", "fixtures",
			"spec", "specs", "specification", "specifications",
			"testi", "speci", "sinam", "sinama", "spesifikasyon", "spesifikasyonu":
			return true
		}
		// Turkish case and possessive endings can survive nominal stemming,
		// especially in queries without diacritics (testinde, testlerimizi).
		if strings.HasPrefix(term, "testler") || strings.HasPrefix(term, "testin") ||
			strings.HasPrefix(term, "specler") || strings.HasPrefix(term, "specin") {
			return true
		}
	}
	return false
}

// IsTestPath matches complete directories and filename markers on slash-separated index
// paths without compiling a regular expression on cold hook invocations.
func IsTestPath(filePath string) bool {
	p := strings.ToLower(filePath)
	for {
		dir, rest, ok := strings.Cut(p, "/")
		if !ok {
			break
		}
		switch dir {
		case "test", "tests", "__tests__", "spec", "testdata", "fixtures":
			return true
		}
		p = rest
	}
	ext := path.Ext(p)
	stem := strings.TrimSuffix(p, ext)
	switch ext {
	case ".go", ".rs":
		return strings.HasSuffix(stem, "_test")
	case ".py":
		return strings.HasSuffix(stem, "_test") || (strings.HasPrefix(stem, "test_") && len(stem) > len("test_"))
	case ".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs", ".mts", ".cts", ".mjsx", ".cjsx", ".mtsx", ".ctsx":
		return strings.HasSuffix(stem, ".test") || strings.HasSuffix(stem, ".spec")
	}
	return false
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
	seen := make(map[int64]int, len(ftsRows)+len(directRows))
	out := make([]ftsRow, 0, len(ftsRows)+len(directRows))
	for _, r := range ftsRows {
		seen[r.passageID] = len(out)
		out = append(out, r)
	}
	for _, r := range directRows {
		if i, ok := seen[r.passageID]; ok {
			// Keep the BM25 rank, but carry over the indexed declaration line.
			out[i].definition = out[i].definition || r.definition
		} else {
			seen[r.passageID] = len(out)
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
		       `+bm25Expr+` AS rank, 0 AS is_definition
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

// foreignNames returns the spellings of two-part capitalized names, such as JavaScript or
// GitHub, that no code in the project defines. A text that mentions one is not
// evidence by itself. On a query error every name keeps its weight.
func foreignNames(ctx context.Context, store *index.Store, names [][]string) map[string]bool {
	foreign := map[string]bool{}
	for _, spellings := range names {
		args := make([]any, len(spellings))
		for i, s := range spellings {
			args[i] = s
		}
		var defined bool
		err := store.DB().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM symbols
			WHERE name COLLATE NOCASE IN (?`+strings.Repeat(",?", len(args)-1)+`) AND kind NOT IN ('import','env'))`, args...).Scan(&defined)
		if err != nil || defined {
			continue
		}
		for _, s := range spellings {
			foreign[s] = true
		}
	}
	return foreign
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
	symbolCTE, definition := "", "0"
	if len(anchors.symbols) > 0 {
		ph := make([]string, len(anchors.symbols))
		symbolArgs := make([]any, len(anchors.symbols))
		for i, s := range anchors.symbols {
			ph[i] = "?"
			symbolArgs[i] = s
		}
		args = append(symbolArgs, args...)
		symbolCTE = `matched_symbols AS (SELECT file_path, line, kind FROM symbols WHERE name COLLATE NOCASE IN (` + strings.Join(ph, ",") + `)), `
		unions = append(unions, `SELECT file_path FROM matched_symbols`)
		definition = `EXISTS (SELECT 1 FROM matched_symbols s WHERE s.file_path = p.file_path
			AND s.kind NOT IN ('import','env') AND s.line BETWEEN p.line_start AND p.line_end)`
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

	q := `WITH ` + symbolCTE + `matched_files(file_path) AS (` + strings.Join(unions, " UNION ") + `)
	      SELECT p.id, p.file_path, p.heading, p.body, p.line_start, p.line_end, p.page,
	             p.file_sha, p.derived, f.kind, f.record_id, f.record_status, f.error_signatures, f.evidence_paths, ` + evidHashCol + `,
	             -1.0 AS rank, ` + definition + ` AS is_definition
	      FROM matched_files m
	      JOIN files f ON f.path = m.file_path
	      JOIN passages p ON p.file_path = f.path
	      WHERE f.sha256 != '' AND p.file_sha = f.sha256
	        AND (? = 0 OR lower(f.record_status) NOT IN ('superseded', 'deprecated'))
	        AND (? = 0 OR lower(f.kind) = 'solved' OR lower(p.file_path) LIKE 'brain/memory/solved/%')
	      ORDER BY ` + orderPrefix + `is_definition DESC, p.derived DESC, p.file_path ASC, p.line_start ASC LIMIT ?`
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
			&r.fileSHA, &r.derived, &r.kind, &r.recID, &r.recStatus, &r.errSigs, &r.evidPaths, &r.evidHashes, &r.rank, &r.definition); err != nil {
			return nil, fmt.Errorf("scan fts hit: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func scoreCandidate(r ftsRow, fullWords map[string]bool, terms, nonPathTerms []string, termDF map[string]int, totalDocs int, anchors queryAnchors, strict bool, errSigCache map[string]map[string]bool) (float64, bool, bool) {
	rawText := r.filePath + " " + r.heading + " " + r.body + " " + r.errSigs + " " + r.evidPaths
	headWords := foldWordsSet(r.heading)
	rawFold := foldText(rawText)
	bodyFold := foldText(r.heading + " " + r.body + " " + r.errSigs + " " + r.evidPaths)

	symHit, errHit, recPrimaryHit, recBodyHit := false, false, false, false
	for _, s := range anchors.symbols {
		if anchors.foreign[s] {
			continue
		}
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
	// A saved decision, solution or rule that names the ticket is evidence about
	// it. A passing mention in other files is not.
	ownRecHit := false
	if !recPrimaryHit && r.derived == 1 && (r.kind == "decision" || r.kind == "solved" || r.kind == "rule") {
		named := 0
		for _, id := range anchors.mentions {
			if containsExactRecordID(r.body, id) || containsExactRecordID(r.heading, id) {
				named++
			}
		}
		// Lowercase IDs can be tickets or versions, so all of them must match.
		ownRecHit = named > 0 && (anchors.ticketed || named == len(anchors.mentions))
	}

	pathHit := false
	if len(anchors.paths) > 0 {
		lowPath := strings.ToLower(r.filePath)
		base := path.Base(lowPath)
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
	}

	effTerms, matchWords := terms, fullWords
	if strict && len(anchors.paths) > 0 && !symHit && !errHit {
		effTerms = nonPathTerms
		if r.derived == 0 {
			matchWords = foldWordsSet(r.heading + " " + r.body)
		}
	}

	matched, distinctive, informative, headHit := 0, 0, 0, false
	rarity, headMatched := 0.0, 0
	titleWords := foldWordsSet(r.heading + " " + path.Base(r.filePath)) // a file name is a title too
	var seekable [][]string                                             // variants of each distinctive term
	for _, t := range effTerms {
		isGeneric := strict && (len(t) < 3 || genericCodeWords[t] || isASCIIDigits(t))
		if !isGeneric {
			informative++
		}
		vs := ExpandQueryVariants(t)
		if setMatchesAny(matchWords, vs) {
			matched++
			if !isGeneric {
				if df := termDF[t]; df > 0 && (totalDocs <= 4 || float64(df)/float64(totalDocs) <= 0.5) {
					distinctive++
					rarity += math.Log(float64(totalDocs) / float64(df))
					if setMatchesAny(titleWords, vs) {
						headMatched++
					}
					seekable = append(seekable, vs)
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
	// A page of a PDF has no title. The name of the file stands in for it when it
	// starts with a part number of the question, as in "LM5164.pdf".
	ownDocument := r.page > 0 && slices.ContainsFunc(anchors.parts, func(p string) bool {
		return strings.HasPrefix(foldText(path.Base(r.filePath)), p)
	})
	score := 0.35*(bm25Abs/(bm25Abs+3.0)) + 0.45*cov
	for _, b := range []struct {
		on bool
		w  float64
	}{{recPrimaryHit, 0.55}, {(recBodyHit || ownRecHit) && !recPrimaryHit, 0.25}, {effPathHit, 0.35}, {symHit, 0.30}, {errHit, 0.30}, {r.derived == 1, 0.12}, {headHit || ownDocument, 0.08}} {
		if b.on {
			score += b.w
		}
	}
	// A few incidental words can match a question that has nothing to do with the
	// project. Strict, unanchored matches therefore need more words the longer the
	// question is, unless two of them stand in the title of the section.
	// A part number, such as LM5164, ties the question to the project by itself.
	partHit := slices.ContainsFunc(anchors.parts, func(p string) bool { return strings.Contains(rawFold, p) })
	need := 2
	if strict {
		switch {
		case partHit: // the part number is a signal too
		case informative >= 7:
			need = 4
		case informative >= 4:
			need = 3
		}
	}
	termMatch := distinctive >= need
	// Together the words must also be rare enough in this project. "Commit",
	// "current" and "changes" meet somewhere in every repository.
	if strict && termMatch && !partHit && totalDocs >= minRarityDocs {
		enough := minRarity
		switch {
		case headMatched >= 2:
			enough = minTitleRarity
		case informative == 3 && distinctive == 2: // one word of a short question is unknown here
			enough = minPartRarity
		}
		termMatch = rarity/math.Log(float64(totalDocs)) >= enough
	}
	// Words of a general question can be scattered over a long passage by
	// chance. Without a stronger signal they must meet in one place.
	if strict && termMatch && r.derived == 0 && !headHit && !recPrimaryHit && !ownRecHit && !effPathHit && !symHit && !errHit {
		termMatch = termsMeet(r.body, seekable, need)
	}
	// Code passages have the file path as their heading, which is no title.
	if strict && !termMatch && r.heading != r.filePath {
		termMatch = headingInQuery(r.heading, anchors.phrase)
	}
	confirmed := recPrimaryHit || ownRecHit || (!strict && recBodyHit) || effPathHit || symHit || errHit ||
		termMatch ||
		(!strict && matched >= 2 && distinctive >= 1) ||
		(len(effTerms) == 1 && distinctive >= 1 && len(effTerms[0]) >= 8 && (r.derived == 1 || headHit))
	return score, confirmed, recPrimaryHit || ownRecHit
}

// The rarity of a word is log(passages/passages with it)/log(passages): 1 for a
// word that occurs once and 0 for a word in every passage. The sums below were
// chosen on one half of a set of general requests and project questions, and
// checked on the other half.
const (
	minRarity      = 1.2
	minTitleRarity = 0.8
	minPartRarity  = 1.5
	minRarityDocs  = 30 // passages. In fewer, one more or less changes too much
)

// termsMeet reports whether at least need different terms, each given as its
// spelling variants, occur within meetWindow consecutive words of body.
func termsMeet(body string, terms [][]string, need int) bool {
	owner := make(map[string]int)
	for i, vs := range terms {
		for _, v := range vs {
			owner[v] = i
		}
	}
	last := make([]int, len(terms)) // latest 1-based position of each term
	for i, w := range NormalizeTokens(body) {
		term, ok := owner[w]
		if !ok {
			continue
		}
		last[term] = i + 1
		near := 0
		for _, at := range last {
			if at > 0 && i+1-at < meetWindow {
				near++
			}
		}
		if near >= need {
			return true
		}
	}
	return false
}

const meetWindow = 16

// headingInQuery reports whether the query contains the title of the section
// word for word. Common project words then still identify that section.
func headingInQuery(heading, phrase string) bool {
	if i := strings.LastIndex(heading, " > "); i >= 0 {
		heading = heading[i+3:]
	}
	words := phraseWords(heading)
	for len(words) > 0 && isASCIIDigits(words[0]) { // section number
		words = words[1:]
	}
	title := strings.Join(words, " ")
	return len(title) >= 10 && len(NormalizeTokens(title)) >= 2 && strings.Contains(phrase, " "+title+" ")
}

func phraseWords(s string) []string {
	return strings.FieldsFunc(foldText(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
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

const (
	smallFileBytes = 4 << 20  // verified in any number
	hotLargeBytes  = 32 << 20 // larger files that one strict search may read, so that a hook answers in time
)

// evidenceChecks remembers which evidence was verified in one search, and how
// much it may still read of files above smallFileBytes.
type evidenceChecks struct {
	seen  map[string]evidVerifyStatus
	large int64
}

func newEvidenceChecks(strict bool) *evidenceChecks {
	c := &evidenceChecks{seen: map[string]evidVerifyStatus{}, large: math.MaxInt64}
	if strict {
		c.large = hotLargeBytes
	}
	return c
}

// limit returns how many bytes of a file may be read to verify it. A file is
// verified up to the size that the index accepts.
func (c *evidenceChecks) limit(root *os.Root, rel string) int64 {
	if root == nil || strings.ContainsRune(rel, 0) {
		return smallFileBytes
	}
	fi, err := root.Lstat(rel)
	if err != nil || fi.Size() <= smallFileBytes || fi.Size() > min(c.large, extract.MaxDecompressedBytes) {
		return smallFileBytes
	}
	c.large -= fi.Size()
	return fi.Size()
}

// citedFiles hands out lines of cited sources. It reads a source only as far as
// a quote needs it, and shares the text between the notes of one search.
type citedFiles struct {
	open func(rel string) (io.ReadCloser, error)
	read map[string]citedText
	size int
}

type citedText struct {
	raw   []byte
	lines int // that raw has at least, or all of the file
}

func (c *citedFiles) upTo(rel string, lines int) []byte {
	if t, ok := c.read[rel]; ok && t.lines >= lines {
		return t.raw
	}
	t := citedText{lines: lines}
	if f, err := c.open(rel); err == nil {
		defer f.Close()
		buf := make([]byte, 64<<10)
		for found := 0; found < lines; {
			n, err := f.Read(buf)
			found += bytes.Count(buf[:n], []byte{'\n'})
			t.raw = append(t.raw, buf[:n]...)
			if err != nil {
				t.lines = math.MaxInt
				break
			}
		}
	}
	if c.size += len(t.raw); c.read == nil || c.size > extract.MaxDecompressedBytes {
		c.read, c.size = map[string]citedText{}, len(t.raw)
	}
	c.read[rel] = t
	return t.raw
}

// lines returns the lines from..to, counted from 1, or nil when the file does
// not have all of them.
func (c *citedFiles) lines(rel string, from, to int) []string {
	raw := c.upTo(rel, to)
	var out []string
	for n := 1; n <= to; n++ {
		line, rest, more := bytes.Cut(raw, []byte{'\n'})
		if n >= from {
			out = append(out, strings.TrimSuffix(string(line), "\r"))
		}
		if raw = rest; !more && n < to {
			return nil
		}
	}
	return out
}

func verifyFileFresh(root *os.Root, canonRoot, relPath, expectedSHA string, maxBytes int64, ignoreMatcher *workspace.IgnoreMatcher) (fresh bool, ignored bool, tooLarge bool) {
	if root == nil || expectedSHA == "" || strings.ContainsRune(relPath, 0) {
		return false, false, false
	}
	_, f, _, err := workspace.OpenNonIgnoredRegularFile(root, canonRoot, relPath, maxBytes, ignoreMatcher)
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
		data, readErr := io.ReadAll(io.LimitReader(f, maxBytes+1))
		if readErr != nil || int64(len(data)) > maxBytes || extract.HasMergeConflict(data) {
			return false, false, int64(len(data)) > maxBytes
		}
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:]) == expectedSHA, false, false
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxBytes+1))
	if err != nil {
		return false, false, false
	}
	if n > maxBytes {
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

func verifyEvidenceHashesFresh(root *os.Root, canonRoot string, ignoreMatcher *workspace.IgnoreMatcher, evidCache *evidenceChecks, rawJSON string) evidVerifyStatus {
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
		st, ok := evidCache.seen[cacheKey]
		if !ok {
			wst, werr := workspace.VerifyEvidenceFileDetailed(root, canonRoot, clean, expectedSHA, evidCache.limit(root, clean), ignoreMatcher)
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
			evidCache.seen[cacheKey] = st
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

func extractFreshSourceHit(root *os.Root, canonRoot string, ignoreMatcher *workspace.IgnoreMatcher, evidItemCache *evidenceChecks, orig ftsRow, terms, nonPathTerms []string, termDF map[string]int, totalDocs int, anchors queryAnchors, strict, recordScoped, excludeInactive bool, floor float64, skipIDs map[string]string) (schema.RecallHitV2, bool, string) {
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
		sc, confirmed, recMatch := scoreCandidate(candRow, words, terms, nonPathTerms, termDF, totalDocs, anchors, strict, nil)
		if strict && (sc < floor || !confirmed) {
			continue
		}
		if recordScoped && !recMatch {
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
			Snippet: cleanBody, Score: sc, Verified: hitVerified,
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

func filterRuleBlocksForRecall(body string, origStart, origEnd int, strict, excludeInactive, verifyFresh bool, root *os.Root, canonRoot string, ignoreMatcher *workspace.IgnoreMatcher, evidCache *evidenceChecks) (string, int, int, bool, string, bool) {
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
	recordAnchorRe   = regexp.MustCompile(`(?i)[a-z]{2,8}-[0-9]{1,6}(?:-[0-9]{1,6})?`)
	symAnchorRe      = regexp.MustCompile(`\b(?:[A-Za-z][A-Za-z0-9_]*[a-z][0-9]*[A-Z][A-Za-z0-9_]*|[a-z][0-9]*[A-Z][A-Za-z0-9_]*|[A-Za-z][A-Za-z0-9]*(?:_[A-Za-z0-9]+)+|[A-Za-z_][A-Za-z0-9_]*\.[A-Za-z_][A-Za-z0-9_]+)\b`)
	mechanicalEditRe = regexp.MustCompile(`\b(?:gofmt|goimports|prettier|eslint|black|ruff|rustfmt|clang-format|lint|linter|format|reformat|beautify|prettify|indent|reindent|bicimlendir)\b|\b(?:rename|yeniden\s+adlandir)\s+(?:this\s+|the\s+)?(?:var|variable|ident|identifier|symbol|param|parameter|field|degisken)\b|\b(?:sort|order|organize|remove\s+unused)\s+(?:the\s+)?(?:imports?|includes?|usings?)\b|\b(?:fix|correct|remove|clean|strip|duzelt)\s+(?:a\s+|the\s+|this\s+|all\s+)?(?:typo|typos|spelling|whitespace|trailing\s+spaces?|spaces?|indentation|formatting|yazim\s+hatasi)\b|\b(?:yazim\s+hatas\w*|bosluk\w*|girinti\w*|satir\s+son\w*)\s+(?:duzelt|temizle|sil|duzenle)\b`)
	directReadRe     = regexp.MustCompile(`^\s*(?:please\s+)?(?:read|open|inspect|cat|view|show)\b.*\bdirectly\b|\bdosyas\w*\s+(?:dogrudan\s+)?(?:oku|ac|goster)\b|\bdogrudan\s+(?:oku|ac|goster)\b|^\s*(?:lutfen\s+)?(?:'?[a-z]{1,4}\s+)?(?:oku|ac|goster)\b`)
	directTestRunRe  = regexp.MustCompile(`^\s*(?:please\s+)?(?:run|execute)\s+(?:the\s+)?(?:[a-z0-9_./:-]+\s+){0,4}(?:go\s+|python\s+|rust\s+|node\s+|regression\s+)?(?:unit\s+|integration\s+)?tests?\b|^\s*(?:please\s+)?(?:run|execute)\s+(?:go\s+test|pytest|vitest|jest|cargo\s+test|npm\s+test)\b|^\s*(?:lutfen\s+)?(?:[a-z0-9_./:-]+\s+){0,4}(?:birim\s+)?test(?:ini|lerini|leri)?\s+(?:calistir|kos)\b`)
	knowledgeCueRe   = regexp.MustCompile(`\b(?:why|how|what|explain|decision|policy|rule|bug|error|fail|failed|failure|crash|broken|issue|behavior|architecture|reason|history|constraint|invariant|solved|workaround|regression|neden|nasil|nedir|acikla|karar|politika|kural|hata|sorun|mimari|cozum)\b`)
	comparisonCueRe  = regexp.MustCompile(`\b(?:compare|comparison|versus|vs|contradict|contradicts|contradiction|discrepancy|mismatch|inconsistent|karsilastir|celiski|celisiyor|uyusmazlik)\b`)
	nonRecordPrefix  = map[string]bool{"UTF": true, "ISO": true, "SHA": true, "AES": true, "RSA": true, "MD": true, "HTTP": true, "TLS": true, "ASCII": true, "IEC": true, "IEEE": true, "ANSI": true}
)

// A request to rewrite or translate the quoted text carries its own subject.
var (
	quotedTextRe = regexp.MustCompile(`:\s*['"“‘«].{30,}['"”’»]\s*$`)
	textTaskRe   = regexp.MustCompile(`^\s*(?:please\s+|(?:can|could)\s+you\s+)?(?:rewrite|rephrase|paraphrase|translate|summari[sz]e|shorten|proofread|convert|turn|count|(?:check|fix|correct)\s+(?:the\s+)?grammar)\b|\b(?:cumle|metin|metn|paragraf|e-?posta)\w*\b.*\b(?:cevir|yeniden\s+yaz|ozetle|kisalt|birlestir|donustur|duzenle)\w*\s*$`)
)

func isMechanicalEditPrompt(raw string, anchors queryAnchors) bool {
	if len(anchors.paths)+len(anchors.symbols)+len(anchors.errors)+len(anchors.records) == 0 {
		if loc := quotedTextRe.FindStringIndex(raw); loc != nil && textTaskRe.MatchString(foldText(raw[:loc[0]])) {
			return true
		}
	}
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
		pref := tok[:dash]
		if nonRecordPrefix[strings.ToUpper(pref)] {
			continue
		}
		// One digit is a ticket only after a known or capitalized prefix, as in
		// ADR-7 or PROJ-7. Otherwise it is usually prose, such as step-2.
		if len(tok) == dash+2 && !canonicalRecordPrefixes[strings.ToLower(pref)] && pref != strings.ToUpper(pref) {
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
	a.mentions = ticketIDs(raw, a.records)
	if a.ticketed = len(a.mentions) > 0; a.ticketed {
		a.records = a.mentions
	} else {
		a.mentions = a.records
	}
	for _, m := range symAnchorRe.FindAllString(raw, -1) {
		if !pathAnchorRe.MatchString(m) {
			if f, _ := foldRunes([]rune(m)); len(f) >= 4 {
				spellings := append([]string{f}, expandSymbolCaseVariants(m)...)
				a.symbols = append(a.symbols, spellings...)
				// Longer compounds are specific enough to be project names, and
				// names such as fileEntries can be local variables.
				if m[0] < 'a' && !strings.ContainsAny(m, "_.") && len(splitIdentifierRun([]rune(m))) <= 2 {
					a.names = append(a.names, spellings)
				}
			}
		}
	}
	for _, w := range partNumbers(raw) {
		digits := strings.Count(strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return '0'
			}
			return r
		}, w), "0")
		if extract.IsPartName(w) && len(extractRecordIDs(w)) == 0 && (strings.ToUpper(w[:1]) == w[:1] || digits >= 3) {
			a.parts = append(a.parts, foldText(w))
		}
	}
	a.paths, a.symbols, a.errors = dedupeStrings(a.paths), dedupeStrings(a.symbols), dedupeStrings(a.errors)
	a.phrase = " " + strings.Join(phraseWords(raw), " ") + " "
	return a
}

// ticketIDs returns the IDs that are written like a ticket: a known prefix, or
// a prefix in capitals.
func ticketIDs(raw string, ids []string) []string {
	var out []string
	for _, id := range ids {
		pref, num, _ := strings.Cut(id, "-")
		if canonicalRecordPrefixes[pref] || strings.Contains(raw, strings.ToUpper(pref)+"-"+num) {
			out = append(out, id)
		}
	}
	return out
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
