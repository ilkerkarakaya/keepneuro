package consistency

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
	"gopkg.in/yaml.v3"
)

type DeepPair struct {
	ID       string `json:"id"`
	FileA    string `json:"file_a"`
	LineA    int    `json:"line_a"`
	ExcerptA string `json:"excerpt_a"`
	FileB    string `json:"file_b"`
	LineB    int    `json:"line_b"`
	ExcerptB string `json:"excerpt_b"`
	Reason   string `json:"reason"`
}
type DeepPackage struct {
	SchemaVersion   int        `json:"schema_version"`
	Pairs           []DeepPair `json:"pairs"`
	EstimatedTokens int        `json:"estimated_tokens"`
}
type DeepApplyPayload struct {
	SchemaVersion int       `json:"schema_version"`
	Findings      []Finding `json:"findings"`
}
type IngestChunk struct {
	Index     int    `json:"index"`
	Heading   string `json:"heading,omitempty"`
	LineStart int    `json:"line_start,omitempty"`
	LineEnd   int    `json:"line_end,omitempty"`
	Page      int    `json:"page,omitempty"`
	Text      string `json:"text"`
}
type IngestPackage struct {
	SchemaVersion   int           `json:"schema_version"`
	SourcePath      string        `json:"source_path"`
	Kind            string        `json:"kind"`
	SourceSHA       string        `json:"source_sha"`
	Chunks          []IngestChunk `json:"chunks"`
	EstimatedTokens int           `json:"estimated_tokens"`
}
type IngestApplyPayload struct {
	SchemaVersion int                 `json:"schema_version"`
	TargetRelPath string              `json:"target_rel_path"`
	Title         string              `json:"title"`
	Kind          string              `json:"kind"`
	Body          string              `json:"body"`
	Evidence      []schema.EvidenceV2 `json:"evidence"`
}

func serializedTokens(v any) int {
	if b, err := json.Marshal(v); err == nil && len(b) > 0 {
		return int(math.Ceil(float64(len(b)) / 3.5))
	}
	return 0
}

// PrepareDeepPackage builds an LLM-free bounded JSON package of up to 3 candidate pairs (<= 1500 tokens).
func PrepareDeepPackage(ctx context.Context, store *index.Store, maxPairs, maxTokens int) (DeepPackage, error) {
	return PrepareDeepPackageWithOverlay(ctx, store, maxPairs, maxTokens, nil)
}

