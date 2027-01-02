package extract

import (
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ilkerkarakaya/keepneuro/internal/lazy"
)

// A note can quote a source correctly and still draw a wrong value from it.
// This file checks whether a cited excerpt really states a value for what the
// note talks about: in one statement, with its unit and sign, for the same
// part and the same kind of limit. What cannot be tied together counts as not
// stated. That can be too strict, and then the reader gets the source instead.

// CitedSource is one piece of evidence of a note.
type CitedSource struct {
	Path, Excerpt string
	// BelowLimits reports whether the excerpt stands below a title such as
	// "Absolute Maximum Ratings". It is called only when that matters. nil
	// means no.
	BelowLimits func() bool
}

// statedValue is a value with the words that say what it is. They are read only
// when a note has a value of that size, because a table can have hundreds.
type statedValue struct {
	Quantity
	about, near, lead string // see qualify
	parts             []string
	described         *description
	qualified         *qualifiers
	with              []Quantity // the other values of the statement, such as its conditions
	row               bool       // from a table, where a title can be missing
}

// description is what a text says about a value, read once.
type description struct {
	words       map[string]bool
	text        string // the same words as written
	last, prior string // the last content word and the one before it
	signless    bool
}

func describe(text string) description {
	d := description{words: contentWords(text), text: text, signless: signlessRe().MatchString(text)}
	d.last, d.prior = lastWords(text)
	return d
}

func (v *statedValue) describe() description {
	if v.described == nil {
		d := describe(v.about)
		v.described = &d
	}
	return *v.described
}

func (v *statedValue) qualify() qualifiers {
	if v.qualified == nil {
		q := qualify(v.about, v.near, v.lead)
		v.qualified = &q
	}
	return *v.qualified
}

type citedValues struct {
	text   string // folded path and excerpt, to find part names
	values []statedValue
	limits func() bool
}

var (
	calculatedRe  = lazy.Regexp(`(?i)\b(?:calculat(?:e|i)|comput(?:e[ds]?\b|i?ng\b|ation)|estimat|deriv|assum|hesap|hesab|tahmin|varsay)`)
	approximateRe = lazy.Regexp(`(?i)\b(?:approx|about|roughly|ca\.)|yaklaşık|≈|~\s?\d`)
	sentenceRe    = lazy.Regexp(`[.!?]\s+|;`)
	shortFormRe   = lazy.Regexp(`(?i)(?:^|[\s(])(?:max|min|typ|abs|approx|ca|vs|no|fig|nom|e\.g|i\.e|örn|maks|tip)$`)
	claimWordRe   = lazy.Regexp(`\p{L}[\p{L}\d_]*`)
	damageRe      = lazy.Regexp(`(?i)\babsolute|\babs\.?\s*max|maximum\s+rating|mutlak|dayanım|hasar|damage|destr|stress|surviv`)
	typWordRe     = lazy.Regexp(`(?i)\btyp(?:\b|ical)|\bnom(?:\b|inal)|tipik`)
	maxWordRe     = lazy.Regexp(`(?i)\bmax|\bup to\b|at most|\bupper|azami|maks|en fazla|en çok|üst sınır`)
	minWordRe     = lazy.Regexp(`(?i)\bmin(?:\b|imum)|at least|\blower|asgari|en az|en düşük|alt sınır`)
	// The sign of these is often left out in text about P-channel parts.
	signlessRe = lazy.Regexp(`\b[VI]_?\(?(?i:DSS?|GSS?|SD|BR|TH|D)\b|(?i:\b[PN][- ]?(?:channel|kanal)|MOSFET|BVDSS)`)
	// Between the numbers of a table row: "5 60 V", "-0.5 -0.9 -1.3 V", "5 to 60 V".
	rowGapRe   = lazy.Regexp(`^(?:\s|[,/|~…±—–]|\.\.+|\bto\b|\band\b|\bor\b|\bile\b|\bila\b|\bve\b|\bmin\b|\btyp\b|\bmax\b|-)*$`)
	cellOnlyRe = lazy.Regexp(`^[*_\s]*[<>≤≥±~]?\s*[-+]?\d+(?:[.,]\d+)*(?:\s*(?:-|to|~|\.\.+|…|/|ila)\s*[-+]?\d+(?:[.,]\d+)*)?[*_\s]*$`)
	unitCellRe = lazy.Regexp(`[(\[]\s*([^()\[\]\s]{1,8})\s*[)\]]`)
)

