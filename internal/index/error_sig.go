package index

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const ErrorSigAnchorPrefix = "errsig:"

var (
	errSigRegexOnce  sync.Once
	errTimestampRe   *regexp.Regexp
	errClockRe       *regexp.Regexp
	errUUIDRe        *regexp.Regexp
	errHexRe         *regexp.Regexp
	errWinPathRe     *regexp.Regexp
	errUnixPathRe    *regexp.Regexp
	errFileLineRe    *regexp.Regexp
	errLineNumRe     *regexp.Regexp
	errEmptyWrapRe   *regexp.Regexp
	errPriorityCueRe *regexp.Regexp
	errGenericStop   map[string]bool
)

func initErrorSigRegexes() {
	errSigRegexOnce.Do(func() {
		errTimestampRe = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b`)
		errClockRe = regexp.MustCompile(`\b\d{2}:\d{2}:\d{2}(?:\.\d+)?\b`)
		errUUIDRe = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
		errHexRe = regexp.MustCompile(`(?i)\b0x[0-9a-f]+\b`)
		errWinPathRe = regexp.MustCompile(`[A-Za-z]:[/\\][^\s"'()\[\]{}]+`)
		errUnixPathRe = regexp.MustCompile(`/(?:home|Users|tmp|var|opt|srv|workspace|root|etc|usr|private)/[^\s"'()\[\]{}]+`)
		// Strip line/column numbers ONLY when attached to a recognized source file extension,
		// never stripping arbitrary ":403" / ":404" HTTP or protocol status codes.
		errFileLineRe = regexp.MustCompile(`(?i)\b[A-Za-z0-9_./-]+\.(?:go|py|ts|tsx|js|jsx|rs|java|kt|cs|c|cc|cpp|h|hpp|rb|php|sh|ps1|yaml|yml|json|toml|sql|tf):\d+(?::\d+)?\b`)
		errLineNumRe = regexp.MustCompile(`(?i)\bline\s+\d+(?:,\s*col(?:umn)?\s+\d+)?\b`)
		errEmptyWrapRe = regexp.MustCompile(`\(\s*\)|\[\s*\]|\{\s*\}`)
		errPriorityCueRe = regexp.MustCompile(`(?i)\b(?:panic|fatal|error|exception|failed|failure|denied|refused|timeout|timed\s+out|deadlock|cannot|invalid|mismatch|corrupt|traceback)\b`)
		errGenericStop = map[string]bool{
			"exit status":      true,
			"exit status 1":    true,
			"exit status 2":    true,
			"exit code 1":      true,
			"exit code 2":      true,
			"command failed":   true,
			"process exited":   true,
			"test failed":      true,
			"tests failed":     true,
			"build failed":     true,
			"npm err":          true,
			"fail":             true,
			"error occurred":   true,
			"operation failed": true,
		}
	})
}

// NormalizeErrorSignature strips ephemeral host paths, source file:line numbers, hex addresses,
// UUIDs, and timestamps so identical failures across machines map to the same canonical text,
// while preserving semantic error/status codes such as HTTP status:403 vs status:404.
func NormalizeErrorSignature(raw string) string {
	initErrorSigRegexes()
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, re := range []*regexp.Regexp{
		errTimestampRe, errClockRe, errUUIDRe, errHexRe,
		errWinPathRe, errUnixPathRe, errFileLineRe, errLineNumRe,
	} {
		s = re.ReplaceAllString(s, " ")
	}
	s = errEmptyWrapRe.ReplaceAllString(s, " ")
	s = strings.ToLower(strings.Join(strings.Fields(s), " "))
	s = strings.Trim(s, " \t\r\n.,;:-_()[]{}\"'`")
	if len(s) > 160 {
		cut := 160
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = strings.TrimSpace(s[:cut])
	}
	return s
}

// ErrorSignatureAnchorKey returns a deterministic B-tree anchor key ("errsig:<16hex>") for
// a normalized error message, or "" when the message is too short or generic to hash safely.
func ErrorSignatureAnchorKey(raw string) string {
	norm := NormalizeErrorSignature(raw)
	if len(norm) < 12 || errGenericStop[norm] {
		return ""
	}
	words := strings.FieldsFunc(norm, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
	informative := 0
	maxWordLen := 0
	for _, w := range words {
		if len(w) >= 3 {
			informative++
			if len(w) > maxWordLen {
				maxWordLen = len(w)
			}
		}
	}
	if informative < 3 {
		return ""
	}
	if maxWordLen < 4 {
		return ""
	}
	sum := sha256.Sum256([]byte(norm))
	return ErrorSigAnchorPrefix + hex.EncodeToString(sum[:8])
}

// ErrorSignatureAnchorKeys extracts up to 6 distinct normalized error anchor keys from multi-line output,
// prioritizing lines with concrete failure cues from bottom to top (where stack/test root errors appear).
func ErrorSignatureAnchorKeys(raw string) []string {
	initErrorSigRegexes()
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if len(out) >= 6 {
			return
		}
		if k := ErrorSignatureAnchorKey(s); k != "" && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	// Pass 1: priority failure-cue lines scanned bottom-to-top (root errors usually appear near output tail).
	for i := len(lines) - 1; i >= 0 && len(out) < 6; i-- {
		if errPriorityCueRe.MatchString(lines[i]) {
			add(lines[i])
		}
	}
	// Pass 2: remaining non-empty lines scanned bottom-to-top.
	for i := len(lines) - 1; i >= 0 && len(out) < 6; i-- {
		add(lines[i])
	}
	return out
}
