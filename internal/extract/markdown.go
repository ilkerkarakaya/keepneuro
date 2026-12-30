package extract

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"gopkg.in/yaml.v3"
)

type headingEntry struct {
	level int
	title string
}

// Lazy, race-free regex accessors keep cold `kn hook` process startup free of regex
// compilation overhead while avoiding mutable package-level regex variables.
var (
	getMDHeadingRe = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`^(#{1,6})\s+(.+?)\s*#*\s*$`)
	})
	getMDFenceRe = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`^ {0,3}(` + "`" + `{3,}|~{3,})(.*)$`)
	})
	// Match all GFM / markdown-it pipe table separator rows:
	// `| --- |`, `| --- | --- |`, `--- | ---`, AND single-column `| ---` or `--- |`,
	// while strictly rejecting bare horizontal rules (`---`) that contain no `|`.
	getMDTableSepRe = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`^\s*(?:\|\s*:?-{1,}:?(?:\s*\|\s*:?-{1,}:?)*\s*\|?|:?-{1,}:?(?:\s*\|\s*:?-{1,}:?)+\s*\|?|:?-{1,}:?\s*\|)\s*$`)
	})
	getFoldedPipeRowRe = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`\|\s+\|`)
	})
)

func isFrontmatterOpen(line string) bool {
	return strings.TrimRight(line, " \t\r") == "---"
}

func isFrontmatterClose(line string) bool {
	t := strings.TrimRight(line, " \t\r")
	return t == "---" || t == "..."
}

func stripContainerPrefix(line string, allowListMarker bool) (prefix, rest string, quoteDepth int) {
	pos := 0
	for {
		p := pos
		for p < len(line) && (line[p] == ' ' || line[p] == '\t') {
			p++
		}
		if p < len(line) && line[p] == '>' {
			p++
			if p < len(line) && (line[p] == ' ' || line[p] == '\t') {
				p++
			}
			pos = p
			quoteDepth++
			continue
		}
		if allowListMarker && p < len(line) {
			// Unordered list marker: `- `, `* `, `+ `
			if (line[p] == '-' || line[p] == '*' || line[p] == '+') && p+1 < len(line) && (line[p+1] == ' ' || line[p+1] == '\t') {
				pos = p + 2
				continue
			}
			// Ordered list marker: `1. ` or `1) `
			d := p
			for d < len(line) && d-p < 9 && line[d] >= '0' && line[d] <= '9' {
				d++
			}
			if d > p && d+1 < len(line) && (line[d] == '.' || line[d] == ')') && (line[d+1] == ' ' || line[d+1] == '\t') {
				pos = d + 2
				continue
			}
		}
		break
	}
	if pos == 0 {
		return "", line, 0
	}
	return line[:pos], line[pos:], quoteDepth
}

func startsWithListMarker(line string) bool {
	p := 0
	for p < len(line) && (line[p] == ' ' || line[p] == '\t') {
		p++
	}
	if p >= len(line) {
		return false
	}
	if (line[p] == '-' || line[p] == '*' || line[p] == '+') && p+1 < len(line) && (line[p+1] == ' ' || line[p+1] == '\t') {
		return true
	}
	d := p
	for d < len(line) && d-p < 9 && line[d] >= '0' && line[d] <= '9' {
		d++
	}
	return d > p && d+1 < len(line) && (line[d] == '.' || line[d] == ')') && (line[d+1] == ' ' || line[d+1] == '\t')
}

// thematicBreakCheck checks whether c is a CommonMark 4.1 thematic break for its leading
// '-', '*', or '_' character. Scanning backward from rightEnd returns the rightmost byte
// offset within line[0:rightEnd] that disqualifies the thematic break (or -1 if <3 markers),
// guaranteeing O(1) memoization across outer containers while still recognizing inner breaks
// past the disqualifying byte (e.g. `- > - - -`).
func thematicBreakCheck(c mdLineCursor, lineLen, rightEnd int) (isBreak bool, badOff int) {
	trimmed, ok := c.stripUpTo3Indent()
	if !ok || trimmed == "" {
		return false, -1
	}
	ch := trimmed[0]
	if ch != '-' && ch != '_' && ch != '*' {
		return false, -1
	}
	startOff := lineLen - len(trimmed)
	end := rightEnd - startOff
	if end <= 0 {
		return false, -1
	}
	if end > len(trimmed) {
		end = len(trimmed)
	}
	count := 0
	for j := end - 1; j >= 0; j-- {
		switch trimmed[j] {
		case ch:
			count++
		case ' ', '\t', '\r':
		default:
			return false, startOff + j
		}
	}
	return count >= 3, -1
}

// isThematicBreakAt matches CommonMark 4.1 thematic breaks: 0-3 columns of leading indent,
// followed by 3 or more matching '-', '_', or '*' characters with optional spaces/tabs between them.
func isThematicBreakAt(c mdLineCursor) bool {
	ok, _ := thematicBreakCheck(c, len(c.s), len(c.s))
	return ok
}

func isTableRowTerminator(row string, _ int) bool {
	trimmed := strings.TrimSpace(row)
	if trimmed == "" || getMDHeadingRe().MatchString(row) || isOpeningFence(row) || startsWithListMarker(row) {
		return true
	}
	if trimmed == "<!-- kn-rule:end -->" || strings.HasPrefix(trimmed, "<!-- kn-rule:start ") {
		return true
	}
	if !strings.Contains(row, "|") {
		if detectHTMLBlockTypeAt(mdLineCursor{s: row}, false) != 0 {
			return true
		}
		if strings.HasPrefix(trimmed, ">") {
			return true
		}
		if isThematicBreakAt(mdLineCursor{s: row}) {
			return true
		}
	}
	return false
}

// mdLineCursor tracks a zero-copy slice into a Markdown line, its global CommonMark 2.2
// document column, and 0..3 virtual spaces remaining from a partially-consumed '\t' tab stop.
// Tracking virtSp eliminates repeated string allocations/copies on deeply nested `>\t` lines (O(n)).
type mdLineCursor struct {
	s      string
	col    int
	virtSp int
}

func (c mdLineCursor) isBlankAt(lineLen, rightEnd int) bool {
	return lineLen-len(c.s) >= rightEnd
}

func (c mdLineCursor) leadingIndentCapped(limit int) int {
	col := c.col + c.virtSp
	if col-c.col >= limit {
		return col - c.col
	}
	for i := 0; i < len(c.s); i++ {
		switch c.s[i] {
		case ' ':
			col++
		case '\t':
			col += 4 - (col % 4)
		default:
			return col - c.col
		}
		if col-c.col >= limit {
			return col - c.col
		}
	}
	return col - c.col
}

func (c mdLineCursor) hasIndentAtLeast(need int) bool {
	return need <= 0 || c.leadingIndentCapped(need) >= need
}

func (c mdLineCursor) stripLeadingCols(cols int) mdLineCursor {
	if cols <= 0 {
		return c
	}
	target := c.col + cols
	if c.virtSp > 0 {
		if c.virtSp >= cols {
			return mdLineCursor{s: c.s, col: target, virtSp: c.virtSp - cols}
		}
		c.col += c.virtSp
		c.virtSp = 0
	}
	col := c.col
	for i := 0; i < len(c.s); i++ {
		if col >= target {
			return mdLineCursor{s: c.s[i:], col: col}
		}
		switch c.s[i] {
		case ' ':
			col++
		case '\t':
			tabCols := 4 - (col % 4)
			nextCol := col + tabCols
			if nextCol > target {
				// CommonMark 2.2: partially-consumed tab leaves `nextCol-target` virtual spaces at `target`.
				return mdLineCursor{s: c.s[i+1:], col: target, virtSp: nextCol - target}
			}
			col = nextCol
		default:
			return mdLineCursor{s: c.s[i:], col: col}
		}
	}
	return mdLineCursor{s: "", col: col}
}

func (c mdLineCursor) stripUpTo3Indent() (string, bool) {
	if c.virtSp > 3 {
		return c.s, false
	}
	col := c.col + c.virtSp
	i := 0
	for i < len(c.s) && (c.s[i] == ' ' || c.s[i] == '\t') {
		step := 1
		if c.s[i] == '\t' {
			step = 4 - (col % 4)
		}
		if (col+step)-c.col > 3 {
			return c.s, false
		}
		col += step
		i++
	}
	return c.s[i:], true
}

func matchFenceAt(c mdLineCursor) (tok, rest string, ok bool) {
	trimmed, ok := c.stripUpTo3Indent()
	if !ok || len(trimmed) < 3 {
		return "", "", false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return "", "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return "", "", false
	}
	return trimmed[:n], trimmed[n:], true
}

// stripOneQuoteMarkerAt strips a single CommonMark blockquote marker (0-3 columns of leading
// spaces/tabs + `>` + optional 1 column of space or tab) in zero-copy O(1) time.
func stripOneQuoteMarkerAt(c mdLineCursor) (mdLineCursor, bool) {
	if c.virtSp > 3 {
		return c, false
	}
	col := c.col + c.virtSp
	i := 0
	for i < len(c.s) && (c.s[i] == ' ' || c.s[i] == '\t') {
		step := 1
		if c.s[i] == '\t' {
			step = 4 - (col % 4)
		}
		if (col+step)-c.col > 3 {
			return c, false
		}
		col += step
		i++
	}
	if i >= len(c.s) || c.s[i] != '>' {
		return c, false
	}
	i++
	col++ // consumed '>'
	if i < len(c.s) {
		if c.s[i] == ' ' {
			return mdLineCursor{s: c.s[i+1:], col: col + 1}, true
		}
		if c.s[i] == '\t' {
			// CommonMark 2.2 + 5.1: tab expands to `tabCols = 4 - (col % 4)` columns at global
			// column `col`; 1 column is consumed as the optional space after `>`, leaving
			// `tabCols - 1` virtual spaces starting at `col + 1` (zero string copies).
			tabCols := 4 - (col % 4)
			return mdLineCursor{s: c.s[i+1:], col: col + 1, virtSp: tabCols - 1}, true
		}
	}
	return mdLineCursor{s: c.s[i:], col: col}, true
}

