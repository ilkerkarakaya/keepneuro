package extract

import "strings"

// ParseMADRStatus parses MADR / Nygard ADR status metadata from raw Markdown content
// using a single-pass CommonMark-compliant block state machine (§2.2 tab stops,
// §4.2 ATX headings, §4.4 indented code blocks, §4.5 fenced code blocks,
// §4.6 Type-2 HTML comments, and §6.6 inline HTML comments respecting backtick spans).
//
// It returns one of the canonical lowercase status values ("accepted", "proposed",
// "deprecated", "superseded", "draft", "rejected"), the first H1 title (if any within
// the top 35 content lines), and found=true when a valid status was located.
// Fail-closed precedence: if any status entry declares "superseded", "deprecated",
// or "rejected", it always overrides any earlier "accepted"/"proposed"/"draft" entry.
func ParseMADRStatus(content string) (status, title string, found bool) {
	clean := strings.TrimPrefix(content, "\xef\xbb\xbf")
	norm := strings.ReplaceAll(strings.ReplaceAll(clean, "\r\n", "\n"), "\r", "\n")
	return ParseMADRStatusLines(strings.Split(norm, "\n"))
}

// CanonicalStatus extracts the canonical lowercase status keyword from raw YAML or MADR
// status values (e.g. "Superseded by ADR-999" -> "superseded", "[Deprecated](v2.md)" -> "deprecated",
// "Accepted" -> "accepted"). Unknown non-empty values are returned lowercased and trimmed.
func CanonicalStatus(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	tok := extractMADRStatusTokenSingle(trimmed)
	switch tok {
	case "superseded", "deprecated", "rejected", "accepted", "active", "proposed", "draft":
		return tok
	}
	return strings.ToLower(trimmed)
}

// IsInactiveStatus reports whether raw resolves to an inactive/retired status ("superseded" or "deprecated").
func IsInactiveStatus(raw string) bool {
	st := CanonicalStatus(raw)
	return st == "superseded" || st == "deprecated"
}

// StatusConflictSeverity ranks statuses on a monotonic fail-closed lattice for resolving
// duplicate or conflicting YAML/body status declarations:
//   3 = retired ("superseded", "deprecated")
//   2 = non-active ("rejected", "draft", "proposed")
//   1 = active ("accepted", "active")
//   0 = empty / unknown
func StatusConflictSeverity(raw string) int {
	switch CanonicalStatus(raw) {
	case "superseded", "deprecated":
		return 3
	case "rejected", "draft", "proposed":
		return 2
	case "accepted", "active":
		return 1
	default:
		return 0
	}
}

