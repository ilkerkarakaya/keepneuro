package consistency

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
)

// The text of an ingest package is plain, because JSON around every passage
// costs about 40% more tokens. Nothing is summarized. Three things are written
// shorter, and a reader can restore each of them:
//   - a run of lines that was handed out before points to that place
//   - a line that repeats in one document, such as a page header, gets a mark
//   - long rows of the same drawing character are cut to three

const (
	sharedWindow   = 3 // lines that must agree before text counts as shared
	minWindowBytes = 60
	maxLineGap     = 3
	maxSameTitle   = 3
	runningLines   = 4    // at the top and the bottom of a page
	shortSHA       = 16   // hash digits in a package, enough to detect a change
	maxPiece       = 1000 // bytes of one line. Minified data can have megabytes in a line.
	maxTitle       = 160
)

// streamLine is one line of a source with its place in the original.
type streamLine struct {
	text    string
	no      int // line number, or the line within a page
	part    int // of a line that is cut into parts, from 1
	parts   int
	page    string // "p4", or "" for numbered lines
	in      string // heading path, or a line range for text without line numbers
	low     string // text in lower case, to find names in it
	key     bool   // below a title such as "Absolute Maximum Ratings"
	title   bool   // is such a title
	top     bool   // below a title of absolute limits or operating conditions
	running bool   // a page header or footer
}

// stream turns the passages of a source into one sequence of lines.
func (s IngestSource) stream() []streamLine {
	out := cutLongLines(s.streamText())
	markRunning(out)
	// A title at the top of every page names a chapter, not one table.
	titles := map[string]int{}
	for i := range out {
		l := &out[i]
		if l.low = foldLine(l.text); len(l.text) < 90 && keySectionRe().MatchString(l.low) && !contentsRe().MatchString(l.text) {
			titles[l.low]++
		}
	}
	key, top := false, false
	for i := range out {
		l := &out[i]
		if n := titles[l.low]; n > 0 && n <= maxSameTitle {
			key, l.title = true, true
			top = topSectionRe().MatchString(l.low)
		} else if key && (strings.HasPrefix(l.text, "#") || l.page != "" && pdfTitleRe().MatchString(l.text)) {
			key, top = false, false
		}
		l.key, l.top = key, top
	}
	return out
}

// cutLongLines splits lines that are longer than a package should be, so that
// every byte of them is handed out and counted. It cuts at a space or a
// separator if there is one, and never inside a character.
func cutLongLines(lines []streamLine) []streamLine {
	if !slices.ContainsFunc(lines, func(l streamLine) bool { return len(l.text) > maxPiece }) {
		return lines
	}
	var out []streamLine
	for _, l := range lines {
		first := len(out)
		for text := l.text; text != ""; {
			n := len(text)
			if n > maxPiece {
				n = maxPiece
				if i := strings.LastIndexAny(text[:n], " \t;|{}"); i > maxPiece/2 {
					n = i + 1
				} else if i := strings.LastIndexByte(text[:n], ','); i > maxPiece/2 {
					n = i + 1
				}
				for n > maxPiece-utf8.UTFMax && !utf8.RuneStart(text[n]) {
					n--
				}
			}
			p := l
			p.text, text = text[:n], text[n:]
			out = append(out, p)
		}
		if n := len(out) - first; n == 0 {
			out = append(out, l)
		} else if n > 1 {
			for i := range n {
				out[first+i].part, out[first+i].parts = i+1, n
			}
		}
	}
	return out
}

// markRunning finds page headers and footers. They repeat on many pages, often
// with another page number. A line with a unit is a value and no header.
func markRunning(lines []streamLine) {
	seen := map[string][]int{}
	for i, l := range lines {
		first := i < runningLines || lines[i-runningLines].page != l.page
		last := i+runningLines >= len(lines) || lines[i+runningLines].page != l.page
		if strings.HasPrefix(l.page, "p") && (first || last) && len(l.text) < 120 && len(extract.Quantities(l.text)) == 0 {
			k := strings.Map(func(r rune) rune {
				if unicode.IsDigit(r) {
					return '0'
				}
				return r
			}, l.text)
			k = strings.ReplaceAll(strings.ReplaceAll(k, "00", "0"), "00", "0")
			seen[k] = append(seen[k], i)
		}
	}
	for _, at := range seen {
		if len(at) > maxSameTitle {
			for _, i := range at {
				lines[i].running = true
			}
		}
	}
}

