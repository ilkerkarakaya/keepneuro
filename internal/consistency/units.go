package consistency

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

type unitDef struct {
	base   string
	factor float64
}

var (
	unitsRegexOnce sync.Once
	numericRe      *regexp.Regexp
	exactUnits     = map[string]unitDef{
		"mW": {"W", 1e-3}, "W": {"W", 1}, "kW": {"W", 1e3}, "MW": {"W", 1e6}, "mV": {"V", 1e-3}, "V": {"V", 1}, "kV": {"V", 1e3},
		"mA": {"A", 1e-3}, "A": {"A", 1}, "Hz": {"Hz", 1}, "kHz": {"Hz", 1e3}, "MHz": {"Hz", 1e6}, "GHz": {"Hz", 1e9},
		"B": {"B", 1}, "KB": {"B", 1e3}, "kB": {"B", 1e3}, "MB": {"B", 1e6}, "GB": {"B", 1e9}, "TB": {"B", 1e12},
		"KiB": {"B", 1024}, "MiB": {"B", 1 << 20}, "GiB": {"B", 1 << 30}, "TiB": {"B", 1 << 40},
	}
	lowerUnits = map[string]unitDef{
		"ns": {"s", 1e-9}, "us": {"s", 1e-6}, "µs": {"s", 1e-6}, "μs": {"s", 1e-6}, "ms": {"s", 1e-3}, "s": {"s", 1}, "sec": {"s", 1}, "secs": {"s", 1}, "second": {"s", 1}, "seconds": {"s", 1},
		"m": {"s", 60}, "min": {"s", 60}, "mins": {"s", 60}, "minute": {"s", 60}, "minutes": {"s", 60}, "h": {"s", 3600}, "hr": {"s", 3600}, "hrs": {"s", 3600}, "hour": {"s", 3600}, "hours": {"s", 3600}, "d": {"s", 86400}, "day": {"s", 86400}, "days": {"s", 86400},
		"byte": {"B", 1}, "bytes": {"B", 1}, "kb": {"B", 1e3}, "mb": {"B", 1e6}, "gb": {"B", 1e9}, "tb": {"B", 1e12}, "kib": {"B", 1024}, "mib": {"B", 1 << 20}, "gib": {"B", 1 << 30}, "tib": {"B", 1 << 40},
		"w": {"W", 1}, "kw": {"W", 1e3}, "mv": {"V", 1e-3}, "v": {"V", 1}, "kv": {"V", 1e3}, "ma": {"A", 1e-3}, "a": {"A", 1},
		"hz": {"Hz", 1}, "khz": {"Hz", 1e3}, "mhz": {"Hz", 1e6}, "ghz": {"Hz", 1e9}, "%": {"%", 1}, "pct": {"%", 1}, "percent": {"%", 1},
	}
)

func initUnitsRegexes() {
	unitsRegexOnce.Do(func() {
		numericRe = regexp.MustCompile(`^[+-]?(?:\d(?:_?\d)*(?:\.\d(?:_?\d)*)?|\.\d(?:_?\d)*)(?:[eE][+-]?\d(?:_?\d)*)?$`)
	})
}

// NormalizeValue parses rawVal (underscores, decimals, sign) and converts rawUnit to its base unit.
func NormalizeValue(rawVal, rawUnit string) (float64, string, bool) {
	initUnitsRegexes()
	s := strings.TrimSpace(rawVal)
	if !numericRe.MatchString(s) {
		return 0, "", false
	}
	v, err := strconv.ParseFloat(strings.ReplaceAll(s, "_", ""), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, "", false
	}
	u := strings.TrimSpace(rawUnit)
	if u == "" {
		return v, "", true
	}
	if d, ok := exactUnits[u]; ok {
		return v * d.factor, d.base, true
	}
	low := strings.ToLower(u)
	if d, ok := lowerUnits[low]; ok {
		return v * d.factor, d.base, true
	}
	return v, low, true
}

// ValuesEqual compares two normalized values within a 1e-9 pure relative epsilon.
func ValuesEqual(a, b float64) bool {
	if a == b {
		return true
	}
	return math.Abs(a-b) <= math.Max(math.Abs(a), math.Abs(b))*1e-9
}
