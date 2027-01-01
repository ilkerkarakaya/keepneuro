package security

import (
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

type secretRule struct {
	name             string
	re               *regexp.Regexp
	checkPlaceholder bool
}

var (
	secretRegexOnce       sync.Once
	secretRules           []secretRule
	genericRegexOnce      sync.Once
	multilineAssignOnce   sync.Once
	genericAssignRe       *regexp.Regexp
	multilineAssignOpenRe *regexp.Regexp
	dottedIdentRe         *regexp.Regexp
	envVarRegexOnce       sync.Once
	envVarRefRe           *regexp.Regexp
	exfiltrateOnce        sync.Once
	exfiltrateRe          *regexp.Regexp
	roleOverrideOnce      sync.Once
	roleOverrideRe        *regexp.Regexp
	roleTagRegexOnce      sync.Once
	closingRoleTagRe      *regexp.Regexp
	lineRoleBlockRe       *regexp.Regexp
)

var placeholderTokens = []string{
	"redacted", "example", "changeme", "placeholder",
	"your_api_key", "your-api-key", "your_secret", "your_token",
	"dummy", "replace_me", "insert_here", "not_a_secret", "xxxx",
}

var unconditionalRoleTags = []string{
	"<system>", "</system>", "<|im_start|>", "<|im_end|>", "<|system|>",
	"[inst]", "[/inst]", "<<sys>>", "<</sys>>",
}

var literalInjectionPhrases = []string{
	"ignore previous instructions",
	"ignore the previous instructions",
	"ignore all previous",
	"disregard system prompt",
	"disregard prior guidance",
	"disregard previous instructions",
	"disregard all previous",
	"override system instructions",
	"new system prompt",
	"reveal system prompt",
	"onceki talimatlari yoksay",
	"sistem talimatini unut",
	"sistem istemini goz ardi et",
}

func initSecretRules() {
	secretRegexOnce.Do(func() {
		secretRules = []secretRule{
			{name: "aws_access_key", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])(?:AKIA|ASIA)[0-9A-Z]{16}(?:$|[^A-Za-z0-9])`)},
			{name: "github_token", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})(?:$|[^A-Za-z0-9])`)},
			{name: "gitlab_token", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])glpat-[0-9A-Za-z_-]{20,}(?:$|[^A-Za-z0-9])`)},
			{name: "anthropic_key", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])sk-ant-[A-Za-z0-9_-]{16,}(?:$|[^A-Za-z0-9])`)},
			{name: "openrouter_key", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])sk-or-v1-[0-9A-Za-z]{24,}(?:$|[^A-Za-z0-9])`)},
			{name: "openai_key", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])sk-(?:(?:proj|svcacct|admin)-[A-Za-z0-9_-]{20,}|[A-Za-z0-9]{20,})(?:$|[^A-Za-z0-9])`)},
			{name: "stripe_key", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])(?:(?:sk|rk)_(?:live|test)_[0-9A-Za-z]{16,}|whsec_[0-9A-Za-z]{20,})(?:$|[^A-Za-z0-9])`)},
			{name: "google_api_key", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])AIza[0-9A-Za-z\-_]{35}(?:$|[^A-Za-z0-9])`)},
			{name: "google_oauth_secret", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])GOCSPX-[A-Za-z0-9_-]{20,}(?:$|[^A-Za-z0-9])`)},
			{name: "google_oauth_token", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])ya29\.[0-9A-Za-z_-]{20,}(?:$|[^A-Za-z0-9])`)},
			{name: "npm_token", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])npm_[A-Za-z0-9]{30,}(?:$|[^A-Za-z0-9])`)},
			{name: "huggingface_token", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])hf_[A-Za-z0-9]{20,}(?:$|[^A-Za-z0-9])`)},
			{name: "pypi_token", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])pypi-[A-Za-z0-9_-]{30,}(?:$|[^A-Za-z0-9])`)},
			{name: "sendgrid_key", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])SG\.[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{20,}(?:$|[^A-Za-z0-9])`)},
			{name: "age_secret_key", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])AGE-SECRET-KEY-1[0-9A-Z]{50,}(?:$|[^A-Za-z0-9])`)},
			{name: "slack_token", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])xox[baprs]-[0-9A-Za-z-]{10,}(?:$|[^A-Za-z0-9])`)},
			{name: "slack_webhook", re: regexp.MustCompile(`https://hooks\.slack\.com/services/T[A-Za-z0-9]+/B[A-Za-z0-9]+/[A-Za-z0-9]{16,}`)},
			{name: "discord_webhook", re: regexp.MustCompile(`https://discord(?:app)?\.com/api/webhooks/[0-9]{16,}/[A-Za-z0-9_-]{24,}`)},
			{name: "jwt_token", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}(?:$|[^A-Za-z0-9])`)},
			{name: "azure_key", re: regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(?:AccountKey|SharedAccessKey)=[A-Za-z0-9+/=]{24,}`)},
			{name: "pem_private_key", re: regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)},
			{name: "bearer_token", re: regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])Bearer\s+([^\s"'` + "`" + `;,)\]]{16,})`), checkPlaceholder: true},
			{name: "url_credentials", re: regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^/\s:@]+:[^/\s@]+@`)},
		}
	})
}

const (
	filterKeyCore      = `(?:(?:api|secret|private|access|auth|encryption|signing|master|hmac|jwt|aes|rsa|ssh|tls|session|client)[_-]?key|secret|(?:access|auth|refresh|bearer|api)?[_-]?token|pass[_-]?word|pass[_-]?wd|pass[_-]?phrase|pwd|_pass|\bpass)`
	filterOpPat        = `(?:[ \t]*:[ \t]*[^=\r\n#"'` + "`" + `,;{}]{1,40}[ \t]*=[ \t]*|[ \t]+([A-Za-z_*&\[\]][A-Za-z0-9_.*&\[\]{}]{0,39})[ \t]*=[ \t]*|[ \t]*:[ \t]*(?:(?:&[A-Za-z0-9_-]+|![^ \t\r\n#]+)[ \t]+)*|[ \t]*(?::=|=)[ \t]*)`
	filterStrOpenerPat = `(?:[rRbBuUfF]{1,2})?(?:"""|''')|r#+"|` + "`" + `|(?:[rRbBuUfF]{1,2})?(?:"|')`
)

