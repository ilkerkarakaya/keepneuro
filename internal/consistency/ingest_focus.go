package consistency

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
	"github.com/ilkerkarakaya/keepneuro/internal/lazy"
)

// A focused run reads about a subject instead of whole documents. kn collects
// the lines of all documents that concern the subject, so the assistant can
// compare sources without reading them completely. What a package leaves out
// stays searchable with kn recall.

// Subject is something that a wiki page can be about.
type Subject struct {
	Name  string
	Terms []string // any of them marks a line. Matching ignores case.
	Docs  []string // instead of terms: the documents of a folder
}

const (
	subjectTokens    = 4000 // of one package
	focusShare       = 5    // a focused run takes at most a fifth of a complete one
	minSubjectTokens = 1200
	maxDisagreements = 8
)

// span is a run of lines of one source.
type span struct {
	Source int `json:"s"`
	From   int `json:"f"`
	To     int `json:"t"`
}

type runSubject struct {
	Name  string            `json:"name"`
	Spans []span            `json:"spans"`
	Notes []string          `json:"notes,omitempty"` // possible disagreements
	Docs  map[string]string `json:"docs"`            // fingerprint of what each document says about it
}

var (
	limitWordRe = lazy.Regexp(`(?i)\b(?:max(?:imum)?|min(?:imum)?|typ(?:ical)?|absolute|limit|rated|must|shall|never|only|not|warning|caution|error|fail\w*|risk\w*|required|recommend\w*|because|instead|TODO|open)\b|(?:^|[^\p{L}])(?:azami|asgari|mutlak|sınır|zorunlu|asla|yalnız|değil|uyarı|dikkat|hata|risk|eksik|öner\w*|çünkü|yerine|uyuşmaz\w*|çeliş\w*|açık|karar)`)
	numberSeqRe = lazy.Regexp(`\d+(?:[.,]\d+)?`)
	// Sections of a datasheet that hold the limits. A new numbered title ends them.
	keySectionRe = lazy.Regexp(`absolute\s+maximum|recommended\s+operating|operating\s+conditions|electrical\s+characteristics|mutlak\s+(?:maksimum|azami)|çalışma\s+koşul|elektriksel\s+özellik`)
	topSectionRe = lazy.Regexp(`absolute\s+maximum|operating\s+conditions|mutlak|çalışma\s+koşul`)
	pdfTitleRe   = lazy.Regexp(`^\d{1,2}(?:\.\d{1,2}){0,3}\.?\s+\p{Lu}[^.]{2,70}$`)
	// Numbers that count nothing: of a title, a list entry, a footnote or a figure.
	labelNumberRe = lazy.Regexp(`(?i)^\s*\(?\d{1,2}[.)]\s|^\s*\d{1,2}(?:\.\d{1,2}){1,3}\.?\s+\p{L}{3}|\(\d{1,2}\)|\b(?:table|figure|fig\.?|section|note|page|rev\.?|tablo|şekil|bölüm|sayfa)\s*\d+(?:\.\d+)*`)
	numberRe      = lazy.Regexp(`(?:^|[^\p{L}\d_.,-])[-+±]?\d+(?:[.,]\d+)?`)
	contentsRe    = lazy.Regexp(`(?:\.\s?){3,}\s*\d+\s*$`) // a line of a table of contents
	tableTitleRe  = lazy.Regexp(`^(?:Table|TABLE|Tablo)\s+\d+(?:[-.]\d+)*[.:]?\s+\p{Lu}`)
	drawnRe       = lazy.Regexp(`[│┃┤├┬┴┼─━═║╔╗╚╝┌┐└┘▼▲►◄]`)
)

// saysSomething rejects lines that are no use without their surroundings, such
// as the axis of a chart ("V 1.5V 6V") or a drawn box.
func saysSomething(text string) bool {
	if drawnRe().MatchString(text) && len(extract.Quantities(text)) == 0 {
		return false
	}
	for _, w := range labelWordRe().FindAllString(text, -1) {
		if len([]rune(w)) >= 3 && !linkWords[foldLine(w)] && !extract.IsUnit(w) {
			return true
		}
	}
	return false
}

// numbersIn counts the numbers of a line that can be values.
func numbersIn(text string) int {
	if !strings.ContainsAny(text, "0123456789") {
		return 0
	}
	return len(numberRe().FindAllString(labelNumberRe().ReplaceAllString(text, " "), -1))
}