// parseOneListMarkerAt strips a single CommonMark list marker (0-3 columns of leading
// spaces/tabs + `-`/`*`/`+` or `1.`/`1)` + space/tab) using global document column `c.col`
// and returns the remaining zero-copy cursor and relative list-item content indent.
func parseOneListMarkerAt(c mdLineCursor) (rest mdLineCursor, contentIndent int, ok bool) {
	if c.virtSp > 3 {
		return c, 0, false
	}
	col := c.col + c.virtSp
	i := 0
	for i < len(c.s) && (c.s[i] == ' ' || c.s[i] == '\t') {
		step := 1
		if c.s[i] == '\t' {
			step = 4 - (col % 4)
		}
		if (col+step)-c.col > 3 {
			return c, 0, false
		}
		col += step
		i++
	}
	if i >= len(c.s) {
		return c, 0, false
	}
	markerEnd := -1
	markerCols := 0
	if (c.s[i] == '-' || c.s[i] == '*' || c.s[i] == '+') && i+1 < len(c.s) && (c.s[i+1] == ' ' || c.s[i+1] == '\t') {
		markerEnd = i + 1
		markerCols = 1
	} else {
		d := i
		for d < len(c.s) && d-i < 9 && c.s[d] >= '0' && c.s[d] <= '9' {
			d++
		}
		if d > i && d+1 < len(c.s) && (c.s[d] == '.' || c.s[d] == ')') && (c.s[d+1] == ' ' || c.s[d+1] == '\t') {
			markerEnd = d + 1
			markerCols = markerEnd - i
		}
	}
	if markerEnd < 0 {
		return c, 0, false
	}
	afterMarkerCol := col + markerCols
	wsEnd, wsCol := markerEnd, afterMarkerCol
	for wsEnd < len(c.s) && (c.s[wsEnd] == ' ' || c.s[wsEnd] == '\t') {
		if c.s[wsEnd] == ' ' {
			wsCol++
		} else {
			wsCol += 4 - (wsCol % 4)
		}
		wsEnd++
		if wsCol-afterMarkerCol >= 5 {
			break
		}
	}
	addedSpaces := wsCol - afterMarkerCol
	if wsEnd == len(c.s) || addedSpaces >= 5 {
		// CommonMark 5.2: blank after marker or >=5 columns -> content column is marker + 1.
		next := (mdLineCursor{s: c.s[markerEnd:], col: afterMarkerCol}).stripLeadingCols(1)
		return next, (afterMarkerCol + 1) - c.col, true
	}
	return mdLineCursor{s: c.s[wsEnd:], col: wsCol}, wsCol - c.col, true
}

type mdContainer struct {
	isQuote bool
	indent  int // list-item content column when !isQuote
}

// mdFenceTracker implements CommonMark Phase-1 block container matching across arbitrarily
// nested and interleaved blockquotes (`>`) and list items (`- `, `1. `) so fenced code blocks
// inside any container combination (`- ~~~`, `- > ~~~`, `> - > ~~~`, `- outer\n  - inner\n\n  ~~~`)
// open, close on matching fences, and terminate automatically when any enclosing container closes.
type mdFenceTracker struct {
	inFence           bool
	htmlBlockType     uint8 // CommonMark 4.6 HTML block type 1..7 (0 = none; 6/7 end on blank line)
	inIndentedCode    bool
	prevBlankOrBlock  bool
	fenceChar         byte
	fenceLen          int
	fenceContainerLen int
	containers        []mdContainer
	quoteIdxs         []int // strictly increasing indices of isQuote entries in containers (O(1) blank-line skip)
}

// isCMBlankBytes reports whether s contains only CommonMark 2.1 blank-line characters
// (ASCII space, tab, and CR; excludes Unicode spaces such as NBSP U+00A0).
func isCMBlankBytes(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != ' ' && s[i] != '\t' && s[i] != '\r' {
			return false
		}
	}
	return true
}

// CommonMark 4.6 Type-6 block-level HTML tag names (case-insensitive).
var cmType6HTMLTags = map[string]bool{
	"address": true, "article": true, "aside": true, "base": true, "basefont": true,
	"blockquote": true, "body": true, "caption": true, "center": true, "col": true,
	"colgroup": true, "dd": true, "details": true, "dialog": true, "dir": true,
	"div": true, "dl": true, "dt": true, "fieldset": true, "figcaption": true,
	"figure": true, "footer": true, "form": true, "frame": true, "frameset": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"head": true, "header": true, "hr": true, "html": true, "iframe": true,
	"legend": true, "li": true, "link": true, "main": true, "menu": true,
	"menuitem": true, "nav": true, "noframes": true, "ol": true, "optgroup": true,
	"option": true, "p": true, "param": true, "search": true, "section": true,
	"summary": true, "table": true, "tbody": true, "td": true, "tfoot": true,
	"th": true, "thead": true, "title": true, "tr": true, "track": true, "ul": true,
}

func isCompleteType7HTMLTagLine(trimmed string) bool {
	if len(trimmed) < 3 || trimmed[0] != '<' {
		return false
	}
	// Closing tag: `</tagname>` + optional trailing whitespace.
	if trimmed[1] == '/' {
		i := 2
		if i >= len(trimmed) || !((trimmed[i] >= 'a' && trimmed[i] <= 'z') || (trimmed[i] >= 'A' && trimmed[i] <= 'Z')) {
			return false
		}
		i++
		for i < len(trimmed) && ((trimmed[i] >= 'a' && trimmed[i] <= 'z') || (trimmed[i] >= 'A' && trimmed[i] <= 'Z') || (trimmed[i] >= '0' && trimmed[i] <= '9') || trimmed[i] == '-') {
			i++
		}
		for i < len(trimmed) && (trimmed[i] == ' ' || trimmed[i] == '\t') {
			i++
		}
		if i >= len(trimmed) || trimmed[i] != '>' {
			return false
		}
		return isCMBlankBytes(trimmed[i+1:])
	}
	// Opening tag (CommonMark 6.6 + 4.6 Type 7): `<tagname` followed by zero or more
	// whitespace-separated attributes, optional whitespace, optional `/`, `>`, and only trailing
	// whitespace until EOL. Requiring whitespace before any attribute prevents autolinks like
	// `<https://example.com>` or `<user@example.com>` from triggering a Type-7 HTML block.
	if !((trimmed[1] >= 'a' && trimmed[1] <= 'z') || (trimmed[1] >= 'A' && trimmed[1] <= 'Z')) {
		return false
	}
	i := 2
	for i < len(trimmed) && ((trimmed[i] >= 'a' && trimmed[i] <= 'z') || (trimmed[i] >= 'A' && trimmed[i] <= 'Z') || (trimmed[i] >= '0' && trimmed[i] <= '9') || trimmed[i] == '-') {
		i++
	}
	for i < len(trimmed) {
		wsStart := i
		for i < len(trimmed) && (trimmed[i] == ' ' || trimmed[i] == '\t') {
			i++
		}
		if i >= len(trimmed) {
			return false
		}
		if trimmed[i] == '>' {
			return isCMBlankBytes(trimmed[i+1:])
		}
		if trimmed[i] == '/' {
			if i+1 < len(trimmed) && trimmed[i+1] == '>' {
				return isCMBlankBytes(trimmed[i+2:])
			}
			return false
		}
		if i == wsStart {
			return false
		}
		c := trimmed[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == ':') {
			return false
		}
		i++
		for i < len(trimmed) {
			c = trimmed[i]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == ':' || c == '-' {
				i++
			} else {
				break
			}
		}
		save := i
		for i < len(trimmed) && (trimmed[i] == ' ' || trimmed[i] == '\t') {
			i++
		}
		if i < len(trimmed) && trimmed[i] == '=' {
			i++
			for i < len(trimmed) && (trimmed[i] == ' ' || trimmed[i] == '\t') {
				i++
			}
			if i >= len(trimmed) {
				return false
			}
			if trimmed[i] == '"' || trimmed[i] == '\'' {
				q := trimmed[i]
				i++
				closed := false
				for i < len(trimmed) {
					if trimmed[i] == q {
						i++
						closed = true
						break
					}
					i++
				}
				if !closed {
					return false
				}
			} else {
				valStart := i
				for i < len(trimmed) {
					c = trimmed[i]
					if c == ' ' || c == '\t' || c == '\r' || c == '"' || c == '\'' || c == '=' || c == '<' || c == '>' || c == '`' {
						break
					}
					i++
				}
				if i == valStart {
					return false
				}
			}
		} else {
			i = save
		}
	}
	return false
}

// detectHTMLBlockTypeAt identifies CommonMark 4.6 Types 1..7 HTML blocks
// (1: <pre>/<script>/<style>/<textarea>, 2: <!--, 3: <?, 4: <!LETTER, 5: <![CDATA[,
// 6: standard block tags like <div>/<table>/<details>, 7: standalone open/close tag when allowType7).
func detectHTMLBlockTypeAt(c mdLineCursor, allowType7 bool) uint8 {
	trimmed, ok := c.stripUpTo3Indent()
	if !ok || len(trimmed) < 2 || trimmed[0] != '<' {
		return 0
	}
	if strings.HasPrefix(trimmed, "<!--") {
		return 2
	}
	if strings.HasPrefix(trimmed, "<?") {
		return 3
	}
	if strings.HasPrefix(trimmed, "<![CDATA[") {
		return 5
	}
	if len(trimmed) >= 3 && trimmed[1] == '!' {
		ch := trimmed[2]
		if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') {
			return 4
		}
	}
	// Type 1: <pre, <script, <style, <textarea (opening tags only)
	for _, tag := range []string{"pre", "script", "style", "textarea"} {
		n := len(tag)
		if len(trimmed) >= 1+n && strings.EqualFold(trimmed[1:1+n], tag) {
			if len(trimmed) == 1+n {
				return 1
			}
			ch := trimmed[1+n]
			if ch == ' ' || ch == '\t' || ch == '>' || ch == '\r' || ch == '\n' {
				return 1
			}
		}
	}
	// Type 6: `<tag` or `</tag` followed by space, tab, EOL, `>`, or `/>`.
	pos := 1
	if pos < len(trimmed) && trimmed[pos] == '/' {
		pos++
	}
	nameStart := pos
	for pos < len(trimmed) && ((trimmed[pos] >= 'a' && trimmed[pos] <= 'z') || (trimmed[pos] >= 'A' && trimmed[pos] <= 'Z') || (trimmed[pos] >= '0' && trimmed[pos] <= '9')) {
		pos++
	}
	if pos > nameStart && pos-nameStart <= 12 {
		atDelim := pos == len(trimmed) ||
			trimmed[pos] == ' ' || trimmed[pos] == '\t' || trimmed[pos] == '>' || trimmed[pos] == '\r' || trimmed[pos] == '\n' ||
			(trimmed[pos] == '/' && pos+1 < len(trimmed) && trimmed[pos+1] == '>')
		if atDelim && cmType6HTMLTags[strings.ToLower(trimmed[nameStart:pos])] {
			return 6
		}
	}
	if allowType7 && isCompleteType7HTMLTagLine(trimmed) {
		return 7
	}
	return 0
}