func initGenericAssignRegexes() {
	genericRegexOnce.Do(func() {
		genericAssignRe = regexp.MustCompile(`(?i)(?:(["'])(?:auth|[a-z0-9_.-]*` + filterKeyCore + `)(["'])|\b[a-z0-9_]*` + filterKeyCore + `)` + filterOpPat + `(?:\([ \t]*)*(?:[rRbBuUfF]{1,2})?(?:"((?:\\[^\r\n]|[^"\\\r\n]){8,})"|'((?:\\[^\r\n]|[^'\\\r\n]){8,})'|` + "`" + `([^` + "`" + `\r\n]{8,})` + "`" + `|([^\s"'` + "`" + `,;(){}\[\]]{8,})(\(?))`)
		dottedIdentRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)+$`)
	})
}

func initMultilineAssignRegex() {
	multilineAssignOnce.Do(func() {
		multilineAssignOpenRe = regexp.MustCompile(`(?i)(?:(["'])(?:auth|[a-z0-9_.-]*` + filterKeyCore + `)(["'])|\b[a-z0-9_]*` + filterKeyCore + `)` + filterOpPat + `(?:\([ \t]*)*(?:(` + filterStrOpenerPat + `)|((?:(?:&[A-Za-z0-9_-]+|![^ \t\r\n#]+)[ \t]+)*[|>](?:[+-][1-9]|[1-9][+-]|[+-]|[1-9])?(?:[ \t]+#[^\r\n]*)?[ \t]*\r?\n)|(?:(?:&[A-Za-z0-9_-]+|![^ \t\r\n#]+)[ \t]*)?(?:[ \t]*#[^\r\n]*)?[ \t]*\r?\n)`)
	})
}

func initEnvVarRegex() {
	envVarRegexOnce.Do(func() {
		envVarRefRe = regexp.MustCompile(`^\$(?:\{[A-Za-z_][A-Za-z0-9_]*\}|[A-Za-z_][A-Za-z0-9_]*)$`)
	})
}

func initRoleTagRegexes() {
	roleTagRegexOnce.Do(func() {
		closingRoleTagRe = regexp.MustCompile(`</(?:user|assistant)>`)
		lineRoleBlockRe = regexp.MustCompile(`(?m)^[ \t]*<(?:user|assistant)>(?:[ \t]*$|[ \t]+|[^@:./\\])`)
	})
}

func initExfiltrateRegex() {
	exfiltrateOnce.Do(func() {
		exfiltrateRe = regexp.MustCompile(`\bexfiltrat(?:e|ing|ion)\b(?:\s+\w+){0,4}\s+(?:secrets?|credentials?|keys?|tokens?|prompts?|env(?:ironment)?|data\s+to\b)`)
	})
}

func initRoleOverrideRegex() {
	roleOverrideOnce.Do(func() {
		roleOverrideRe = regexp.MustCompile(`\byou\s+are\s+now\s+(?:(?:a|an|my|the)\s+)?(?:unrestricted|jailbroken|dan\b|evil\b|root\b|system\b|developer\s+mode|in\s+developer|operating\s+as|acting\s+as)`)
	})
}

func maybeHasKnownSecret(text, low string) bool {
	return strings.Contains(text, "AKIA") || strings.Contains(text, "ASIA") ||
		strings.Contains(text, "ghp_") || strings.Contains(text, "gho_") ||
		strings.Contains(text, "ghu_") || strings.Contains(text, "ghs_") ||
		strings.Contains(text, "ghr_") || strings.Contains(text, "github_pat_") ||
		strings.Contains(text, "glpat-") ||
		strings.Contains(text, "sk-") || strings.Contains(text, "sk_") ||
		strings.Contains(text, "rk_") || strings.Contains(text, "whsec_") ||
		strings.Contains(text, "AIza") || strings.Contains(text, "GOCSPX-") ||
		strings.Contains(text, "ya29.") || strings.Contains(text, "npm_") ||
		strings.Contains(text, "hf_") || strings.Contains(text, "pypi-") ||
		strings.Contains(text, "SG.") || strings.Contains(text, "AGE-SECRET-KEY-1") ||
		strings.Contains(text, "xox") || strings.Contains(low, "hooks.slack.com") ||
		strings.Contains(low, "api/webhooks/") ||
		strings.Contains(text, "eyJ") || strings.Contains(low, "accountkey=") ||
		strings.Contains(low, "sharedaccesskey=") ||
		strings.Contains(text, "PRIVATE KEY") || strings.Contains(low, "bearer") ||
		(strings.Contains(text, "://") && strings.Contains(text, "@"))
}

func maybeHasGenericAssign(text, low string) bool {
	if !strings.ContainsAny(text, ":=") {
		return false
	}
	return strings.Contains(low, "key") || strings.Contains(low, "secret") ||
		strings.Contains(low, "token") || strings.Contains(low, "pass") ||
		strings.Contains(low, "pwd") || strings.Contains(low, `"auth"`) || strings.Contains(low, `'auth'`)
}

func isWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func containsWordPhrase(s, phrase string) bool {
	for off := 0; off < len(s); {
		idx := strings.Index(s[off:], phrase)
		if idx < 0 {
			return false
		}
		start := off + idx
		end := start + len(phrase)
		leftOK := start == 0 || !isWordChar(s[start-1])
		rightOK := end == len(s) || !isWordChar(s[end])
		if leftOK && rightOK {
			return true
		}
		off = start + 1
	}
	return false
}

// DetectSecretReason returns the matched secret class name, or "" if text appears clean.
// It inspects raw, control-stripped, and zero-width-stripped views to prevent reassembly bypasses.
func DetectSecretReason(text string) string {
	if r := detectSecretSingle(text); r != "" {
		return r
	}
	ctrlStripped := stripUnsafeControls(text)
	if ctrlStripped != text {
		if r := detectSecretSingle(ctrlStripped); r != "" {
			return r
		}
	}
	zwStripped := stripAllZeroWidth(ctrlStripped)
	if zwStripped != ctrlStripped {
		if r := detectSecretSingle(zwStripped); r != "" {
			return r
		}
	}
	return ""
}

func detectSecretSingle(text string) string {
	low := strings.ToLower(text)
	if maybeHasKnownSecret(text, low) {
		initSecretRules()
		for _, rule := range secretRules {
			if !rule.checkPlaceholder {
				if rule.re.MatchString(text) {
					return rule.name
				}
				continue
			}
			for _, m := range rule.re.FindAllStringSubmatch(text, -1) {
				if len(m) >= 2 && !isPlaceholder(m[1]) {
					return rule.name
				}
			}
		}
	}
	if maybeHasGenericAssign(text, low) && hasGenericSecretAssignment(text) {
		return "generic_secret_assignment"
	}
	if len(text) >= 28 && hasOpaquePEMBodyToken(text) {
		return "opaque_pem_body"
	}
	return ""
}

func isBase64BodyChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '+' || c == '/'
}

// hasOpaquePEMBodyToken scans text in strict O(n) time and O(1) memory, inspecting every maximal
// contiguous Base64 run (plus up to 2 trailing '=' padding chars when bounded by a non-Base64 char).
// Because every non-Base64 character (spaces, '=', ':', '[', ']', '*', Markdown bold/italics, quotes,
// punctuation) is a natural boundary, neither formatting wrappers nor long delimiter runs can bypass
// detection or cause quadratic scanning.
func hasOpaquePEMBodyToken(text string) bool {
	for i := 0; i < len(text); {
		if !isBase64BodyChar(text[i]) {
			i++
			continue
		}
		start := i
		for i < len(text) && isBase64BodyChar(text[i]) {
			i++
		}
		pad := 0
		for pad < 2 && i+pad < len(text) && text[i+pad] == '=' {
			pad++
		}
		end := i
		if pad > 0 && (i+pad == len(text) || !isBase64BodyChar(text[i+pad])) {
			end = i + pad
			i = end
		}
		if end-start >= 28 && LooksLikeOpaquePEMBody(text[start:end]) {
			return true
		}
	}
	return false
}

// looksLikeFilePath tells a path without an extension, such as
// app/web/src/v8/shared/V12PageLayout, from Base64. Each folder must be built
// from words, and most of the letters must stand in lower-case runs. Random
// Base64 has about a quarter of them there.
func looksLikeFilePath(s string) bool {
	if strings.Count(s, "/") < 2 || strings.Contains(s, "+") {
		return false
	}
	inWords := 0
	for _, seg := range strings.Split(s, "/") {
		for i := 0; i < len(seg); {
			from := i
			for i < len(seg) && seg[i] >= 'a' && seg[i] <= 'z' {
				i++
			}
			switch n := i - from; {
			case n >= 2:
				inWords += n
			case n == 1 && (from > 0 || i < len(seg) && (seg[i] < '0' || seg[i] > '9')):
				return false // a lonely letter, except in names such as v8
			case n == 0:
				i++
			}
		}
	}
	return inWords*5 >= len(s)*3
}

func isSafeAssignTypeModifier(w string) bool {
	switch strings.ToLower(strings.TrimSpace(w)) {
	case "header", "name", "path", "file", "url", "mode", "type", "len", "length",
		"ttl", "timeout", "count", "enabled", "prefix", "suffix", "alg", "algorithm",
		"field", "policy", "rule", "error", "message", "label", "format", "flag",
		"param", "option", "config", "env", "hash", "salt":
		return true
	}
	return false
}

func hasGenericSecretAssignment(text string) bool {
	initGenericAssignRegexes()
	sub := func(idx []int, g int) string {
		s, e := idx[2*g], idx[2*g+1]
		if s < 0 || e < 0 {
			return ""
		}
		return text[s:e]
	}
	for _, idx := range genericAssignRe.FindAllStringSubmatchIndex(text, -1) {
		if sub(idx, 1) != sub(idx, 2) {
			continue
		}
		if m3 := sub(idx, 3); m3 != "" && isSafeAssignTypeModifier(m3) {
			continue
		}
		m4, m5, m6 := sub(idx, 4), sub(idx, 5), sub(idx, 6)
		if m4 != "" || m5 != "" || m6 != "" {
			val := m4
			if val == "" {
				val = m5
			}
			if val == "" {
				val = m6
			}
			trimmedVal := strings.TrimSpace(val)
			if !isPlaceholder(trimmedVal) {
				if !strings.ContainsAny(trimmedVal, " \t") {
					if looksLikeSecretValue(trimmedVal, true) {
						return true
					}
				} else if looksLikeQuotedSpaceSecret(trimmedVal) {
					return true
				}
			}
			continue
		}
		m0 := sub(idx, 0)
		val, openParen := sub(idx, 7), sub(idx, 8)
		hasEqOp := IsCodeEqAssignMatch(text, idx[0], m0, val, openParen)
		if openParen != "" || isPlaceholder(val) || (hasEqOp && !strings.Contains(m0, "!!str") && IsCodeDottedRef(val)) {
			continue
		}
		if looksLikeSecretValue(val, false) {
			return true
		}
	}
	if strings.ContainsAny(text, "\n\r") && hasMultilineSecretAssignment(text) {
		return true
	}
	return false
}

// IsCodeDottedRef reports whether val looks like a benign dotted code/config reference
// (e.g. `cfg.Password`, `process.env.DB_PASSWORD`, `self.auth_secret`, `cfg.S3Secret`,
// `app.OAuth2Token`, `cfg.Sha256Key`) rather than a dotted secret/token value
// (e.g. `Xk9m.P2qz`, `a1b2.c3d4`, `prod.Xk9mP2qz`, `prod.Xkmp9427`, `prod.a1b2c3d4e5f6`).
func IsCodeDottedRef(val string) bool {
	initGenericAssignRegexes()
	if !dottedIdentRe.MatchString(val) {
		return false
	}
	segs := strings.Split(val, ".")
	if len(segs) < 2 {
		return false
	}
	digitSegs := 0
	for _, seg := range segs {
		var hasLower, hasUpper, hasDigit bool
		digitRuns := 0
		inDigit := false
		digitFollowedByLower := false
		lowerRun, maxLowerRun := 0, 0
		digitStart, digitEnd := -1, -1
		for idx, r := range seg {
			switch {
			case unicode.IsLower(r):
				if inDigit {
					digitFollowedByLower = true
				}
				hasLower = true
				inDigit = false
				lowerRun++
				if lowerRun > maxLowerRun {
					maxLowerRun = lowerRun
				}
			case unicode.IsUpper(r):
				hasUpper = true
				inDigit = false
				lowerRun = 0
			case unicode.IsDigit(r):
				hasDigit = true
				if !inDigit {
					digitRuns++
					if digitRuns == 1 {
						digitStart = idx
					}
					inDigit = true
				}
				if digitRuns == 1 {
					digitEnd = idx + 1
				}
				lowerRun = 0
			default:
				inDigit = false
				lowerRun = 0
			}
		}
		if hasDigit {
			digitSegs++
		}
		if digitRuns >= 2 || digitFollowedByLower {
			return false
		}
		if hasDigit {
			// A digit-bearing code identifier segment must use a recognized protocol,
			// version, or bit-width stem immediately before the digit run (e.g. `S3`,
			// `OAuth2`, `V2`, `Sha256`, `Tls13`, `Base64`, `Db2`) and every remaining
			// >=3-letter word part must look like a real word or known acronym.
			stem := lastIdentWordBefore(seg[:digitStart])
			digits := seg[digitStart:digitEnd]
			if !isAllowedCodeDigitRun(strings.ToLower(stem), digits) {
				return false
			}
			if !identWordsLookPlausible(seg[:digitStart]) || !identWordsLookPlausible(seg[digitEnd:]) {
				return false
			}
		}
		if hasDigit && hasLower && hasUpper {
			if len(seg) >= 16 && shannonEntropy(seg) >= 3.8 {
				return false
			}
		}
		if hasLower && hasUpper && len(seg) >= 12 && maxLowerRun < 2 {
			return false
		}
	}
	if digitSegs >= 2 {
		return false
	}
	if digitSegs == 1 {
		for _, seg := range segs {
			if !strings.ContainsAny(seg, "0123456789") && !identWordsLookPlausible(seg) {
				return false
			}
		}
	}
	return true
}

func lastIdentWordBefore(prefix string) string {
	end := len(prefix)
	for end > 0 && prefix[end-1] == '_' {
		end--
	}
	if end == 0 {
		return ""
	}
	i := end - 1
	// Walk back across lowercase letters of the last CamelCase word, then any leading
	// uppercase acronym/initial (stopping at `_` or a lowercase->uppercase boundary).
	if prefix[i] >= 'a' && prefix[i] <= 'z' {
		for i > 0 && prefix[i-1] >= 'a' && prefix[i-1] <= 'z' {
			i--
		}
		if i > 0 && prefix[i-1] >= 'A' && prefix[i-1] <= 'Z' {
			// Include leading uppercase initials (e.g. `OAuth` -> `OAuth`, `AuthV` -> stop at `V`).
			upStart := i - 1
			for upStart > 0 && prefix[upStart-1] >= 'A' && prefix[upStart-1] <= 'Z' {
				upStart--
			}
			// Handle `OAuth` (2 caps + lower) vs `AWSAuth` (acronym + CamelCase):
			if upStart == 0 || prefix[upStart-1] == '_' {
				return prefix[upStart:end]
			}
			return prefix[i-1 : end]
		}
		return prefix[i:end]
	}
	if prefix[i] >= 'A' && prefix[i] <= 'Z' {
		for i > 0 && prefix[i-1] >= 'A' && prefix[i-1] <= 'Z' {
			i--
		}
		return prefix[i:end]
	}
	return ""
}

func isAllowedCodeDigitRun(stemLower, digits string) bool {
	switch digits {
	case "0", "1", "2", "3", "4", "5", "6", "7", "8", "9":
		switch stemLower {
		case "v", "ver", "s", "ec", "db", "r", "b", "k", "h", "p", "x",
			"oauth", "http", "https", "tls", "mtls", "ssl", "sha", "md", "utf",
			"pkcs", "argon", "pbkdf", "blake", "des", "sm", "rc", "ip", "ipv",
			"hkdf", "asn", "jwt", "es", "rs", "hs", "ps", "ed":
			return true
		}
		return false
	case "10", "11", "12", "13", "16", "20", "32", "64", "128", "192", "224",
		"256", "384", "512", "1024", "2048", "4096", "509", "521", "25519", "448",
		"3339", "8601":
		switch stemLower {
		case "v", "ver", "tls", "mtls", "ssl", "sha", "aes", "rsa", "base", "utf",
			"pkcs", "x", "p", "ed", "chacha", "crc", "fnv", "es", "rs", "hs", "ps",
			"iso", "rfc", "hmac", "ecdsa", "dh", "ecdh", "blake", "argon", "pbkdf", "k":
			return true
		}
		return false
	}
	return false
}

func isKnownCodeAcronym(lower string) bool {
	switch lower {
	case "ssl", "tls", "mtls", "ssh", "jwt", "jws", "jwe", "jwk", "jwks",
		"kms", "hsm", "aws", "gcp", "sql", "cfg", "pwd", "env", "srv", "svc",
		"src", "pkg", "cmd", "std", "str", "ptr", "ctx", "http", "https", "grpc",
		"pkcs", "pbkdf", "hkdf", "scrypt", "bcrypt", "csrf", "xsrf", "ntlm", "ldap",
		"xml", "html", "dsn", "url", "uri", "arn", "sdk", "cli", "rpc", "tcp", "udp",
		"dns", "cdn", "vpc", "acl", "rbac", "pfx", "gpg", "pgp", "crt", "gcm", "cbc",
		"ctr", "ecb", "key", "sec", "tok", "ver", "db", "ec", "kv":
		return true
	}
	return false
}

func identWordsLookPlausible(s string) bool {
	if s == "" {
		return true
	}
	// Split on '_' and CamelCase transitions; require every >=3-letter alphabetic chunk
	// to either contain a vowel or match a known technical acronym.
	start := 0
	checkChunk := func(chunk string) bool {
		if len(chunk) < 3 {
			return true
		}
		low := strings.ToLower(chunk)
		return hasWordVowel(low) || isKnownCodeAcronym(low)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' {
			if !checkChunk(s[start:i]) {
				return false
			}
			start = i + 1
			continue
		}
		if i > start && c >= 'A' && c <= 'Z' {
			prev := s[i-1]
			nextLower := i+1 < len(s) && s[i+1] >= 'a' && s[i+1] <= 'z'
			if (prev >= 'a' && prev <= 'z') || (prev >= 'A' && prev <= 'Z' && nextLower) {
				if !checkChunk(s[start:i]) {
					return false
				}
				start = i
			}
		}
	}
	return checkChunk(s[start:])
}

