package consistency

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
	"github.com/ilkerkarakaya/keepneuro/internal/lazy"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"gopkg.in/yaml.v3"
)

var (
	errExcerptMissing = errors.New("not found")
	errExcerptLossy   = errors.New("the source has an unreadable character there, so the exact text is unknown")
	errExcerptCut     = errors.New("the excerpt cuts a number or drops its sign")
)

// matchExcerpt reports whether source contains excerpt. Case and white space
// do not matter. A place where the PDF text lost a character never matches,
// because "1?2" is not evidence for "12" and "?40" is not evidence for "40".
func matchExcerpt(source, excerpt string) error {
	fold := func(s string) string {
		s = strings.NewReplacer("\u00b5", "\u03bc", "\u2212", "-").Replace(strings.ToLower(s))
		return strings.Join(strings.Fields(squeeze(s)), " ") // packages squeeze drawn lines
	}
	src, want := fold(source), fold(excerpt)
	if want == "" {
		return nil
	}
	if extract.HasLostGlyph(want) {
		return errExcerptLossy
	}
	result := errExcerptMissing
	for from := 0; ; {
		i := strings.Index(src[from:], want)
		if i < 0 {
			break
		}
		start := from + i
		before, after := src[:start], src[start+len(want):]
		err := excerptEdges(before, want, after)
		if err == nil {
			return nil
		}
		result = err
		_, n := utf8.DecodeRuneInString(src[start:])
		from = start + n
	}
	if result == errExcerptMissing && lostInside(src, want) {
		return errExcerptLossy
	}
	return result
}

func excerptEdges(before, want, after string) error {
	first, _ := utf8.DecodeRuneInString(want)
	last, _ := utf8.DecodeLastRuneInString(want)
	leftWord := before[strings.LastIndexByte(before, ' ')+1:]
	rightWord, _, _ := strings.Cut(after, " ")
	if extract.HasLostGlyph(leftWord) || extract.HasLostGlyph(rightWord) {
		return errExcerptLossy
	}
	numberStart := unicode.IsDigit(first) || strings.ContainsRune("+-.,±", first)
	mark := string(extract.LostGlyph)
	if numberStart && strings.HasSuffix(strings.TrimSpace(before), mark) || unicode.IsDigit(last) && strings.HasPrefix(strings.TrimSpace(after), mark) {
		return errExcerptLossy
	}
	digitEnd := func(s string) bool {
		r, n := utf8.DecodeLastRuneInString(s)
		if r == '.' || r == ',' {
			r, _ = utf8.DecodeLastRuneInString(s[:len(s)-n])
		}
		return unicode.IsDigit(r)
	}
	digitStart := func(s string) bool {
		r, n := utf8.DecodeRuneInString(s)
		if r == '.' || r == ',' {
			r, _ = utf8.DecodeRuneInString(s[n:])
		}
		return unicode.IsDigit(r)
	}
	if unicode.IsDigit(first) && digitEnd(before) || unicode.IsDigit(last) && digitStart(after) {
		return errExcerptCut
	}
	if unicode.IsDigit(first) && (leftWord == "-" || leftWord == "–" || leftWord == "±") {
		return errExcerptCut
	}
	return nil
}

// lostInside reports whether the excerpt would match if unreadable characters
// were skipped. It only improves the error message.
func lostInside(src, want string) bool {
	return extract.HasLostGlyph(src) && strings.Contains(strings.ReplaceAll(src, string(extract.LostGlyph), ""), want)
}

var (
	absoluteMaxRe = lazy.Regexp(`absolutemax|maximumratings|limitingvalues|mutlak(?:maksimum|azami)`)
	operatingRe   = lazy.Regexp(`recommendedoperating|electricalcharacteristics|operatingconditions|çalışmakoşul|elektrikselözellik`)
)

// absoluteMaximumOnly reports whether the excerpt stands below an "Absolute
// Maximum Ratings" title with no operating table in between. Those values are
// damage limits and not operating values.
func absoluteMaximumOnly(source, excerpt string) bool {
	src := lettersOf(source)
	i := strings.LastIndex(src, lettersOf(excerpt)) // the cited lines end the text
	if i < 0 {
		return false
	}
	last := func(re *regexp.Regexp) int {
		if m := re.FindAllStringIndex(src[:i], -1); m != nil {
			return m[len(m)-1][0]
		}
		return -1
	}
	return last(absoluteMaxRe()) > last(operatingRe())
}

