package extract

import (
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/lazy"
)

// The same number with the same unit can still say something else: an input is
// no output, a typical value is no maximum, "must not be 9 V" is no 9 V, and a
// value at 25 °C says nothing about 85 °C. This file reads such words around a
// value. It knows pairs of opposites. It does not understand the sentence.

// clause is a part of a sentence that states something of its own.
type clause struct {
	text string
	lead string // what stands before a colon, for the parts after the first
}

// isSentence reports whether a text says by itself what its value is. In a row
// of a table the title can be missing from the quote.
func isSentence(s string) bool {
	return len(claimWordRe().FindAllString(s, -1)) >= 5 && verbRe().MatchString(s)
}

var (
	clauseRe    = lazy.Regexp(`(?i),\s+|\s(?:and|but|while|whereas|ve|ama|fakat|ancak)\s`)
	conditionRe = lazy.Regexp(`(?i)^\s*(?:at|@|for|with|when|under|if|from|during)\s`)
	verbRe      = lazy.Regexp(`(?i)\b(?:is|are|was|were|be|has|have|runs?|uses?|needs?|takes?|draws?|the)\b|[dt][ıiuü]r(?:\P{L}|$)|\p{L}{2}[ae]r(?:\P{L}|$)|\p{L}{2}l[ıi]r(?:\P{L}|$)`)
	symbolRe    = lazy.Regexp(`^(?:[A-Z]{1,5}|[IPRTV]_?(?:in|out|dd|cc|ss|ee|ds|gs|ref|amb|[abcdgjs]))\d?$`) // VGS, ID, Tamb
)

// clauses cuts a line where the next value is about something else, as in
// "3.3 V at 25 °C, and the fan starts at 85 °C".
func clauses(line string) []clause {
	initQuantities()
	var out []clause
	for _, s := range sentences(line) {
		from, first := 0, len(out)
		cuts := clauseRe().FindAllStringIndex(s, -1)
		if len(cuts) == 0 {
			out = append(out, clause{text: s})
			continue
		}
		spans := quantitySpans(s)
		lead := ""
		if i := strings.Index(s, ": "); i > 0 && (len(spans) == 0 || spans[0].from > i) {
			lead = s[:i]
		}
		next := 0 // the first value after the cut
		for _, m := range cuts {
			for next < len(spans) && spans[next].from < m[1] {
				next++
			}
			if next == 0 || next == len(spans) || spans[next-1].from < from || conditionRe().MatchString(s[from:m[0]]) ||
				!namesSomething(s[m[1]:spans[next].from]) && !namesSomething(s[spans[next-1].to:m[0]]) {
				continue
			}
			out = append(out, clause{text: s[from:m[0]]})
			from = m[1]
		}
		out = append(out, clause{text: s[from:]})
		for i := first + 1; i < len(out); i++ {
			out[i].lead = lead
		}
	}
	return out
}

// namesSomething reports whether a text before a value says what it is. A
// symbol such as VGS can also be a condition of the value before.
func namesSomething(text string) bool {
	for _, w := range claimWordRe().FindAllString(text, -1) {
		if stem(w) != "" && !symbolRe().MatchString(w) {
			return true
		}
	}
	return false
}

// around returns the text between the values next to value i. Unlike
// surroundings it keeps what stands after the value, as in "9 V is not allowed".
func around(text string, all [][2]int, i int) string {
	from, to := 0, len(text)
	if i > 0 {
		from = all[i-1][1]
	}
	if i+1 < len(all) {
		to = all[i+1][0]
	}
	after := text[all[i][1]:to]
	if m := clauseRe().FindStringIndex(after); m != nil {
		after = after[:m[0]]
	}
	if m := lastWordRe().FindStringIndex(after); m != nil && i+1 < len(all) {
		after = after[:m[0]] // "5 V, not 9 V"
	}
	return text[from:all[i][0]] + "\x00" + after
}

const (
	minimum = 1 << iota
	typical
	maximum
)