// onlyNumbers recognizes a cell that stands alone, or a tick of a chart axis.
func onlyNumbers(text string) bool {
	return !strings.ContainsFunc(text, unicode.IsLetter) && strings.ContainsAny(text, "0123456789")
}

func startsWithPart(text string) bool {
	w, _, _ := strings.Cut(strings.TrimLeft(text, "|*_ "), " ")
	return strings.ContainsAny(w, "0123456789") && extract.IsPartName(w) && numbersIn(text) > 0
}

func foldLine(s string) string { return strings.ToLower(s) }

// mentionsTerm finds a term as a whole word or as the start of a longer code,
// so LM5164 also marks LM5164DDAR.
func mentionsTerm(folded string, terms []string) bool {
	for _, t := range terms {
		for from := 0; ; {
			i := strings.Index(folded[from:], t)
			if i < 0 {
				break
			}
			i += from
			if i == 0 || !isWordByte(folded[i-1]) {
				return true
			}
			from = i + len(t)
		}
	}
	return false
}

func isWordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 0x80
}

type focusLine struct {
	source, at int
	score      float64
	values     []string
	named      bool // the line states a number and names the subject or stands in a key section
	hit        bool
	used       bool
}

const (
	maxOwnDocs    = 16 // documents about the subject
	maxSideDocs   = 10 // documents that only mention it
	documentTitle = 40 // bytes around a path in a package
	lineTitle     = 14 // bytes of a line range
)