// citedEvidence accepts the full form and the short form, which is only a path.
type citedEvidence schema.EvidenceV2

func (e *citedEvidence) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		e.Path = n.Value
		return nil
	}
	return n.Decode((*schema.EvidenceV2)(e))
}

type citedNote struct {
	Title    string          `yaml:"title"`
	Kind     string          `yaml:"kind"`
	Status   string          `yaml:"status"`
	Evidence []citedEvidence `yaml:"evidence"`
	Hashes   yaml.Node       `yaml:"evidence_hashes"` // of memory records: path to hash
}

func (n *citedNote) hash(rel string) string {
	hashes := map[string]string{}
	if n.Hashes.Kind != yaml.MappingNode || n.Hashes.Decode(&hashes) != nil {
		return ""
	}
	for p, h := range hashes {
		if cleanSlash(p) == rel {
			return h
		}
	}
	return ""
}

// readCitedNote splits a note into its evidence and its body.
func readCitedNote(raw []byte) (ev []schema.EvidenceV2, body string, bodyLine int) {
	n, body, bodyLine := splitNote(raw)
	for _, e := range n.Evidence {
		ev = append(ev, schema.EvidenceV2(e))
	}
	return ev, body, bodyLine
}

func splitNote(raw []byte) (n citedNote, body string, bodyLine int) {
	text := strings.ReplaceAll(strings.TrimPrefix(string(raw), "\uFEFF"), "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return n, text, 1
	}
	head, body, ok := strings.Cut(text[4:], "\n---\n")
	if !ok || yaml.Unmarshal([]byte(head), &n) != nil {
		return citedNote{}, text, 1
	}
	return n, body, strings.Count(head, "\n") + 4
}

// NoteCitations reads the evidence of a wiki note, to check the quantities in
// its parts against it. Notes without quoted or located evidence return
// nothing, because there is nothing to compare with. lines reads the lines
// from..to of a source as it is now, db holds the text of PDF and DOCX files.
func NoteCitations(ctx context.Context, db *sql.DB, lines func(rel string, from, to int) []string, raw []byte) *extract.Citations {
	ev, _, _ := readCitedNote(raw)
	// known is false when the text should be there but cannot be read.
	span := func(e schema.EvidenceV2, above int) (text string, known bool) {
		rel := cleanSlash(e.Path)
		switch {
		case isPDFPath(rel):
			err := db.QueryRowContext(ctx, `SELECT body FROM extract_pages WHERE file_path = ? AND page_num = ?`, rel, e.Page).Scan(&text)
			return text, err == nil
		case e.LineStart < 1 || e.LineEnd < e.LineStart: // a note can name only the file
			return "", true
		case isDOCXPath(rel):
			text, err := storedParagraphs(ctx, db, rel, max(1, e.LineStart-above), e.LineEnd)
			return text, err == nil && text != ""
		}
		found := lines(rel, max(1, e.LineStart-above), e.LineEnd)
		return strings.Join(found, "\n"), found != nil
	}
	for i := range ev {
		if strings.TrimSpace(ev[i].Excerpt) == "" {
			if text, _ := span(ev[i], 0); len(text) <= maxSpanAsExcerpt {
				ev[i].Excerpt = text
			}
		}
	}
	return &extract.Citations{Cited: citedSources(ev, func(e schema.EvidenceV2) (string, bool) { return span(e, linesAbove) })}
}

// linesAbove is how far above a quote the title of its section is looked for.
const linesAbove = 80

// storedParagraphs returns paragraphs of a DOCX file with their titles.
func storedParagraphs(ctx context.Context, db *sql.DB, rel string, from, to int) (string, error) {
	var out []string
	err := queryEach(ctx, db, `SELECT heading, body FROM passages WHERE file_path = ? AND line_start <= ? AND line_end >= ? ORDER BY line_start, id`, func(r *sql.Rows) error {
		var heading, body string
		if err := r.Scan(&heading, &body); err != nil {
			return err
		}
		out = append(out, heading, body)
		return nil
	}, rel, to, from)
	return strings.Join(out, "\n"), err
}