type qualifiers struct {
	kinds   uint8             // minimum, typical, maximum
	names   map[string]string // R1 as "R": "1", "Box A" as "box": "A"
	negated bool
	// prohibits means "must not be". A note can also say "not" to keep two
	// values apart, and that is no claim about the source.
	prohibits bool
	sides     sides
	// bound is the side that "< 5 V", "above 5 V" and the ends of a range leave
	// open. symbol means that it was written as a sign.
	bound  uint8
	symbol bool
	// without holds "battery" for "no battery", "brushless" and "pilsiz".
	without []string
}

// sides tells for each group of opposites which of them a text names.
type sides [len(opposites)]uint8

var (
	lastWordRe = lazy.Regexp(`(?i)\b(?:not|never|instead of|rather than|değil)\s*$`)
	negatedRe  = lazy.Regexp(`(?i)\b(?:not|never|cannot|avoid|forbidden|prohibited|unsupported)\b|n't\b|\bno\s*\x00|\b(?:instead of|rather than)\s*\x00|\x00\s*yerine|değil|yasak|\p{L}m[ae]m[ae]l[ıi]|\p{L}{2}m[ae]z(?:\P{L}|$)|\p{L}{2}m[ıiuü]yor`)
	// "must not exceed 9 V" names a maximum.
	notAboveRe  = lazy.Regexp(`(?i)(?:\b(?:no|not|never|cannot)\b|n't\b)[^.\x00]{0,30}\b(?:exceed|above|over|more|greater|higher|beyond)|aş(?:ıl)?ma|geç(?:il)?me[mz]|üzerine\s+çık|üstüne\s+çık`)
	notBelowRe  = lazy.Regexp(`(?i)(?:\b(?:no|not|never|cannot)\b|n't\b)[^.\x00]{0,30}\b(?:below|under|less|fall|drop|lower)|altına\s+(?:düş|in)`)
	prohibitRe  = lazy.Regexp(`(?i)\b(?:must|shall|should|may|can)\s*(?:not|never)|\bnever\b|n't\b|avoid|forbidden|prohibited|not (?:be )?(?:allowed|permitted|supported|used)|yasak|\p{L}m[ae]m[ae]l[ıi]`)
	bracketRe   = lazy.Regexp(`\([^()]*\)`)
	kindNextRe  = lazy.Regexp(`(?i)\x00\s*\(?(?:min|typ|max|maks|nom|tipik|asgari|azami|minimum|maksimum)`)
	nameRe      = lazy.Regexp(`\b([A-Z]{1,4})(\d{1,3})\b|(\p{L}{3,}) ([A-Z])\b|(?i:\b(channel|kanal|port|pin|phase|faz|zone|stage|layer|sensor|motor|pump|class|type|mode) (\d{1,2})\b)`)
	nameRangeRe = lazy.Regexp(`\b[A-Z]{1,4}\d{1,3}\s*(?:-|\.\.|to|ile)\s*[A-Z]{0,4}\d`)
	compoundRe  = lazy.Regexp(`(?i)\b(high|low|turn|start|shut|power)[- ](side|on|off|up|down)\b`)
)

const negationReach = 40 // characters

var (
	boundBeforeRe = lazy.Regexp(`(?i)(?:^|[^-=<>])(<=?|>=?|≤|≥)\s*[~±]?\s*$|\b(below|under|(?:less|lower|smaller|shorter|fewer) than)\s*$|\b(above|over|beyond|exceed(?:s|ing)?|(?:more|greater|higher|larger|longer) than)\s*$`)
	boundAfterRe  = lazy.Regexp(`(?i)^\s*(<=?|>=?|≤|≥)(?:[^<>=]|$)|^\s*(?:or|and)\s+(?:(less|lower|below|under|shorter)|(more|higher|above|over|longer))\b|^(?:['’]?\s?(?:[dt][ae]n|[ny]?[ıiuü]n))?\s+(?:(altında|az(?:\P{L}|$)|düşük|küçük|kısa)|(üzerinde|üstünde|fazla|çok(?:\P{L}|$)|yüksek|büyük|uzun))`)
	suffixRe      = lazy.Regexp(`(?i)^['’]?\s?(?:[dt][ae]n|[ny]?[ıiuü]n)\s|^\s+(?:altında|üzerinde|üstünde)`)
	tagRe         = lazy.Regexp(`<[a-zA-Z/][^<>]*>`)
	withoutRe     = lazy.Regexp(`(?i)\b(?:without|no)\s+(?:an?\s+|the\s+)?(\p{L}{3,})|(\p{L}{4,})less(?:\P{L}|$)|(\p{L}{3,})s[ıiuü]z(?:\P{L}|$|d[ıiuü]r)`)
)