// PrepareDeepPackageWithOverlay builds a bounded deep-review package honoring an optional
// StagedOverlay (stage-0 IgnoreMatcher, stage-0 blobs, and stage-0 deletions) so
// `kn check --staged --deep --prepare` evaluates pure commit truth rather than working-tree files.
func PrepareDeepPackageWithOverlay(ctx context.Context, store *index.Store, maxPairs, maxTokens int, stagedOverlay *StagedOverlay) (DeepPackage, error) {
	if store == nil || store.DB() == nil {
		return DeepPackage{}, errors.New("deep package requires an open index store")
	}
	if maxPairs <= 0 || maxPairs > 3 {
		maxPairs = 3
	}
	if maxTokens <= 0 || maxTokens > 1500 {
		maxTokens = 1500
	}
	root, err := os.OpenRoot(store.CanonicalRoot())
	if err != nil {
		return DeepPackage{}, err
	}
	defer root.Close()
	ci := workspace.IsPathCaseInsensitive(store.CanonicalRoot())
	ov := normalizeStagedOverlay(stagedOverlay, ci)
	var matcher *workspace.IgnoreMatcher
	if ov != nil && ov.IgnoreMatcher != nil {
		matcher = ov.IgnoreMatcher
	} else {
		var merr error
		matcher, merr = workspace.NewIgnoreMatcherForRoot(root, store.CanonicalRoot(), nil)
		if merr != nil {
			return DeepPackage{}, fmt.Errorf("load ignore matcher for deep package: %w", merr)
		}
	}
	rep, err := Check(ctx, store, CheckOpts{StagedOverlay: ov})
	if err != nil {
		return DeepPackage{}, err
	}
	indexedSHA := map[string]string{}
	if err := queryEach(ctx, store.DB(), `SELECT path, sha256 FROM files`, func(r *sql.Rows) error {
		var p, s string
		if err := r.Scan(&p, &s); err != nil {
			return err
		}
		indexedSHA[cleanSlash(p)] = strings.ToLower(strings.TrimSpace(s))
		return nil
	}); err != nil {
		return DeepPackage{}, err
	}
	var cands []DeepPair
	seen := map[string]bool{}
	ovKey := func(p string) string {
		if ci {
			return strings.ToLower(p)
		}
		return p
	}
	readWin := func(rel string, ln int) (string, bool) {
		normRel := cleanSlash(rel)
		if normRel == "" {
			return "", false
		}
		wantSHA := indexedSHA[normRel]
		if wantSHA == "" {
			return "", false
		}
		var (
			raw  []byte
			rerr error
		)
		if ov != nil {
			if matcher != nil {
				if err := matcher.EnsurePath(normRel); err != nil || matcher.Match(normRel, false) {
					return "", false
				}
			}
			key := ovKey(normRel)
			if b, ok := ov.Blobs[key]; ok {
				raw = b
			} else if ov.Deletes[key] || ov.UntrackedLocalBrain[key] {
				return "", false
			} else if ov.FallbackReader != nil {
				b, inIdx, ferr := ov.FallbackReader(normRel)
				if ferr != nil || !inIdx {
					return "", false
				}
				raw = b
			} else {
				return "", false
			}
		} else {
			_, raw, rerr = workspace.ReadNonIgnoredRegularFile(root, store.CanonicalRoot(), normRel, extract.MaxDecompressedBytes, matcher)
		}
		if rerr != nil {
			// Fail closed on ignored, symlinked, missing, or unreadable files.
			return "", false
		}
		if sha256HexBytes(raw) != wantSHA {
			// Content diverged from indexed snapshot: drop stale pair fail-closed.
			return "", false
		}
		lines := splitRawLines(raw)
		if len(lines) == 0 {
			return "", false
		}
		if isMarkdownRelPath(normRel) {
			lines = extract.SanitizeMarkdownTableLines(lines)
		}
		safeLines := extract.SanitizeLinesForPath(normRel, lines)
		pemFlags := pemLineFlags(lines)
		idx := max(0, min(ln-1, len(lines)-1))
		start, end := max(0, idx-1), min(len(lines), idx+2)
		sanitized := make([]string, 0, end-start)
		for i := start; i < end; i++ {
			if pemFlags[i] || safeLines[i] != lines[i] {
				return "", false
			}
			clean, blocked, _ := security.SanitizeText(safeLines[i])
			if blocked {
				return "", false
			}
			sanitized = append(sanitized, clean)
		}
		cleanWin, blocked, _ := security.SanitizeText(strings.Join(sanitized, "\n"))
		if blocked {
			return "", false
		}
		return trimExcerpt(cleanWin, 300), true
	}
	addCand := func(fa string, la int, fb string, lb int, reason string) {
		k := fmt.Sprintf("%s:%d|%s:%d", fa, la, fb, lb)
		if seen[k] || fa == "" || fb == "" {
			return
		}
		exA, okA := readWin(fa, la)
		exB, okB := readWin(fb, lb)
		if !okA || !okB {
			return
		}
		if sanitizeFields(&fa, &fb, &exA, &exB, &reason) == nil {
			seen[k] = true
			cands = append(cands, DeepPair{fmt.Sprintf("pair-%d", len(cands)+1), fa, max(1, la), exA, fb, max(1, lb), exB, reason})
		}
	}
	for _, f := range rep.Findings {
		addCand(f.EvidenceA.Path, f.EvidenceA.LineStart, f.EvidenceB.Path, f.EvidenceB.LineStart, f.Rule+": "+f.Message)
	}
	if len(cands) < maxPairs {
		_ = queryEach(ctx, store.DB(), `SELECT c1.file_path, c1.line_start, c2.file_path, c2.line_start, c1.attribute
			FROM claims c1 JOIN claims c2 ON LOWER(c1.attribute) = LOWER(c2.attribute) AND c1.file_path < c2.file_path
			JOIN files f1 ON f1.path = c1.file_path JOIN files f2 ON f2.path = c2.file_path
			WHERE c1.source_kind IN ('structured','table','code') AND c2.source_kind IN ('structured','table','code')
			  AND LOWER(f1.record_status) NOT IN ('superseded','deprecated') AND LOWER(f2.record_status) NOT IN ('superseded','deprecated')
			ORDER BY c1.file_path, c1.line_start, c2.file_path, c2.line_start LIMIT 12`, func(r *sql.Rows) error {
			var fa, fb, attr string
			var la, lb int
			if r.Scan(&fa, &la, &fb, &lb, &attr) == nil {
				addCand(fa, la, fb, lb, "shared attribute: "+attr)
			}
			return nil
		})
	}
	pkg := DeepPackage{SchemaVersion: schema.SchemaVersion}
	for _, p := range cands {
		if len(pkg.Pairs) >= maxPairs {
			break
		}
		try := pkg
		try.Pairs = append(append([]DeepPair(nil), pkg.Pairs...), p)
		try.EstimatedTokens = maxTokens
		toks := serializedTokens(try)
		if toks > maxTokens {
			p.ExcerptA, p.ExcerptB = trimExcerpt(p.ExcerptA, 80), trimExcerpt(p.ExcerptB, 80)
			try.Pairs[len(try.Pairs)-1] = p
			if toks = serializedTokens(try); toks > maxTokens {
				continue
			}
		}
		pkg.Pairs, pkg.EstimatedTokens = try.Pairs, toks
	}
	if pkg.EstimatedTokens == 0 {
		pkg.EstimatedTokens = serializedTokens(pkg)
	}
	return pkg, nil
}