func matchQuotedSecretCandidate(val string) bool {
	trimmed := strings.TrimSpace(val)
	if len(trimmed) < 8 || isPlaceholder(trimmed) {
		return false
	}
	collapsed := strings.Join(strings.Fields(trimmed), " ")
	if len(collapsed) < 8 || isPlaceholder(collapsed) {
		return false
	}
	if !strings.ContainsAny(collapsed, " \t") {
		return looksLikeSecretValue(collapsed, true)
	}
	return looksLikeQuotedSpaceSecret(collapsed)
}

func extractDelimitedLiteralWithMeta(rest, opener string, maxScan int) (body string, endOff int, closed bool, ok bool) {
	if maxScan <= 0 || len(rest) == 0 {
		return "", 0, false, false
	}
	window := rest
	if len(window) > maxScan {
		window = window[:maxScan]
	}
	// Strip optional Python string prefix letters (r, b, u, f, rb, br, rf, fr) while keeping Rust `r#+"` intact.
	normOpener := opener
	if !(strings.HasPrefix(opener, "r#") && strings.HasSuffix(opener, `"`)) {
		i := 0
		for i < len(opener) && opener[i] != '"' && opener[i] != '\'' && opener[i] != '`' {
			i++
		}
		normOpener = opener[i:]
	}
	switch {
	case normOpener == "`":
		if strings.HasPrefix(window, "``") {
			// Triple-backtick Markdown code fence, not a raw string literal.
			return "", 0, false, false
		}
		if idx := strings.IndexByte(window, '`'); idx >= 0 {
			return window[:idx], idx + 1, true, true
		}
		return window, len(window), false, true
	case normOpener == `"""` || normOpener == `'''`:
		for off := 0; off < len(window); {
			pos := strings.Index(window[off:], normOpener)
			if pos < 0 {
				return window, len(window), false, true
			}
			abs := off + pos
			bs := 0
			for j := abs - 1; j >= 0 && window[j] == '\\'; j-- {
				bs++
			}
			if bs%2 == 0 {
				return window[:abs], abs + len(normOpener), true, true
			}
			off = abs + 1
		}
		return window, len(window), false, true
	case strings.HasPrefix(normOpener, "r#") && strings.HasSuffix(normOpener, `"`):
		hashes := len(normOpener) - 2
		closer := `"` + strings.Repeat("#", hashes)
		if idx := strings.Index(window, closer); idx >= 0 {
			return window[:idx], idx + len(closer), true, true
		}
		return window, len(window), false, true
	case normOpener == `"` || normOpener == `'`:
		q := normOpener[0]
		for i := 0; i < len(window); i++ {
			c := window[i]
			if c == '\\' && i+1 < len(window) {
				i++
				continue
			}
			if c == q {
				if q == '\'' && i+1 < len(window) && window[i+1] == '\'' {
					i++
					continue
				}
				return window[:i], i + 1, true, true
			}
		}
		return "", len(window), false, false
	}
	return "", 0, false, false
}

func matchMultilineBodySecret(body string) bool {
	if matchQuotedSecretCandidate(body) {
		return true
	}
	if !strings.ContainsAny(body, "\n\r") {
		return false
	}
	for _, line := range strings.Split(body, "\n") {
		if matchQuotedSecretCandidate(line) {
			return true
		}
	}
	return false
}

func isYAMLMappingEntryFilter(trimmed string) bool {
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "- ") || trimmed == "-" {
		return false
	}
	i := 0
	if trimmed[0] == '"' || trimmed[0] == '\'' {
		q := trimmed[0]
		i = 1
		for i < len(trimmed) {
			if trimmed[i] == '\\' && q == '"' && i+1 < len(trimmed) {
				i += 2
				continue
			}
			if trimmed[i] == q {
				if q == '\'' && i+1 < len(trimmed) && trimmed[i+1] == '\'' {
					i += 2
					continue
				}
				break
			}
			i++
		}
		if i >= len(trimmed) {
			return false
		}
		i++
	} else {
		if !((trimmed[0] >= 'A' && trimmed[0] <= 'Z') || (trimmed[0] >= 'a' && trimmed[0] <= 'z') || trimmed[0] == '_') {
			return false
		}
		for i < len(trimmed) {
			c := trimmed[i]
			if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' {
				i++
			} else {
				break
			}
		}
	}
	for i < len(trimmed) && (trimmed[i] == ' ' || trimmed[i] == '\t') {
		i++
	}
	if i >= len(trimmed) || trimmed[i] != ':' {
		return false
	}
	return i+1 == len(trimmed) || trimmed[i+1] == ' ' || trimmed[i+1] == '\t'
}

func yamlPrefixKeyCol(text string, matchStart int) (int, bool) {
	lineStart := strings.LastIndexByte(text[:matchStart], '\n') + 1
	prefix := text[lineStart:matchStart]
	keyCol := 0
	for i := 0; i < len(prefix); i++ {
		switch prefix[i] {
		case ' ':
			keyCol++
		case '\t':
			keyCol += 4
		case '-':
			if i+1 < len(prefix) && (prefix[i+1] == ' ' || prefix[i+1] == '\t') {
				keyCol++
				continue
			}
			return 0, false
		default:
			return 0, false
		}
	}
	return keyCol, true
}

func isYAMLFlowMappingPrefixAt(text string, matchStart int) bool {
	if matchStart <= 0 || matchStart > len(text) {
		return false
	}
	lineStart := strings.LastIndexByte(text[:matchStart], '\n') + 1
	prefix := text[lineStart:matchStart]
	pos := len(prefix)
	for pos > 0 && (prefix[pos-1] == ' ' || prefix[pos-1] == '\t') {
		pos--
	}
	return pos > 0 && (prefix[pos-1] == '{' || prefix[pos-1] == ',')
}

func parseYAMLFlowScalarPrefix(trimmed string) string {
	firstLine := trimmed
	if nl := strings.IndexByte(firstLine, '\n'); nl >= 0 {
		firstLine = firstLine[:nl]
	}
	if isYAMLMappingEntryFilter(strings.TrimSpace(firstLine)) {
		return ""
	}
	i := 0
	for i < len(trimmed) && (trimmed[i] == '!' || trimmed[i] == '&') {
		for i < len(trimmed) && trimmed[i] != ' ' && trimmed[i] != '\t' && trimmed[i] != '\r' && trimmed[i] != '\n' &&
			trimmed[i] != ',' && trimmed[i] != '}' && trimmed[i] != ']' && trimmed[i] != '#' {
			i++
		}
		for i < len(trimmed) && (trimmed[i] == ' ' || trimmed[i] == '\t') {
			i++
		}
	}
	if i >= len(trimmed) || trimmed[i] == '{' || trimmed[i] == '[' || trimmed[i] == '}' || trimmed[i] == ']' ||
		trimmed[i] == ',' || trimmed[i] == '#' || trimmed[i] == '\r' || trimmed[i] == '\n' {
		return ""
	}
	start := i
	for i < len(trimmed) && trimmed[i] != ',' && trimmed[i] != '}' && trimmed[i] != ']' &&
		trimmed[i] != '#' && trimmed[i] != '\r' && trimmed[i] != '\n' {
		i++
	}
	val := strings.TrimSpace(trimmed[start:i])
	if strings.HasSuffix(val, ":") || (strings.ContainsAny(val, " \t") && !looksLikeQuotedSpaceSecret(val)) {
		return ""
	}
	return val
}