func closesHTMLBlock(kind uint8, s string, isOpenLine bool) bool {
	switch kind {
	case 1:
		if !strings.Contains(s, "</") {
			return false
		}
		low := strings.ToLower(s)
		return strings.Contains(low, "</pre>") ||
			strings.Contains(low, "</script>") ||
			strings.Contains(low, "</style>") ||
			strings.Contains(low, "</textarea>")
	case 2:
		if isOpenLine && strings.HasPrefix(s, "<!--") {
			s = s[4:]
		}
		return strings.Contains(s, "-->")
	case 3:
		if isOpenLine && strings.HasPrefix(s, "<?") {
			s = s[2:]
		}
		return strings.Contains(s, "?>")
	case 4:
		if isOpenLine && len(s) >= 2 {
			s = s[2:]
		}
		return strings.ContainsRune(s, '>')
	case 5:
		if isOpenLine && strings.HasPrefix(s, "<![CDATA[") {
			s = s[9:]
		}
		return strings.Contains(s, "]]>")
	case 6, 7:
		return !isOpenLine && isCMBlankBytes(s)
	default:
		return false
	}
}

func (t *mdFenceTracker) clone() mdFenceTracker {
	cp := *t
	if len(t.containers) > 0 {
		cp.containers = append([]mdContainer(nil), t.containers...)
	}
	if len(t.quoteIdxs) > 0 {
		cp.quoteIdxs = append([]int(nil), t.quoteIdxs...)
	}
	return cp
}

func isBlockStarterAfterStrip(c mdLineCursor) bool {
	trimmed, ok := c.stripUpTo3Indent()
	if !ok {
		return false
	}
	if getMDHeadingRe().MatchString(trimmed) {
		return true
	}
	return isThematicBreakAt(c)
}

func (t *mdFenceTracker) step(line string) (lineBody string, lineDepth int, innerIndent int, isFenceLine bool) {
	lineLen := len(line)
	rightEnd := lineLen
	for rightEnd > 0 && (line[rightEnd-1] == ' ' || line[rightEnd-1] == '\t' || line[rightEnd-1] == '\r') {
		rightEnd--
	}
	cur := mdLineCursor{s: line}
	matched, qPos := 0, 0
	for matched < len(t.containers) {
		// On a blank remaining cursor, all list-item containers stay open up to the next
		// blockquote container (which fails immediately), jumping in O(1) via quoteIdxs
		// instead of rescanning deep list stacks on every consecutive blank line (O(D + B)).
		if cur.isBlankAt(lineLen, rightEnd) {
			if qPos < len(t.quoteIdxs) {
				matched = t.quoteIdxs[qPos]
			} else {
				matched = len(t.containers)
			}
			break
		}
		c := t.containers[matched]
		if c.isQuote {
			next, ok := stripOneQuoteMarkerAt(cur)
			if !ok {
				break
			}
			cur = next
			matched++
			qPos++
			continue
		}
		if cur.hasIndentAtLeast(c.indent) {
			cur = cur.stripLeadingCols(c.indent)
			matched++
			continue
		}
		break
	}
	prevContainers := len(t.containers)
	t.containers = t.containers[:matched]
	t.quoteIdxs = t.quoteIdxs[:qPos]
	if len(t.containers) < prevContainers {
		t.prevBlankOrBlock = true
	}
	if t.inFence && len(t.containers) < t.fenceContainerLen {
		t.inFence = false
		t.fenceContainerLen = 0
		t.prevBlankOrBlock = true
	}
	if t.htmlBlockType != 0 && len(t.containers) < t.fenceContainerLen {
		t.htmlBlockType = 0
		t.fenceContainerLen = 0
		t.prevBlankOrBlock = true
	}
	if t.inIndentedCode && len(t.containers) < t.fenceContainerLen {
		t.inIndentedCode = false
		t.fenceContainerLen = 0
		t.prevBlankOrBlock = true
	}

	if t.inFence {
		if len(t.containers) == t.fenceContainerLen {
			if tok, rest, ok := matchFenceAt(cur); ok {
				if tok[0] == t.fenceChar && len(tok) >= t.fenceLen && isCMBlankBytes(rest) {
					t.inFence = false
					t.fenceContainerLen = 0
					t.prevBlankOrBlock = true
					_, body, d := stripContainerPrefix(line, true)
					return body, d, 0, true
				}
			}
		}
		_, body, d := stripContainerPrefix(line, true)
		return body, d, 0, false
	}

	if t.htmlBlockType != 0 {
		if closesHTMLBlock(t.htmlBlockType, cur.s, false) {
			t.htmlBlockType = 0
			t.fenceContainerLen = 0
			t.prevBlankOrBlock = true
		}
		_, body, d := stripContainerPrefix(line, true)
		return body, d, 0, true
	}

	if cur.isBlankAt(lineLen, rightEnd) {
		t.prevBlankOrBlock = true
		_, body, d := stripContainerPrefix(line, true)
		return body, d, 0, false
	}

	// CommonMark 4.4 Indented Code Blocks: once active, any subsequent line with >=4 columns
	// of indentation after container prefixes stays inside the indented code block.
	indBeforeContainers := cur.leadingIndentCapped(4)
	if t.inIndentedCode {
		if indBeforeContainers >= 4 {
			_, body, d := stripContainerPrefix(line, true)
			return body, d, indBeforeContainers, true
		}
		t.inIndentedCode = false
		t.fenceContainerLen = 0
		t.prevBlankOrBlock = true
	}
	if t.prevBlankOrBlock && indBeforeContainers >= 4 {
		t.inIndentedCode = true
		t.fenceContainerLen = len(t.containers)
		_, body, d := stripContainerPrefix(line, true)
		return body, d, indBeforeContainers, true
	}

	// Open any new nested blockquotes or list items left-to-right (supporting arbitrary interleaving
	// with zero-copy CommonMark 2.2 global document column tracking for tab stops).
	// CommonMark 4.1: thematic breaks (`- - -`, `* * *`, `_ _ _`) take precedence over list items.
	// Track the rightmost disqualifying byte offset per marker ('-', '*', '_') so outer failed
	// checks memoize in O(1) while inner containers past that offset (e.g. `- > - - -`) still match.
	openedContainer := false
	failedTBBadOff := [3]int{-2, -2, -2}
	for {
		if next, ok := stripOneQuoteMarkerAt(cur); ok {
			t.quoteIdxs = append(t.quoteIdxs, len(t.containers))
			t.containers = append(t.containers, mdContainer{isQuote: true})
			cur = next
			openedContainer = true
			continue
		}
		if trimmed, ok := cur.stripUpTo3Indent(); ok && len(trimmed) > 0 {
			slot := -1
			switch trimmed[0] {
			case '-':
				slot = 0
			case '*':
				slot = 1
			case '_':
				slot = 2
			}
			if slot >= 0 {
				curOff := lineLen - len(cur.s)
				cached := failedTBBadOff[slot]
				if cached == -2 || (cached >= 0 && cached < curOff) {
					isBreak, badOff := thematicBreakCheck(cur, lineLen, rightEnd)
					if isBreak {
						break
					}
					failedTBBadOff[slot] = badOff
				}
			}
		}
		if next, indent, ok := parseOneListMarkerAt(cur); ok {
			t.containers = append(t.containers, mdContainer{isQuote: false, indent: indent})
			cur = next
			openedContainer = true
			continue
		}
		break
	}
	if openedContainer {
		t.prevBlankOrBlock = true
	}

	innerInd := cur.leadingIndentCapped(4)
	if cur.isBlankAt(lineLen, rightEnd) {
		t.prevBlankOrBlock = true
		_, body, d := stripContainerPrefix(line, true)
		return body, d, innerInd, false
	}
	if t.prevBlankOrBlock && innerInd >= 4 {
		t.inIndentedCode = true
		t.fenceContainerLen = len(t.containers)
		_, body, d := stripContainerPrefix(line, true)
		return body, d, innerInd, true
	}

	// CommonMark 4.6 Types 1..7 HTML blocks (`<pre>`/`<script>`/`<style>`/`<textarea>`,
	// `<!--`, `<?`, `<!DOCTYPE`, `<![CDATA[`, `<div>`/`<table>`/..., standalone tags):
	// never open fences or emit headings/claims.
	if kind := detectHTMLBlockTypeAt(cur, t.prevBlankOrBlock); kind != 0 {
		trimmed, _ := cur.stripUpTo3Indent()
		if !closesHTMLBlock(kind, trimmed, true) {
			t.htmlBlockType = kind
			t.fenceContainerLen = len(t.containers)
		} else {
			t.prevBlankOrBlock = true
		}
		_, body, d := stripContainerPrefix(line, true)
		return body, d, innerInd, true
	}

	if tok, rest, ok := matchFenceAt(cur); ok {
		if tok[0] != '`' || !strings.ContainsRune(rest, '`') {
			t.inFence = true
			t.fenceChar = tok[0]
			t.fenceLen = len(tok)
			t.fenceContainerLen = len(t.containers)
			_, body, d := stripContainerPrefix(line, true)
			return body, d, innerInd, true
		}
	}

	t.prevBlankOrBlock = isBlockStarterAfterStrip(cur)
	_, body, d := stripContainerPrefix(line, true)
	return body, d, innerInd, false
}

