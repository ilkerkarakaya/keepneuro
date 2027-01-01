package consistency

import (
	"cmp"
	"path"
	"slices"
	"strings"
)

// Digest works out the most useful lines about a subject without a model: its
// values and limits with their places, and labels for which documents give
// different values. Every line is a quote. Nothing is summarized.
type Digest struct {
	sources []runSource
	lines   [][]streamLine
	byPath  map[string]int
}

// DigestLine is one quoted line of a document.
type DigestLine struct {
	Path, Place, Text string
	Section           string // title above the line
	Limit             bool   // below a title such as "Absolute Maximum Ratings"
}

// NewDigest takes the extracted passages of each document.
func NewDigest(docs []IngestSource) *Digest {
	d := &Digest{byPath: map[string]int{}}
	first := map[string]string{}
	for _, s := range docs {
		lines := s.stream()
		rs := runSource{Path: s.SourcePath, SHA: s.SourceSHA, Lines: len(lines)}
		if s.SourceSHA != "" {
			if rs.SameAs = first[s.SourceSHA]; rs.SameAs == "" {
				first[s.SourceSHA] = s.SourcePath
			}
		}
		d.byPath[s.SourcePath] = len(d.sources)
		d.sources, d.lines = append(d.sources, rs), append(d.lines, lines)
	}
	return d
}

// Subject returns the chosen lines about a subject, up to limit tokens, and the
// places where documents disagree. The document that is named after the subject,
// usually its datasheet, comes first and gets most of the space.
func (d *Digest) Subject(s Subject, limit int) ([]DigestLine, []string) {
	terms := make([]string, len(s.Terms))
	for i, t := range s.Terms {
		terms[i] = foldLine(t)
	}
	main := -1
	for i, rs := range d.sources {
		base := path.Base(rs.Path)
		if rs.SameAs == "" && mentionsTerm(strings.ReplaceAll(foldLine(base), "_", " "), terms) && (main < 0 || len(base) < len(path.Base(d.sources[main].Path))) {
			main = i
		}
	}
	if main < 0 {
		return d.choose(s, d.sources, d.lines, limit), d.Differences(s)
	}
	out := d.document(main, s.Terms, limit*2/3)
	slices.SortStableFunc(out, func(a, b DigestLine) int { return cmp.Compare(rank(a), rank(b)) })
	others, lines := slices.Clone(d.sources), d.lines
	others[main].SameAs = others[main].Path // left out below
	return append(out, d.choose(s, others, lines, limit/3)...), d.Differences(s)
}

func rank(l DigestLine) int {
	if l.Limit {
		return 0
	}
	return 1
}

// Differences returns the places where documents disagree about a subject.
func (d *Digest) Differences(s Subject) []string {
	terms := make([]string, len(s.Terms))
	for i, t := range s.Terms {
		terms[i] = foldLine(t)
	}
	return disagreements(terms, d.sources, d.lines)
}

// Document returns the chosen lines of one document: about a quarter of it, up
// to limit tokens.
func (d *Digest) Document(rel string, limit int) []DigestLine {
	i, ok := d.byPath[rel]
	if !ok {
		return nil
	}
	size := 0
	for _, l := range d.lines[i] {
		size += len(l.text) + 1
	}
	return d.document(i, nil, min(limit, max(minDocumentDigest, textTokens(size)/4)))
}

const minDocumentDigest = 500

func (d *Digest) document(i int, terms []string, limit int) []DigestLine {
	rs := d.sources[i]
	rs.SameAs = ""
	return d.choose(Subject{Name: rs.Path, Terms: terms, Docs: []string{rs.Path}}, []runSource{rs}, d.lines[i:i+1], limit)
}

// sectionAbove finds the title that a line stands below.
func sectionAbove(lines []streamLine, n int) string {
	if in := lines[n].in; in != "" || lines[n].page == "" {
		parts := strings.Split(in, " > ")
		return trimExcerpt(strings.TrimSpace(parts[len(parts)-1]), 80)
	}
	for i := n; i >= 0 && n-i < 400; i-- {
		t := lines[i].text
		if len(t) < 90 && !strings.HasSuffix(t, ".") && (pdfTitleRe().MatchString(t) || tableTitleRe().MatchString(t) || lines[i].title) {
			return strings.TrimSpace(t)
		}
	}
	return ""
}

func (d *Digest) choose(s Subject, sources []runSource, lines [][]streamLine, limit int) []DigestLine {
	rs := focusSubject(s, sources, lines, limit, 4)
	var out []DigestLine
	for _, sp := range rs.Spans {
		for n := sp.From; n < sp.To; n++ {
			text := strings.TrimSpace(lines[sp.Source][n].text)
			if text == "" || strings.Trim(text, "|-: =═─") == "" {
				continue
			}
			out = append(out, DigestLine{sources[sp.Source].Path, place(lines[sp.Source], n, n+1), text, sectionAbove(lines[sp.Source], n), lines[sp.Source][n].key})
		}
	}
	return out
}