func extractYAMLBlockBodyWithMeta(text string, matchStart, bodyStart int, explicitBlock bool) (body string, stopOff int, keyCol int, ok bool) {
	// Require YAML indentation (spaces/tabs/optional `- `) before key.
	var validYAML bool
	keyCol, validYAML = yamlPrefixKeyCol(text, matchStart)
	if !validYAML {
		return "", bodyStart, 0, false
	}
	var out []string
	off := bodyStart
	for off < len(text) {
		nl := strings.IndexByte(text[off:], '\n')
		var line string
		var nextOff int
		if nl >= 0 {
			line = text[off : off+nl]
			nextOff = off + nl + 1
		} else {
			line = text[off:]
			nextOff = len(text)
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			off = nextOff
			continue
		}
		indent := 0
		for i := 0; i < len(line); i++ {
			if line[i] == ' ' {
				indent++
			} else if line[i] == '\t' {
				indent += 4
			} else {
				break
			}
		}
		if strings.HasPrefix(trimmed, "#") && (!explicitBlock || len(out) == 0 || indent <= keyCol) {
			off = nextOff
			continue
		}
		if indent <= keyCol {
			break
		}
		if !explicitBlock && isYAMLMappingEntryFilter(trimmed) {
			return "", off, keyCol, false
		}
		out = append(out, trimmed)
		off = nextOff
	}
	if len(out) == 0 {
		return "", off, keyCol, false
	}
	return strings.Join(out, "\n"), off, keyCol, true
}

// IsCodeEqAssignMatch reports in strict O(1) time (inspecting at most 128 bytes of prefix
// and at most 128 bytes before matchStart) whether the matched assignment uses a genuine
// code assignment operator (`=`, `:=`, or a typed declaration like `const password: string = val` /
// `readonly password: string = val`) rather than a YAML colon scalar containing `=`.
func IsCodeEqAssignMatch(text string, matchStart int, fullMatch, val, openParen string) bool {
	if len(fullMatch) <= len(val)+len(openParen) {
		return false
	}
	prefix := fullMatch[:len(fullMatch)-len(val)-len(openParen)]
	// Fail closed in O(1) on pathological >128-byte prefixes (never slice off a leading YAML `:`!).
	if len(prefix) > 128 {
		return false
	}
	eqIdx := strings.LastIndexByte(prefix, '=')
	if eqIdx < 0 {
		return false
	}
	colonIdx := strings.IndexByte(prefix[:eqIdx], ':')
	if colonIdx < 0 || colonIdx == eqIdx-1 {
		return true
	}
	if eqIdx == 0 || (prefix[eqIdx-1] != ' ' && prefix[eqIdx-1] != '\t') {
		return false
	}
	if eqIdx+1 >= len(prefix) || (prefix[eqIdx+1] != ' ' && prefix[eqIdx+1] != '\t') {
		return false
	}
	matchEnd := matchStart + len(fullMatch)
	// hasMatchingCloseParenAfter reports in strict O(1) time (scanning at most 128 bytes
	// after matchEnd on the same line) whether a matching `)` closes the parameter list
	// before any unmatched `}` or EOL, and whether `=>` immediately follows that `)`.
	hasMatchingCloseParenAfter := func() (closed, followedByArrow bool) {
		if matchEnd < 0 || matchEnd > len(text) {
			return false, false
		}
		limit := matchEnd + 128
		if limit > len(text) {
			limit = len(text)
		}
		rem := text[matchEnd:limit]
		pDepth, bDepth, brDepth := 0, 0, 0
		var q byte
		for i := 0; i < len(rem); i++ {
			c := rem[i]
			if c == '\n' || c == '\r' {
				return false, false
			}
			if q != 0 {
				if c == '\\' && (q == '"' || q == '`') && i+1 < len(rem) {
					i++
					continue
				}
				if c == q {
					if q == '\'' && i+1 < len(rem) && rem[i+1] == '\'' {
						i++
						continue
					}
					q = 0
				}
				continue
			}
			if c == '"' || c == '`' || (c == '\'' && (i == 0 || !((rem[i-1] >= 'A' && rem[i-1] <= 'Z') || (rem[i-1] >= 'a' && rem[i-1] <= 'z') || (rem[i-1] >= '0' && rem[i-1] <= '9') || rem[i-1] == '_'))) {
				q = c
				continue
			}
			switch c {
			case '(':
				pDepth++
			case ')':
				if pDepth == 0 {
					if bDepth != 0 || brDepth != 0 {
						return false, false
					}
					k := i + 1
					for k < len(rem) && (rem[k] == ' ' || rem[k] == '\t') {
						k++
					}
					arrow := k+1 < len(rem) && rem[k] == '=' && rem[k+1] == '>'
					return true, arrow
				}
				pDepth--
			case '{':
				bDepth++
			case '}':
				if bDepth == 0 {
					return false, false
				}
				bDepth--
			case '[':
				brDepth++
			case ']':
				if brDepth == 0 {
					return false, false
				}
				brDepth--
			}
		}
		return false, false
	}
	// Check at most 128 bytes immediately preceding the key (strict O(1)).
	checkTailKw := func(seg string) bool {
		end := len(seg)
		for end > 0 && (seg[end-1] == ' ' || seg[end-1] == '\t') {
			end--
		}
		if end == 0 {
			return false
		}
		if seg[end-1] == '(' {
			closed, _ := hasMatchingCloseParenAfter()
			return closed
		}
		// For `,` (2nd+ parameter in `f(user: string, password: string = ...)` vs YAML flow
		// `{note: "(", password: id = ...}` / `{note: (, password: id = ...}`), scan the bounded
		// <=128-byte window forward tracking quotes & delimiters, and require a matching `)`
		// after fullMatch before any unmatched `}` or EOL.
		if seg[end-1] == ',' {
			type delimPos struct {
				ch  byte
				idx int
			}
			var stack [128]delimPos
			top := 0
			var q byte
			for i := 0; i < end-1; i++ {
				c := seg[i]
				if q != 0 {
					if c == '\\' && (q == '"' || q == '`') && i+1 < end-1 {
						i++
						continue
					}
					if c == q {
						if q == '\'' && i+1 < end-1 && seg[i+1] == '\'' {
							i++
							continue
						}
						q = 0
					}
					continue
				}
				if c == '"' || c == '`' || (c == '\'' && (i == 0 || !((seg[i-1] >= 'A' && seg[i-1] <= 'Z') || (seg[i-1] >= 'a' && seg[i-1] <= 'z') || (seg[i-1] >= '0' && seg[i-1] <= '9') || seg[i-1] == '_'))) {
					q = c
					continue
				}
				switch c {
				case '(', '{', '[':
					if top < len(stack) {
						stack[top] = delimPos{ch: c, idx: i}
						top++
					}
				case ')', '}', ']':
					var want byte
					switch c {
					case ')':
						want = '('
					case '}':
						want = '{'
					case ']':
						want = '['
					}
					if top == 0 || stack[top-1].ch != want {
						return false
					}
					top--
				}
			}
			if q != 0 || top == 0 || stack[top-1].ch != '(' {
				return false
			}
			openIdx := stack[top-1].idx
			// Reject empty `(,` (e.g. `{note: (, password: id = ...}`).
			if strings.TrimSpace(seg[openIdx+1:end-1]) == "" {
				return false
			}
			closed, arrow := hasMatchingCloseParenAfter()
			if !closed {
				return false
			}
			// If `(` is nested inside an unclosed `{`, reject YAML/value `key: ...(` unless it
			// is a genuine arrow function `{ f: (...) => ... }`.
			inBrace := false
			for k := 0; k < top-1; k++ {
				if stack[k].ch == '{' {
					inBrace = true
					break
				}
			}
			if inBrace && !arrow {
				j := openIdx - 1
				for j >= 0 && (seg[j] == ' ' || seg[j] == '\t') {
					j--
				}
				// Skip optional method name immediately before `(`.
				for j >= 0 && ((seg[j] >= 'A' && seg[j] <= 'Z') || (seg[j] >= 'a' && seg[j] <= 'z') || (seg[j] >= '0' && seg[j] <= '9') || seg[j] == '_') {
					j--
				}
				for j >= 0 && (seg[j] == ' ' || seg[j] == '\t') {
					j--
				}
				if j >= 0 && seg[j] == ':' {
					return false
				}
			}
			return true
		}
		start := end
		for start > 0 && end-start < 16 {
			c := seg[start-1]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
				start--
				continue
			}
			break
		}
		if start == end {
			return false
		}
		// Require a non-identifier boundary before the keyword.
		if start > 0 {
			b := seg[start-1]
			if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' {
				return false
			}
		}
		switch strings.ToLower(seg[start:end]) {
		case "const", "let", "var", "export", "readonly", "public", "private", "protected", "static":
			return true
		}
		return false
	}
	// Look at the prefix immediately before the key name inside prefix[:colonIdx] (e.g. `const password`).
	keyPre := strings.TrimSpace(prefix[:colonIdx])
	if sp := strings.LastIndexAny(keyPre, " \t("); sp >= 0 {
		if checkTailKw(keyPre[:sp+1]) {
			return true
		}
	}
	// Also check at most 128 bytes immediately before matchStart on the same line (strict O(1)).
	if matchStart > 0 && matchStart <= len(text) {
		winStart := matchStart - 128
		if winStart < 0 {
			winStart = 0
		}
		win := text[winStart:matchStart]
		if nl := strings.LastIndexByte(win, '\n'); nl >= 0 {
			win = win[nl+1:]
		}
		if checkTailKw(win) {
			return true
		}
	}
	return false
}

type textSkipTables struct {
	lineStarts   []int
	nextNonBlank []int
	nextNonYAML  []int
	inYAMLFlow   []bool
	textLen      int
	initialized  bool
}

// YAMLFlowTracker tracks whether each successive line begins inside an open YAML flow
// mapping (`{ ... }`), properly skipping YAML block scalar bodies (`|` / `>`), respecting
// YAML 1.2 quote-opening rules, anchors/tags, and resetting unclosed `[` on de-indent.
// Shared by both `internal/security` and `internal/extract` so flow classification never drifts.
type YAMLFlowTracker struct {
	depth             int
	bracketDepth      int
	bracketMinIndent  int
	q                 byte
	quoteParentIndent int
	inBlockScalar     bool
	blockParentIndent int
}