// maxSpanAsExcerpt is the size up to which the cited lines stand in for a
// missing quote. A whole document states nearly every number somewhere.
const maxSpanAsExcerpt = 4000

// citedSources pairs each quote with a check of the title above it in the
// source. sourceText can be nil. When it cannot tell, the quote counts as a
// limit: a value must not look confirmed because its source is large or gone.
func citedSources(ev []schema.EvidenceV2, sourceText func(schema.EvidenceV2) (string, bool)) []extract.CitedSource {
	var out []extract.CitedSource
	for _, e := range ev {
		if strings.TrimSpace(e.Excerpt) == "" {
			continue
		}
		c := extract.CitedSource{Path: e.Path, Excerpt: e.Excerpt}
		if sourceText != nil {
			c.BelowLimits = sync.OnceValue(func() bool {
				text, known := sourceText(e)
				return !known || absoluteMaximumOnly(text, e.Excerpt)
			})
		}
		out = append(out, c)
	}
	return out
}

// noteWarnings checks what a note claims against its evidence. It does not
// judge the wording, and it never blocks a write.
func noteWarnings(title, body string, ev []schema.EvidenceV2, sourceText func(schema.EvidenceV2) (string, bool)) []string {
	if len(citedSources(ev, nil)) == 0 {
		return nil
	}
	text := "# " + title + "\n" + body
	missing := extract.UnsupportedValues(text, citedSources(ev, nil))
	limits := slices.DeleteFunc(extract.UnsupportedValues(text, citedSources(ev, sourceText)), func(v string) bool { return slices.Contains(missing, v) })
	var out []string
	if len(missing) > 0 {
		out = append(out, "the cited excerpts do not state this for the same thing, unit, sign and limit: "+strings.Join(missing, ", "))
	}
	if len(limits) > 0 {
		out = append(out, "these stand under Absolute Maximum Ratings in the source, but the line does not say so: "+strings.Join(limits, ", "))
	}
	return out
}

func evidenceLocation(e schema.EvidenceV2) string {
	switch {
	case e.Page > 0:
		return fmt.Sprintf("%s#p%d", e.Path, e.Page)
	case e.LineStart > 0:
		return fmt.Sprintf("%s:L%d-L%d", e.Path, e.LineStart, max(e.LineStart, e.LineEnd))
	}
	return e.Path
}