// ApplyDeepResult strictly validates grounded evidence ranges and applies fail-closed sanitization.
func ApplyDeepResult(projectRoot string, payload []byte) ([]Finding, error) {
	var in DeepApplyPayload
	if err := json.Unmarshal(payload, &in); err != nil || in.SchemaVersion != schema.SchemaVersion {
		return nil, fmt.Errorf("invalid deep result payload (schema=%d, err=%v)", in.SchemaVersion, err)
	}
	out := make([]Finding, 0, len(in.Findings))
	for i, f := range in.Findings {
		if err := sanitizeFields(&f.Rule, &f.Severity, &f.Key, &f.Scope, &f.Message, &f.EvidenceA.Path, &f.EvidenceA.Value, &f.EvidenceB.Path, &f.EvidenceB.Value); err != nil {
			return nil, fmt.Errorf("finding[%d]: %w", i, err)
		}
		if strings.TrimSpace(f.Rule) == "" || strings.TrimSpace(f.Message) == "" {
			return nil, fmt.Errorf("finding[%d]: rule and message required", i)
		}
		if err := errors.Join(
			checkEvidence(projectRoot, f.EvidenceA.Path, f.EvidenceA.LineStart, f.EvidenceA.LineEnd, 0, "", f.EvidenceA.Value),
			checkEvidence(projectRoot, f.EvidenceB.Path, f.EvidenceB.LineStart, f.EvidenceB.LineEnd, 0, "", f.EvidenceB.Value),
		); err != nil {
			return nil, fmt.Errorf("finding[%d]: %w", i, err)
		}
		out = append(out, f)
	}
	return out, nil
}