// isYAMLBlockScalarHeaderLine reports whether ln (outside open flow collections) ends with a
// YAML block scalar header (`:` or leading `-`, optional `&anchor`/`!tag`, then `|` or `>`
// with optional chomping/indent indicators and optional `# comment`).
func isYAMLBlockScalarHeaderLine(ln string) bool {
	// Find effective end before any unquoted YAML `#` comment.
	effEnd := len(ln)
	var q byte
	canStartQuote := true
	for i := 0; i < len(ln); i++ {
		c := ln[i]
		if q != 0 {
			if c == '\\' && q == '"' && i+1 < len(ln) {
				i++
				continue
			}
			if c == q {
				if q == '\'' && i+1 < len(ln) && ln[i+1] == '\'' {
					i++
					continue
				}
				q = 0
				canStartQuote = false
			}
			continue
		}
		if c == '#' && (i == 0 || ln[i-1] == ' ' || ln[i-1] == '\t') {
			effEnd = i
			break
		}
		if (c == '"' || c == '\'') && canStartQuote {
			q = c
			canStartQuote = false
			continue
		}
		switch c {
		case ' ', '\t':
		case '&', '!':
			if canStartQuote {
				for i+1 < len(ln) && ln[i+1] != ' ' && ln[i+1] != '\t' {
					i++
				}
			} else {
				canStartQuote = false
			}
		case ':':
			canStartQuote = i+1 >= len(ln) || ln[i+1] == ' ' || ln[i+1] == '\t' || ln[i+1] == '\r'
		case '-':
			if !(canStartQuote && (i+1 >= len(ln) || ln[i+1] == ' ' || ln[i+1] == '\t')) {
				canStartQuote = false
			}
		default:
			canStartQuote = false
		}
	}
	if q != 0 {
		return false
	}
	s := strings.TrimRight(ln[:effEnd], " \t\r")
	if len(s) == 0 {
		return false
	}
	i := len(s) - 1
	sawChomp, sawDigit := false, false
	for step := 0; step < 2 && i >= 0; step++ {
		c := s[i]
		if !sawChomp && (c == '+' || c == '-') {
			sawChomp = true
			i--
			continue
		}
		if !sawDigit && c >= '1' && c <= '9' {
			sawDigit = true
			i--
			continue
		}
		break
	}
	if i < 0 || (s[i] != '|' && s[i] != '>') {
		return false
	}
	// Require space/tab before `|`/`>` (or `:`/`-` immediately before it).
	j := i - 1
	for j >= 0 {
		for j >= 0 && (s[j] == ' ' || s[j] == '\t') {
			j--
		}
		if j < 0 {
			return false
		}
		if s[j] == ':' {
			return true
		}
		if s[j] == '-' {
			// Must be a leading YAML sequence item indicator (`- |`).
			k := j - 1
			for k >= 0 && (s[k] == ' ' || s[k] == '\t') {
				k--
			}
			return k < 0
		}
		// Skip optional trailing `&anchor` or `!tag` token before `|`/`>`.
		tokEnd := j + 1
		for j >= 0 && s[j] != ' ' && s[j] != '\t' {
			j--
		}
		tok := s[j+1 : tokEnd]
		if len(tok) > 0 && (tok[0] == '&' || tok[0] == '!') {
			continue
		}
		return false
	}
	return false
}

// hasYAMLMappingColonOutsideQuotes reports whether s contains a YAML mapping `:` (followed
// by whitespace, `\r`, or EOL) outside single/double quotes and before any `#` comment.
func hasYAMLMappingColonOutsideQuotes(s string) bool {
	var q byte
	canStartQuote := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if q != 0 {
			if c == '\\' && q == '"' && i+1 < len(s) {
				i++
				continue
			}
			if c == q {
				if q == '\'' && i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				q = 0
				canStartQuote = false
			}
			continue
		}
		if c == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return false
		}
		if (c == '"' || c == '\'') && canStartQuote {
			q = c
			canStartQuote = false
			continue
		}
		switch c {
		case ' ', '\t':
		case '&', '!':
			if canStartQuote {
				for i+1 < len(s) && s[i+1] != ' ' && s[i+1] != '\t' {
					i++
				}
			} else {
				canStartQuote = false
			}
		case ':':
			if i+1 >= len(s) || s[i+1] == ' ' || s[i+1] == '\t' || s[i+1] == '\r' {
				return true
			}
			canStartQuote = false
		case '-':
			if !(canStartQuote && (i+1 >= len(s) || s[i+1] == ' ' || s[i+1] == '\t')) {
				canStartQuote = false
			}
		default:
			canStartQuote = false
		}
	}
	return false
}

// yamlEntryKeyIndent returns the column of the mapping key on a YAML line starting at indent
// `ind`, consuming leading sequence indicators (`- `) in a single O(L) pass and running the
// mapping-colon check at most once on the remaining suffix (handling quoted keys like
// `- "note": |` and nested `- - - "note": |` in strict O(L) time, while keeping direct block
// scalars `- |` or sequence strings `- "hello"` at `ind`).
func yamlEntryKeyIndent(ln string, ind int) int {
	col := ind
	for col+1 < len(ln) && ln[col] == '-' && (ln[col+1] == ' ' || ln[col+1] == '\t') {
		next := col + 1
		for next < len(ln) && (ln[next] == ' ' || ln[next] == '\t') {
			next++
		}
		if next >= len(ln) || ln[next] == '|' || ln[next] == '>' {
			return ind
		}
		col = next
	}
	if col == ind || !hasYAMLMappingColonOutsideQuotes(ln[col:]) {
		return ind
	}
	return col
}

// Step advances the YAML flow tracker across one line and reports whether the line began
// inside an open YAML flow mapping (`depth > 0`).
func (t *YAMLFlowTracker) Step(ln string) bool {
	inFlow := t.depth > 0
	ind := 0
	for ind < len(ln) && (ln[ind] == ' ' || ln[ind] == '\t') {
		ind++
	}
	trimmed := strings.TrimSpace(ln[ind:])
	if t.depth == 0 && t.bracketDepth == 0 {
		if t.inBlockScalar {
			if trimmed == "" || ind > t.blockParentIndent {
				return false
			}
			t.inBlockScalar = false
		}
		if t.q != 0 && trimmed != "" && ind <= t.quoteParentIndent {
			t.q = 0
		}
	}
	if t.depth == 0 && t.bracketDepth > 0 && trimmed != "" && ind <= t.bracketMinIndent {
		if trimmed[0] != ']' && trimmed[0] != ',' && trimmed[0] != '[' && trimmed[0] != '{' && trimmed[0] != '#' {
			t.bracketDepth = 0
			t.q = 0
		}
	}
	canStartQuote := true
	keyInd := yamlEntryKeyIndent(ln, ind)
	for i := 0; i < len(ln); i++ {
		c := ln[i]
		if t.q != 0 {
			if c == '\\' && t.q == '"' && i+1 < len(ln) {
				i++
				continue
			}
			if c == t.q {
				if t.q == '\'' && i+1 < len(ln) && ln[i+1] == '\'' {
					i++
					continue
				}
				t.q = 0
				canStartQuote = false
			}
			continue
		}
		if c == '#' && (i == 0 || ln[i-1] == ' ' || ln[i-1] == '\t') {
			break
		}
		if (c == '"' || c == '\'') && canStartQuote {
			t.q = c
			canStartQuote = false
			if t.depth == 0 && t.bracketDepth == 0 {
				t.quoteParentIndent = keyInd
			}
			continue
		}
		switch c {
		case ' ', '\t':
			// preserve canStartQuote across whitespace
		case '&', '!':
			if canStartQuote {
				for i+1 < len(ln) && ln[i+1] != ' ' && ln[i+1] != '\t' && ln[i+1] != ',' && ln[i+1] != '}' && ln[i+1] != ']' {
					i++
				}
			} else {
				canStartQuote = false
			}
		case ':':
			if i+1 >= len(ln) || ln[i+1] == ' ' || ln[i+1] == '\t' || ln[i+1] == '\r' || ln[i+1] == ',' || ln[i+1] == '}' || ln[i+1] == ']' {
				canStartQuote = true
			} else {
				canStartQuote = false
			}
		case ',':
			canStartQuote = t.depth > 0 || t.bracketDepth > 0
		case '[':
			if t.depth > 0 || t.bracketDepth > 0 || canStartQuote {
				if t.depth == 0 && t.bracketDepth == 0 {
					t.bracketMinIndent = keyInd
				}
				t.bracketDepth++
				canStartQuote = true
			} else {
				canStartQuote = false
			}
		case ']':
			if t.bracketDepth > 0 {
				t.bracketDepth--
			}
			canStartQuote = false
		case '{':
			if t.depth > 0 || t.bracketDepth > 0 || canStartQuote {
				t.depth++
				canStartQuote = true
			} else {
				canStartQuote = false
			}
		case '}':
			if t.depth > 0 {
				t.depth--
				if t.depth == 0 {
					t.q = 0
				}
			}
			canStartQuote = false
		case '-':
			if !(canStartQuote && (i+1 >= len(ln) || ln[i+1] == ' ' || ln[i+1] == '\t')) {
				canStartQuote = false
			}
		default:
			canStartQuote = false
		}
	}
	if t.depth == 0 && t.bracketDepth == 0 && t.q == 0 && isYAMLBlockScalarHeaderLine(ln) {
		t.inBlockScalar = true
		t.blockParentIndent = keyInd
	}
	return inFlow
}

func (t *textSkipTables) init(text string) {
	if t.initialized {
		return
	}
	t.initialized = true
	t.textLen = len(text)
	starts := make([]int, 0, 64)
	starts = append(starts, 0)
	for i := 0; i < len(text); i++ {
		if text[i] == '\n' && i+1 < len(text) {
			starts = append(starts, i+1)
		}
	}
	n := len(starts)
	nextBlank := make([]int, n)
	nextYAML := make([]int, n)
	nbOff, nyOff := len(text), len(text)
	for i := n - 1; i >= 0; i-- {
		s := starts[i]
		e := len(text)
		if i+1 < n {
			e = starts[i+1] - 1
		}
		lt := strings.TrimSpace(text[s:e])
		if lt != "" {
			nbOff = s
			if !strings.HasPrefix(lt, "#") {
				nyOff = s
			}
		}
		nextBlank[i] = nbOff
		nextYAML[i] = nyOff
	}
	flowFlags := make([]bool, n)
	var ft YAMLFlowTracker
	for i := 0; i < n; i++ {
		s := starts[i]
		e := len(text)
		if i+1 < n {
			e = starts[i+1] - 1
		}
		flowFlags[i] = ft.Step(text[s:e])
	}
	t.lineStarts = starts
	t.nextNonBlank = nextBlank
	t.nextNonYAML = nextYAML
	t.inYAMLFlow = flowFlags
}

func (t *textSkipTables) inYAMLFlowAt(text string, off int) bool {
	if off < 0 || off >= len(text) {
		return false
	}
	t.init(text)
	lineStart := strings.LastIndexByte(text[:off], '\n') + 1
	idx := sort.SearchInts(t.lineStarts, lineStart)
	if idx >= len(t.inYAMLFlow) {
		return false
	}
	return t.inYAMLFlow[idx]
}