var commonWords = map[string]bool{"the": true, "and": true, "with": true, "from": true, "than": true, "for": true, "are": true, "its": true, "this": true, "that": true,
	"when": true, "after": true, "uses": true, "use": true, "has": true, "have": true, "can": true, "will": true, "per": true, "into": true, "ile": true, "için": true, "olan": true,
	"olarak": true, "veya": true, "bir": true, "bu": true, "kadar": true, "ise": true, "value": true, "instead": true, "rather": true, "yerine": true, "değer": true, "değeri": true}

// contentWords folds words to a short stem, so that "voltages" meets "voltage".
func contentWords(text string) map[string]bool {
	out := map[string]bool{}
	for _, w := range claimWordRe().FindAllString(text, -1) {
		if s := stem(w); s != "" {
			out[s] = true
		}
	}
	return out
}

// stem shortens a content word, and returns "" for any other word.
func stem(w string) string {
	low := strings.ToLower(w)
	if utf8.RuneCountInString(w) < 3 || commonWords[low] || IsUnit(w) || isPart(w) {
		return ""
	}
	if r := []rune(low); len(r) > 6 {
		low = string(r[:6])
	}
	return low
}

func isPart(w string) bool {
	return strings.ContainsAny(w, "0123456789") && !signalRe().MatchString(w) && IsPartName(w)
}

func partsIn(text string) []string {
	var out []string
	for _, w := range partNameRe.FindAllString(text, -1) {
		if isPart(w) {
			out = append(out, strings.ToLower(w))
		}
	}
	return out
}

// sharesPart accepts order codes: LM5164DDAR is an LM5164.
func sharesPart(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if startsWithName(x, y) || startsWithName(y, x) {
				return true
			}
		}
	}
	return false
}

// startsWithName reports whether a code is a name with something after it. One
// more digit makes another part: JTF85400 is no JTF8540.
func startsWithName(code, name string) bool {
	rest, ok := strings.CutPrefix(code, name)
	return ok && (rest == "" || !isDigit(rest[0]) || !isDigit(name[len(name)-1]))
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// sentences cuts a line where one statement ends. "max. 5 V" is not an end.
func sentences(line string) []string {
	var out []string
	from := 0
	for _, m := range sentenceRe().FindAllStringIndex(line, -1) {
		if line[m[0]] == '.' && shortFormRe().MatchString(line[from:m[0]]) {
			continue
		}
		out = append(out, line[from:m[0]])
		from = m[1]
	}
	return append(out, line[from:])
}

// surroundings returns the text that describes the quantity at [from,to): up to
// the next comma or the next value on each side.
func surroundings(text string, all [][2]int, i int) string {
	from, to := 0, len(text)
	if i > 0 {
		from = all[i-1][1]
	}
	if i+1 < len(all) {
		to = all[i+1][0]
	}
	before, after := text[from:all[i][0]], text[all[i][1]:to]
	if c := strings.LastIndexAny(before, ","); c >= 0 && len(contentWords(before[c:])) > 0 {
		before = before[c+1:]
	}
	if c := strings.IndexAny(after, ","); c >= 0 {
		after = after[:c]
	}
	// Words between two values belong to the next one: "3.3 V, absolute 9 V".
	if i+1 < len(all) && len(contentWords(before)) > 0 {
		after = ""
	}
	return before + " " + after
}

// statedIn lists the values of an excerpt.
func statedIn(excerpt string) []statedValue {
	var out []statedValue
	var part []string // named last
	var header []string
	lines, joined := joinCells(strings.Split(unitText.Replace(excerpt), "\n"))
	for n, line := range lines {
		if strings.Count(line, "|") >= 2 {
			cells := strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
			if strings.Trim(line, "|-: ") == "" {
				continue
			}
			if !strings.ContainsAny(line, "0123456789") || n+1 < len(lines) && strings.Trim(lines[n+1], "|-: ") == "" && strings.Contains(lines[n+1], "-") {
				header = cells
				continue
			}
			if p := partsIn(line); len(p) > 0 {
				part = p
			}
			out = append(out, rowValues(cells, header, part)...)
			continue
		}
		header = nil
		if !strings.ContainsAny(line, "0123456789") {
			continue
		}
		for _, c := range clauses(line) {
			if p := partsIn(c.text); len(p) > 0 {
				part = p
			}
			for _, v := range proseValues(c, part) {
				v.row = v.row || joined[n]
				out = append(out, v)
			}
		}
	}
	return out
}

// joinCells rebuilds table rows of a PDF whose cells stand below each other,
// as in "Forward current", "1000", "mA". A unit alone on a line ends a row. It
// also tells which lines of the result it built.
func joinCells(lines []string) (out []string, joined map[int]bool) {
	joined = map[int]bool{}
	var row []string
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if len(t) == 0 || len(t) > 48 || strings.Contains(t, "|") || strings.HasSuffix(t, ".") {
			out, row = append(append(out, row...), l), nil
			continue
		}
		row = append(row, t)
		if !IsUnit(strings.Trim(t, "()[]")) {
			continue
		}
		if slices.ContainsFunc(row, cellOnlyRe().MatchString) {
			joined[len(out)] = true
			out = append(out, strings.Join(row, " "))
		} else {
			out = append(out, row...)
		}
		row = nil
	}
	return append(out, row...), joined
}