// stripLeadingYAMLPrefixes removes optional leading YAML 1.2 whitespace, UTF-8 BOM,
// comments (`#...`), directives (`%...`), explicit document markers (`---` / `...`),
// anchors (`&...`), and tags (`!...`) before inspecting the root node indicator.
func stripLeadingYAMLPrefixes(raw string) string {
	s := raw
	for {
		s = strings.TrimLeft(s, " \t\r\n")
		if s == "" {
			return ""
		}
		if strings.HasPrefix(s, "\xef\xbb\xbf") {
			s = s[3:]
			continue
		}
		if (strings.HasPrefix(s, "---") || strings.HasPrefix(s, "...")) &&
			(len(s) == 3 || s[3] == ' ' || s[3] == '\t' || s[3] == '\r' || s[3] == '\n') {
			s = s[3:]
			continue
		}
		if s[0] == '#' || s[0] == '%' {
			if nl := strings.IndexByte(s, '\n'); nl >= 0 {
				s = s[nl+1:]
				continue
			}
			return ""
		}
		if s[0] == '&' || s[0] == '!' {
			i := 1
			for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' && s[i] != '\n' {
				i++
			}
			s = s[i:]
			continue
		}
		return s
	}
}

// startsWithYAMLDirective reports whether raw begins (after optional whitespace, UTF-8 BOM,
// and `#` comments) with a YAML 1.2 directive (`%YAML`, `%TAG`, or any `%<alpha>` directive).
// Used so a frontmatter block whose leading `%YAML` directive is followed by a second `---`
// document-start marker fails closed instead of silently skipping evidence verification.
func startsWithYAMLDirective(raw string) bool {
	s := raw
	for {
		s = strings.TrimLeft(s, " \t\r\n")
		if strings.HasPrefix(s, "\xef\xbb\xbf") {
			s = s[3:]
			continue
		}
		if strings.HasPrefix(s, "#") {
			if nl := strings.IndexByte(s, '\n'); nl >= 0 {
				s = s[nl+1:]
				continue
			}
			return false
		}
		return len(s) >= 2 && s[0] == '%' && ((s[1] >= 'A' && s[1] <= 'Z') || (s[1] >= 'a' && s[1] <= 'z'))
	}
}

// looksLikeYAMLMapping reports whether raw contains any YAML 1.2 root mapping indicator
// (YAML `%` directive, root-level `{` flow mapping opener, `?` explicit mapping key indicator —
// including after explicit document/tag/anchor prefixes — or `:` followed by whitespace/EOL or
// immediately after a quoted key `":`/`':`) so plain prose containing URLs (`https://...`),
// timestamps (`12:30`), or placeholders (`{project}`) between horizontal rules (`---`) is
// preserved while any malformed or unclosed YAML mapping fails closed.
func looksLikeYAMLMapping(raw string) bool {
	if startsWithYAMLDirective(raw) {
		return true
	}
	stripped := stripLeadingYAMLPrefixes(raw)
	if strings.HasPrefix(stripped, "{") ||
		stripped == "?" ||
		strings.HasPrefix(stripped, "? ") ||
		strings.HasPrefix(stripped, "?\t") ||
		strings.HasPrefix(stripped, "?\r") ||
		strings.HasPrefix(stripped, "?\n") {
		return true
	}
	for _, line := range strings.Split(raw, "\n") {
		t := strings.TrimSpace(line)
		if t == "?" || strings.HasPrefix(t, "? ") || strings.HasPrefix(t, "?\t") {
			return true
		}
		for i := 0; i < len(line); i++ {
			if line[i] != ':' {
				continue
			}
			if i+1 == len(line) || line[i+1] == ' ' || line[i+1] == '\t' || line[i+1] == '\r' {
				return true
			}
			if i > 0 && (line[i-1] == '"' || line[i-1] == '\'') {
				return true
			}
		}
	}
	return false
}