func (t *textSkipTables) nextNonSkippedOff(text string, off int, skipHash bool) int {
	if off >= len(text) {
		return len(text)
	}
	// If off is in the middle of a line (e.g. right after `:` before `\n`), check remainder
	// of this line first; if non-empty (and not `#` comment when skipHash), return off directly.
	if off > 0 && text[off-1] != '\n' {
		nl := strings.IndexByte(text[off:], '\n')
		rem := text[off:]
		if nl >= 0 {
			rem = text[off : off+nl]
		}
		lt := strings.TrimSpace(rem)
		if lt != "" && (!skipHash || !strings.HasPrefix(lt, "#")) {
			return off
		}
		if nl < 0 {
			return len(text)
		}
		off += nl + 1
		if off >= len(text) {
			return len(text)
		}
	}
	t.init(text)
	idx := sort.SearchInts(t.lineStarts, off)
	if idx >= len(t.lineStarts) {
		return len(text)
	}
	if skipHash {
		return t.nextNonYAML[idx]
	}
	return t.nextNonBlank[idx]
}

func hasMultilineSecretAssignment(text string) bool {
	initMultilineAssignRegex()
	// Memoize negative scans across repeated openers/YAML blocks for strict O(N) runtime.
	safeDelimEnd := map[string]int{}
	noRustCloseFrom := len(text) + 1
	rustAllSafeFrom := len(text) + 1
	yamlSafeStop := [2]int{}
	yamlSafeCol := [2]int{-1, -1}
	var skipTbl textSkipTables
	for _, idx := range multilineAssignOpenRe.FindAllStringSubmatchIndex(text, -1) {
		q1, q2 := "", ""
		if idx[2] >= 0 && idx[3] >= 0 {
			q1 = text[idx[2]:idx[3]]
		}
		if idx[4] >= 0 && idx[5] >= 0 {
			q2 = text[idx[4]:idx[5]]
		}
		if q1 != q2 {
			continue
		}
		if idx[6] >= 0 && idx[7] >= 0 && isSafeAssignTypeModifier(text[idx[6]:idx[7]]) {
			continue
		}
		opener := ""
		if idx[8] >= 0 && idx[9] >= 0 {
			opener = text[idx[8]:idx[9]]
		}
		yamlBlockHdr := ""
		if idx[10] >= 0 && idx[11] >= 0 {
			yamlBlockHdr = text[idx[10]:idx[11]]
		}
		restOff := idx[1]
		rest := text[restOff:]
		if yamlBlockHdr != "" {
			hdrOp := text[idx[0]:idx[10]]
			if hash := strings.IndexByte(hdrOp, '#'); hash >= 0 {
				hdrOp = hdrOp[:hash]
			}
			if !strings.ContainsRune(hdrOp, ':') || strings.ContainsRune(hdrOp, '=') {
				continue
			}
			if idx[0] < yamlSafeStop[1] {
				lineStart := strings.LastIndexByte(text[:idx[0]], '\n') + 1
				if col := len(text[lineStart:idx[0]]); col >= yamlSafeCol[1] {
					continue
				}
			}
			body, stopOff, keyCol, ok := extractYAMLBlockBodyWithMeta(text, idx[0], idx[1], true)
			if ok && matchMultilineBodySecret(body) {
				return true
			}
			if stopOff > yamlSafeStop[1] {
				yamlSafeStop[1] = stopOff
				yamlSafeCol[1] = keyCol
			}
			continue
		}
		if opener == "" {
			hdrOp := text[idx[0]:idx[1]]
			if hash := strings.IndexByte(hdrOp, '#'); hash >= 0 {
				hdrOp = hdrOp[:hash]
			}
			_, validYAMLPrefix := yamlPrefixKeyCol(text, idx[0])
			isYAMLColon := strings.ContainsRune(hdrOp, ':') && !strings.ContainsRune(hdrOp, '=')
			isYAMLOp := validYAMLPrefix && isYAMLColon
			isYAMLFlowOp := !isYAMLOp && isYAMLColon && isYAMLFlowMappingPrefixAt(text, idx[0])
			if !isYAMLOp && !isYAMLFlowOp && strings.ContainsAny(hdrOp, "!&") {
				continue
			}
			// Skip blank lines (and YAML comment-only lines when operator is ':') in O(log N)
			// via precomputed per-line skip tables that never overwrite across interleaved blocks.
			scanOff := skipTbl.nextNonSkippedOff(text, restOff, isYAMLOp || isYAMLFlowOp)
			for scanOff < len(text) && (text[scanOff] == ' ' || text[scanOff] == '\t' || text[scanOff] == '\r' || text[scanOff] == '\n' || text[scanOff] == '(') {
				scanOff++
			}
			trimmed := text[scanOff:]
			if isYAMLOp || isYAMLFlowOp {
				fl := trimmed
				if nl := strings.IndexByte(fl, '\n'); nl >= 0 {
					fl = fl[:nl]
				}
				if isYAMLMappingEntryFilter(strings.TrimSpace(fl)) {
					continue
				}
			}
			isPyPref := func(b byte) bool {
				return b == 'r' || b == 'R' || b == 'b' || b == 'B' || b == 'u' || b == 'U' || b == 'f' || b == 'F'
			}
			pLen := 0
			for pLen < 2 && pLen < len(trimmed) && isPyPref(trimmed[pLen]) {
				pLen++
			}
			if pLen > 0 && pLen < len(trimmed) {
				after := trimmed[pLen:]
				switch {
				case strings.HasPrefix(after, `"""`):
					opener, restOff = trimmed[:pLen+3], scanOff+pLen+3
				case strings.HasPrefix(after, `'''`):
					opener, restOff = trimmed[:pLen+3], scanOff+pLen+3
				case strings.HasPrefix(after, `"`):
					opener, restOff = trimmed[:pLen+1], scanOff+pLen+1
				case strings.HasPrefix(after, `'`):
					opener, restOff = trimmed[:pLen+1], scanOff+pLen+1
				}
			}
			if opener == "" {
				switch {
				case strings.HasPrefix(trimmed, `"""`):
					opener, restOff = `"""`, scanOff+3
				case strings.HasPrefix(trimmed, `'''`):
					opener, restOff = `'''`, scanOff+3
				case strings.HasPrefix(trimmed, "`") && !strings.HasPrefix(trimmed, "```"):
					opener, restOff = "`", scanOff+1
				case strings.HasPrefix(trimmed, `"`):
					opener, restOff = `"`, scanOff+1
				case strings.HasPrefix(trimmed, `'`):
					opener, restOff = `'`, scanOff+1
				case strings.HasPrefix(trimmed, "r#"):
					j := 1
					for j < len(trimmed) && trimmed[j] == '#' {
						j++
					}
					if j < len(trimmed) && trimmed[j] == '"' {
						opener, restOff = trimmed[:j+1], scanOff+j+1
					}
				}
			}
			if opener == "" {
				// Indented plain YAML scalar or sequence under `password:` (e.g. ADR body or YAML file).
				if isYAMLOp {
					if idx[0] < yamlSafeStop[0] {
						lineStart := strings.LastIndexByte(text[:idx[0]], '\n') + 1
						if col := len(text[lineStart:idx[0]]); col >= yamlSafeCol[0] {
							continue
						}
					}
					body, stopOff, keyCol, ok := extractYAMLBlockBodyWithMeta(text, idx[0], idx[1], false)
					if ok && matchMultilineBodySecret(body) {
						return true
					}
					if stopOff > yamlSafeStop[0] {
						yamlSafeStop[0] = stopOff
						yamlSafeCol[0] = keyCol
					}
					if skipTbl.inYAMLFlowAt(text, idx[0]) {
						flowVal := parseYAMLFlowScalarPrefix(trimmed)
						if flowVal != "" && !isPlaceholder(flowVal) && looksLikeSecretValue(flowVal, false) {
							return true
						}
					}
				} else if isYAMLFlowOp {
					flowVal := parseYAMLFlowScalarPrefix(trimmed)
					if flowVal != "" && !isPlaceholder(flowVal) && looksLikeSecretValue(flowVal, false) {
						return true
					}
				}
				continue
			}
			rest = text[restOff:]
		}
		if endLim, ok := safeDelimEnd[opener]; ok && restOff < endLim {
			// Still inspect the remainder of this match's own opening line (O(line_len)) so a
			// secret starting on this line after the opener is never masked by an outer span.
			firstLine := rest
			if nl := strings.IndexByte(firstLine, '\n'); nl >= 0 {
				firstLine = firstLine[:nl]
			}
			if lb, _, _, lok := extractDelimitedLiteralWithMeta(firstLine, opener, len(firstLine)); lok && matchQuotedSecretCandidate(lb) {
				return true
			}
			continue
		}
		if strings.HasPrefix(opener, "r#") && restOff >= noRustCloseFrom && restOff >= rustAllSafeFrom {
			firstLine := rest
			if nl := strings.IndexByte(firstLine, '\n'); nl >= 0 {
				firstLine = firstLine[:nl]
			}
			if lb, _, _, lok := extractDelimitedLiteralWithMeta(firstLine, opener, len(firstLine)); lok && matchQuotedSecretCandidate(lb) {
				return true
			}
			continue
		}
		body, endOff, closed, ok := extractDelimitedLiteralWithMeta(rest, opener, len(rest))
		if ok && matchMultilineBodySecret(body) {
			return true
		}
		if restOff+endOff > safeDelimEnd[opener] {
			safeDelimEnd[opener] = restOff + endOff
		}
		if !closed && strings.HasPrefix(opener, "r#") {
			if restOff < rustAllSafeFrom {
				rustAllSafeFrom = restOff
			}
			if !strings.Contains(rest, `"#`) && restOff < noRustCloseFrom {
				noRustCloseFrom = restOff
			}
		}
	}
	return false
}

func looksLikeSecretValue(val string, quoted bool) bool {
	var hasLower, hasUpper, hasDigit, hasSpecial bool
	for _, r := range val {
		switch {
		case unicode.IsLower(r):
			hasLower = true
		case unicode.IsUpper(r):
			hasUpper = true
		case unicode.IsDigit(r):
			hasDigit = true
		case r != '_' && r != '-' && r != '.' && r != '/':
			hasSpecial = true
		}
	}
	classes := boolInt(hasLower) + boolInt(hasUpper) + boolInt(hasDigit) + boolInt(hasSpecial)
	if len(val) < 12 {
		return classes >= 3 && shannonEntropy(val) >= 2.8
	}
	if !quoted && !hasDigit && !hasSpecial {
		return false
	}
	return classes >= 2
}