func withWords(q Quantity, text string, parts []string) statedValue {
	return statedValue{Quantity: q, about: text, parts: parts}
}

func rowValues(cells, header []string, part []string) []statedValue {
	var out []statedValue
	var label, units []string
	var at []int // the cell of each value
	done := 0
	for _, c := range cells {
		c = strings.Trim(strings.TrimSpace(c), "*_`")
		if IsUnit(c) {
			units = append(units, c)
		} else if !cellOnlyRe().MatchString(c) && len(Quantities(c)) == 0 {
			label = append(label, c)
			for _, m := range unitCellRe().FindAllStringSubmatch(c, -1) {
				if IsUnit(m[1]) {
					units = append(units, m[1])
				}
			}
		}
	}
	for i, c := range cells {
		column, unit := "", units
		if i < len(header) {
			column = header[i]
			for _, m := range unitCellRe().FindAllStringSubmatch(column, -1) {
				if IsUnit(m[1]) {
					unit = []string{m[1]}
				}
			}
		}
		about := strings.Join(label, " ") + " " + column
		if qs := Quantities(c); len(qs) > 0 {
			own := quantityRe.ReplaceAllString(c, " ")
			for _, q := range qs {
				out = append(out, withWords(q, about+" "+own, part))
			}
			// "-0.3 to 6 V" in one cell.
			for _, v := range proseValues(clause{text: c}, part) {
				out = append(out, withWords(v.Quantity, about+" "+own, part))
			}
		} else if cellOnlyRe().MatchString(c) {
			for _, n := range numberRe.FindAllString(c, -1) {
				for _, u := range unit {
					out = append(out, statedNumber(n, u, about, part)...)
				}
			}
		}
		for ; done < len(out); done++ {
			at = append(at, i)
		}
	}
	// A row states its values together, and a title such as "85 °C" belongs to
	// its column.
	for i := range out {
		v := &out[i]
		v.row = true
		for j := range out {
			if at[j] != at[i] && out[j].Base != v.Base {
				v.with = append(v.with, out[j].Quantity)
			}
		}
		v.with = append(v.with, slices.DeleteFunc(Quantities(cells[at[i]]), func(q Quantity) bool { return q.Base == v.Base })...)
	}
	for i, v := range out {
		if at[i] >= len(header) {
			continue
		}
		for _, q := range Quantities(header[at[i]]) {
			out[i].with = append(out[i].with, q)
			title := withWords(q, strings.Join(label, " "), part)
			title.row, title.with = true, []Quantity{v.Quantity}
			out = append(out, title)
		}
	}
	return out
}

func statedNumber(num, unit, about string, part []string) []statedValue {
	var out []statedValue
	u := measureUnits[unit]
	for _, v := range parseNumber(num) {
		out = append(out, withWords(Quantity{Raw: num + " " + unit, Value: v * u.factor, Base: u.base, num: v, unit: unit}, about, part))
	}
	return out
}