// HasMergeConflict recognizes whole Git conflict blocks outside fenced
// examples. Once a block starts, fences on either side cannot hide its end.
// A YAML header is not Markdown, so nothing in it can open a fence.
func HasMergeConflict(data []byte) bool {
	if !bytes.Contains(data, []byte("<<<<<<<")) {
		return false
	}
	tracker := mdFenceTracker{prevBlankOrBlock: true}
	width, separator := 0, false
	lines := splitLines(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
	headerEnd := -1
	if len(lines) > 0 && isFrontmatterOpen(lines[0]) {
		headerEnd = 1 + slices.IndexFunc(lines[1:], isFrontmatterClose)
	}
	for i, line := range lines {
		if width == 0 {
			if i > headerEnd {
				_, _, _, fence := tracker.step(line)
				if fence || tracker.inFence {
					continue
				}
			}
			if !strings.HasPrefix(line, "<<<<<<<") {
				continue
			}
			n := len(line) - len(strings.TrimLeft(line, "<"))
			if len(line) == n || line[n] == ' ' || line[n] == '\t' {
				width = n
			}
			continue
		}
		if len(line) < width {
			continue
		}
		if !separator {
			separator = strings.Trim(line[:width], "=") == "" && strings.TrimSpace(line[width:]) == ""
		} else if strings.Trim(line[:width], ">") == "" && (len(line) == width || line[width] == ' ' || line[width] == '\t') {
			return true
		}
	}
	return false
}

func extractMarkdown(relPath string, data []byte) (FileExtract, error) {
	initExtractRegexes()
	lines := splitLines(data)
	fe := FileExtract{RelPath: relPath, Kind: "markdown", Status: StatusOK}
	normRel := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(relPath), `\`, "/"))
	isMemoryDoc := schema.IsAnyBrainMemoryPath(normRel) && !schema.IsAnyBrainRulesPath(normRel)
	isDerivedDoc := isMemoryDoc || schema.IsAnyBrainWikiPath(normRel)
	if (isDerivedDoc || schema.IsAnyBrainRulesPath(normRel)) && HasMergeConflict(data) {
		fe.Status = StatusNoText
		return fe, nil
	}
	bodyStart := 0
	if len(lines) >= 2 && isFrontmatterOpen(lines[0]) {
		closedAt := -1
		for i := 1; i < len(lines); i++ {
			if isFrontmatterClose(lines[i]) {
				closedAt = i
				break
			}
		}
		if closedAt > 0 {
			rawFM := strings.Join(lines[1:closedAt], "\n")
			if fm, claims, ok := parseMarkdownFrontmatter(rawFM, 2, relPath); ok {
				fe.Frontmatter, fe.Claims = fm, claims
				bodyStart = closedAt + 1
			} else if (isDerivedDoc && strings.TrimSpace(rawFM) != "") || looksLikeYAMLMapping(rawFM) {
				// Fail closed on any unparseable/malformed YAML frontmatter mapping (covering `:`, `{`,
				// and explicit `?` keys regardless of Unicode escapes, flow syntax, or quoting) while
				// preserving plain prose between horizontal rules (`---`).
				fe.Frontmatter = map[string]any{"evidence_hashes": "__invalid_yaml__"}
				bodyStart = closedAt + 1
			}
		} else if isDerivedDoc || looksLikeYAMLMapping(strings.Join(lines[1:], "\n")) {
			// Fail closed on any unclosed line-1 `---` frontmatter block in derived docs or containing
			// any YAML 1.2 mapping indicator (`:`, `{`, or `?` explicit key).
			fe.Frontmatter = map[string]any{"evidence_hashes": "__invalid_yaml__"}
		}
	}

	if schema.IsAnyBrainRulesPath(normRel) {
		fe.Passages = extractRulePassages(lines, bodyStart)
		if len(fe.Passages) == 0 && len(fe.Claims) == 0 && len(fe.Frontmatter) == 0 {
			fe.Status = StatusNoText
		}
		return fe, nil
	}

	// Pre-mask Markdown tables AND full-document single/multiline/YAML secrets unconditionally
	// BEFORE section flushing so heading-like comments (`# rotated`) inside unfenced YAML/code
	// snippets can never split a sensitive key from its indented value across flush boundaries.
	maskedBody := sanitizeLines(SanitizeMarkdownTableLines(lines[bodyStart:]))
	var stack []headingEntry
	var secLines []string
	secStart := bodyStart + 1
	fences := mdFenceTracker{prevBlankOrBlock: true}

	flush := func() {
		if len(secLines) > 0 {
			fe.Passages = append(fe.Passages, chunkLines(joinHeadingStack(stack), secLines, secStart, targetPassageChars)...)
			secLines = nil
		}
	}
	appendSec := func(ln int, ls ...string) {
		if len(secLines) == 0 {
			secStart = ln
		}
		secLines = append(secLines, ls...)
	}

	for i := bodyStart; i < len(lines); i++ {
		line, lineNo := lines[i], i+1
		safeLine := maskedBody[i-bodyStart]
		lineBody, lineDepth, innerIndent, isFenceLine := fences.step(line)
		if isFenceLine || fences.inFence || fences.htmlBlockType != 0 || fences.inIndentedCode {
			appendSec(lineNo, safeLine)
			continue
		}
		if lineDepth == 0 && safeLine != "[REDACTED]" {
			if m := getMDHeadingRe().FindStringSubmatch(line); m != nil {
				flush()
				stack = pushHeading(stack, len(m[1]), strings.TrimSpace(m[2]))
				appendSec(lineNo, safeLine)
				continue
			}
		}
		if innerIndent <= 3 && strings.Contains(lineBody, "|") && i+1 < len(lines) {
			sepProbe := fences.clone()
			sepBody, sepDepth, sepIndent, sepSpecial := sepProbe.step(lines[i+1])
			if !sepSpecial && !sepProbe.inFence && sepProbe.htmlBlockType == 0 && !sepProbe.inIndentedCode &&
				len(sepProbe.containers) == len(fences.containers) &&
				sepDepth == lineDepth && sepIndent <= 3 && getMDTableSepRe().MatchString(sepBody) {
				_, safeHeaderBody, _ := stripContainerPrefix(safeLine, true)
				headers := splitMDTableRow(safeHeaderBody)
				headerSens, _ := precomputeHeaderSensitivity(headers)
				appendSec(lineNo, safeLine, maskedBody[i+1-bodyStart])
				fences = sepProbe
				leaf := fileStem(relPath)
				if len(stack) > 0 && len(stack[len(stack)-1].title) <= 120 {
					leaf = stack[len(stack)-1].title
				}
				fallbackScope := inferScope(joinHeadingStack(stack), relPath)
				for i += 2; i < len(lines); i++ {
					row := lines[i]
					if isCMBlankBytes(row) {
						i--
						break
					}
					// Probe the real CommonMark fence/HTML(1..5)/indented-code/container state machine
					// before accepting a table row so fences, `<pre>`, `<![CDATA[`, HTML comments,
					// indented code, or container transitions right after a table are never swallowed.
					probe := fences.clone()
					_, _, rowIndent, probeSpecial := probe.step(row)
					if probeSpecial || probe.inFence || probe.htmlBlockType != 0 || probe.inIndentedCode || len(probe.containers) != len(fences.containers) {
						i--
						break
					}
					_, rowBody, rowDepth := stripContainerPrefix(row, false)
					if rowDepth != lineDepth || isTableRowTerminator(rowBody, len(headers)) || strings.HasPrefix(strings.TrimSpace(rowBody), "<!--") {
						i--
						break
					}
					// If an adjacent sensitive table starts immediately without a blank line, break so the
					// outer loop parses it under its own headers instead of emitting cells under old headers.
					if rowIndent <= 3 && strings.Contains(rowBody, "|") && i+1 < len(lines) {
						_, nextSep, nextSepDepth := stripContainerPrefix(lines[i+1], false)
						if nextSepDepth == lineDepth && getMDTableSepRe().MatchString(nextSep) && hasSensitiveTableHeader(splitMDTableRow(rowBody)) {
							i--
							break
						}
					}
					fences = probe
					// Always parse claim cells from the pre-redacted `maskedBody` line (single source of
					// truth) so redacted secrets/PINs can never leak into structured table RawClaims.
					safeRow := maskedBody[i-bodyStart]
					_, safeRowBody, _ := stripContainerPrefix(safeRow, false)
					cells := splitMDTableRow(safeRowBody)
					secLines = append(secLines, safeRow)
					fe.Claims = append(fe.Claims, emitTableClaimsWithFlags(headers, headerSens, cells, i+1, leaf, fallbackScope)...)
				}
				fences.prevBlankOrBlock = true
				continue
			}
		}
		appendSec(lineNo, safeLine)
	}
	flush()
	if !schema.IsAnyBrainMemoryPath(normRel) && bodyStart < len(lines) {
		if st, _, ok := ParseMADRStatusLines(lines[bodyStart:]); ok {
			fe.DocStatus = st
		}
	}
	if len(fe.Passages) == 0 && len(fe.Claims) == 0 && len(fe.Frontmatter) == 0 {
		fe.Status = StatusNoText
	}
	return fe, nil
}

func extractRulePassages(lines []string, bodyStart int) []Passage {
	if bodyStart >= len(lines) {
		return nil
	}
	// Pre-mask the entire post-frontmatter body once (Markdown tables + full-document
	// single/multiline/YAML secrets) BEFORE rule/heading splitting so heading-like comments
	// (`# rotated`) outside or inside rule markers can never split a sensitive key from its value.
	bodyLines := sanitizeLines(SanitizeMarkdownTableLines(lines[bodyStart:]))
	var passages []Passage
	var stack []headingEntry
	var plainLines []string
	plainStart := bodyStart + 1

	flushPlain := func() {
		if len(plainLines) > 0 {
			passages = append(passages, chunkLines(joinHeadingStack(stack), plainLines, plainStart, targetPassageChars)...)
			plainLines = nil
		}
	}

	for idx := 0; idx < len(bodyLines); idx++ {
		line, lineNo := bodyLines[idx], bodyStart+idx+1
		trimmed := strings.TrimSpace(line)

		if strings.HasPrefix(trimmed, "<!-- kn-rule:start ") {
			flushPlain()
			blockStart := lineNo
			blockLines := []string{line}
			for idx+1 < len(bodyLines) {
				idx++
				nextLine := bodyLines[idx]
				nextTrim := strings.TrimSpace(nextLine)
				// Do not absorb the next rule block if the current one was missing its end marker.
				if strings.HasPrefix(nextTrim, "<!-- kn-rule:start ") {
					idx--
					break
				}
				blockLines = append(blockLines, nextLine)
				if nextTrim == "<!-- kn-rule:end -->" {
					break
				}
			}
			if strings.TrimSpace(strings.Join(blockLines, "\n")) != "" {
				passages = append(passages, Passage{
					HeadingPath: joinHeadingStack(stack),
					LineStart:   blockStart,
					LineEnd:     blockStart + len(blockLines) - 1,
					Text:        strings.Join(blockLines, "\n"),
				})
			}
			continue
		}

		if trimmed == "<!-- kn-rule:end -->" {
			flushPlain()
			if trimmed != "" {
				passages = append(passages, Passage{
					HeadingPath: joinHeadingStack(stack),
					LineStart:   lineNo,
					LineEnd:     lineNo,
					Text:        line,
				})
			}
			continue
		}

		if m := getMDHeadingRe().FindStringSubmatch(line); m != nil {
			flushPlain()
			stack = pushHeading(stack, len(m[1]), strings.TrimSpace(m[2]))
			plainStart = lineNo
			plainLines = append(plainLines, line)
			continue
		}
		if len(plainLines) == 0 {
			plainStart = lineNo
		}
		plainLines = append(plainLines, line)
	}
	flushPlain()
	return passages
}

func hasSensitiveTableHeader(headers []string) bool {
	for _, h := range headers {
		if isSecretValue(h, "x", "") {
			return true
		}
	}
	return false
}

func leadingWS(s string) string {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return s[:i]
}

// SanitizeMarkdownTableLines applies column-header secret redaction (Password, Token, Secret, etc.)
// unconditionally to every Markdown table (1-column or multi-column, including escaped pipes) across
// every line with exact 1-to-1 line numbering. Because table secret redaction is decoupled from
// fenced-code/HTML-comment/YAML state, no fence, comment, YAML scalar, or list/quote nesting
// construct can ever bypass sensitive column redaction.
func SanitizeMarkdownTableLines(lines []string) []string {
	out, _ := sanitizeMarkdownTableLinesChanged(lines)
	return out
}

func sanitizeMarkdownTableLinesChanged(lines []string) ([]string, bool) {
	initExtractRegexes()
	out := make([]string, len(lines))
	copy(out, lines)
	anyRedacted := false
	for i := 0; i < len(out); i++ {
		_, lineBody, lineDepth := stripContainerPrefix(out[i], true)
		if strings.Contains(lineBody, "|") && i+1 < len(out) {
			_, sepBody, sepDepth := stripContainerPrefix(out[i+1], false)
			if sepDepth == lineDepth && getMDTableSepRe().MatchString(sepBody) {
				headers := splitMDTableRow(lineBody)
				headerSens, curSensitive := precomputeHeaderSensitivity(headers)
				for i += 2; i < len(out); i++ {
					row := out[i]
					rowPrefix, rowBody, rowDepth := stripContainerPrefix(row, false)
					if rowDepth != lineDepth || isTableRowTerminator(rowBody, len(headers)) {
						i--
						break
					}
					// If an adjacent sensitive table starts immediately without a blank separator line:
					// - when the current table is non-sensitive, break so the new header starts a fresh table;
					// - when the current table IS already sensitive, mask THIS row under the current
					//   sensitive headers first, then UNION sensitive column flags in-place in O(len(nextHeaders))
					//   time so wide tables followed by narrow tables never become quadratic.
					nextStartsSensitive := false
					var nextHeaders []string
					var nextSens []bool
					if strings.Contains(rowBody, "|") && i+1 < len(out) {
						_, nextSep, nextSepDepth := stripContainerPrefix(out[i+1], false)
						if nextSepDepth == lineDepth && getMDTableSepRe().MatchString(nextSep) {
							candHeaders := splitMDTableRow(rowBody)
							candSens, candAny := precomputeHeaderSensitivity(candHeaders)
							if candAny {
								nextStartsSensitive = true
								nextHeaders = candHeaders
								nextSens = candSens
							}
						}
					}
					if nextStartsSensitive && !curSensitive {
						i--
						break
					}
					cells := splitMDTableRow(rowBody)
					safe := sanitizeTableCellsWithFlags(headers, headerSens, cells)
					changed := len(safe) != len(cells)
					for ci := 0; !changed && ci < len(safe); ci++ {
						if safe[ci] != cells[ci] {
							changed = true
						}
					}
					if changed {
						anyRedacted = true
						out[i] = rowPrefix + leadingWS(rowBody) + "| " + strings.Join(safe, " | ") + " |"
					}
					if nextStartsSensitive {
						if len(nextSens) > len(headerSens) {
							grownS := make([]bool, len(nextSens))
							copy(grownS, headerSens)
							headerSens = grownS
							grownH := make([]string, len(nextSens))
							copy(grownH, headers)
							headers = grownH
						}
						for c := 0; c < len(nextSens); c++ {
							if nextSens[c] {
								headerSens[c] = true
								headers[c] = nextHeaders[c]
							} else if !headerSens[c] {
								headers[c] = nextHeaders[c]
							}
						}
						curSensitive = true
						i++ // skip the next separator row
					}
				}
			}
		}
	}
	return out, anyRedacted
}

func sanitizeFoldedMarkdownTables(val string) string {
	re := getFoldedPipeRowRe()
	if !strings.Contains(val, "|") || !re.MatchString(val) {
		return val
	}
	split := re.ReplaceAllString(val, "|\n|")
	lines := strings.Split(split, "\n")
	masked := SanitizeMarkdownTableLines(lines)
	changed := false
	for i := range lines {
		if lines[i] != masked[i] {
			changed = true
			break
		}
	}
	if !changed {
		return val
	}
	return strings.Join(masked, " ")
}

// yamlColCursor converts 0-based rune columns to byte offsets and caches per-line indentation
// in O(n) amortized time across single-line YAML sequences/maps (e.g. `note: ['|', '|', ...]`)
// by advancing monotonically on the active physical line instead of rescanning from column 0.
type yamlColCursor struct {
	lineIdx       int
	runeCol       int
	byteOff       int
	indentLineIdx int
	lineIndent    int
}

func (c *yamlColCursor) indent(lineIdx int, s string) int {
	if c != nil && c.indentLineIdx == lineIdx {
		return c.lineIndent
	}
	ind := len(leadingWS(s))
	if c != nil {
		c.indentLineIdx = lineIdx
		c.lineIndent = ind
	}
	return ind
}

func (c *yamlColCursor) byteOffset(lineIdx int, s string, col0 int) int {
	if col0 <= 0 {
		return 0
	}
	startCol, startByte := 0, 0
	if c != nil && c.lineIdx == lineIdx && col0 >= c.runeCol {
		startCol, startByte = c.runeCol, c.byteOff
	}
	col := startCol
	for off := range s[startByte:] {
		if col == col0 {
			res := startByte + off
			if c != nil {
				c.lineIdx, c.runeCol, c.byteOff = lineIdx, col0, res
			}
			return res
		}
		col++
	}
	if c != nil {
		c.lineIdx, c.runeCol, c.byteOff = lineIdx, col, len(s)
	}
	return len(s)
}

func findClosingYAMLQuote(s string, quote byte) int {
	for i := 0; i < len(s); i++ {
		if quote == '"' {
			if s[i] == '\\' {
				i++
				continue
			}
			if s[i] == '"' {
				return i
			}
		} else {
			if s[i] == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				return i
			}
		}
	}
	return -1
}

// skipYAMLNodeProperties advances (idx, off) past up to two leading YAML 1.2 node properties
// (`&anchor` and/or `!tag` / `!<verbatim-tag>`, plus separating whitespace, comments, and line
// breaks) so extractNodeRawLines always starts at the actual scalar token.
func skipYAMLNodeProperties(rawLines []string, idx, off int) (int, int) {
	props := 0
	for props < 2 && idx < len(rawLines) {
		ln := rawLines[idx]
		if off < 0 {
			off = 0
		}
		if off >= len(ln) {
			break
		}
		ch := ln[off]
		if ch != '&' && ch != '!' {
			break
		}
		props++
		if ch == '!' && off+1 < len(ln) && ln[off+1] == '<' {
			off += 2
			for off < len(ln) && ln[off] != '>' {
				off++
			}
			if off < len(ln) && ln[off] == '>' {
				off++
			}
		} else {
			off++
			for off < len(ln) {
				c := ln[off]
				if c == ' ' || c == '\t' || c == '\r' || c == ',' || c == '[' || c == ']' || c == '{' || c == '}' {
					break
				}
				off++
			}
		}
		for idx < len(rawLines) {
			cur := rawLines[idx]
			for off < len(cur) && (cur[off] == ' ' || cur[off] == '\t' || cur[off] == '\r') {
				off++
			}
			if off < len(cur) && cur[off] != '#' {
				break
			}
			idx++
			off = 0
		}
	}
	return idx, off
}

func yamlScalarStyle(s yaml.Style) yaml.Style {
	switch {
	case s&yaml.LiteralStyle != 0:
		return yaml.LiteralStyle
	case s&yaml.FoldedStyle != 0:
		return yaml.FoldedStyle
	case s&yaml.DoubleQuotedStyle != 0:
		return yaml.DoubleQuotedStyle
	case s&yaml.SingleQuotedStyle != 0:
		return yaml.SingleQuotedStyle
	default:
		return 0
	}
}

func yamlBlockHeaderExplicitIndent(header string) int {
	for i := 1; i < len(header); i++ {
		c := header[i]
		if c >= '1' && c <= '9' {
			return int(c - '0')
		}
		if c == '+' || c == '-' {
			continue
		}
		break
	}
	return 0
}

// yamlBlockCollectionIndent returns the effective YAML 1.2 indentation column of the
// innermost block mapping/sequence entry on ln before colLimit (handling compact `- key:`,
// `? key`, and `: key:` prefixes on the same physical line).
func yamlBlockCollectionIndent(ln string, colLimit int) int {
	if colLimit > len(ln) {
		colLimit = len(ln)
	}
	i := 0
	for i < colLimit && (ln[i] == ' ' || ln[i] == '\t') {
		i++
	}
	eff := i
	for i < colLimit {
		if (ln[i] == '-' || ln[i] == '?' || ln[i] == ':') && (i+1 == len(ln) || ln[i+1] == ' ' || ln[i+1] == '\t' || ln[i+1] == '\r') {
			j := i + 1
			for j < colLimit && (ln[j] == ' ' || ln[j] == '\t') {
				j++
			}
			if j < colLimit && ln[j] != '#' && ln[j] != '\r' {
				eff = j
				i = j
				continue
			}
		}
		break
	}
	return eff
}

func yamlParentBlockIndent(rawLines []string, origStartIdx, origColIdx int, colCur *yamlColCursor) int {
	origIndent := colCur.indent(origStartIdx, rawLines[origStartIdx])
	if origColIdx > origIndent {
		return yamlBlockCollectionIndent(rawLines[origStartIdx], origColIdx)
	}
	for i := origStartIdx - 1; i >= 0; i-- {
		ln := rawLines[i]
		ind := len(leadingWS(ln))
		if ind >= len(ln) || ln[ind] == '\r' || ln[ind] == '#' {
			continue
		}
		if eff := yamlBlockCollectionIndent(ln, len(ln)); eff < origIndent {
			return eff
		}
	}
	return 0
}

// extractNodeRawLines extracts the physical source lines belonging to a YAML scalar node using
// its 1-based Line/Column anchor so table secret redaction runs on the exact scalar payload
// without YAML mapping key prefixes (`note: "`) or node properties (`&a`, `!!str`) shifting
// Markdown pipe column indices.
func extractNodeRawLines(n *yaml.Node, rawLines []string, colCur *yamlColCursor) []string {
	if n == nil || n.Line < 1 || n.Line > len(rawLines) {
		return nil
	}
	origStartIdx := n.Line - 1
	origColIdx := colCur.byteOffset(origStartIdx, rawLines[origStartIdx], n.Column-1)
	startIdx, colIdx := skipYAMLNodeProperties(rawLines, origStartIdx, origColIdx)
	if startIdx >= len(rawLines) {
		return nil
	}
	firstLine := rawLines[startIdx]
	if colIdx > len(firstLine) {
		colIdx = len(firstLine)
	}
	scalarStyle := yamlScalarStyle(n.Style)
	switch scalarStyle {
	case yaml.LiteralStyle, yaml.FoldedStyle:
		// YAML 1.2 §8.1.1.1: explicit indentation indicator `d` (1..9) sets the exact block
		// content indent to `parentKeyIndent + d`; otherwise the first non-empty body line
		// (which must have indent > parentKeyIndent) establishes the block content indent.
		// Matching each non-blank line monotonically against `n.Value[:valEnd]` additionally
		// guarantees that no trailing YAML comment or sibling line outside the parsed scalar
		// value can ever be absorbed into `out`.
		parentKeyIndent := yamlParentBlockIndent(rawLines, origStartIdx, origColIdx, colCur)
		minBodyIndent := -1
		if explicitD := yamlBlockHeaderExplicitIndent(firstLine[colIdx:]); explicitD > 0 {
			minBodyIndent = parentKeyIndent + explicitD
		}
		valEnd := len(n.Value)
		for valEnd > 0 && (n.Value[valEnd-1] == ' ' || n.Value[valEnd-1] == '\t' || n.Value[valEnd-1] == '\n' || n.Value[valEnd-1] == '\r') {
			valEnd--
		}
		var out []string
		pos := 0
		for i := startIdx + 1; i < len(rawLines) && pos < valEnd; i++ {
			ln := rawLines[i]
			if isCMBlankBytes(ln) {
				out = append(out, ln)
				continue
			}
			ind := len(leadingWS(ln))
			if minBodyIndent < 0 {
				if ind == 0 || ind <= parentKeyIndent {
					break
				}
				minBodyIndent = ind
			} else if ind == 0 || ind < minBodyIndent {
				break
			}
			for pos < valEnd {
				b := n.Value[pos]
				if b == ' ' || b == '\t' || b == '\n' || b == '\r' {
					pos++
					continue
				}
				if strings.HasPrefix(n.Value[pos:], "\u0085") {
					pos += len("\u0085")
					continue
				}
				if strings.HasPrefix(n.Value[pos:], "\u2028") || strings.HasPrefix(n.Value[pos:], "\u2029") {
					pos += len("\u2028")
					continue
				}
				break
			}
			t := strings.Trim(ln[ind:], " \t\r")
			if t == "" || !strings.HasPrefix(n.Value[pos:], t) {
				break
			}
			out = append(out, ln)
			pos += len(t)
		}
		return out
	case yaml.DoubleQuotedStyle, yaml.SingleQuotedStyle:
		quote := byte('"')
		if scalarStyle == yaml.SingleQuotedStyle {
			quote = '\''
		}
		seg := firstLine[colIdx:]
		if len(seg) > 0 && seg[0] == quote {
			seg = seg[1:]
		}
		var out []string
		for i := startIdx; i < len(rawLines); i++ {
			s := seg
			if i > startIdx {
				s = rawLines[i]
			}
			if endPos := findClosingYAMLQuote(s, quote); endPos >= 0 {
				out = append(out, s[:endPos])
				break
			}
			out = append(out, s)
		}
		return out
	default:
		// Single-line plain scalars (including flow-sequence elements) appear verbatim at
		// firstLine[colIdx:] with length len(n.Value), returning in O(len(n.Value)) time.
		if strings.HasPrefix(firstLine[colIdx:], n.Value) {
			return []string{n.Value}
		}
		// Multi-line plain scalar: match physical lines directly against n.Value in O(len(n.Value))
		// time so flow-collection items sharing the last line (`, next_item]`), trailing comments,
		// or zero-indented flow continuation lines are trimmed cleanly to the exact scalar payload
		// without ever dropping a valid table row.
		var out []string
		pos := 0
		for i := startIdx; i < len(rawLines) && pos < len(n.Value); i++ {
			seg := rawLines[i]
			if i == startIdx {
				seg = firstLine[colIdx:]
			} else {
				seg = seg[len(leadingWS(seg)):]
			}
			if isCMBlankBytes(seg) {
				if n.Value[pos] != '\n' {
					break
				}
				out = append(out, "")
				pos++
				continue
			}
			if i > startIdx && pos < len(n.Value) && n.Value[pos] == ' ' {
				pos++
			}
			remVal := n.Value[pos:]
			if strings.HasPrefix(seg, remVal) {
				out = append(out, remVal)
				pos = len(n.Value)
				break
			}
			t := strings.TrimRight(seg, " \t\r")
			if t == "" || !strings.HasPrefix(remVal, t) {
				break
			}
			out = append(out, t)
			pos += len(t)
		}
		return out
	}
}

func countTrailingBackslashes(s string) int {
	n := 0
	for i := len(s) - 1; i >= 0 && s[i] == '\\'; i-- {
		n++
	}
	return n
}

// joinYAMLEscapedContinuations joins YAML 1.2 double-quoted trailing-backslash line continuations
// in linear O(n) time using strings.Builder and exact parity tracking across consecutive lines.
func joinYAMLEscapedContinuations(lines []string) []string {
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); i++ {
		tbs := countTrailingBackslashes(lines[i])
		if tbs%2 == 0 || i+1 >= len(lines) {
			out = append(out, lines[i])
			continue
		}
		var b strings.Builder
		cur := lines[i]
		trailingBS := tbs
		for {
			if trailingBS%2 == 1 && i+1 < len(lines) {
				b.WriteString(cur[:len(cur)-1])
				trailingBS--
				i++
				cur = strings.TrimLeft(lines[i], " \t")
				curBS := countTrailingBackslashes(cur)
				if curBS == len(cur) {
					trailingBS += curBS
				} else {
					trailingBS = curBS
				}
				continue
			}
			b.WriteString(cur)
			break
		}
		out = append(out, b.String())
	}
	return out
}

func splitAllLineBreaks(s string) []string {
	norm := strings.NewReplacer(
		"\r\n", "\n",
		"\r", "\n",
		"\u0085", "\n",
		"\u2028", "\n",
		"\u2029", "\n",
	).Replace(s)
	return strings.Split(norm, "\n")
}

func containsAnyLineBreak(s string) bool {
	return strings.ContainsAny(s, "\r\n") ||
		strings.ContainsRune(s, '\u0085') ||
		strings.ContainsRune(s, '\u2028') ||
		strings.ContainsRune(s, '\u2029')
}

// unescapeYAMLQuotedLine decodes YAML 1.2 double-quoted escapes (\xHH, \uHHHH, \UHHHHHHHH,
// \n, \r, \t, \", \\, \/, \ , etc.) on a physical line so escaped separators (`\x7c`) or
// escaped sensitive headers (`\x50assword`) are visible before Markdown table redaction.
func unescapeYAMLQuotedLine(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		esc := s[i+1]
		switch esc {
		case 'n':
			b.WriteByte('\n')
			i++
		case 'r':
			b.WriteByte('\r')
			i++
		case 't', '\t':
			b.WriteByte('\t')
			i++
		case 'a':
			b.WriteByte('\a')
			i++
		case 'b':
			b.WriteByte('\b')
			i++
		case 'v':
			b.WriteByte('\v')
			i++
		case 'f':
			b.WriteByte('\f')
			i++
		case 'e':
			b.WriteByte(0x1b)
			i++
		case 'N':
			b.WriteRune('\u0085')
			i++
		case '_':
			b.WriteRune('\u00a0')
			i++
		case 'L':
			b.WriteRune('\u2028')
			i++
		case 'P':
			b.WriteRune('\u2029')
			i++
		case '"', '\\', '/', ' ':
			b.WriteByte(esc)
			i++
		case '0':
			b.WriteByte(0)
			i++
		case 'x':
			if i+3 < len(s) {
				if v, err := strconv.ParseUint(s[i+2:i+4], 16, 8); err == nil {
					// YAML 1.2 §5.7: \xHH encodes Unicode code point U+0000..U+00FF (not a raw UTF-8 byte).
					b.WriteRune(rune(v))
					i += 3
					continue
				}
			}
			b.WriteByte(s[i])
		case 'u':
			if i+5 < len(s) {
				if v, err := strconv.ParseUint(s[i+2:i+6], 16, 32); err == nil {
					b.WriteRune(rune(v))
					i += 5
					continue
				}
			}
			b.WriteByte(s[i])
		case 'U':
			if i+9 < len(s) {
				if v, err := strconv.ParseUint(s[i+2:i+10], 16, 32); err == nil {
					b.WriteRune(rune(v))
					i += 9
					continue
				}
			}
			b.WriteByte(s[i])
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func decodeYAMLScalarRawLines(style yaml.Style, rawLines []string) []string {
	switch yamlScalarStyle(style) {
	case yaml.DoubleQuotedStyle:
		joined := joinYAMLEscapedContinuations(rawLines)
		out := make([]string, 0, len(joined))
		for _, ln := range joined {
			dec := unescapeYAMLQuotedLine(ln)
			if containsAnyLineBreak(dec) {
				out = append(out, splitAllLineBreaks(dec)...)
			} else {
				out = append(out, dec)
			}
		}
		return out
	case yaml.SingleQuotedStyle:
		out := make([]string, 0, len(rawLines))
		for _, ln := range rawLines {
			dec := strings.ReplaceAll(ln, "''", "'")
			if containsAnyLineBreak(dec) {
				out = append(out, splitAllLineBreaks(dec)...)
			} else {
				out = append(out, dec)
			}
		}
		return out
	default:
		return rawLines
	}
}

func scrubYAMLScalarRawTable(n *yaml.Node, val string, rawLines []string, colCur *yamlColCursor) string {
	// Skip trivially short scalars (a valid Markdown table with separator + row is >= 8 bytes).
	if len(val) < 8 || !strings.Contains(val, "|") || len(rawLines) == 0 {
		return val
	}
	nodeLines := extractNodeRawLines(n, rawLines, colCur)
	if len(nodeLines) == 0 {
		return val
	}
	decodedLines := decodeYAMLScalarRawLines(n.Style, nodeLines)
	if len(decodedLines) < 3 {
		return val
	}
	masked, anyChanged := sanitizeMarkdownTableLinesChanged(decodedLines)
	if !anyChanged {
		return val
	}
	// For compact scalars (<=32 lines AND <=4 KiB AND <=64 distinct tokens), mask the exact
	// interval union of every occurrence of every >=3-char redacted cell in `val` so even
	// overlapping tokens (e.g. `abc` + `bcdef` in `abcdef` or `abc` + `abcdef`) are replaced
	// completely without leaving any suffix exposed, while preserving exact YAML formatting.
	if len(decodedLines) <= 32 && len(val) <= 4096 {
		var tokens []string
		seenTok := map[string]bool{}
		allScrubbed := true
		for i := 0; i < len(decodedLines) && i < len(masked); i++ {
			if decodedLines[i] == masked[i] {
				continue
			}
			_, rawBody, _ := stripContainerPrefix(decodedLines[i], false)
			_, maskBody, _ := stripContainerPrefix(masked[i], false)
			rawCells := splitMDTableRow(rawBody)
			maskCells := splitMDTableRow(maskBody)
			for ci := 0; ci < len(rawCells) && ci < len(maskCells); ci++ {
				if rawCells[ci] == maskCells[ci] {
					continue
				}
				tok := strings.TrimSpace(rawCells[ci])
				if tok == "" || seenTok[tok] {
					continue
				}
				seenTok[tok] = true
				if !strings.Contains(val, tok) {
					// Already redacted in an earlier pass (e.g. a `\n`-delimited table in the same scalar).
					continue
				}
				if len(tok) >= 3 {
					tokens = append(tokens, tok)
				} else {
					allScrubbed = false
				}
			}
		}
		if allScrubbed && len(tokens) <= 64 {
			if len(tokens) > 0 {
				mask := make([]bool, len(val))
				for _, tok := range tokens {
					for off := 0; off < len(val); {
						idx := strings.Index(val[off:], tok)
						if idx < 0 {
							break
						}
						start := off + idx
						for p := start; p < start+len(tok); p++ {
							mask[p] = true
						}
						off = start + 1
					}
				}
				var b strings.Builder
				b.Grow(len(val))
				for p := 0; p < len(val); {
					if mask[p] {
						b.WriteString("[REDACTED]")
						for p < len(val) && mask[p] {
							p++
						}
					} else {
						start := p
						for p < len(val) && !mask[p] {
							p++
						}
						b.WriteString(val[start:p])
					}
				}
				return b.String()
			}
			return val
		}
	}
	safeMasked := sanitizeLines(masked)
	if yamlScalarStyle(n.Style) == yaml.LiteralStyle || containsAnyLineBreak(val) {
		return strings.Join(safeMasked, "\n")
	}
	parts := make([]string, 0, len(safeMasked))
	for _, ln := range safeMasked {
		if t := strings.TrimSpace(ln); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, " ")
}

func isOpeningFence(line string) bool {
	m := getMDFenceRe().FindStringSubmatch(line)
	return m != nil && (m[1][0] != '`' || !strings.ContainsRune(m[2], '`'))
}

func parseMarkdownFrontmatter(raw string, lineOffset int, relPath string) (map[string]any, []RawClaim, bool) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil || len(doc.Content) == 0 {
		return nil, nil, false
	}
	docRawLines := splitAllLineBreaks(raw)
	colCur := &yamlColCursor{lineIdx: -1, indentLineIdx: -1}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode || len(root.Content) < 2 {
		return nil, nil, false
	}
	fm := map[string]any{}
	seenFMKeys := map[string]bool{}
	evidenceInvalid := false
	isEvidenceKey := func(k string) bool {
		switch strings.ToLower(k) {
		case "evidence", "evidence_hashes", "evidence_paths", "fix_ref":
			return true
		}
		return false
	}
	isCanonicalFrontmatterMetaKey := func(k string) bool {
		switch k {
		case "id", "kind", "status", "scope", "title", "error_signatures", "superseded_by":
			return true
		}
		return false
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		kNode, vNode := root.Content[i], root.Content[i+1]
		// Reject YAML alias keys, non-scalar keys, and merge keys (<< / !!merge) fail-closed
		// so aliased or merged keys can never smuggle or bypass evidence_hashes pinning validation.
		if kNode.Kind == yaml.AliasNode || kNode.Tag == "!!merge" || strings.TrimSpace(kNode.Value) == "<<" {
			evidenceInvalid = true
			continue
		}
		key := strings.TrimSpace(kNode.Value)
		if key == "" {
			continue
		}
		lowKey := strings.ToLower(key)
		if security.ContainsSecret(key) {
			if isEvidenceKey(lowKey) {
				evidenceInvalid = true
			}
			continue
		}
		if seenFMKeys[lowKey] {
			if isEvidenceKey(lowKey) {
				evidenceInvalid = true
				continue
			}
			if lowKey != "status" {
				continue
			}
		}
		seenFMKeys[lowKey] = true
		if isEvidenceKey(lowKey) && yamlNodeHasAliasOrDupKey(vNode) {
			evidenceInvalid = true
			continue
		}
		if vNode.Kind == yaml.AliasNode {
			if lowKey == "status" {
				target := vNode.Alias
				for depth := 0; target != nil && target.Kind == yaml.AliasNode && depth < 4; depth++ {
					target = target.Alias
				}
				if target != nil && target.Kind == yaml.ScalarNode {
					vNode = target
				} else {
					continue
				}
			} else {
				continue
			}
		}
		if v, ok, dropped := yamlNodeToSafeValue(key, vNode, docRawLines, colCur); ok {
			if isEvidenceKey(lowKey) && (dropped || v == nil) {
				// Fail closed if any evidence field is explicitly null or had an entry stripped
				// by the secret/malformed filter so pinning can never be silently skipped.
				evidenceInvalid = true
			} else if isEvidenceKey(lowKey) {
				// Store evidence metadata under canonical lowercase keys regardless of YAML key casing
				// (e.g. Evidence_Hashes -> evidence_hashes) so index sync and recall always enforce it.
				fm[lowKey] = v
			} else if isCanonicalFrontmatterMetaKey(lowKey) {
				if lowKey == "status" {
					curCanon := CanonicalStatus(fmt.Sprint(v))
					if fm["status"] == nil {
						if curCanon != "" {
							fm["status"] = curCanon
						} else {
							fm["status"] = v
						}
					} else {
						prevCanon := CanonicalStatus(fmt.Sprint(fm["status"]))
						if StatusConflictSeverity(curCanon) > StatusConflictSeverity(prevCanon) {
							fm["status"] = curCanon
						}
					}
				} else {
					fm[lowKey] = v
				}
			} else {
				fm[key] = v
			}
		} else if isEvidenceKey(lowKey) {
			evidenceInvalid = true
		}
	}
	// Apply the fail-closed sentinel AFTER scanning all frontmatter keys so a subsequent
	// valid or empty evidence_hashes entry can never overwrite an earlier invalid evidence field.
	if evidenceInvalid {
		fm["evidence_hashes"] = "__invalid_yaml__"
	}
	entity := fileStem(relPath)
	if id, ok := fm["id"]; ok && strings.TrimSpace(fmt.Sprint(id)) != "" {
		entity = strings.TrimSpace(fmt.Sprint(id))
	}
	scope := inferScope(relPath)
	if s, ok := fm["scope"].(string); ok && strings.TrimSpace(s) != "" {
		scope = strings.TrimSpace(s)
	}
	seen := map[string]bool{}
	var claims []RawClaim
	for i := 0; i+1 < len(root.Content); i += 2 {
		kNode, vNode := root.Content[i], root.Content[i+1]
		if vNode.Kind != yaml.ScalarNode || vNode.Tag == "!!null" {
			continue
		}
		key := strings.TrimSpace(kNode.Value)
		if key == "" || seen[key] || key == "scope" || key == "id" || key == "title" {
			continue
		}
		// Always read the already-sanitized Frontmatter value (never raw vNode.Value) so
		// table/folded/fallback redactions protect structured RawClaims identically to Frontmatter.
		lowKey := strings.ToLower(key)
		fmVal, ok := fm[key]
		if !ok && isEvidenceKey(lowKey) {
			fmVal, ok = fm[lowKey]
		}
		if !ok || fmVal == nil {
			continue
		}
		val := strings.TrimSpace(fmt.Sprint(fmVal))
		if val == "" || len(val) > 120 || containsAnyLineBreak(val) ||
			strings.Contains(val, "[REDACTED]") || isSecretValue(key, val, key+": "+val) {
			continue
		}
		seen[key] = true
		v, u := splitValueUnit(val)
		ln := lineOffset + vNode.Line - 1
		claims = append(claims, RawClaim{Entity: entity, Attribute: key, Scope: scope, ValueRaw: v, UnitRaw: u, SourceKind: "structured", LineStart: ln, LineEnd: ln})
	}
	return fm, claims, true
}

func yamlNodeHasAliasOrDupKey(n *yaml.Node) bool {
	if n == nil {
		return false
	}
	if n.Kind == yaml.AliasNode {
		return true
	}
	if n.Kind == yaml.MappingNode {
		seen := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			kn := n.Content[i]
			if kn.Kind == yaml.AliasNode || kn.Tag == "!!merge" || kn.Value == "<<" || yamlNodeHasAliasOrDupKey(kn) {
				return true
			}
			k := kn.Value
			if seen[k] {
				return true
			}
			seen[k] = true
			if yamlNodeHasAliasOrDupKey(n.Content[i+1]) {
				return true
			}
		}
		return false
	}
	for _, c := range n.Content {
		if yamlNodeHasAliasOrDupKey(c) {
			return true
		}
	}
	return false
}

func yamlNodeToSafeValue(key string, n *yaml.Node, rawLines []string, colCur *yamlColCursor) (any, bool, bool) {
	if n == nil || n.Kind == yaml.AliasNode {
		return nil, false, false
	}
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Tag == "!!null" {
			return nil, true, false
		}
		if isSecretValue(key, n.Value, key+": "+n.Value) {
			return nil, false, true
		}
		switch n.Tag {
		case "!!int":
			if iv, err := strconv.Atoi(n.Value); err == nil {
				return iv, true, false
			}
		case "!!bool":
			if bv, err := strconv.ParseBool(n.Value); err == nil {
				return bv, true, false
			}
		case "!!float":
			if fv, err := strconv.ParseFloat(n.Value, 64); err == nil {
				return fv, true, false
			}
		}
		val := n.Value
		if strings.Contains(val, "|") {
			if containsAnyLineBreak(val) {
				sep := "\n"
				if !strings.ContainsRune(val, '\n') && strings.ContainsRune(val, '\r') {
					sep = "\r"
				}
				masked, didRedact := sanitizeMarkdownTableLinesChanged(splitAllLineBreaks(val))
				if didRedact {
					val = strings.Join(masked, sep)
				}
			}
			// Always run folded-table + raw-node-line sanitization on non-literal scalars
			// (FoldedStyle, DoubleQuotedStyle, SingleQuotedStyle, plain) even if an earlier `\n`
			// table in the same scalar was already redacted, so mixed folded+literal scalars never leak.
			if yamlScalarStyle(n.Style) != yaml.LiteralStyle {
				val = sanitizeFoldedMarkdownTables(val)
				val = scrubYAMLScalarRawTable(n, val, rawLines, colCur)
			}
		}
		return val, true, false
	case yaml.SequenceNode:
		out := make([]any, 0, len(n.Content))
		anyDropped := false
		for _, c := range n.Content {
			v, ok, dropped := yamlNodeToSafeValue(key, c, rawLines, colCur)
			if dropped || !ok {
				anyDropped = true
			}
			if ok {
				out = append(out, v)
			}
		}
		return out, true, anyDropped
	case yaml.MappingNode:
		m := map[string]any{}
		anyDropped := false
		for i := 0; i+1 < len(n.Content); i += 2 {
			kn := n.Content[i]
			ck := kn.Value
			if kn.Kind != yaml.ScalarNode || kn.Tag == "!!null" || ck == "" {
				anyDropped = true
				continue
			}
			if security.ContainsSecret(ck) {
				anyDropped = true
				continue
			}
			v, ok, dropped := yamlNodeToSafeValue(ck, n.Content[i+1], rawLines, colCur)
			if dropped || !ok {
				anyDropped = true
			}
			if ok {
				m[ck] = v
			}
		}
		return m, true, anyDropped
	}
	return nil, false, false
}

