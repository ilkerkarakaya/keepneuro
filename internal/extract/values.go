package extract

import (
	"math"
	"regexp"
	"sort"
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
	quantityRe   *regexp.Regexp
	numberRe     *regexp.Regexp
	measureUnits map[string]measureUnit
	derivedRe    *regexp.Regexp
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
			"mil": {"m", 25.4e-6}, "min": {"s", 60}, "kWh": {"Wh", 1e3}, "Wh": {"Wh", 1}, "mWh": {"Wh", 1e-3}, "mAh": {"Ah", 1e-3}, "Ah": {"Ah", 1},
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
		names := make([]string, 0, len(measureUnits))
		for n := range measureUnits {
			names = append(names, regexp.QuoteMeta(n))
		}
		// Longest first, so that "mAh" is not read as "mA".
		sort.Slice(names, func(i, j int) bool {
			return len(names[i]) > len(names[j]) || len(names[i]) == len(names[j]) && names[i] < names[j]
		})
		num := `[-+]?\d+(?:[.,]\d+)*`
		numberRe = regexp.MustCompile(num)
		quantityRe = regexp.MustCompile(`(` + num + `) ?(` + strings.Join(names, "|") + `)`)
		partNameRe = regexp.MustCompile(`\b[A-Z][A-Z0-9-]*\d[A-Z0-9-]*\b`)
		derivedRe = regexp.MustCompile(`(?i)\b(calculat|comput|estimat|deriv|approx|assum|hesap|tahmin|yaklaşık|varsay)`)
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
	for _, m := range quantityRe.FindAllStringSubmatchIndex(text, -1) {
		if !wholeQuantity(text, m[0], m[1]) {
			continue
		}
		num := text[m[2]:m[3]]
		if m[0] > 0 && num[0] == '-' {
			// "5-60 V" is a range, not a negative number.
			if r, _ := utf8.DecodeLastRuneInString(text[:m[0]]); !unicode.IsSpace(r) && r != '(' && r != '|' && r != '=' && r != ':' {
				num = num[1:]
			}
		}
		u := measureUnits[text[m[4]:m[5]]]
		if v := parseNumber(num); len(v) > 0 {
			out = append(out, Quantity{Raw: num + " " + text[m[4]:m[5]], Value: v[0] * u.factor, Base: u.base, num: v[0], unit: text[m[4]:m[5]]})
		}
	}
	return out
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

// CitedSource is one piece of evidence of a note.
type CitedSource struct {
	Path, Excerpt string
}

type sourceValues struct {
	text    string // folded path and excerpt, to find part names
	values  []Quantity
	numbers []float64
	units   map[string]bool // unit symbols that occur anywhere in the excerpt
}

func readSource(c CitedSource) sourceValues {
	text := unitText.Replace(c.Excerpt)
	s := sourceValues{text: strings.ToLower(c.Path + " " + text), values: Quantities(text), units: map[string]bool{}}
	for _, n := range numberRe.FindAllString(text, -1) {
		s.numbers = append(s.numbers, parseNumber(n)...)
	}
	for _, q := range s.values {
		s.units[q.unit] = true
	}
	for _, w := range strings.FieldsFunc(text, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune("()[]|,;", r) }) {
		if _, ok := measureUnits[w]; ok {
			s.units[w] = true
		}
	}
	return s
}

// supports reports whether the source states the quantity. In a table row the
// unit often has its own column, as in "Input voltage 5 60 V".
func (s sourceValues) supports(q Quantity) bool {
	same := func(a, b float64) bool {
		// Text about P-channel parts often drops the sign of voltages and
		// currents. For a temperature the sign is the value.
		return sameValue(a, b) || (q.Base == "V" || q.Base == "A") && sameValue(math.Abs(a), math.Abs(b))
	}
	for _, v := range s.values {
		if v.Base == q.Base && same(v.Value, q.Value) {
			return true
		}
	}
	if s.units[q.unit] {
		for _, n := range s.numbers {
			if same(n, q.num) {
				return true
			}
		}
	}
	return false
}

// UnsupportedValues returns the quantities of a note that its cited excerpts do
// not state with the same unit. Units are converted, so 0.5 A supports 500 mA.
// When a line names a part and some evidence is about that part, only that
// evidence counts. Code blocks and lines that say the value was calculated or
// estimated are skipped. The check cannot tell whether the sentence is right.
func UnsupportedValues(body string, cited []CitedSource) []string {
	initQuantities()
	var sources []sourceValues
	var out []string
	seen := map[string]bool{}
	fenced := false
	for _, line := range strings.Split(body, "\n") {
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		qs := Quantities(line)
		if len(qs) == 0 || derivedRe.MatchString(line) {
			continue
		}
		if sources == nil {
			for _, c := range cited {
				sources = append(sources, readSource(c))
			}
		}
		about := aboutPart(sources, line)
		for _, q := range qs {
			if seen[q.Raw] {
				continue
			}
			supported := false
			for _, s := range about {
				supported = supported || s.supports(q)
			}
			if !supported {
				seen[q.Raw] = true
				out = append(out, q.Raw)
			}
		}
	}
	return out
}

// aboutPart returns the sources that mention a part named in the line, or all
// sources when none does.
func aboutPart(sources []sourceValues, line string) []sourceValues {
	var about []sourceValues
	for _, s := range sources {
		for _, w := range partNameRe.FindAllString(line, -1) {
			if len(w) >= 5 && strings.Contains(s.text, strings.ToLower(w)) {
				about = append(about, s)
				break
			}
		}
	}
	if about == nil {
		return sources
	}
	return about
}