// PrepareIngestPackage extracts and sanitizes a source document into a token-bounded JSON package,
// enforcing symlink rejection and active workspace ignore rules (fail-closed).
func PrepareIngestPackage(projectRoot, targetRelPath string, maxTokens int) (IngestPackage, error) {
	if maxTokens <= 0 {
		maxTokens = 4000
	} else if maxTokens > 16000 {
		maxTokens = 16000
	}
	canonRoot, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		return IngestPackage{}, err
	}
	normRel := cleanSlash(targetRelPath)
	if normRel == "" || normRel == "." {
		return IngestPackage{}, errors.New("source path is required")
	}
	// Sanitize requested path BEFORE touching disk or returning ignore/size errors so secret-bearing
	// filenames can NEVER leak into CLI stderr or JSON error envelopes.
	safeReq := normRel
	if sanitizeFields(&safeReq) != nil {
		return IngestPackage{}, fmt.Errorf("ingest source path blocked by secret/injection filter")
	}
	rh, err := os.OpenRoot(canonRoot)
	if err != nil {
		return IngestPackage{}, err
	}
	defer rh.Close()
	matcher, err := workspace.NewIgnoreMatcherForRoot(rh, canonRoot, nil)
	if err != nil {
		return IngestPackage{}, fmt.Errorf("load ignore rules: %w", err)
	}
	exactRel, raw, err := workspace.ReadNonIgnoredRegularFile(rh, canonRoot, normRel, extract.MaxDecompressedBytes, matcher)
	if err != nil {
		return IngestPackage{}, sanitizeErr(err)
	}
	safeSource := exactRel
	if sanitizeFields(&safeSource) != nil {
		return IngestPackage{}, fmt.Errorf("ingest source path blocked by secret/injection filter")
	}
	canonSHA, _, _ := workspace.HashEvidenceBytes(exactRel, raw)
	fe, extErr := extract.ExtractBytes(exactRel, raw)
	if extErr != nil && len(fe.Passages) == 0 {
		return IngestPackage{}, extErr
	}
	pkg := IngestPackage{SchemaVersion: schema.SchemaVersion, SourcePath: safeSource, Kind: fe.Kind, SourceSHA: canonSHA}
	for _, p := range fe.Passages {
		txt, head := p.Text, p.HeadingPath
		if sanitizeFields(&txt, &head) != nil || strings.TrimSpace(txt) == "" {
			continue
		}
		ch := IngestChunk{len(pkg.Chunks) + 1, head, p.LineStart, p.LineEnd, p.Page, txt}
		try := pkg
		try.Chunks = append(append([]IngestChunk(nil), pkg.Chunks...), ch)
		try.EstimatedTokens = maxTokens
		if toks := serializedTokens(try); toks <= maxTokens {
			pkg.Chunks, pkg.EstimatedTokens = try.Chunks, toks
			continue
		} else {
			for limit := len(txt); limit > 32; {
				if limit = min(limit-max(int(float64(toks-maxTokens)*3.5), 16), limit*3/4); limit <= 32 {
					break
				}
				ch.Text = trimExcerpt(txt, limit)
				try.Chunks[len(try.Chunks)-1] = ch
				if toks = serializedTokens(try); toks <= maxTokens {
					pkg.Chunks, pkg.EstimatedTokens = try.Chunks, toks
					break
				}
			}
			break
		}
	}
	if pkg.EstimatedTokens == 0 {
		pkg.EstimatedTokens = serializedTokens(pkg)
	}
	return pkg, nil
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
	var in IngestApplyPayload
	if err := json.Unmarshal(payload, &in); err != nil || in.SchemaVersion != schema.SchemaVersion || len(in.Evidence) == 0 {
		return AppliedIngestTarget{}, fmt.Errorf("invalid ingest payload (err=%v)", err)
	}
	if err := sanitizeFields(&in.TargetRelPath, &in.Title, &in.Kind, &in.Body); err != nil {
		return AppliedIngestTarget{}, err
	}
	if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Body) == "" {
		return AppliedIngestTarget{}, errors.New("title and body are required")
	}
	resolvedRoot, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		return AppliedIngestTarget{}, fmt.Errorf("resolve project root: %w", err)
	}
	brainDir, berr := schema.ResolveBrainDir(resolvedRoot)
	if berr != nil {
		return AppliedIngestTarget{}, berr
	}
	wikiRel := schema.BrainWikiRel(brainDir)
	wikiPrefix := wikiRel + "/"
	normTarget := cleanSlash(in.TargetRelPath)
	if !strings.HasPrefix(normTarget, wikiPrefix) || len(normTarget) <= len(wikiPrefix) {
		return AppliedIngestTarget{}, fmt.Errorf("target_rel_path must stay inside %s: %q", wikiPrefix, in.TargetRelPath)
	}
	for _, seg := range []string{brainDir, filepath.Join(brainDir, "wiki")} {
		if lfi, lerr := os.Lstat(filepath.Join(resolvedRoot, seg)); lerr == nil && lfi.Mode()&os.ModeSymlink != 0 {
			return AppliedIngestTarget{}, fmt.Errorf("%s must not be a symlink", seg)
		}
	}
	wikiRoot, err := security.SafeJoin(resolvedRoot, wikiRel)
	if err != nil {
		return AppliedIngestTarget{}, err
	}
	expectedWiki := filepath.Join(resolvedRoot, brainDir, "wiki")
	if !sameLocalPath(wikiRoot, expectedWiki) {
		return AppliedIngestTarget{}, fmt.Errorf("%s redirects outside expected directory", wikiRel)
	}
	normTarget, targetAbs, err := validateWikiTargetInRoot(resolvedRoot, wikiRoot, normTarget)
	if err != nil {
		return AppliedIngestTarget{}, err
	}
	rhTarget, rhErr := os.OpenRoot(resolvedRoot)
	if rhErr != nil {
		return AppliedIngestTarget{}, fmt.Errorf("open project root for target policy: %w", rhErr)
	}
	defer rhTarget.Close()
	targetMatcher, merr := workspace.NewIgnoreMatcherForRoot(rhTarget, resolvedRoot, []string{normTarget})
	if merr != nil {
		return AppliedIngestTarget{}, fmt.Errorf("load ignore matcher for target %q: %w", normTarget, merr)
	}
	if targetMatcher.Match(normTarget, false) {
		return AppliedIngestTarget{}, fmt.Errorf("target_rel_path %q is excluded by active ignore rules", normTarget)
	}
	if len(in.Evidence) > maxIngestItemEvidences {
		return AppliedIngestTarget{}, fmt.Errorf("evidence count exceeds limit (%d)", maxIngestItemEvidences)
	}
	for i := range in.Evidence {
		ev := &in.Evidence[i]
		if err := sanitizeFields(&ev.Path, &ev.Excerpt, &ev.SHA256); err != nil {
			return AppliedIngestTarget{}, fmt.Errorf("evidence[%d]: %w", i, err)
		}
		if strings.TrimSpace(ev.SHA256) == "" || strings.TrimSpace(ev.Excerpt) == "" {
			return AppliedIngestTarget{}, fmt.Errorf("evidence[%d]: sha256 and excerpt are required", i)
		}
		if err := checkEvidence(resolvedRoot, ev.Path, ev.LineStart, ev.LineEnd, ev.Page, ev.SHA256, ev.Excerpt); err != nil {
			return AppliedIngestTarget{}, fmt.Errorf("evidence[%d]: %w", i, err)
		}
	}
	fm, err := yaml.Marshal(map[string]any{"schema_version": schema.SchemaVersion, "title": strings.TrimSpace(in.Title), "kind": strings.TrimSpace(in.Kind), "evidence": in.Evidence})
	if err != nil {
		return AppliedIngestTarget{}, err
	}
	doc := []byte(fmt.Sprintf("---\n%s---\n\n# %s\n\n%s\n", string(fm), strings.TrimSpace(in.Title), strings.TrimSpace(in.Body)))
	// Capture pre-image state through the verified root handle so single-item ingest enforces
	// the exact same createOnly / preHash concurrent-edit guards as batch ingest and rejects FIFOs/symlinks.
	existed := false
	preHash := ""
	writePerm := os.FileMode(0o644)
	_, preF, preFI, preErr := workspace.OpenNonIgnoredRegularFile(rhTarget, resolvedRoot, normTarget, extract.MaxDecompressedBytes, targetMatcher)
	if preErr == nil {
		preRaw, rerr := io.ReadAll(io.LimitReader(preF, extract.MaxDecompressedBytes+1))
		_ = preF.Close()
		if rerr != nil {
			return AppliedIngestTarget{}, rerr
		}
		if int64(len(preRaw)) > extract.MaxDecompressedBytes {
			return AppliedIngestTarget{}, fmt.Errorf("existing target %q exceeds %d-byte limit", normTarget, extract.MaxDecompressedBytes)
		}
		existed = true
		preHash = sha256HexBytes(preRaw)
		if preFI != nil && preFI.Mode().Perm() != 0 {
			writePerm = preFI.Mode().Perm()
		}
	} else if !errors.Is(preErr, os.ErrNotExist) {
		return AppliedIngestTarget{}, preErr
	}
	if err := workspace.WriteFileAtomicInRootChecked(rhTarget, resolvedRoot, normTarget, doc, writePerm, !existed, preHash, targetMatcher); err != nil {
		return AppliedIngestTarget{}, err
	}
	return AppliedIngestTarget{AbsPath: targetAbs, RelPath: normTarget, SHA256: sha256HexBytes(doc)}, nil
}