// ParseMADRStatusLines runs ParseMADRStatus over pre-split Markdown lines (without YAML frontmatter),
// reusing the full CommonMark mdFenceTracker state machine (blockquotes, nested lists, fenced code
// blocks inside containers, tab-expanded indented code blocks, and HTML blocks Types 1..7).
func ParseMADRStatusLines(lines []string) (status, title string, found bool) {
	fences := mdFenceTracker{prevBlankOrBlock: true}
	inInlineHTMLComment := false
	inStatusSection := false
	contentLineNo := 0

	recordStatus := func(cand string) {
		switch cand {
		case "accepted", "proposed", "deprecated", "superseded", "draft", "rejected":
			// Retired statuses ("superseded", "deprecated") are sticky so a subsequent
			// "rejected"/"draft"/"accepted" entry can never unmask a superseded ADR.
			if status == "superseded" || status == "deprecated" {
				return
			}
			if cand == "superseded" || cand == "deprecated" {
				status = cand
				found = true
				return
			}
			if status == "rejected" {
				return
			}
			status = cand
			found = true
		}
	}

	for i := 0; i < len(lines); i++ {
		rawLine := lines[i]
		wasHTMLBlock := fences.htmlBlockType
		lineBody, lineDepth, _, isSpecial := fences.step(rawLine)
		if fences.inFence || fences.inIndentedCode || fences.htmlBlockType != 0 {
			continue
		}
		if isSpecial {
			if wasHTMLBlock == 2 && strings.Contains(lineBody, "-->") {
				vis, _, nextInline := consumeMADRHTMLCommentLine(lineBody, true, false)
				inInlineHTMLComment = nextInline
				if vis == "" {
					continue
				}
				lineBody = vis
			} else if wasHTMLBlock == 0 && strings.Contains(lineBody, "<!--") && strings.Contains(lineBody, "-->") {
				vis, _, nextInline := consumeMADRHTMLCommentLine(lineBody, false, false)
				inInlineHTMLComment = nextInline
				if vis == "" {
					continue
				}
				lineBody = vis
			} else {
				continue
			}
		}
		trimmed := strings.TrimSpace(lineBody)
		if trimmed == "" {
			inInlineHTMLComment = false
			continue
		}
		if inInlineHTMLComment || strings.Contains(trimmed, "<!--") {
			var inBlk bool
			trimmed, inBlk, inInlineHTMLComment = consumeMADRHTMLCommentLine(trimmed, false, inInlineHTMLComment)
			if inBlk {
				inInlineHTMLComment = true
			}
			if trimmed == "" {
				continue
			}
		}

		// CommonMark §4.3 Setext H1 (`===`) / H2 (`---`) heading lookahead BEFORE parsing line `i`
		// as status text so headings like `Accepted risks\n--------------` close `inStatusSection`
		// without ever promoting an earlier `Proposed` status to `accepted`.
		if lineDepth == 0 && !inInlineHTMLComment && isPlainMADRParagraphLine(rawLine, trimmed) {
			if endIdx, headingText, isH1, ok := matchSetextHeadingAhead(lines, i, trimmed, &fences); ok {
				contentLineNo++
				if strings.EqualFold(strings.Trim(headingText, "*_ "), "status") {
					inStatusSection = true
				} else {
					inStatusSection = false
					if isH1 && title == "" && contentLineNo <= 35 {
						title = headingText
					}
				}
				i = endIdx
				fences.prevBlankOrBlock = true
				continue
			}
		}

		contentLineNo++
		if lineDepth == 0 && title == "" && contentLineNo <= 35 && (strings.HasPrefix(trimmed, "# ") || strings.HasPrefix(trimmed, "#\t")) {
			title = strings.TrimSpace(trimmed[2:])
		}
		if inStatusSection {
			if lineDepth == 0 && isMADRATXHeading(trimmed) {
				inStatusSection = false
			} else {
				// Ignore blockquoted examples (`> Status: Accepted`) even inside `## Status`.
				if lineDepth == 0 {
					recordStatus(extractMADRStatusToken(trimmed))
				}
				continue
			}
		}
		if lineDepth == 0 {
			if cand := extractLabeledMADRStatus(trimmed); cand != "" {
				recordStatus(cand)
			}
			if isMADRStatusHeading(trimmed) {
				inStatusSection = true
			}
		}
	}
	return status, title, found
}

func matchSetextHeadingAhead(lines []string, start int, firstTrimmed string, curFences *mdFenceTracker) (underlineIdx int, headingText string, isH1 bool, ok bool) {
	// CommonMark §4.3 + §4.6 lookahead using a cloned mdFenceTracker so any paragraph-interrupting
	// block (HTML blocks Types 1..6 such as `<pre>`/`<div>`/`<!--`, fenced code blocks, indented
	// code blocks, blockquotes, lists, ATX headings, thematic breaks, or unclosed inline HTML
	// comments) immediately aborts the Setext probe without swallowing HTML/code block openers.
	const maxHeadingLines = 32
	probe := curFences.clone()
	parts := []string{firstTrimmed}
	for j := start + 1; j < len(lines) && j <= start+maxHeadingLines; j++ {
		nextRaw := lines[j]
		if isMADRSetextUnderline(nextRaw) {
			t := strings.TrimSpace(nextRaw)
			return j, strings.Join(parts, " "), len(t) > 0 && t[0] == '=', true
		}
		nextBody, nextDepth, _, nextSpecial := probe.step(nextRaw)
		if probe.inFence || probe.inIndentedCode || probe.htmlBlockType != 0 || nextSpecial || nextDepth != 0 {
			return 0, "", false, false
		}
		nextTrim := strings.TrimSpace(nextBody)
		if nextTrim == "" || !isPlainMADRParagraphLine(nextRaw, nextTrim) {
			return 0, "", false, false
		}
		if strings.Contains(nextTrim, "<!--") {
			vis, inBlk, inInl := consumeMADRHTMLCommentLine(nextTrim, false, false)
			if inBlk || inInl || vis == "" {
				return 0, "", false, false
			}
			nextTrim = vis
		}
		parts = append(parts, nextTrim)
	}
	return 0, "", false, false
}

