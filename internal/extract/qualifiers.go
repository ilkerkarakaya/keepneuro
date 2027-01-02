package extract

import (
	"math"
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
	sides     [len(opposites)]uint8
}

var (
	lastWordRe = lazy.Regexp(`(?i)\b(?:not|never|instead of|rather than|değil)\s*$`)
	negatedRe  = lazy.Regexp(`(?i)\b(?:not|never|cannot|avoid|forbidden|prohibited|unsupported)\b|n't\b|\bno\s*\x00|\b(?:instead of|rather than)\s*\x00|\x00\s*yerine|değil|yasak|\p{L}m[ae]m[ae]l[ıi]|\p{L}{2}m[ae]z(?:\P{L}|$)|\p{L}{2}m[ıiuü]yor`)
	// "must not exceed 9 V" names a maximum.
	notAboveRe  = lazy.Regexp(`(?i)(?:\b(?:not|never|cannot)\b|n't\b)[^.\x00]{0,30}\b(?:exceed|above|over|more|greater|higher|beyond)|aş(?:ıl)?ma|geç(?:il)?me[mz]|üzerine\s+çık|üstüne\s+çık`)
	notBelowRe  = lazy.Regexp(`(?i)(?:\b(?:not|never|cannot)\b|n't\b)[^.\x00]{0,30}\b(?:below|under|less|fall|drop|lower)|altına\s+(?:düş|in)`)
	prohibitRe  = lazy.Regexp(`(?i)\b(?:must|shall|should|may|can)\s*(?:not|never)|\bnever\b|n't\b|avoid|forbidden|prohibited|not (?:be )?(?:allowed|permitted|supported|used)|yasak|\p{L}m[ae]m[ae]l[ıi]`)
	bracketRe   = lazy.Regexp(`\([^()]*\)`)
	kindNextRe  = lazy.Regexp(`(?i)\x00\s*\(?(?:min|typ|max|maks|nom|tipik|asgari|azami|minimum|maksimum)`)
	nameRe      = lazy.Regexp(`\b([A-Z]{1,4})(\d{1,3})\b|(\p{L}{3,}) ([A-Z])\b|(?i:\b(channel|kanal|port|pin|phase|faz|zone|stage|layer|sensor|motor|pump|class|type|mode) (\d{1,2})\b)`)
	nameRangeRe = lazy.Regexp(`\b[A-Z]{1,4}\d{1,3}\s*(?:-|\.\.|to|ile)\s*[A-Z]{0,4}\d`)
	compoundRe  = lazy.Regexp(`(?i)\b(high|low|turn|start|shut|power)[- ](side|on|off|up|down)\b`)
)

const negationReach = 40 // characters

// opposites are words that exclude each other. A word counts from its start,
// so "outputs" is an output. With "=" only the whole word counts.
var opposites = [...][][]string{
	{{"input", "vin", "iin", "v_in", "i_in", "giriş"}, {"output", "vout", "iout", "v_out", "i_out", "çıkış"}},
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
	{{"above", "=over", "üzerinde", "üstünde"}, {"below", "=under", "altında"}},
	{{"=rises", "increas", "artar", "arttı", "artış"}, {"=drops", "=dropped", "decreas", "reduc", "azal"}},
	{{"=with"}, {"=without"}},
	{{"active", "etkin"}, {"idle", "standby", "sleep", "inactive", "boşta", "uyku"}},
	{{"internal", "dahili"}, {"external", "harici"}},
}

// The regular expressions above are slow, and most texts have none of these.
var (
	limitHints    = []string{"min", "max", "maks", "typ", "nom", "tipik", "up to", "at most", "at least", "upper", "lower", "azami", "asgari", "en ", "sınır", "≥", "≤"}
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
		if minWordRe().MatchString(s) || strings.Contains(s, "≥") {
			k |= minimum
		}
		if typWordRe().MatchString(s) {
			k |= typical
		}
		if maxWordRe().MatchString(s) || strings.Contains(s, "≤") {
			k |= maximum
		}
		return k
	}
	negation := hasAny(strings.ToLower(near), negationHints)
	switch before, _, _ := strings.Cut(near, "\x00"); {
	case negation && notAboveRe().MatchString(near):
		q.kinds = maximum
	case negation && notBelowRe().MatchString(near):
		q.kinds = minimum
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
	if strings.ContainsAny(text, "-") || hasAny(strings.ToLower(text), []string{" side", " on", " off", " up", " down"}) {
		text = compoundRe().ReplaceAllString(text, "$1$2")
	}
	for _, w := range claimWordRe().FindAllString(text, -1) {
		w = strings.ToLower(w)
		for g, sides := range opposites {
			for s, words := range sides {
				for _, o := range words {
					if whole, ok := strings.CutPrefix(o, "="); ok && w == whole || !ok && strings.HasPrefix(w, o) {
						q.sides[g] |= 1 << s
					}
				}
			}
		}
	}
	return q
}

// fits reports whether nothing in the words about a stated value excludes what
// a note says about it.
func (q qualifiers) fits(stated qualifiers, row bool) bool {
	if stated.negated && !q.negated || q.prohibits && !stated.negated || q.kinds != 0 && stated.kinds != 0 && q.kinds&stated.kinds == 0 {
		return false
	}
	for kind, name := range q.names {
		if other := stated.names[kind]; name != "" && other != "" && name != other {
			return false
		}
	}
	// A sentence that names no limit does not state a maximum.
	if q.kinds != 0 && q.kinds&typical == 0 && stated.kinds == 0 && !row {
		return false
	}
	for g := range q.sides {
		if q.sides[g] != 0 && stated.sides[g] != 0 && q.sides[g]&stated.sides[g] == 0 {
			return false
		}
	}
	return true
}

// conditions returns the values that value i stands with. In "3.3 V at 25 °C
// and 2.8 V at 85 °C" the first belongs to the first.
func conditions(all []Quantity, i int) []Quantity {
	count, at := map[string]int{}, 0
	for j, q := range all {
		if count[q.Base]++; j < i && q.Base == all[i].Base {
			at++
		}
	}
	var out []Quantity
	nth := map[string]int{}
	for _, q := range all {
		n := nth[q.Base]
		nth[q.Base]++
		if q.Base == all[i].Base || count[q.Base] > 1 && count[q.Base] == count[all[i].Base] && n != at {
			continue
		}
		out = append(out, q)
	}
	return out
}

// sameConditions compares the conditions of a claim and of a source. It returns
// -1 when the source gives another value of the same unit, 1 when it gives the
// same one, and 0 when they have nothing to compare.
func sameConditions(claimed, stated []Quantity) int {
	result := 0
	for _, base := range claimed {
		compared, same := false, false
		for _, c := range claimed {
			for _, s := range stated {
				if c.Base == base.Base && s.Base == base.Base {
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
