package consistency

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
	Truncated       bool          `json:"truncated"`
	SchemaVersion   int           `json:"schema_version"`
	SourcePath      string        `json:"source_path"`
	Kind            string        `json:"kind"`
	SourceSHA       string        `json:"source_sha"`
	Chunks          []IngestChunk `json:"chunks"`
	EstimatedTokens int           `json:"estimated_tokens"`
}
type IngestApplyPayload struct {
	SchemaVersion int                 `json:"schema_version,omitempty"`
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
	sources, err := newEvidenceReader(projectRoot)
	if err != nil {
		return nil, err
	}
	defer sources.Close()
	for i, f := range in.Findings {
		if err := sanitizeFields(&f.Rule, &f.Severity, &f.Key, &f.Scope, &f.Message, &f.EvidenceA.Path, &f.EvidenceA.Value, &f.EvidenceB.Path, &f.EvidenceB.Value); err != nil {
			return nil, fmt.Errorf("finding[%d]: %w", i, err)
		}
		if strings.TrimSpace(f.Rule) == "" || strings.TrimSpace(f.Message) == "" {
			return nil, fmt.Errorf("finding[%d]: rule and message required", i)
		}
		if err := errors.Join(
			sources.check(f.EvidenceA.Path, f.EvidenceA.LineStart, f.EvidenceA.LineEnd, 0, "", f.EvidenceA.Value),
			sources.check(f.EvidenceB.Path, f.EvidenceB.LineStart, f.EvidenceB.LineEnd, 0, "", f.EvidenceB.Value),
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
		if toks := prettySerializedTokens(try); toks <= maxTokens {
			pkg.Chunks, pkg.EstimatedTokens = try.Chunks, toks
			continue
		} else {
			pkg.Truncated = true
			try.Truncated = true
			for limit := len(txt); limit > 32; {
				if limit = min(limit-max(int(float64(toks-maxTokens)*3.5), 16), limit*3/4); limit <= 32 {
					break
				}
				ch.Text = trimExcerpt(txt, limit)
				try.Chunks[len(try.Chunks)-1] = ch
				if toks = prettySerializedTokens(try); toks <= maxTokens {
					pkg.Chunks, pkg.EstimatedTokens = try.Chunks, toks
					break
				}
			}
			break
		}
	}
	if pkg.Truncated && len(pkg.Chunks) == 0 {
		return IngestPackage{}, errors.New("max-tokens too small for source prefix")
	}
	if pkg.EstimatedTokens == 0 {
		pkg.EstimatedTokens = prettySerializedTokens(pkg)
	}
	return pkg, nil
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

// evidenceReader opens cited sources through the ignore and symlink guards. It
// keeps each parsed source, because one batch often cites the same PDF often.
type evidenceReader struct {
	canonRoot string
	root      *os.Root
	matcher   *workspace.IgnoreMatcher
	sources   map[string]*evidenceSource
}

type evidenceSource struct {
	rel              string
	raw              []byte
	canonSHA, rawSHA string
	pages            []extract.PageText
	pagesErr         error
	lines            []string
}

func newEvidenceReader(projectRoot string) (*evidenceReader, error) {
	canonRoot, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		return nil, err
	}
	rh, err := os.OpenRoot(canonRoot)
	if err != nil {
		return nil, err
	}
	matcher, err := workspace.NewIgnoreMatcherForRoot(rh, canonRoot, nil)
	if err != nil {
		_ = rh.Close()
		return nil, fmt.Errorf("load ignore rules for evidence: %w", err)
	}
	return &evidenceReader{canonRoot, rh, matcher, map[string]*evidenceSource{}}, nil
}

func (r *evidenceReader) Close() { _ = r.root.Close() }

func (r *evidenceReader) open(rel string) (*evidenceSource, error) {
	norm := cleanSlash(rel)
	if s := r.sources[norm]; s != nil {
		return s, nil
	}
	exactRel, raw, err := workspace.ReadNonIgnoredRegularFile(r.root, r.canonRoot, norm, extract.MaxDecompressedBytes, r.matcher)
	if err != nil {
		return nil, fmt.Errorf("evidence target %q rejected: %w", rel, err)
	}
	s := &evidenceSource{rel: exactRel, raw: raw}
	if s.canonSHA, s.rawSHA, _, err = workspace.HashEvidenceReader(exactRel, bytes.NewReader(raw), extract.MaxDecompressedBytes); err != nil {
		return nil, fmt.Errorf("hash %q: %w", rel, err)
	}
	switch {
	case isPDFPath(exactRel):
		fe, err := extract.ExtractBytes(exactRel, raw)
		s.pages, s.pagesErr = fe.Pages, err
	case !isDOCXPath(exactRel):
		s.lines = splitRawLines(raw)
		if isMarkdownRelPath(norm) {
			s.lines = extract.SanitizeMarkdownTableLines(s.lines)
		}
		s.lines = extract.SanitizeLinesForPath(norm, s.lines)
	}
	r.sources[norm] = s
	return s, nil
}

// span returns the cited part of the source.
func (s *evidenceSource) span(ls, le, page int) (string, error) {
	switch {
	case page > 0:
		if !isPDFPath(s.rel) {
			return "", fmt.Errorf("page range is only valid for PDF targets, got %q", s.rel)
		}
		if ls > 0 || le > 0 {
			return "", errors.New("cannot combine line range with PDF page range")
		}
		if s.pagesErr != nil || len(s.pages) == 0 {
			return "", fmt.Errorf("page %d out of bounds (pages=%d, err=%v)", page, len(s.pages), s.pagesErr)
		}
		for _, p := range s.pages {
			if p.Page == page {
				if p.Text == "" {
					return "", fmt.Errorf("page %d of %q has no readable text", page, s.rel)
				}
				return p.Text, nil
			}
		}
		return "", fmt.Errorf("page %d not found in %q (pages=%d)", page, s.rel, len(s.pages))
	case isDOCXPath(s.rel):
		if ls < 1 || le < ls {
			return "", errors.New("DOCX evidence requires valid 1-based paragraph range (line_start..line_end)")
		}
		text, err := extract.ExtractDOCXParagraphRange(s.raw, ls, le)
		if err != nil {
			return "", fmt.Errorf("DOCX paragraph range L%d-L%d in %q: %w", ls, le, s.rel, err)
		}
		return text, nil
	case isPDFPath(s.rel):
		return "", errors.New("PDF evidence requires page > 0")
	case ls <= 0 && le <= 0:
		return "", errors.New("valid line range or page is required")
	case ls < 1 || le < ls || le > len(s.lines):
		return "", fmt.Errorf("line range L%d-L%d out of bounds (1..%d)", ls, le, len(s.lines))
	}
	return strings.Join(s.lines[ls-1:le], "\n"), nil
}

// context returns the cited part with the text above it, to find its section.
func (s *evidenceSource) context(e schema.EvidenceV2) (string, bool) {
	ls := e.LineStart
	if ls > 0 {
		ls = max(1, ls-linesAbove)
	}
	text, err := s.span(ls, e.LineEnd, e.Page)
	return text, err == nil
}

// fullSHA completes a shortened source hash from an ingest package. A prefix
// that does not match is returned unchanged and fails the normal check.
func (r *evidenceReader) fullSHA(rel, sha string) string {
	sha = strings.ToLower(strings.TrimSpace(sha))
	if len(sha) < shortSHA || len(sha) >= 64 {
		return sha
	}
	if s, err := r.open(rel); err == nil && strings.HasPrefix(s.canonSHA, sha) {
		return s.canonSHA
	}
	return sha
}

func (r *evidenceReader) check(rel string, ls, le, page int, expectedSHA, expectedText string) error {
	if strings.TrimSpace(rel) == "" {
		return errors.New("path is required")
	}
	if ls < 0 || le < 0 || page < 0 {
		return errors.New("line and page numbers must be non-negative")
	}
	s, err := r.open(rel)
	if err != nil {
		return err
	}
	if want := strings.TrimSpace(expectedSHA); want != "" && !strings.EqualFold(s.rawSHA, want) && !strings.EqualFold(s.canonSHA, want) {
		return fmt.Errorf("sha256 mismatch for %q (got %s, want %s)", rel, s.rawSHA, want)
	}
	text, err := s.span(ls, le, page)
	if err != nil {
		return err
	}
	if err := matchExcerpt(text, expectedText); err != nil {
		return fmt.Errorf("evidence text %q not confirmed in %q: %w", trimExcerpt(strings.TrimSpace(expectedText), 80), rel, err)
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