func findMADRMatchingBackticks(s string, start, k int) int {
	for i := start; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == '`' {
			j++
		}
		if j-i == k {
			return j
		}
		i = j
	}
	return -1
}

func consumeMADRHTMLCommentLine(line string, inBlock, inInline bool) (visible string, nextBlock, nextInline bool) {
	cur := line
	if inBlock {
		end := strings.Index(cur, "-->")
		if end < 0 {
			return "", true, false
		}
		cur = cur[end+3:]
	} else if inInline {
		if strings.TrimSpace(cur) == "" {
			return "", false, false
		}
		end := strings.Index(cur, "-->")
		if end < 0 {
			return "", false, true
		}
		cur = cur[end+3:]
	}
	var b strings.Builder
	hasVisible := false
	for i := 0; i < len(cur); {
		if cur[i] == '`' {
			j := i
			for j < len(cur) && cur[j] == '`' {
				j++
			}
			k := j - i
			if closeEnd := findMADRMatchingBackticks(cur, j, k); closeEnd >= 0 {
				b.WriteString(cur[i:closeEnd])
				hasVisible = true
				i = closeEnd
				continue
			}
			b.WriteString(cur[i:j])
			hasVisible = true
			i = j
			continue
		}
		if strings.HasPrefix(cur[i:], "<!--") {
			end := strings.Index(cur[i+2:], "-->")
			if end < 0 {
				if !hasVisible {
					return "", true, false
				}
				return strings.TrimSpace(b.String()), false, true
			}
			if hasVisible {
				b.WriteByte(' ')
			}
			i = i + 2 + end + 3
			continue
		}
		ch := cur[i]
		b.WriteByte(ch)
		if ch != ' ' && ch != '\t' && ch != '\r' && ch != '\n' {
			hasVisible = true
		}
		i++
	}
	return strings.TrimSpace(b.String()), false, false
}

func isMADRATXHeading(trimmed string) bool {
	n := 0
	for n < len(trimmed) && n < 6 && trimmed[n] == '#' {
		n++
	}
	if n == 0 {
		return false
	}
	return n == len(trimmed) || trimmed[n] == ' ' || trimmed[n] == '\t'
}

func isMADRSetextUnderline(rawLine string) bool {
	// CommonMark §4.3: 0..3 leading spaces, 1+ '=' or 1+ '-' (all identical), optional trailing spaces/tabs.
	cols := 0
	i := 0
	for i < len(rawLine) && (rawLine[i] == ' ' || rawLine[i] == '\t') {
		if rawLine[i] == ' ' {
			cols++
		} else {
			cols += 4 - (cols % 4)
		}
		i++
	}
	if cols >= 4 || i >= len(rawLine) {
		return false
	}
	ch := rawLine[i]
	if ch != '=' && ch != '-' {
		return false
	}
	for i < len(rawLine) && rawLine[i] == ch {
		i++
	}
	for i < len(rawLine) {
		if rawLine[i] != ' ' && rawLine[i] != '\t' && rawLine[i] != '\r' {
			return false
		}
		i++
	}
	return true
}