// focusSubject chooses the lines about a subject. It takes the line that adds
// most for its length, again and again: values that are not in the package
// yet, limits and conditions, and the name itself. The order is stable, so the
// same documents always give the same package.
//
// limits raises the weight of numbers below titles such as "Absolute Maximum
// Ratings" or next to the name. A digest needs them more than a package that
// is compared.
func focusSubject(sub Subject, sources []runSource, lines [][]streamLine, limit int, limits float64) runSubject {
	out := runSubject{Name: sub.Name, Docs: map[string]string{}}
	terms := make([]string, 0, len(sub.Terms))
	for _, t := range sub.Terms {
		if t = foldLine(strings.TrimSpace(t)); t != "" {
			terms = append(terms, t)
		}
	}
	digest := limits > 1
	out.Notes = disagreements(terms, sources, lines)
	limit -= textTokens(len(strings.Join(out.Notes, "\n- "))+160) + len(sub.Name)/3 // the head of the package
	chosen := map[string]bool{}
	for _, d := range sub.Docs {
		chosen[d] = true
	}
	var own, side [][]*focusLine
	inDocs := map[string]int{} // how many documents state a value
	for i, src := range sources {
		if src.SameAs != "" {
			continue
		}
		low := foldLine(src.Path)
		mine := chosen[src.Path] || mentionsTerm(low, terms) || mentionsTerm(strings.ReplaceAll(low, "_", " "), terms)
		count := map[string]int{}
		for _, l := range lines[i] {
			count[l.text]++
		}
		var found []*focusLine
		var about strings.Builder
		title := false // the current section is about the subject
		stated := map[string]bool{}
		for n, l := range lines[i] {
			if strings.TrimSpace(l.text) == "" {
				continue
			}
			hit := mentionsTerm(l.low, terms)
			if strings.HasPrefix(l.text, "#") {
				title = hit
			} else if !title && l.in != "" && (n == 0 || lines[i][n-1].in != l.in) {
				title = mentionsTerm(foldLine(l.in), terms)
			}
			if !hit && !mine && !title {
				continue
			}
			if hit || title {
				about.WriteString(l.text + "\n")
			}
			if !hit && len(terms) > 0 && startsWithPart(l.text) && len(extract.Quantities(l.text)) == 0 {
				continue // a row about another part of the family
			}
			if len(l.text) < 4 || l.running || contentsRe().MatchString(l.text) || count[l.text] > 2 || strings.HasPrefix(l.text, "#") || strings.Trim(l.text, "|-: =") == "" || !saysSomething(l.text) {
				continue
			}
			numbers := numbersIn(l.text)
			f := &focusLine{source: i, at: n, hit: hit, named: numbers > 0 && (hit || l.key)}
			for _, q := range extract.Quantities(l.text) {
				v := fmt.Sprintf("%g %s", q.Value, q.Base)
				f.values = append(f.values, v)
				if !stated[v] {
					stated[v] = true
					inDocs[v]++
				}
			}
			f.score = 0.6 * float64(min(2, len(limitWordRe().FindAllString(l.text, 2))))
			if hit {
				f.score++
			}
			if title {
				f.score += 0.5
			}
			if len(f.values) == 0 && (isTableRow(l.text) && numbers > 0 || digest && l.page != "" && numbers > 2) {
				f.score += 0.5 // a row whose unit stands elsewhere
			}
			if l.key && numbers > 0 {
				f.score++
				if digest && l.top {
					f.score++
				}
			}
			if f.score > 0 || len(f.values) > 0 {
				found = append(found, f)
			}
		}
		if mine {
			out.Docs[src.Path] = src.SHA[:min(len(src.SHA), shortSHA)]
		} else if about.Len() > 0 {
			out.Docs[src.Path] = textHash(about.String())
		}
		if len(found) == 0 {
			continue
		}
		if mine {
			own = append(own, found)
		} else {
			side = append(side, found)
		}
	}
	byLength := func(a, b []*focusLine) int { return cmp.Compare(len(b), len(a)) }
	slices.SortStableFunc(own, byLength)
	slices.SortStableFunc(side, byLength)
	// A small package about fewer documents says more than one line of each.
	most := max(2, limit/250)
	own, side = own[:min(len(own), maxOwnDocs, most)], side[:min(len(side), maxSideDocs, most)]

	taken, seenText, seenValue, open := map[[2]int]bool{}, map[string]bool{}, map[string]int{}, map[int]bool{}
	used, plain := 0, 0
	gain := func(f *focusLine) float64 {
		g := f.score
		for _, v := range f.values {
			// A second source for a value is worth something, a third is not.
			g += []float64{1.5, 0.4, 0}[min(seenValue[v], 2)] * (1 + 0.25*float64(min(inDocs[v]-1, 3)))
		}
		if f.named {
			g *= limits
		}
		if digest && f.named && lines[f.source][f.at].top {
			g *= 3
		} else if len(f.values) == 0 && !f.hit {
			g /= 1 + float64(plain)/8 // rows of a long table without units
		}
		return g / float64(len(lines[f.source][f.at].text)+60)
	}
	take := func(f *focusLine) bool {
		ls := lines[f.source]
		want := []int{f.at}
		if isTableRow(ls[f.at].text) {
			// The header row says what the columns mean.
			first := f.at
			for first > 0 && ls[first].follows(ls[first-1]) && isTableRow(ls[first-1].text) {
				first--
			}
			if first < f.at {
				want = append(want, first)
			}
		} else if f.at+1 < len(ls) && ls[f.at+1].follows(ls[f.at]) && len(f.values) == 0 && len(ls[f.at].text) < 60 {
			// A short label often has its value below.
			if next := strings.TrimSpace(ls[f.at+1].text); numbersIn(ls[f.at].text) > 0 && extract.IsUnit(next) ||
				numbersIn(ls[f.at].text) == 0 && !onlyNumbers(next) {
				want = append(want, f.at+1)
			} else if f.hit {
				for n := f.at + 1; n < len(ls) && n < f.at+4 && ls[n].follows(ls[n-1]) && onlyNumbers(ls[n].text); n++ {
					want = append(want, n)
				}
			}
		}
		cost := 0
		for _, n := range want {
			if !taken[[2]int{f.source, n}] {
				cost += len(ls[n].text) + 1
				if !taken[[2]int{f.source, n - 1}] && !taken[[2]int{f.source, n + 1}] {
					cost += lineTitle + len(sectionTitle(ls[n]))
				}
			}
		}
		if !open[f.source] {
			cost += len(sources[f.source].Path) + documentTitle
		}
		if textTokens(used+cost) > limit {
			return false
		}
		for _, n := range want {
			taken[[2]int{f.source, n}] = true
		}
		open[f.source] = true
		used += cost
		return true
	}
	// Documents about the subject and documents that mention it share the
	// package, so that a comparison always has more than one source.
	next := func(docs [][]*focusLine, turn int) bool {
		if len(docs) == 0 {
			return false
		}
		for range docs {
			d := docs[turn%len(docs)]
			turn++
			var best *focusLine
			bestGain := 0.0
			for _, f := range d {
				if !f.used {
					if g := gain(f); g > bestGain {
						best, bestGain = f, g
					}
				}
			}
			if best == nil {
				continue
			}
			best.used = true
			key := strings.Join(strings.Fields(foldLine(lines[best.source][best.at].text)), " ")
			if seenText[key] || !take(best) {
				return true
			}
			seenText[key] = true
			if len(best.values) == 0 {
				plain++
			}
			for _, v := range best.values {
				seenValue[v]++
			}
			return true
		}
		return false
	}
	for turn := 0; textTokens(used) < limit-60; turn++ {
		a := next(own, turn)
		if turn%2 == 0 || !a {
			b := next(side, turn/2)
			if !a && !b {
				break
			}
		}
	}
	keys := slices.SortedFunc(maps.Keys(taken), func(a, b [2]int) int { return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1])) })
	for _, k := range keys {
		if n := len(out.Spans); n > 0 && out.Spans[n-1].Source == k[0] && k[1] == out.Spans[n-1].To && lines[k[0]][k[1]].follows(lines[k[0]][k[1]-1]) {
			out.Spans[n-1].To++
			continue
		}
		out.Spans = append(out.Spans, span{k[0], k[1], k[1] + 1})
	}
	return out
}