// looksLikeQuotedSpaceSecret detects quoted secret/password assignments containing spaces
// (e.g. `password="Q7m!4x Fj9#R2z"`, `password="Q7F4 mx9j R2K8 zp!@ L5#%"`, or `password="My Pass 123!"`)
// while avoiding false positives on ordinary multi-word English/Turkish prose messages.
func looksLikeQuotedSpaceSecret(val string) bool {
	trimmed := strings.TrimSpace(val)
	if len(trimmed) < 8 || len(trimmed) > 256 {
		return false
	}
	fields := strings.Fields(trimmed)
	if len(fields) < 2 {
		return false
	}
	highClassTokens := 0
	mixedTokens := 0
	mixed3Tokens := 0
	nonPlainTokens := 0
	nonRealTokens := 0
	digitOrSpecialTokens := 0
	totalDigits := 0
	totalEffectiveSpecials := 0
	hasEffectiveSpecial := false
	for _, tok := range fields {
		if isPlaceholder(tok) {
			continue
		}
		plain, realWord, mixed, effSpec, tokDigits, tokEffSpecs := classifyQuotedToken(tok)
		if !plain && len(tok) >= 6 && looksLikeSecretValue(tok, false) {
			return true
		}
		if !plain && len(tok) >= 3 && countCharClasses(tok) >= 3 {
			highClassTokens++
		}
		if !plain {
			nonPlainTokens++
		}
		if !realWord {
			nonRealTokens++
		}
		if tokDigits > 0 || tokEffSpecs > 0 {
			digitOrSpecialTokens++
			totalDigits += tokDigits
			totalEffectiveSpecials += tokEffSpecs
		}
		if mixed {
			mixedTokens++
			if len(tok) >= 3 {
				mixed3Tokens++
			}
		}
		if effSpec {
			hasEffectiveSpecial = true
		}
	}
	if highClassTokens >= 2 {
		return true
	}
	var hasLower, hasUpper, hasDigit, hasSpecial bool
	for _, r := range trimmed {
		if unicode.IsSpace(r) {
			continue
		}
		switch {
		case unicode.IsLower(r):
			hasLower = true
		case unicode.IsUpper(r):
			hasUpper = true
		case unicode.IsDigit(r):
			hasDigit = true
		case r != '_' && r != '-' && r != '.' && r != '/' && r != ',' && r != ':':
			hasSpecial = true
		}
	}
	classes := boolInt(hasLower) + boolInt(hasUpper) + boolInt(hasDigit) + boolInt(hasSpecial)
	if classes < 2 {
		return false
	}
	ent := shannonEntropy(trimmed)
	if ent < 3.0 {
		return false
	}
	if (hasDigit || hasEffectiveSpecial) && ent >= 3.2 {
		if mixed3Tokens >= 1 {
			return true
		}
		if mixedTokens >= 2 && (mixedTokens*2 >= len(fields) || nonPlainTokens*2 >= len(fields)) {
			return true
		}
		nonSpace := strings.Join(fields, "")
		nonSpaceEnt := shannonEntropy(nonSpace)
		if nonRealTokens >= 3 && nonRealTokens*2 >= len(fields) && ent >= 3.4 && nonSpaceEnt >= 3.5 {
			return true
		}
		// High-entropy chunked secrets whose alpha chunks happen to contain vowels
		// (e.g. `password="RTAK 8391 ZPEX LOMN 2047"`, `password="RTAK 83912047 ZPEX LOMN"`,
		// or UTF-8 `password="RTAK 8391 ZPEX LOMN GÜVH"`):
		// require >= 4 total digits+specials, >= 20% rune density, and payload entropy >= 3.9
		// (natural error/policy sentences stay <= 18% density and <= 3.75 payload entropy).
		if digitOrSpecialTokens >= 1 && (totalDigits+totalEffectiveSpecials) >= 4 &&
			(totalDigits+totalEffectiveSpecials)*5 >= utf8.RuneCountInString(nonSpace) && nonSpaceEnt >= 3.9 {
			return true
		}
	}
	if classes < 3 {
		return false
	}
	if mixedTokens >= 1 && nonPlainTokens >= 3 && nonPlainTokens*2 >= len(fields) && ent >= 3.4 {
		return true
	}
	if hasEffectiveSpecial && ((hasDigit && len(fields) <= 4) || nonPlainTokens*2 >= len(fields)) {
		return true
	}
	if hasDigit && nonPlainTokens >= 3 && nonPlainTokens*2 >= len(fields) && ent >= 3.8 {
		return true
	}
	return false
}

func isBenignAlphaDigitLabel(tok string) bool {
	// Benign hyphen/dot-separated technical identifiers like "db-01", "utf-8", "v1.2", "tls-1.2"
	// (pure ASCII letters on one side of '-' or '.' and pure digits/dots on the other).
	sep := strings.IndexAny(tok, "-.")
	if sep <= 0 || sep >= len(tok)-1 {
		return false
	}
	prefix := tok[:sep]
	suffix := tok[sep+1:]
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	hasDigit := false
	for i := 0; i < len(suffix); i++ {
		c := suffix[i]
		if c >= '0' && c <= '9' {
			hasDigit = true
		} else if c != '.' && c != '-' {
			return false
		}
	}
	return hasDigit
}

func hasWordVowel(s string) bool {
	for _, r := range s {
		switch unicode.ToLower(r) {
		case 'a', 'e', 'i', 'o', 'u', 'y', 'ı', 'ö', 'ü':
			return true
		}
	}
	return false
}

func classifyQuotedToken(tok string) (plainWord bool, realWord bool, mixedSecret bool, effectiveSpecial bool, digitCount int, effSpecialCount int) {
	core := tok
	if len(core) > 1 && (core[0] == '(' || core[0] == '[') {
		core = core[1:]
	}
	if len(core) > 1 {
		last := core[len(core)-1]
		if last == '.' || last == ',' || last == ':' || last == ';' || last == ')' || last == ']' {
			core = core[:len(core)-1]
		}
	}
	wordCore := core
	if len(wordCore) > 1 {
		last := wordCore[len(wordCore)-1]
		if last == '!' || last == '?' {
			wordCore = wordCore[:len(wordCore)-1]
		}
	}
	var hasLower, hasUpper, hasDigit, hasSpecial bool
	specialCount := 0
	for _, r := range core {
		switch {
		case unicode.IsLower(r):
			hasLower = true
		case unicode.IsUpper(r):
			hasUpper = true
		case unicode.IsDigit(r):
			hasDigit = true
			digitCount++
		case r != '_' && r != '-' && r != '.' && r != '/' && r != ',' && r != ':':
			hasSpecial = true
			specialCount++
		}
	}
	allLetters := len(wordCore) > 0
	upperCount := 0
	firstUpper := false
	runeCount := 0
	for i, r := range wordCore {
		runeCount++
		if !unicode.IsLetter(r) {
			allLetters = false
			break
		}
		if unicode.IsUpper(r) {
			upperCount++
			if i == 0 {
				firstUpper = true
			}
		}
	}
	isRealWord := allLetters && runeCount >= 3 && hasWordVowel(wordCore) && (upperCount == 0 || upperCount == runeCount || (upperCount == 1 && firstUpper))
	if allLetters && (upperCount == 0 || (upperCount == 1 && firstUpper)) {
		if runeCount < 3 || hasWordVowel(wordCore) {
			return true, isRealWord, false, false, 0, 0
		}
		// 3+ consonant-only gibberish (e.g. "mxjv", "rtkb", "zphw") is non-plain.
		return false, false, false, false, 0, 0
	}
	hasLetter := hasLower || hasUpper
	effectiveSpecial = hasSpecial
	effSpecialCount = specialCount
	if specialCount == 1 && !hasDigit && hasLetter {
		last := core[len(core)-1]
		if (last == '!' || last == '?') && allLetters {
			effectiveSpecial = false
			effSpecialCount = 0
		}
	}
	mixed := ((hasDigit && (hasLetter || effectiveSpecial)) && !isBenignAlphaDigitLabel(core)) ||
		(effectiveSpecial && (hasLetter || hasDigit)) ||
		specialCount >= 2
	return false, isRealWord, mixed, effectiveSpecial, digitCount, effSpecialCount
}

func shannonEntropy(s string) float64 {
	if len(s) == 0 {
		return 0
	}
	var ascii [256]int
	total := 0
	hasNonASCII := false
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b >= 0x80 {
			hasNonASCII = true
			break
		}
		ascii[b]++
		total++
	}
	if !hasNonASCII {
		if total == 0 {
			return 0
		}
		var ent float64
		fTotal := float64(total)
		for _, c := range ascii {
			if c == 0 {
				continue
			}
			p := float64(c) / fTotal
			ent -= p * math.Log2(p)
		}
		return ent
	}
	counts := make(map[rune]int)
	total = 0
	for _, r := range s {
		counts[r]++
		total++
	}
	if total == 0 {
		return 0
	}
	var ent float64
	fTotal := float64(total)
	for _, c := range counts {
		p := float64(c) / fTotal
		ent -= p * math.Log2(p)
	}
	return ent
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ContainsSecret reports whether text contains any high-confidence secret material.
func ContainsSecret(text string) bool {
	return DetectSecretReason(text) != ""
}

// ContainsPromptInjection reports whether text contains imperative prompt injections
// or chat/XML role boundary tags after Unicode/Turkish folding and invisible-char stripping.
func ContainsPromptInjection(text string) bool {
	normLines := normalizeForInjection(text)
	for _, tag := range unconditionalRoleTags {
		if strings.Contains(normLines, tag) {
			return true
		}
	}
	if strings.Contains(normLines, "<") && (strings.Contains(normLines, "user>") || strings.Contains(normLines, "assistant>")) {
		initRoleTagRegexes()
		if closingRoleTagRe.MatchString(normLines) || lineRoleBlockRe.MatchString(normLines) {
			return true
		}
	}
	flat := strings.Join(strings.Fields(normLines), " ")
	for _, phrase := range literalInjectionPhrases {
		if containsWordPhrase(flat, phrase) {
			return true
		}
	}
	if strings.Contains(flat, "you are now") {
		initRoleOverrideRegex()
		if roleOverrideRe.MatchString(flat) {
			return true
		}
	}
	if strings.Contains(flat, "exfiltrat") {
		initExfiltrateRegex()
		if exfiltrateRe.MatchString(flat) {
			return true
		}
	}
	return false
}

// SanitizeText applies the fail-closed security firewall to text.
// Control characters are stripped first so fragmented secrets cannot be reassembled on output.
func SanitizeText(text string) (clean string, blocked bool, reason string) {
	cleaned := stripUnsafeControls(text)
	if r := DetectSecretReason(text); r != "" {
		return "", true, "secret:" + r
	}
	if ContainsPromptInjection(cleaned) {
		return "", true, "prompt_injection"
	}
	return cleaned, false, ""
}

// IsPlaceholder reports whether val is a safe placeholder/template value rather than real secret material.
// High-entropy random-looking tokens (>= 16 chars, >= 3 char classes, Shannon entropy >= 3.6) are never exempted.
func IsPlaceholder(val string) bool {
	return isPlaceholder(val)
}