func isPlainMADRParagraphLine(rawLine, trimmed string) bool {
	if trimmed == "" || isMADRATXHeading(trimmed) {
		return false
	}
	cur := mdLineCursor{s: rawLine}
	if isThematicBreakAt(cur) || detectHTMLBlockTypeAt(cur, false) != 0 {
		return false
	}
	if _, _, ok := matchFenceAt(cur); ok {
		return false
	}
	rawTrim := strings.TrimLeft(rawLine, " \t")
	if rawTrim == "" {
		return false
	}
	// Exclude blockquotes, unordered list items, ordered list items, and thematic breaks.
	if rawTrim[0] == '>' {
		return false
	}
	if (rawTrim[0] == '-' || rawTrim[0] == '*' || rawTrim[0] == '+') && len(rawTrim) > 1 && (rawTrim[1] == ' ' || rawTrim[1] == '\t') {
		return false
	}
	if rawTrim[0] >= '0' && rawTrim[0] <= '9' {
		d := 0
		for d < len(rawTrim) && d < 9 && rawTrim[d] >= '0' && rawTrim[d] <= '9' {
			d++
		}
		if d < len(rawTrim)-1 && (rawTrim[d] == '.' || rawTrim[d] == ')') && (rawTrim[d+1] == ' ' || rawTrim[d+1] == '\t') {
			return false
		}
	}
	return true
}

func isMADRStatusHeading(trimmed string) bool {
	// Support ATX H2 (`## Status`) and H3 (`### Status`) with optional CommonMark closing '#' sequence.
	n := 0
	for n < len(trimmed) && n < 4 && trimmed[n] == '#' {
		n++
	}
	if n != 2 && n != 3 {
		return false
	}
	rest := trimmed[n:]
	if rest == "" || (rest[0] != ' ' && rest[0] != '\t') {
		return false
	}
	rest = strings.TrimSpace(rest)
	if idx := strings.LastIndexAny(rest, " \t"); idx >= 0 {
		tail := strings.TrimSpace(rest[idx+1:])
		if tail != "" && strings.Trim(tail, "#") == "" {
			rest = strings.TrimSpace(rest[:idx])
		}
	}
	return strings.EqualFold(rest, "status")
}

func stripMADRListPrefix(line string) string {
	// Do NOT strip leading backticks so inline code spans like `` `status: superseded` `` in prose
	// are never misread as document status declarations.
	s := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "-*+> "))
	if len(s) >= 3 && s[0] >= '0' && s[0] <= '9' {
		d := 0
		for d < len(s) && d < 3 && s[d] >= '0' && s[d] <= '9' {
			d++
		}
		if d < len(s)-1 && (s[d] == '.' || s[d] == ')') && (s[d+1] == ' ' || s[d+1] == '\t') {
			s = strings.TrimSpace(s[d+2:])
		}
	}
	return s
}

func stripMADRDatePrefix(s string) string {
	cur := strings.TrimSpace(s)
	if cur == "" {
		return cur
	}
	openIdx := 0
	for openIdx < len(cur) && (cur[openIdx] == '[' || cur[openIdx] == '(' || cur[openIdx] == '*' || cur[openIdx] == '_' || cur[openIdx] == '`') {
		openIdx++
	}
	rest := cur[openIdx:]
	if len(rest) < 7 || rest[0] < '0' || rest[0] > '9' {
		return cur
	}
	j := 0
	for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
		j++
	}
	if (j != 4 && j != 2 && j != 1) || j >= len(rest) || (rest[j] != '-' && rest[j] != '/' && rest[j] != '.') {
		return cur
	}
	sep := rest[j]
	k := j + 1
	d2 := 0
	for k < len(rest) && rest[k] >= '0' && rest[k] <= '9' {
		k++
		d2++
	}
	if d2 < 1 || d2 > 2 {
		return cur
	}
	if k < len(rest) && rest[k] == sep {
		k++
		d3 := 0
		for k < len(rest) && rest[k] >= '0' && rest[k] <= '9' {
			k++
			d3++
		}
		if d3 < 1 || d3 > 4 {
			return cur
		}
	} else if j != 4 {
		return cur
	}
	if k < len(rest) && (rest[k] == 'T' || rest[k] == 't') {
		for k < len(rest) && rest[k] != ' ' && rest[k] != '\t' && rest[k] != ']' && rest[k] != ')' {
			k++
		}
	}
	after := rest[k:]
	sawDelim := false
	for len(after) > 0 {
		switch {
		case strings.HasPrefix(after, "]("):
			depth := 1
			pos := 2
			for pos < len(after) && depth > 0 {
				if after[pos] == '(' {
					depth++
				} else if after[pos] == ')' {
					depth--
				}
				pos++
			}
			if depth != 0 {
				goto doneDate
			}
			after = after[pos:]
		case strings.HasPrefix(after, "]["):
			closeBracket := strings.IndexByte(after[2:], ']')
			if closeBracket < 0 {
				goto doneDate
			}
			after = after[2+closeBracket+1:]
		case after[0] == ' ' || after[0] == '\t' || after[0] == ':' || after[0] == '-' || after[0] == '|':
			sawDelim = true
			after = after[1:]
		case strings.HasPrefix(after, "\u2013") || strings.HasPrefix(after, "\u2014"):
			sawDelim = true
			after = after[3:]
		case after[0] == ']' || after[0] == ')' || after[0] == '*' || after[0] == '_' || after[0] == '`':
			after = after[1:]
		default:
			goto doneDate
		}
	}