func (s IngestSource) streamText() []streamLine {
	var out []streamLine
	for _, c := range s.Chunks {
		lines := strings.Split(strings.TrimRight(c.Text, "\n"), "\n")
		heading := c.Heading
		if heading == s.SourcePath {
			heading = ""
		}
		switch {
		case c.Page > 0:
			for i, l := range lines {
				out = append(out, streamLine{text: squeeze(l), no: i + 1, page: "p" + strconv.Itoa(c.Page)})
			}
		case c.LineEnd-c.LineStart+1 == len(lines):
			// Blank lines between passages keep the line numbers in step.
			if n := len(out); n > 0 && out[n-1].page == "" && c.LineStart > out[n-1].no+1 && c.LineStart <= out[n-1].no+1+maxLineGap {
				for no := out[n-1].no + 1; no < c.LineStart; no++ {
					out = append(out, streamLine{no: no, in: heading})
				}
			}
			for i, l := range lines {
				out = append(out, streamLine{text: squeeze(l), no: c.LineStart + i, in: heading})
			}
		default:
			for i, l := range lines {
				out = append(out, streamLine{text: squeeze(l), no: i + 1, page: fmt.Sprintf("L%d-L%d", c.LineStart, c.LineEnd)})
			}
		}
	}
	return out
}