// checkNoteEvidence compares excerpts of stored wiki notes with their
// sources again. An older kn accepted text around unreadable PDF characters.
// Notes are never changed here.
func checkNoteEvidence(ctx context.Context, db *sql.DB, pol *checkPolicy) ([]Finding, error) {
	var notes []string
	if err := queryEach(ctx, db, `SELECT path FROM files WHERE derived = 1 AND evidence_hashes != '' ORDER BY path`, func(r *sql.Rows) error {
		var p string
		if err := r.Scan(&p); err != nil {
			return err
		}
		if schema.IsAnyBrainWikiPath(p) {
			notes = append(notes, p)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	var out []Finding
	docs := map[string][]string{}
	for _, note := range notes {
		if pol.isExcludedInput(note) {
			continue
		}
		lines, err := readOverlayLinesPol(pol, note)
		if err != nil {
			continue
		}
		raw := []byte(strings.Join(lines, "\n") + "\n")
		ev, body, bodyLine := readCitedNote(raw)
		meta, _, _ := splitNote(raw)
		var current []schema.EvidenceV2
		spans := map[schema.EvidenceV2]string{}
		var older []string // sources that changed after they were cited
		for _, e := range ev {
			if pol.isExcludedEvidence(e.Path) || !pol.affectsChanged(note, e.Path) {
				continue
			}
			span, above, ok := storedSpan(ctx, db, pol, docs, e)
			if !ok {
				if rel := cleanSlash(e.Path); strings.TrimSpace(e.SHA256) != "" && !slices.Contains(older, rel) && !pol.isFileSHAValid(rel, e.SHA256) {
					older = append(older, rel)
				}
				continue
			}
			if strings.TrimSpace(e.Excerpt) == "" {
				if len(span) > maxSpanAsExcerpt {
					continue
				}
				e.Excerpt = span
			}
			merr := matchExcerpt(span, e.Excerpt)
			if errors.Is(merr, errExcerptMissing) && sameLetters(span, e.Excerpt) {
				merr = nil // only the spacing of the extracted text changed
			}
			if merr != nil && !errors.Is(merr, errExcerptCut) {
				ln := 1
				for i, l := range lines[:min(len(lines), bodyLine)] {
					if strings.Contains(l, e.Path) {
						ln = i + 1
						break
					}
				}
				at := max(e.LineStart, 1)
				out = append(out, Finding{"evidence", "warning", note, "", fmt.Sprintf("excerpt is not confirmed by %s: %v", evidenceLocation(e), merr),
					EvidenceRef{note, ln, ln, trimExcerpt(e.Excerpt, 160)}, EvidenceRef{e.Path, at, max(e.LineEnd, at), evidenceLocation(e)}})
				continue
			}
			spans[e] = above
			current = append(current, e)
		}
		if len(older) > 0 {
			out = append(out, Finding{"evidence", "warning", note, "", "written from an older version of: " + strings.Join(older, ", ") + ". Compare the page with the source and update it",
				EvidenceRef{note, bodyLine, bodyLine, ""}, EvidenceRef{older[0], 1, 1, ""}})
		}
		for _, w := range noteWarnings(meta.Title, body, current, func(e schema.EvidenceV2) (string, bool) { return spans[e], true }) {
			out = append(out, Finding{"evidence", "warning", note, "", w, EvidenceRef{note, bodyLine, bodyLine, ""}, EvidenceRef{note, 1, 1, ""}})
		}
	}
	return out, nil
}

// storedSpan returns the cited text and the same text with the lines above it.
// It answers only while the source still has the cited hash. PDF pages come
// from the index, because reading every PDF again would make check slow.
func storedSpan(ctx context.Context, db *sql.DB, pol *checkPolicy, docs map[string][]string, e schema.EvidenceV2) (span, above string, ok bool) {
	rel := cleanSlash(e.Path)
	if isPDFPath(rel) {
		err := db.QueryRowContext(ctx, `SELECT p.body FROM extract_pages p JOIN files f ON f.path = p.file_path
			WHERE f.path = ? AND f.sha256 = ? AND p.page_num = ?`, rel, strings.ToLower(strings.TrimSpace(e.SHA256)), e.Page).Scan(&span)
		return span, span, err == nil
	}
	if isDOCXPath(rel) || !pol.isFileSHAValid(rel, e.SHA256) {
		return "", "", false
	}
	lines, seen := docs[rel]
	if !seen {
		if raw, err := readOverlayLinesPol(pol, rel); err == nil {
			if isMarkdownRelPath(rel) {
				raw = extract.SanitizeMarkdownTableLines(raw)
			}
			lines = extract.SanitizeLinesForPath(rel, raw)
		}
		docs[rel] = lines
	}
	if e.LineStart < 1 || e.LineEnd < e.LineStart || e.LineEnd > len(lines) {
		return "", "", false
	}
	return strings.Join(lines[e.LineStart-1:e.LineEnd], "\n"), strings.Join(lines[max(0, e.LineStart-1-linesAbove):e.LineEnd], "\n"), true
}

// sameLetters compares text without any white space.
func sameLetters(source, excerpt string) bool {
	return strings.Contains(lettersOf(source), lettersOf(excerpt))
}

func lettersOf(s string) string {
	return strings.Join(strings.Fields(strings.NewReplacer("\u00b5", "\u03bc", "\u2212", "-").Replace(strings.ToLower(squeeze(s)))), "")
}

func isPDFPath(rel string) bool  { return strings.EqualFold(filepath.Ext(rel), ".pdf") }
func isDOCXPath(rel string) bool { return strings.EqualFold(filepath.Ext(rel), ".docx") }