// sectionTitle is the innermost heading above a line, cut to a short label.
func sectionTitle(l streamLine) string {
	parts := strings.Split(l.in, " > ")
	return trimExcerpt(strings.TrimSpace(parts[len(parts)-1]), 48)
}

func isTableRow(s string) bool { return strings.Count(s, "|") >= 2 }

var linkWords = map[string]bool{"the": true, "and": true, "with": true, "from": true, "than": true, "greater": true, "less": true, "about": true, "for": true, "are": true, "ile": true, "için": true, "olan": true, "veya": true}

var labelWordRe = lazy.Regexp(`[\p{L}][\p{L}\d_]*`)

// symbolUnit says which unit a symbol such as VIN or IOUT stands for.
var symbolUnit = map[byte]string{'V': "V", 'I': "A"}

// labelOf names what a value is: the two words before it, or a symbol such as
// VIN. A single ordinary word, such as "total", says too little.
func labelOf(before string, terms []string, unit string) string {
	words := labelWordRe().FindAllString(before, -1)
	words = slices.DeleteFunc(words, func(w string) bool {
		low := foldLine(w)
		return len([]rune(w)) < 3 || mentionsTerm(low, terms) || linkWords[low]
	})
	if len(words) == 0 {
		return ""
	}
	last := words[len(words)-1]
	if strings.ToUpper(last) == last && strings.IndexByte("VI", last[0]) >= 0 {
		if symbolUnit[last[0]] != unit {
			return ""
		}
		return foldLine(last)
	}
	if len(words) == 1 {
		return ""
	}
	return foldLine(words[len(words)-2] + " " + last)
}

// disagreements lists places where documents give different values for the same
// label of a subject. Different conditions can explain them, so this is a hint
// where to look and not a finding. A document that gives several values for a
// label lists conditions, so it is not compared.
func disagreements(terms []string, sources []runSource, lines [][]streamLine) []string {
	if len(terms) == 0 {
		return nil
	}
	type value struct {
		raw   string
		value float64
		where string
	}
	byLabel := map[string]map[int][]value{}
	for i, src := range sources {
		if src.SameAs != "" {
			continue
		}
		mine := mentionsTerm(foldLine(src.Path), terms)
		for n, l := range lines[i] {
			folded := l.low
			if !mine && !mentionsTerm(folded, terms) || !strings.ContainsAny(folded, "0123456789") {
				continue
			}
			qs := extract.Quantities(l.text)
			if len(qs) == 0 || len(qs) > 3 {
				continue
			}
			for _, q := range qs {
				at := strings.Index(folded, strings.ToLower(numberSeqRe().FindString(q.Raw)))
				if at < 0 {
					continue
				}
				label := labelOf(l.text[:min(at, len(l.text))], terms, q.Base)
				if label == "" {
					continue
				}
				label += " " + q.Base
				if byLabel[label] == nil {
					byLabel[label] = map[int][]value{}
				}
				byLabel[label][i] = append(byLabel[label][i], value{q.Raw, q.Value, evidencePlace(src.Path, lines[i], n)})
			}
		}
	}
	var out []string
	for _, label := range slices.Sorted(maps.Keys(byLabel)) {
		docs := byLabel[label]
		for d, vs := range docs {
			if slices.ContainsFunc(vs, func(v value) bool { return v.value != vs[0].value }) {
				delete(docs, d)
			}
		}
		if len(docs) < 2 {
			continue
		}
		order := slices.Sorted(maps.Keys(docs))
		for _, d := range order[1:] {
			shared := false
			for _, a := range docs[order[0]] {
				for _, b := range docs[d] {
					shared = shared || a.value == b.value
				}
			}
			if !shared {
				a, b := docs[order[0]][0], docs[d][0]
				name := label[:strings.LastIndexByte(label, ' ')]
				out = append(out, fmt.Sprintf("%s: %s in %s, %s in %s", name, a.raw, a.where, b.raw, b.where))
				break
			}
		}
		if len(out) == maxDisagreements {
			break
		}
	}
	return out
}