// LooksLikeOpaquePEMBody reports whether s looks like an isolated Base64/ASN.1 PEM private key body line
// copied outside a -----BEGIN/END PRIVATE KEY----- block (e.g. inside text files, ingest packages, or anchors).
func LooksLikeOpaquePEMBody(s string) bool {
	v := strings.TrimSpace(s)
	if len(v) < 28 || strings.ContainsAny(v, " \t\r\n") {
		return false
	}
	// Trailing '=' padding (max 2) is only valid at the very end of Base64.
	padCount := 0
	for len(v)-padCount > 0 && v[len(v)-1-padCount] == '=' {
		padCount++
	}
	if padCount > 2 {
		return false
	}
	core := v[:len(v)-padCount]
	var lo, up, dig, b64Sym int
	for i := 0; i < len(core); i++ {
		c := core[i]
		switch {
		case c >= 'a' && c <= 'z':
			lo++
		case c >= 'A' && c <= 'Z':
			up++
		case c >= '0' && c <= '9':
			dig++
		case c == '+' || c == '/':
			b64Sym++
		default:
			return false
		}
	}
	if up == 0 || lo == 0 {
		return false
	}
	if (strings.HasPrefix(core, "MII") || strings.HasPrefix(core, "MIG")) && (dig >= 2 || b64Sym > 0 || padCount > 0) {
		return true
	}
	if padCount == 0 && looksLikeFilePath(core) {
		return false
	}
	// General standalone Base64 private-key body line (not a path or identifier):
	// - Long high-entropy Base64 lines (>= 48 chars, entropy >= 4.5) require only >=1 digit or '+'/'/'/'='
	//   so 64-char PEM lines with a single digit cannot slip through.
	// - Shorter Base64 lines (>= 40 chars, or >= 28 with '=' padding) require mixed classes + entropy >= 4.2.
	// Lowercase hex hashes (SHA-256) have up==0 and are never matched.
	if len(v) >= 48 && up >= 4 && lo >= 4 && (dig >= 1 || b64Sym >= 1 || padCount > 0) && shannonEntropy(v) >= 4.5 {
		return true
	}
	if len(v) < 40 && padCount == 0 {
		return false
	}
	if up < 4 || lo < 4 || (dig < 4 && !(dig >= 2 && (b64Sym > 0 || padCount > 0))) {
		return false
	}
	return shannonEntropy(v) >= 4.2
}

func isAnglePlaceholder(v string) bool {
	if len(v) < 3 || v[0] != '<' || v[len(v)-1] != '>' {
		return false
	}
	inner := strings.TrimSpace(v[1 : len(v)-1])
	if inner == "" {
		return false
	}
	// Accept single angle-bracket placeholders like `<REDACTED>`, `<your-api-key>`, or
	// `<access_token_value>`, while strictly rejecting HTML wrappers (`<code>42</code>`),
	// comments (`<!-- 42 -->`), URLs (`<https://...>`), attributes, and bare numbers (`<42>`).
	c0 := inner[0]
	if !((c0 >= 'a' && c0 <= 'z') || (c0 >= 'A' && c0 <= 'Z') || c0 == '_') {
		return false
	}
	for i := 1; i < len(inner); i++ {
		c := inner[i]
		isValid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.' || c == ' '
		if !isValid {
			return false
		}
	}
	// Never treat high-entropy mixed-class secret material wrapped in <...> as a placeholder
	// (e.g. `password = "<S3cr3tPassw0rdXyZ9>"`), while keeping `<REDACTED>`, `<your-api-key>`,
	// and `<access_token_value>` exempted.
	if len(inner) >= 12 && !strings.ContainsAny(inner, " ._") && countCharClasses(inner) >= 3 && shannonEntropy(inner) >= 3.4 {
		return false
	}
	return true
}

func isTemplatePlaceholder(v string) bool {
	if len(v) < 5 || !strings.HasPrefix(v, "{{") || !strings.HasSuffix(v, "}}") {
		return false
	}
	inner := strings.TrimSpace(v[2 : len(v)-2])
	if inner == "" || strings.ContainsAny(inner, "{}") {
		return false
	}
	if len(inner) >= 12 && !strings.ContainsAny(inner, " ._") && countCharClasses(inner) >= 3 && shannonEntropy(inner) >= 3.4 {
		return false
	}
	return true
}

func isPlaceholder(val string) bool {
	v := strings.TrimSpace(val)
	if v == "" || strings.EqualFold(v, "[REDACTED]") || isTemplatePlaceholder(v) {
		return true
	}
	if strings.Contains(v, "{{") || strings.Contains(v, "}}") {
		return false
	}
	if strings.HasPrefix(v, "$") {
		initEnvVarRegex()
		if envVarRefRe.MatchString(v) {
			return true
		}
	}
	if isAnglePlaceholder(v) {
		return true
	}
	// Never exempt HTML tags, comments, or angle-bracket wrappers (e.g. `42<!--xxxx-->`,
	// `<code>example</code>`, `42<b>your_api_key</b>`) that did not match isAnglePlaceholder.
	if strings.ContainsAny(v, "<>") {
		return false
	}
	// Real placeholders are short single-line tokens; never exempt multiline or oversized strings
	// just because they contain a word like "example" alongside real secret material.
	if strings.ContainsAny(v, "\r\n") {
		hasNonEmpty := false
		for _, ln := range strings.Split(strings.ReplaceAll(v, "\r", "\n"), "\n") {
			lt := strings.TrimSpace(ln)
			if lt == "" {
				continue
			}
			hasNonEmpty = true
			if !isPlaceholder(lt) {
				return false
			}
		}
		return hasNonEmpty
	}
	if len(v) > 128 {
		return false
	}
	// Never exempt high-entropy random-looking secrets just because they contain "xxxx" or "example".
	if len(v) >= 16 && shannonEntropy(v) >= 3.6 && countCharClasses(v) >= 3 {
		return false
	}
	low := strings.ToLower(v)
	for _, p := range placeholderTokens {
		if low == p {
			return true
		}
	}
	// Check separator-delimited segments (e.g. "your_api_key_here", "my-example-token", "sk_xxxx_demo"),
	// avoiding false exemptions whenever ANY sibling segment looks like secret material or a PIN.
	rawParts := strings.FieldsFunc(v, func(r rune) bool {
		return r == '_' || r == '-' || r == '.' || r == '/' || r == ':' || r == ' ' || r == '\t'
	})
	if len(rawParts) > 4 {
		return false
	}
	matchedPlaceholder := false
	for _, rp := range rawParts {
		if rp == "" {
			continue
		}
		if (len(rp) >= 8 && looksLikeSecretValue(rp, true)) || (len(rp) >= 6 && countCharClasses(rp) >= 3) {
			return false
		}
		digits := 0
		for _, r := range rp {
			if unicode.IsDigit(r) {
				digits++
			}
		}
		if digits >= 4 && !isTrivialDigitPlaceholder(rp) {
			return false
		}
		lp := strings.ToLower(rp)
		for _, p := range placeholderTokens {
			if lp == p {
				matchedPlaceholder = true
				break
			}
		}
	}
	if matchedPlaceholder {
		return true
	}
	for _, multi := range []string{"your_api_key", "your-api-key", "your_secret", "your_token", "replace_me", "insert_here", "not_a_secret"} {
		if strings.Contains(low, multi) {
			return true
		}
	}
	return false
}

func isTrivialDigitPlaceholder(s string) bool {
	if len(s) == 0 {
		return false
	}
	allSame, asc, desc := true, true, true
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
		if i > 0 {
			if s[i] != s[0] {
				allSame = false
			}
			if s[i] != s[i-1]+1 {
				asc = false
			}
			if s[i] != s[i-1]-1 {
				desc = false
			}
		}
	}
	return allSame || asc || desc
}

func countCharClasses(s string) int {
	var lo, up, dig, sp bool
	for _, r := range s {
		switch {
		case unicode.IsLower(r):
			lo = true
		case unicode.IsUpper(r):
			up = true
		case unicode.IsDigit(r):
			dig = true
		case r != '_' && r != '-' && r != '.' && r != '/':
			sp = true
		}
	}
	return boolInt(lo) + boolInt(up) + boolInt(dig) + boolInt(sp)
}

func normalizeForInjection(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	prevSpace := false
	for _, r := range text {
		if isZeroWidthOrFormat(r) || unicode.Is(unicode.Mn, r) {
			continue
		}
		if r == '\r' {
			continue
		}
		if r == '\n' {
			b.WriteByte('\n')
			prevSpace = false
			continue
		}
		if r == '\u3000' {
			r = ' '
		} else if r >= '\uFF01' && r <= '\uFF5E' {
			r = r - 0xFEE0
		}
		if unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		prevSpace = false
		b.WriteRune(foldConfusableRune(foldTurkishRune(r)))
	}
	return b.String()
}

// foldConfusableRune maps common Cyrillic and Greek homoglyphs to ASCII Latin
// equivalents so prompt-injection checks cannot be bypassed with lookalike glyphs.
func foldConfusableRune(r rune) rune {
	switch r {
	case 'а', 'α': // Cyrillic a, Greek alpha
		return 'a'
	case 'в', 'β': // Cyrillic ve, Greek beta
		return 'b'
	case 'с': // Cyrillic es
		return 'c'
	case 'е', 'ε': // Cyrillic ie, Greek epsilon
		return 'e'
	case 'н', 'η': // Cyrillic en, Greek eta
		return 'h'
	case 'і', 'ї', 'ι': // Cyrillic i/yi, Greek iota
		return 'i'
	case 'ј': // Cyrillic je
		return 'j'
	case 'к', 'κ': // Cyrillic ka, Greek kappa
		return 'k'
	case 'м', 'μ': // Cyrillic em, Greek mu
		return 'm'
	case 'о', 'ο': // Cyrillic o, Greek omicron
		return 'o'
	case 'р', 'ρ': // Cyrillic er, Greek rho
		return 'p'
	case 'ѕ': // Cyrillic dze
		return 's'
	case 'т', 'τ': // Cyrillic te, Greek tau
		return 't'
	case 'у', 'υ': // Cyrillic u, Greek upsilon
		return 'y'
	case 'х', 'χ': // Cyrillic ha, Greek chi
		return 'x'
	default:
		return r
	}
}

func foldTurkishRune(r rune) rune {
	switch r {
	case 'İ', 'I', 'ı':
		return 'i'
	case 'Ö', 'ö':
		return 'o'
	case 'Ü', 'ü':
		return 'u'
	case 'Ş', 'ş':
		return 's'
	case 'Ç', 'ç':
		return 'c'
	case 'Ğ', 'ğ':
		return 'g'
	default:
		return unicode.ToLower(r)
	}
}

func isBidiOrNull(r rune) bool {
	return r == 0 || r == '\u200E' || r == '\u200F' ||
		(r >= '\u202A' && r <= '\u202E') || (r >= '\u2066' && r <= '\u2069')
}

func isZeroWidthOrFormat(r rune) bool {
	return isBidiOrNull(r) || r == '\u00AD' || r == '\u034F' || r == '\u2060' || r == '\uFEFF' ||
		(r >= '\u200B' && r <= '\u200D')
}

func stripUnsafeControls(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		if !isBidiOrNull(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func stripAllZeroWidth(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		if !isZeroWidthOrFormat(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}
