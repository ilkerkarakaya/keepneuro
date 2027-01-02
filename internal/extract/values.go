package extract

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Quantity is a number with a unit as written in a text.
type Quantity struct {
	Raw   string  // for example "3.3 V"
	Value float64 // in the base unit
	Base  string
	num   float64 // as written
	unit  string
}

type measureUnit struct {
	base   string
	factor float64
}

var (
	quantityOnce sync.Once
	numberRe     *regexp.Regexp
	measureUnits map[string]measureUnit
	longestUnit  int // bytes
	partNameRe   *regexp.Regexp
)

// unitText folds characters that look the same but have different codes.
var unitText = strings.NewReplacer("\u00b5", "μ", "\u2126", "Ω", "\u2212", "-", "\u2013", "-", "\u2011", "-", "℃", "°C", "º", "°", "\u00a0", " ", "\u202f", " ", "\u2009", " ")

func initQuantities() {
	quantityOnce.Do(func() {
		measureUnits = map[string]measureUnit{
			"%": {"%", 1}, "ppm": {"ppm", 1}, "dB": {"dB", 1}, "dBm": {"dBm", 1}, "dBi": {"dBi", 1}, "°C": {"°C", 1}, "°F": {"°F", 1}, "K": {"K", 1},
			"°C/W": {"K/W", 1}, "K/W": {"K/W", 1}, "lm": {"lm", 1}, "lm/W": {"lm/W", 1}, "lx": {"lx", 1}, "cd": {"cd", 1},
			"rpm": {"rpm", 1}, "bar": {"Pa", 1e5}, "psi": {"Pa", 6894.757293168},
			"mil": {"m", 25.4e-6}, "cm": {"m", 1e-2}, "min": {"s", 60}, "kWh": {"Wh", 1e3}, "Wh": {"Wh", 1}, "mWh": {"Wh", 1e-3}, "mAh": {"Ah", 1e-3}, "Ah": {"Ah", 1},
			"KB": {"B", 1e3}, "MB": {"B", 1e6}, "GB": {"B", 1e9}, "TB": {"B", 1e12}, "KiB": {"B", 1024}, "MiB": {"B", 1 << 20}, "GiB": {"B", 1 << 30},
			"μmol/J": {"mol/J", 1e-6}, "umol/J": {"mol/J", 1e-6}, "μmol/s": {"mol/s", 1e-6}, "umol/s": {"mol/s", 1e-6},
		}
		prefix := map[string]float64{"": 1, "p": 1e-12, "n": 1e-9, "μ": 1e-6, "u": 1e-6, "m": 1e-3, "k": 1e3, "M": 1e6, "G": 1e9}
		for unit, allowed := range map[string]string{"V": " nμumk", "A": " pnμumk", "W": " μumkMG", "Ω": " mkM", "Hz": " mkMG", "F": "pnμum", "H": "nμum", "s": " pnμum", "C": "pnμum", "m": " nμumk", "g": " μumk", "J": " nμumk", "Pa": " mkMG", "bps": " kMG"} {
			for _, p := range allowed {
				name := strings.TrimSpace(string(p))
				measureUnits[name+unit] = measureUnit{unit, prefix[name]}
			}
		}
		measureUnits["ohm"], measureUnits["ohms"], measureUnits["kohm"] = measureUnit{"Ω", 1}, measureUnit{"Ω", 1}, measureUnit{"Ω", 1e3}
		for n := range measureUnits {
			longestUnit = max(longestUnit, len(n))
		}
		numberRe = regexp.MustCompile(`[-+]?\d+(?:[.,]\d+)*`)
		partNameRe = regexp.MustCompile(`\b[A-Z][A-Z0-9-]*\d[A-Z0-9-]*\b`)
	})
}

// IsUnit reports whether a word is a measurement unit.
func IsUnit(w string) bool {
	initQuantities()
	_, ok := measureUnits[w]
	return ok
}

// parseNumber reads "3.3", "3,3", "1,000" and "1.000,5". A separator followed
// by three digits is ambiguous, so both readings are returned.
func parseNumber(s string) []float64 {
	sign := 1.0
	if s[0] == '-' || s[0] == '+' {
		if s[0] == '-' {
			sign = -1
		}
		s = s[1:]
	}
	var out []float64
	add := func(t string) {
		if v, err := strconv.ParseFloat(t, 64); err == nil {
			out = append(out, sign*v)
		}
	}
	i := strings.LastIndexAny(s, ".,")
	if i < 0 {
		add(s)
		return out
	}
	strip := func(t string) string { return strings.NewReplacer(".", "", ",", "").Replace(t) }
	if strings.Count(s, s[i:i+1]) == 1 {
		add(strip(s[:i]) + "." + s[i+1:])
	}
	if len(s)-i-1 == 3 && s[0] != '0' {
		add(strip(s))
	}
	return out
}