func evidencePlace(p string, lines []streamLine, n int) string { return p + " " + place(lines, n, n+1) }

// focusText renders the package of one subject.
func focusText(sub runSubject, sources []runSource, load sourceLoader) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "Subject: %s\nSelected lines from %d documents. Ask kn recall for what is missing.\n", sub.Name, len(sub.Docs))
	if len(sub.Notes) > 0 {
		b.WriteString("Possible disagreements, check the conditions:\n")
		for _, n := range sub.Notes {
			b.WriteString("- " + n + "\n")
		}
	}
	last := -1
	for _, s := range sub.Spans {
		if s.Source >= len(sources) {
			return "", ErrIngestPlanChanged
		}
		lines, err := load(sources[s.Source])
		if err != nil {
			return "", err
		}
		if s.From < 0 || s.To > len(lines) || s.From >= s.To {
			return "", ErrIngestPlanChanged
		}
		if s.Source != last {
			src := sources[s.Source]
			fmt.Fprintf(&b, "== %s sha256:%s\n", src.Path, src.SHA[:min(len(src.SHA), shortSHA)])
			last = s.Source
		}
		b.WriteString("[" + strings.TrimSpace(place(lines, s.From, s.To)+" "+sectionTitle(lines[s.From])) + "]\n")
		for _, l := range lines[s.From:s.To] {
			text := l.text
			if strings.HasPrefix(text, "~") || strings.HasPrefix(text, "[") {
				text = "~" + text
			}
			b.WriteString(text + "\n")
		}
	}
	return b.String(), nil
}

// reviewLine says what changed about a subject and which pages speak about it.
func reviewLine(sub Subject, before, now map[string]string, notes []Note) (line string, hasPages bool) {
	added, changed, gone := 0, 0, 0
	for d, h := range now {
		if old, ok := before[d]; !ok {
			added++
		} else if old != h {
			changed++
		}
	}
	for d := range before {
		if _, ok := now[d]; !ok {
			gone++
		}
	}
	var why []string
	for _, c := range []struct {
		n    int
		what string
	}{{added, "new"}, {changed, "changed"}, {gone, "removed"}} {
		if c.n > 0 {
			why = append(why, fmt.Sprintf("%d %s", c.n, c.what))
		}
	}
	if line = sub.Name; len(why) > 0 {
		line += fmt.Sprintf(" (sources: %s)", strings.Join(why, ", "))
	}
	terms := make([]string, len(sub.Terms))
	for i, t := range sub.Terms {
		terms[i] = foldLine(t)
	}
	inFolder := map[string]bool{}
	for _, d := range sub.Docs {
		inFolder[d] = true
	}
	var pages []string
	for _, n := range notes {
		about := mentionsTerm(foldLine(n.Title+"\n"+n.Body), terms)
		for _, e := range n.Evidence {
			about = about || inFolder[e.Path]
		}
		if about {
			pages = append(pages, n.Path)
		}
	}
	if len(pages) > 0 {
		line += ": " + strings.Join(pages[:min(len(pages), 5)], ", ")
	}
	return line, len(pages) > 0
}