doneDate:
	if !sawDelim {
		return cur
	}
	return strings.TrimSpace(after)
}

func stripMADRStatusLabelPrefix(s string) (string, bool) {
	colon := strings.IndexByte(s, ':')
	if colon <= 0 {
		return s, false
	}
	label := strings.ToLower(strings.Trim(strings.TrimSpace(s[:colon]), "*_ "))
	if label == "status" || label == "current status" || strings.HasPrefix(label, "status ") || strings.HasPrefix(label, "status(") {
		return strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(s[colon+1:]), "*_` \t")), true
	}
	return s, false
}

func extractLabeledMADRStatus(line string) string {
	s := stripMADRDatePrefix(stripMADRListPrefix(line))
	val, ok := stripMADRStatusLabelPrefix(s)
	if !ok {
		return ""
	}
	return extractMADRStatusTokenSingle(val)
}

func extractMADRStatusTokenSingle(line string) string {
	s := stripMADRListPrefix(line)
	s = stripMADRDatePrefix(s)
	if stripped, ok := stripMADRStatusLabelPrefix(s); ok {
		s = stripped
	}
	s = stripMADRDatePrefix(s)
	s = strings.TrimSpace(strings.TrimLeft(s, "*_` \t"))
	if strings.HasPrefix(s, "[") {
		if closeIdx := strings.IndexByte(s, ']'); closeIdx > 1 {
			s = strings.TrimSpace(strings.TrimLeft(s[1:closeIdx], "*_` \t"))
		}
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	tok := fields[0]
	if idx := strings.Index(tok, "]("); idx > 0 {
		tok = tok[:idx]
	} else if idx := strings.Index(tok, "]["); idx > 0 {
		tok = tok[:idx]
	}
	tok = strings.ToLower(strings.Trim(tok, ".,:;*_`[]()"))
	if strings.HasPrefix(tok, "superseded-") {
		return "superseded"
	}
	if strings.HasPrefix(tok, "deprecated-") {
		return "deprecated"
	}
	return tok
}

func extractMADRStatusToken(line string) string {
	trimmed := strings.TrimSpace(line)
	if strings.Contains(trimmed, "|") {
		best := ""
		bestSev := 0
		for _, cell := range splitMDTableRow(trimmed) {
			c := strings.TrimSpace(cell)
			if c == "" || strings.Trim(c, "-: ") == "" {
				continue
			}
			cand := extractMADRStatusTokenSingle(c)
			switch cand {
			case "superseded", "deprecated":
				return cand
			case "rejected", "accepted", "proposed", "draft":
				if sev := StatusConflictSeverity(cand); sev > bestSev {
					best = cand
					bestSev = sev
				}
			}
		}
		return best
	}
	return extractMADRStatusTokenSingle(trimmed)
}