// squeeze shortens rows of one drawing character and drops trailing space.
// Letters and digits are never touched.
func squeeze(s string) string {
	s = strings.TrimRight(s, " \t")
	var b strings.Builder
	var last rune
	run := 0
	for _, r := range s {
		if r == last {
			run++
		} else {
			last, run = r, 1
		}
		if run > 3 && strings.ContainsRune("-=_*~.·•─━═│┃┄┈╌▬█░▓▒ ", r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (l streamLine) follows(p streamLine) bool {
	return l.page == p.page && l.no == p.no+1 && l.parts == 0 && p.parts == 0
}

// place names lines from..to-1 of the stream.
func place(lines []streamLine, from, to int) string {
	a, b := lines[from], lines[to-1]
	switch {
	case a.parts > 0 && a.page == "":
		return fmt.Sprintf("L%d part %d of %d", a.no, a.part, a.parts)
	case a.parts > 0:
		return fmt.Sprintf("%s line %d part %d of %d", a.page, a.no, a.part, a.parts)
	case a.page == "" && a.no == b.no:
		return fmt.Sprintf("L%d", a.no)
	case a.page == "":
		return fmt.Sprintf("L%d-L%d", a.no, b.no)
	case from == 0 || lines[from-1].page != a.page:
		return a.page
	case a.no == b.no:
		return fmt.Sprintf("%s line %d", a.page, a.no)
	}
	return fmt.Sprintf("%s lines %d-%d", a.page, a.no, b.no)
}

// repeatedLines gives a mark to each line that occurs at least three times.
func repeatedLines(lines []streamLine) map[string]string {
	count, marks := map[string]int{}, map[string]string{}
	for _, l := range lines {
		if len(l.text) < 12 {
			continue
		}
		if count[l.text]++; count[l.text] == 3 {
			marks[l.text] = fmt.Sprintf("~%d", len(marks)+1)
		}
	}
	return marks
}

// sharedText remembers where windows of lines were handed out first. Keys are
// short hashes and values are "source:page:line".
type sharedText struct {
	known, added map[string]string
	sources      []runSource
}

func windowKey(lines []streamLine, i int) string {
	if i+sharedWindow > len(lines) {
		return ""
	}
	n := 0
	var b strings.Builder
	for j := i; j < i+sharedWindow; j++ {
		if j > i && !lines[j].follows(lines[j-1]) {
			return ""
		}
		n += len(lines[j].text)
		b.WriteString(lines[j].text + "\n")
	}
	if n < minWindowBytes {
		return ""
	}
	return textHash(b.String())
}

type sharedAt struct {
	source, line int
	page         string
}

func (s *sharedText) find(key string) (sharedAt, bool) {
	if key == "" {
		return sharedAt{}, false
	}
	v, ok := s.known[key]
	if !ok {
		if v, ok = s.added[key]; !ok {
			return sharedAt{}, false
		}
	}
	src, rest, _ := strings.Cut(v, ":")
	page, line, _ := strings.Cut(rest, ":")
	at := sharedAt{page: page}
	at.source, _ = strconv.Atoi(src)
	at.line, _ = strconv.Atoi(line)
	return at, at.source < len(s.sources)
}

func (s *sharedText) add(source int, lines []streamLine, from, to int) {
	for i := from; i+sharedWindow <= to; i++ {
		key := windowKey(lines, i)
		if _, seen := s.find(key); key != "" && !seen {
			s.added[key] = fmt.Sprintf("%d:%s:%d", source, lines[i].page, lines[i].no)
		}
	}
}

// run returns how many lines from i on were handed out before in one piece,
// and a reference to them. It returns 0 when a reference would not be shorter.
func (s *sharedText) run(lines []streamLine, i int) (int, string) {
	at, ok := s.find(windowKey(lines, i))
	if !ok {
		return 0, ""
	}
	n := sharedWindow
	for {
		next, ok := s.find(windowKey(lines, i+n-sharedWindow+1))
		if !ok || next.source != at.source || next.page != at.page || next.line != at.line+n-sharedWindow+1 {
			break
		}
		n++
	}
	where := fmt.Sprintf("L%d-L%d", at.line, at.line+n-1)
	if at.page != "" {
		where = fmt.Sprintf("%s lines %d-%d", at.page, at.line, at.line+n-1)
	}
	a, b := lines[i], lines[i+n-1]
	here := fmt.Sprintf("L%d-L%d", a.no, b.no)
	if a.page != "" {
		here = fmt.Sprintf("%s lines %d-%d", a.page, a.no, b.no)
	}
	ref := fmt.Sprintf("[%s same text as %s %s]\n", here, s.sources[at.source].Path, where)
	size := 0
	for _, l := range lines[i : i+n] {
		size += len(l.text) + 1
	}
	if size < len(ref)+30 {
		return 0, ""
	}
	return n, ref
}

// buildPackage renders the text from pos up to size tokens. It returns the
// position after the package and the shared text that it introduces.
func buildPackage(sources []runSource, known map[string]string, pos ingestPosition, size int, load sourceLoader) (string, ingestPosition, map[string]string, error) {
	var out strings.Builder
	shared := &sharedText{known: known, added: map[string]string{}, sources: sources}
	fits := func(extra int) bool { return textTokens(out.Len()+extra) <= size }
	for ; pos.Source < len(sources); pos = (ingestPosition{Source: pos.Source + 1}) {
		rs := sources[pos.Source]
		if pos.Line = max(pos.Line, rs.Start); pos.Line >= rs.Lines {
			continue
		}
		head := fmt.Sprintf("== %s sha256:%s\n", rs.Path, rs.SHA[:min(len(rs.SHA), shortSHA)])
		if rs.SameAs != "" {
			line := head + "[identical copy of " + rs.SameAs + "]\n"
			if !fits(len(line)) {
				return out.String(), pos, shared.added, nil
			}
			out.WriteString(line)
			continue
		}
		lines, err := load(rs)
		if err != nil {
			return "", pos, nil, err
		}
		marks := repeatedLines(lines)
		defined := map[string]bool{}
		// The title is written together with the first text below it.
		write := func(s string) {
			out.WriteString(head + s)
			head = ""
		}
		for pos.Line < len(lines) {
			from := pos.Line
			if n, ref := shared.run(lines, from); n > 0 {
				if !fits(len(head) + len(ref)) {
					return out.String(), pos, shared.added, nil
				}
				write(ref)
				pos.Line += n
				continue
			}
			var body strings.Builder
			title := ""
			if from > 0 && head != "" {
				title = " " + trimExcerpt(lines[from].in, maxTitle) // where a continued document stands
			}
			fixed := len(head) + len(title) + 40
			full, to := false, from
			for ; to < len(lines); to++ {
				if to > from {
					if !lines[to].follows(lines[to-1]) {
						break
					}
					if n, _ := shared.run(lines, to); n > 0 {
						break
					}
				}
				line := lines[to].text
				text := line
				switch m := marks[line]; {
				case m != "" && defined[line]:
					text = m
				case m != "":
					text = m + "= " + line
				case strings.HasPrefix(line, "~") || strings.HasPrefix(line, "["):
					text = "~" + line // looks like a mark or a title of this format
				}
				if !fits(fixed + body.Len() + len(text) + 1) {
					full = true
					break
				}
				if marks[line] != "" {
					defined[line] = true
				}
				body.WriteString(text + "\n")
			}
			if to == from {
				if out.Len() > 0 {
					return out.String(), pos, shared.added, nil
				}
				// A very long path can leave no room. Nothing is ever left out.
				body.WriteString(lines[from].text + "\n")
				to++
			}
			write("[" + strings.TrimSpace(place(lines, from, to)+title) + "]\n" + body.String())
			shared.add(pos.Source, lines, from, to)
			if pos.Line = to; full {
				return out.String(), pos, shared.added, nil
			}
		}
	}
	return out.String(), pos, shared.added, nil
}