func splitMDTableRow(line string) []string {
	s := strings.TrimSpace(line)
	if strings.HasPrefix(s, "|") {
		s = s[1:]
	}
	if strings.HasSuffix(s, "|") {
		bs := 0
		for i := len(s) - 2; i >= 0 && s[i] == '\\'; i-- {
			bs++
		}
		if bs%2 == 0 {
			s = s[:len(s)-1]
		}
	}
	var parts []string
	start, bs := 0, 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' {
			bs++
			continue
		}
		if s[i] == '|' && bs%2 == 0 {
			parts = append(parts, strings.TrimSpace(s[start:i]))
			start = i + 1
		}
		bs = 0
	}
	parts = append(parts, strings.TrimSpace(s[start:]))
	return parts
}

func pushHeading(stack []headingEntry, lvl int, title string) []headingEntry {
	for len(stack) > 0 && stack[len(stack)-1].level >= lvl {
		stack = stack[:len(stack)-1]
	}
	return append(stack, headingEntry{level: lvl, title: sanitizeTextBlock(strings.TrimSpace(title))})
}

func joinHeadingStack(stack []headingEntry) string {
	parts := make([]string, len(stack))
	for i, h := range stack {
		parts[i] = h.title
	}
	return sanitizeTextBlock(strings.Join(parts, " > "))
}