// boundOf reads a comparison next to a value: its sign, or words such as
// "above" and "5 V'tan az". near is the text around the value.
func boundOf(near string) (bound uint8, symbol bool) {
	before, after, ok := strings.Cut(near, "\x00")
	if signs := strings.ContainsAny(near, "<>≤≥"); !ok || !signs && !hasAny(strings.ToLower(near), boundHints) {
		return 0, false
	} else if signs {
		before, after = tagRe().ReplaceAllString(before, " "), tagRe().ReplaceAllString(after, " ")
	}
	if m := boundBeforeRe().FindStringSubmatch(before); m != nil {
		switch {
		case m[1] != "":
			return map[bool]uint8{true: maximum, false: minimum}[strings.ContainsAny(m[1], "<≤")], true
		case m[2] != "":
			return maximum, false
		}
		return minimum, false
	}
	if m := boundAfterRe().FindStringSubmatch(after); m != nil {
		switch {
		case m[1] != "": // "5 V < VIN"
			return map[bool]uint8{true: minimum, false: maximum}[strings.ContainsAny(m[1], "<≤")], true
		case m[2] != "":
			return maximum, false
		case m[3] != "":
			return minimum, false
		case !suffixRe().MatchString(after): // "9 V yüksek" is no comparison
		case m[4] != "":
			return maximum, false
		default:
			return minimum, false
		}
	}
	return 0, false
}

// rangeEnd tells whether value i is the lower or the upper end of a range that
// gives both with a unit, as in "5 V to 60 V". second means that the value
// stands behind the other one, and so behind the words about both.
func rangeEnd(s string, all []Quantity, at [][2]int, i int) (end uint8, second bool) {
	for _, j := range []int{i - 1, i + 1} {
		if j < 0 || j >= len(all) || j >= len(at) || all[j].Base != all[i].Base || all[j].Value == all[i].Value {
			continue
		}
		first := min(i, j)
		gap, lead := s[at[first][1]:at[first+1][0]], strings.ToLower(s[:at[first][0]])
		between := strings.HasSuffix(strings.TrimSpace(lead), "between") && strings.TrimSpace(gap) == "and"
		switch strings.ToLower(strings.TrimSpace(gap)) {
		case "to", "through", "-", "–", "—", "..", "...", "…", "ila", "ile":
		default:
			if !between {
				continue
			}
		}
		if all[i].Value < all[j].Value {
			return minimum, j < i
		}
		return maximum, j < i
	}
	return 0, false
}

// sidesOf finds the opposites that a text names.
func sidesOf(text string) (out sides) {
	if strings.ContainsAny(text, "-") || hasAny(strings.ToLower(text), []string{" side", " on", " off", " up", " down"}) {
		text = compoundRe().ReplaceAllString(text, "$1$2")
	}
	for _, w := range claimWordRe().FindAllString(text, -1) {
		w = strings.ToLower(w)
		for g, group := range opposites {
			for s, words := range group {
				for _, o := range words {
					if whole, ok := strings.CutPrefix(o, "="); ok && w == whole || !ok && strings.HasPrefix(w, o) {
						out[g] |= 1 << s
					}
				}
			}
		}
	}
	return out
}