// proseValues finds quantities, and bare numbers that share the unit of the
// quantity next to them, as in "Input voltage 5 60 V".
func proseValues(c clause, part []string) []statedValue {
	s := c.text
	var at [][2]int
	type found struct{ num, unit string }
	var what []found
	for _, m := range quantitySpans(s) {
		at, what = append(at, [2]int{m.from, m.to}), append(what, found{s[m.from:m.numEnd], s[m.unit:m.to]})
	}
	var out []statedValue
	all := Quantities(s)
	row := !isSentence(s)
	for i, q := range all {
		if i >= len(at) {
			break
		}
		about, first := surroundings(s, at, i), len(out)
		// Numbers before this quantity that only separators keep apart from it.
		from := 0
		if i > 0 {
			from = at[i-1][1]
		}
		gap := s[from:at[i][0]]
		end := len(gap)
		for nums := numberRe.FindAllStringIndex(gap, -1); len(nums) > 0; nums = nums[:len(nums)-1] {
			n := nums[len(nums)-1]
			if !rowGapRe().MatchString(gap[n[1]:end]) || !wholeQuantity(gap, n[0], n[1]) {
				break
			}
			out = append(out, statedNumber(gap[n[0]:n[1]], what[i].unit, about, part)...)
			end = n[0]
		}
		out = append(out, withWords(q, about, part))
		for _, v := range parseNumber(what[i].num) {
			if v != q.num && math.Abs(v) != math.Abs(q.num) { // "1,500" can be 1.5 or 1500
				out = append(out, statedNumber(what[i].num, what[i].unit, about, part)...)
				break
			}
		}
		for j := first; j < len(out); j++ {
			out[j].near, out[j].lead, out[j].with, out[j].row = around(s, at, i), c.lead, conditions(all, i), row || len(out)-first > 1
		}
	}
	// "Input voltage (V) 5 60" and "VIN V 5 60": the unit stands before the numbers.
	if len(at) == 0 {
		unit := ""
		last := 0
		for _, f := range strings.Fields(s) {
			i := strings.Index(s[last:], f) + last
			last = i + len(f)
			if w := strings.Trim(f, "()[],:"); IsUnit(w) {
				unit = w
			} else if unit != "" && cellOnlyRe().MatchString(f) {
				out = append(out, statedNumber(strings.Trim(f, "<>≤≥±~*_"), unit, s, part)...)
			} else if claimWordRe().MatchString(f) {
				unit = ""
			}
		}
	}
	return out
}

func readCited(c CitedSource) citedValues {
	return citedValues{strings.ToLower(c.Path + " " + unitText.Replace(c.Excerpt)), statedIn(c.Excerpt), c.BelowLimits}
}

// claim is one value in a note.
type claim struct {
	q Quantity
	description
	parts  []string
	loose  bool // "about 3 V"
	damage bool // the note says that it is a damage limit
	qualifiers
	with []Quantity
}

func (c claim) sameSize(v *statedValue) bool {
	if v.Base != c.q.Base {
		return false
	}
	same := func(a, b float64) bool {
		return sameValue(a, b) || c.loose && a*b > 0 && math.Abs(a-b) <= 0.12*math.Max(math.Abs(a), math.Abs(b))
	}
	if same(v.Value, c.q.Value) {
		return true
	}
	return (c.q.Base == "V" || c.q.Base == "A") && same(-v.Value, c.q.Value) && (c.signless || v.describe().signless)
}

func overlap(a, b map[string]bool) int {
	n := 0
	for w := range a {
		if b[w] {
			n++
		}
	}
	return n
}

// states reports whether the source gives this value for the same thing.
func (s citedValues) states(c claim) bool {
	best, other := -1, 0
	tied, contradicted := false, false // by a statement with the same kind of condition
	named := true                      // every statement with this value says what it is
	for i := range s.values {
		v := &s.values[i]
		if len(c.parts) > 0 && len(v.parts) > 0 && !sharesPart(c.parts, v.parts) {
			continue
		}
		if !c.sameSize(v) {
			if v.Base == c.q.Base {
				other = max(other, overlap(c.words, v.describe().words))
			}
			continue
		}
		if !c.damage && damageRe().MatchString(v.about) {
			continue
		}
		if !c.fits(v.qualify(), v.row) || c.replacesWord(v.describe()) {
			continue
		}
		switch sameConditions(c.with, v.with) {
		case -1:
			contradicted = true
			continue
		case 1:
			tied = true
		}
		words := v.describe().words
		best = max(best, overlap(c.words, words))
		named = named && len(words) > 0
	}
	if contradicted && !tied {
		return false
	}
	// The excerpt gives another value for what the note describes.
	if best < 0 || other > best && (other >= 2 || named) && other == len(c.words) || other >= best+2 {
		return false
	}
	return c.damage || s.limits == nil || !s.limits()
}