func sameLocalPath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func sanitizeFields(ptrs ...*string) error {
	for _, p := range ptrs {
		clean, blocked, reason := security.SanitizeText(*p)
		if blocked {
			return fmt.Errorf("rejected by security filter (%s)", reason)
		}
		*p = clean
	}
	return nil
}

func checkEvidence(projectRoot, rel string, ls, le, page int, expectedSHA, expectedText string) error {
	if strings.TrimSpace(rel) == "" {
		return errors.New("path is required")
	}
	if ls < 0 || le < 0 || page < 0 {
		return errors.New("line and page numbers must be non-negative")
	}
	normRel := cleanSlash(rel)
	canonRoot, rerr := workspace.ResolveRoot(projectRoot)
	if rerr != nil {
		return rerr
	}
	rh, err := os.OpenRoot(canonRoot)
	if err != nil {
		return err
	}
	defer rh.Close()
	matcher, merr := workspace.NewIgnoreMatcherForRoot(rh, canonRoot, nil)
	if merr != nil {
		return fmt.Errorf("load ignore rules for evidence %q: %w", rel, merr)
	}
	exactRel, raw, rerr := workspace.ReadNonIgnoredRegularFile(rh, canonRoot, normRel, extract.MaxDecompressedBytes, matcher)
	if rerr != nil {
		return fmt.Errorf("evidence target %q rejected: %w", rel, rerr)
	}
	if wantSHA := strings.TrimSpace(expectedSHA); wantSHA != "" {
		canonSHA, rawSHA, _, herr := workspace.HashEvidenceReader(exactRel, bytes.NewReader(raw), extract.MaxDecompressedBytes)
		if herr != nil {
			return fmt.Errorf("hash %q: %w", rel, herr)
		}
		if !strings.EqualFold(rawSHA, wantSHA) && !strings.EqualFold(canonSHA, wantSHA) {
			return fmt.Errorf("sha256 mismatch for %q (got %s, want %s)", rel, rawSHA, wantSHA)
		}
	}
	isPDF := strings.EqualFold(filepath.Ext(exactRel), ".pdf")
	isDOCX := strings.EqualFold(filepath.Ext(exactRel), ".docx")
	var sliceText string
	if page > 0 {
		if !isPDF {
			return fmt.Errorf("page range is only valid for PDF targets, got %q", rel)
		}
		if ls > 0 || le > 0 {
			return errors.New("cannot combine line range with PDF page range")
		}
		fe, err := extract.ExtractBytes(exactRel, raw)
		if err != nil || len(fe.Pages) == 0 {
			return fmt.Errorf("page %d out of bounds (pages=%d, err=%v)", page, len(fe.Pages), err)
		}
		foundPage := false
		for _, p := range fe.Pages {
			if p.Page == page {
				sliceText, foundPage = p.Text, true
				break
			}
		}
		if !foundPage {
			return fmt.Errorf("page %d not found in %q (pages=%d)", page, rel, len(fe.Pages))
		}
	} else if isDOCX {
		if ls < 1 || le < ls {
			return errors.New("DOCX evidence requires valid 1-based paragraph range (line_start..line_end)")
		}
		rangeText, err := extract.ExtractDOCXParagraphRange(raw, ls, le)
		if err != nil {
			return fmt.Errorf("DOCX paragraph range L%d-L%d in %q: %w", ls, le, rel, err)
		}
		sliceText = rangeText
	} else {
		if isPDF {
			return errors.New("PDF evidence requires page > 0")
		}
		if ls <= 0 && le <= 0 {
			return errors.New("valid line range or page is required")
		}
		lines := splitRawLines(raw)
		if isMarkdownRelPath(normRel) {
			lines = extract.SanitizeMarkdownTableLines(lines)
		}
		lines = extract.SanitizeLinesForPath(normRel, lines)
		if ls < 1 || le < ls || le > len(lines) {
			return fmt.Errorf("line range L%d-L%d out of bounds (1..%d)", ls, le, len(lines))
		}
		sliceText = strings.Join(lines[ls-1:le], "\n")
	}
	if want := strings.TrimSpace(expectedText); want != "" {
		if !containsGroundedText(sliceText, want) {
			return fmt.Errorf("evidence text %q not found in %q", trimExcerpt(want, 80), rel)
		}
	}
	return nil
}