// opposites are words that exclude each other. A word counts from its start,
// so "outputs" is an output. With "=" only the whole word counts.
var opposites = [...][][]string{
	verticalGroup: {{"above", "=over", "üzerinde", "üstünde"}, {"below", "=under", "altında"}},
	{{"input", "inlet", "vin", "iin", "v_in", "i_in", "giriş"}, {"output", "outlet", "vout", "iout", "v_out", "i_out", "çıkış"}},
	{{"storage", "depolama"}, {"operating", "çalışma"}},
	{{"junction", "jonksiyon"}, {"ambient", "ortam"}},
	{{"peak", "pulse", "surge", "tepe", "darbe"}, {"continuous", "average", "rms", "sürekli", "ortalama"}},
	{{"forward", "ileri"}, {"reverse", "ters"}},
	{{"rising", "rise", "yükselen"}, {"falling", "fall", "düşen"}},
	{{"charg", "şarj"}, {"discharg", "deşarj"}},
	{{"highside"}, {"lowside"}},
	{{"turnon", "poweron", "startup", "powerup"}, {"turnoff", "poweroff", "shutdown", "powerdown"}},
	{{"primary", "birincil"}, {"secondary", "ikincil"}},
	{{"positive", "pozitif"}, {"negative", "negatif"}},
	{{"transmit", "gönder"}, {"receiv"}},
	{{"upload", "uplink"}, {"download", "downlink"}},
	{{"read", "okuma"}, {"write", "yazma"}},
	{{"width", "genişli"}, {"height", "yüksekli"}, {"length", "uzunlu"}, {"depth", "derinli"}, {"thickness", "kalınlı"}, {"diameter", "çap"}},
	{{"inner"}, {"outer"}},
	{{"before", "önce"}, {"after", "sonra"}},
	{{"left", "=sol", "=soldaki"}, {"=right", "=sağ", "=sağdaki"}},
	{{"=upper", "=üst", "=üstteki"}, {"=lower", "=alt", "=alttaki"}},
	{{"=rises", "increas", "artar", "arttı", "artış"}, {"=drops", "=dropped", "decreas", "reduc", "azal"}},
	{{"=with"}, {"=without"}},
	{{"active", "etkin"}, {"idle", "standby", "sleep", "inactive", "boşta", "uyku"}},
	{{"internal", "dahili", "inside", "indoor", "=iç", "içinde"}, {"external", "harici", "outside", "outdoor", "=dış", "dışında"}},
	{{"production", "üretimde"}, {"test"}},
}

const verticalGroup = 0

// The regular expressions above are slow, and most texts have none of these.
var (
	limitHints    = []string{"min", "max", "maks", "typ", "nom", "tipik", "up to", "at most", "at least", "upper", "lower", "azami", "asgari", "en ", "sınır"}
	boundHints    = []string{"below", "under", "than", "above", "over", "beyond", "exceed", "or ", "and ", "altında", "üzerinde", "üstünde", " az", "düşük", "küçük", "kısa", "fazla", " çok", "yüksek", "büyük", "uzun"}
	negationHints = []string{"no", "never", "n't", "avoid", "forbid", "prohibit", "unsupported", "instead", "rather", "yerine", "değil", "yasak", "mam", "mem", "maz", "mez", "yor", "aş", "geçme", "geçil", "çık", "altına"}
)