// UnsupportedValues returns the quantities of a note that its cited excerpts do
// not state for the same thing. Units are converted, so 0.5 A supports 500 mA.
// Code blocks and statements that say the value was calculated or estimated are
// skipped. The check knows units, signs, part names, limits and shared words.
// It does not understand the sentence.
func UnsupportedValues(body string, cited []CitedSource) []string {
	return (&Citations{Cited: cited}).Unsupported(body)
}

// Citations are the sources of one note. They are read once for all its parts.
type Citations struct {
	Cited   []CitedSource
	sources []citedValues
}

// Unsupported is UnsupportedValues for one part of the note.
func (e *Citations) Unsupported(body string) []string {
	initQuantities()
	var out []string
	seen := map[string]bool{}
	fenced := false
	var heading []string
	for _, line := range strings.Split(unitText.Replace(body), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		if strings.HasPrefix(t, "#") {
			heading = partsIn(t)
		}
		if len(Quantities(line)) == 0 {
			continue
		}
		if e.sources == nil {
			for _, c := range e.Cited {
				e.sources = append(e.sources, readCited(c))
			}
		}
		for _, c := range claimsIn(line, heading) {
			if seen[c.q.Raw] {
				continue
			}
			if !slices.ContainsFunc(aboutParts(e.sources, c.parts), func(s citedValues) bool { return s.states(c) }) {
				seen[c.q.Raw] = true
				out = append(out, c.q.Raw)
			}
		}
	}
	return out
}

func claimsIn(line string, heading []string) []claim {
	var out []claim
	part := heading
	if p := partsIn(line); len(p) > 0 {
		part = p
	}
	if strings.Count(line, "|") >= 2 {
		if calculatedRe().MatchString(line) {
			return nil
		}
		text := quantityRe.ReplaceAllString(line, " ")
		all := Quantities(line)
		for i, q := range all {
			out = append(out, claim{q, describe(text), part, approximateRe().MatchString(line), damageRe().MatchString(line), qualify(text, "", ""), conditions(all, i)})
		}
		return out
	}
	calculated := false
	for _, c := range clauses(line) {
		if p := partsIn(c.text); len(p) > 0 {
			part = p
		}
		// "Calculated: 1.7 W; 2.3 W" goes on without new words.
		if calculated = calculatedRe().MatchString(c.lead+" "+c.text) || calculated && len(contentWords(quantityRe.ReplaceAllString(c.text, " "))) == 0; calculated {
			continue
		}
		var at [][2]int
		for _, m := range quantitySpans(c.text) {
			at = append(at, [2]int{m.from, m.to})
		}
		all := Quantities(c.text)
		for i, q := range all {
			if i < len(at) {
				text := surroundings(c.text, at, i)
				out = append(out, claim{q, describe(text), part, approximateRe().MatchString(c.text), damageRe().MatchString(c.lead + " " + c.text), qualify(text, around(c.text, at, i), c.lead), conditions(all, i)})
			}
		}
	}
	return out
}

// aboutParts returns the sources that mention a part of the claim, or all
// sources when none does.
func aboutParts(sources []citedValues, parts []string) []citedValues {
	var about []citedValues
	for _, s := range sources {
		if slices.ContainsFunc(parts, func(p string) bool { return mentionsPart(s.text, p) }) {
			about = append(about, s)
		}
	}
	if about == nil {
		return sources
	}
	return about
}

func mentionsPart(text, part string) bool {
	for {
		i := strings.Index(text, part)
		if i < 0 {
			return false
		}
		if text = text[i+len(part):]; text == "" || !isDigit(text[0]) || !isDigit(part[len(part)-1]) {
			return true
		}
	}
}