func isPEMPrivateKeyLine(l, marker string) bool {
	return strings.Contains(l, marker) && (strings.Contains(l, "PRIVATE KEY-----") || strings.Contains(l, "PRIVATE KEY BLOCK-----"))
}

func pemLineFlags(lines []string) []bool {
	flags := make([]bool, len(lines))
	inPEM := false
	for i, l := range lines {
		if isPEMPrivateKeyLine(l, "-----BEGIN ") {
			flags[i] = true
			if !isPEMPrivateKeyLine(l, "-----END ") {
				inPEM = true
			}
			continue
		}
		if inPEM {
			flags[i] = true
			if isPEMPrivateKeyLine(l, "-----END ") {
				inPEM = false
			}
		}
	}
	return flags
}

func isMarkdownRelPath(rel string) bool {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(rel))) {
	case ".md", ".markdown", ".mdx":
		return true
	}
	return false
}

func splitRawLines(data []byte) []string {
	lines := strings.Split(strings.ReplaceAll(strings.ReplaceAll(string(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})), "\r\n", "\n"), "\r", "\n"), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		return lines[:len(lines)-1]
	}
	return lines
}

func containsGroundedText(sliceText, needle string) bool {
	lowSlice := strings.ToLower(sliceText)
	lowNeedle := strings.ToLower(strings.TrimSpace(needle))
	if lowNeedle == "" {
		return true
	}
	if strings.Contains(lowSlice, lowNeedle) {
		return true
	}
	normSlice := strings.Join(strings.Fields(lowSlice), " ")
	normNeedle := strings.Join(strings.Fields(lowNeedle), " ")
	return normNeedle != "" && strings.Contains(normSlice, normNeedle)
}