func hasAny(s string, words []string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// qualify reads the words about a value. near also holds what follows it, and
// lead is a title for several values.
func qualify(text, near, lead string) qualifiers {
	var q qualifiers
	kinds := func(s string) (k uint8) {
		if !hasAny(strings.ToLower(s), limitHints) {
			return 0
		}
		if minWordRe().MatchString(s) {
			k |= minimum
		}
		if typWordRe().MatchString(s) {
			k |= typical
		}
		if maxWordRe().MatchString(s) {
			k |= maximum
		}
		return k
	}
	negation := hasAny(strings.ToLower(near), negationHints)
	switch before, _, _ := strings.Cut(near, "\x00"); {
	case negation && notAboveRe().MatchString(near):
		q.kinds, q.bound = maximum, maximum
	case negation && notBelowRe().MatchString(near):
		q.kinds, q.bound = minimum, minimum
	default:
		if negation {
			// Only words close to the value speak about it.
			was, is, _ := strings.Cut(bracketRe().ReplaceAllString(near, " "), "\x00")
			if r := []rune(was); len(r) > negationReach {
				was = string(r[len(r)-negationReach:])
			}
			if r := []rune(is); len(r) > negationReach {
				is = string(r[:negationReach])
			}
			q.negated = negatedRe().MatchString(was + "\x00" + is)
			q.prohibits = q.negated && prohibitRe().MatchString(was+"\x00"+is)
		}
		if q.bound, q.symbol = boundOf(near); q.bound != 0 && q.negated {
			// "Above 60 V is not allowed" says "up to 60 V".
			q.bound = minimum + maximum - q.bound
			q.kinds, q.negated, q.prohibits = q.bound, false, false
			break
		}
		if next := kindNextRe().FindString(near); next != "" && kinds(before[max(0, strings.LastIndexAny(before, ",(")):]) == 0 {
			q.kinds = kinds(next) // "3 V min, 5 V typ"
		} else if q.kinds = kinds(text); q.kinds == 0 {
			q.kinds = kinds(lead)
		}
	}
	if !nameRangeRe().MatchString(text) { // "L2-L5" also means L3
		for _, m := range nameRe().FindAllStringSubmatch(text, -1) {
			if q.names == nil {
				q.names = map[string]string{}
			}
			kind, name := m[1]+strings.ToLower(m[3]+m[5]), m[2]+m[4]+m[6]
			if before, ok := q.names[kind]; ok && before != name {
				name = "" // the text is about both
			}
			q.names[kind] = name
		}
	}
	if q.sides = sidesOf(text); q.bound != 0 {
		q.sides[verticalGroup] = 0
	}
	if hasAny(strings.ToLower(text), []string{"without", "no ", "less", "sız", "siz", "suz", "süz"}) {
		for _, m := range withoutRe().FindAllStringSubmatch(text, -1) {
			if s := stem(m[1] + m[2] + m[3]); s != "" {
				q.without = append(q.without, s)
			}
		}
	}
	return q
}

// fits reports whether nothing in the words about a stated value excludes what
// a note says about it.
func (q qualifiers) fits(stated qualifiers, row bool) bool {
	limit := stated.kinds
	if limit == 0 {
		limit = stated.bound
	}
	if stated.negated && !q.negated || q.prohibits && !stated.negated || q.kinds != 0 && limit != 0 && q.kinds&limit == 0 {
		return false
	}
	if q.bound != 0 && stated.bound != 0 && q.bound&stated.bound == 0 {
		return false
	}
	// "> 5 V" is neither "5 V" nor "at most 5 V". Words get the benefit of the
	// doubt, as in "above 60 V the part fails".
	if open := stated.kinds | stated.bound; q.symbol && q.bound&open == 0 && (open != 0 || !row) {
		return false
	}
	for kind, name := range q.names {
		if other := stated.names[kind]; name != "" && other != "" && name != other {
			return false
		}
	}
	// A sentence that names no limit does not state a maximum.
	if q.kinds != 0 && q.kinds&typical == 0 && limit == 0 && !row {
		return false
	}
	for g := range q.sides {
		if q.sides[g] != 0 && stated.sides[g] != 0 && q.sides[g]&stated.sides[g] == 0 {
			return false
		}
	}
	return true
}

// condition is another value of the same statement. what is its unit, and for
// an output at a certain input also the side.
type condition struct {
	Quantity
	what string
}

// whatKinds names the kind of each value: its unit, or unit and side where a
// text gives the same unit for both sides, as in "5 V output at 12 V input".
func whatKinds(all []Quantity, text func(i int) string) []string {
	out, count := make([]string, len(all)), map[string]int{}
	for i, q := range all {
		out[i] = q.Base
		count[q.Base]++
	}
	named := make([]sides, len(all))
	for i, q := range all {
		if count[q.Base] > 1 {
			named[i] = sidesOf(text(i))
		}
	}
	for i, a := range named {
		for g := range a {
			if a[g] != 0 && out[i] == all[i].Base {
				for j, b := range named {
					if all[i].Base == all[j].Base && b[g] != 0 && a[g]&b[g] == 0 {
						out[i] = all[i].Base + "/" + strconv.Itoa(g) + "/" + strconv.Itoa(int(a[g]))
						break
					}
				}
			}
		}
	}
	return out
}

// conditions returns the values that value i stands with. In "3.3 V at 25 °C
// and 2.8 V at 85 °C" the first belongs to the first.
func conditions(all []Quantity, what []string, i int) []condition {
	count, at := map[string]int{}, 0
	for j := range all {
		if count[what[j]]++; j < i && what[j] == what[i] {
			at++
		}
	}
	var out []condition
	nth := map[string]int{}
	for j, q := range all {
		n := nth[what[j]]
		nth[what[j]]++
		if what[j] == what[i] || what[j] == q.Base && q.Base == all[i].Base || count[what[j]] > 1 && count[what[j]] == count[what[i]] && n != at {
			continue
		}
		out = append(out, condition{q, what[j]})
	}
	return out
}

// sameConditions compares the conditions of a claim and of a source. It returns
// -1 when the source gives another value of the same unit, 1 when it gives the
// same one, and 0 when they have nothing to compare.
func sameConditions(claimed, stated []condition) int {
	result := 0
	for _, base := range claimed {
		compared, same := false, false
		for _, c := range claimed {
			for _, s := range stated {
				if c.what == base.what && s.what == base.what {
					compared = true
					same = same || sameValue(c.Value, s.Value) || (c.Base == "V" || c.Base == "A") && sameValue(math.Abs(c.Value), math.Abs(s.Value))
				}
			}
		}
		if compared && !same {
			return -1
		}
		if same {
			result = 1
		}
	}
	return result
}

// lacks reports whether one of two texts is about something without the thing
// that the other one has, as in "pilsiz" and "pil".
func lacks(a, b qualifiers, aWords, bWords map[string]bool) bool {
	one := func(q qualifiers, other qualifiers, words map[string]bool) bool {
		return slices.ContainsFunc(q.without, func(thing string) bool {
			if slices.Contains(other.without, thing) {
				return false
			}
			for w := range words {
				if strings.HasPrefix(w, thing) || strings.HasPrefix(thing, w) && len(w) > 3 {
					return true
				}
			}
			return false
		})
	}
	return one(a, b, bWords) || one(b, a, aWords)
}

// replacesWord reports whether a note puts another word where the source says
// which one it means, as in "pump pressure is 5 bar" for "tank pressure". Both
// must name the value with the same last word. Words of another language share
// none.
func (d description) replacesWord(source description) bool {
	return d.last != "" && d.last == source.last && d.prior != "" && source.prior != "" && d.prior != source.prior && !source.words[d.prior] && !d.words[source.prior]
}

// lastWords returns the last content word of a text and the one directly
// before it. Words for a limit are no names.
func lastWords(text string) (last, before string) {
	words := claimWordRe().FindAllString(text, -1)
	name := func(i int) string {
		if i < 0 {
			return ""
		}
		low := strings.ToLower(words[i])
		for _, limit := range []string{"min", "max", "maks", "typ", "nom", "tipik", "upper", "lower", "azami", "asgari"} {
			if strings.HasPrefix(low, limit) {
				return ""
			}
		}
		return stem(words[i])
	}
	for i := len(words) - 1; i >= 0; i-- {
		if last = name(i); last != "" {
			return last, name(i - 1)
		}
	}
	return "", ""
}