// Quantities lists the numbers of a text that carry a measurement unit.
func Quantities(text string) []Quantity {
	initQuantities()
	text = unitText.Replace(text)
	var out []Quantity
	for _, m := range quantitySpans(text) {
		num, unit := text[m.from:m.numEnd], text[m.unit:m.to]
		if v := parseNumber(num); len(v) > 0 {
			u := measureUnits[unit]
			out = append(out, Quantity{Raw: num + " " + unit, Value: v[0] * u.factor, Base: u.base, num: v[0], unit: unit})
		}
	}
	return out
}

type quantitySpan struct{ from, numEnd, unit, to int }

// numbersWithUnit finds every number that a unit follows directly or after one
// space. It does not look at what stands around them. A regular expression with
// all units took most of the time of a value check.
func numbersWithUnit(text string) []quantitySpan {
	var out []quantitySpan
	for i := 0; i < len(text); i++ {
		if !isDigit(text[i]) {
			continue
		}
		s := quantitySpan{from: i}
		if i > 0 && (text[i-1] == '-' || text[i-1] == '+') && (len(out) == 0 || out[len(out)-1].to < i) {
			s.from--
		}
		for i < len(text) && (isDigit(text[i]) || (text[i] == '.' || text[i] == ',') && i+1 < len(text) && isDigit(text[i+1])) {
			i++
		}
		s.numEnd, s.unit = i, i
		if i < len(text) && text[i] == ' ' {
			s.unit++
		}
		// Longest first, so that "mAh" is not read as "mA".
		for n := min(longestUnit, len(text)-s.unit); n > 0; n-- {
			if _, ok := measureUnits[text[s.unit:s.unit+n]]; ok {
				s.to = s.unit + n
				out = append(out, s)
				i = s.to
				break
			}
		}
		i-- // the loop goes on behind the number or the unit
	}
	return out
}

// withoutQuantities replaces each number and its unit by a space.
func withoutQuantities(text string) string {
	var b strings.Builder
	from := 0
	for _, s := range numbersWithUnit(text) {
		b.WriteString(text[from:s.from] + " ")
		from = s.to
	}
	return b.String() + text[from:]
}

// quantitySpans finds the numbers with a unit in folded text.
func quantitySpans(text string) []quantitySpan {
	var out []quantitySpan
	for _, s := range numbersWithUnit(text) {
		if s.from > 0 && text[s.from] == '-' {
			// "5-60 V" is a range, not a negative number.
			if r, _ := utf8.DecodeLastRuneInString(text[:s.from]); !unicode.IsSpace(r) && !strings.ContainsRune("(|=:<>≤≥±~[", r) {
				s.from++
				if unicode.IsDigit(r) || unicode.IsLetter(r) && !insideName(text[:s.from-1]) {
					if wholeQuantity(" "+text[s.from:], 1, 1+s.to-s.from) {
						out = append(out, s)
					}
					continue
				}
			}
		}
		if wholeQuantity(text, s.from, s.to) {
			out = append(out, s)
		}
	}
	return out
}

// insideName reports whether the word at the end of a text has letters and
// digits, as in "LM5164-3V". After a unit, as in "5V-60V", a range goes on.
func insideName(before string) bool {
	word := before[strings.LastIndexAny(before, " \t(|=:,;/")+1:]
	return len(Quantities(word)) == 0
}

// wholeQuantity rejects matches inside identifiers and longer words, such as
// the "4 M" of "Cortex-M4 Motor" or the "10u" of "CAP10uF3".
func wholeQuantity(text string, start, end int) bool {
	if start > 0 {
		r, n := utf8.DecodeLastRuneInString(text[:start])
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == LostGlyph {
			return false
		}
		if (r == '-' || r == '.' || r == ',') && start > n {
			if p, _ := utf8.DecodeLastRuneInString(text[:start-n]); unicode.IsLetter(p) {
				return false
			}
		}
	}
	if end < len(text) {
		r, _ := utf8.DecodeRuneInString(text[end:])
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '/' && endsInUnitSlash(text[end:]) {
			return false
		}
	}
	return true
}

// endsInUnitSlash reports a compound unit that is not in the table, for
// example the "/μs" of "5 V/μs". "5 V/3 A" is two quantities.
func endsInUnitSlash(rest string) bool {
	r, _ := utf8.DecodeRuneInString(rest[1:])
	return unicode.IsLetter(r)
}

func sameValue(a, b float64) bool {
	return a == b || math.Abs(a-b) <= math.Max(math.Abs(a), math.Abs(b))*1e-6
}
