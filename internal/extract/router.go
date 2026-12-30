package extract

import (
	"bytes"
	"fmt"
	"html"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/ilkerkarakaya/keepneuro/internal/security"
)

const (
	MaxTextFileBytes   = 16 * 1024 * 1024
	targetPassageChars = 900
)

type Passage struct {
	HeadingPath, Text  string
	LineStart, LineEnd int
	Page               int
}

type Symbol struct {
	Name, Kind, Signature string
	Line                  int
}

type RawClaim struct {
	Entity, Attribute, Scope      string
	ValueRaw, UnitRaw, SourceKind string
	LineStart, LineEnd            int
}

type FileExtract struct {
	RelPath, Kind, Status string
	DocStatus             string // Body-derived status (e.g. frontmatter-less MADR status) when applicable
	Frontmatter           map[string]any
	Passages              []Passage
	Symbols               []Symbol
	Claims                []RawClaim
	Pages                 []PageText
}

// ExtractFile opens absPath, verifies it is a regular file within size bounds, reads bounded bytes, and routes by extension.
func ExtractFile(absPath, relPath string) (FileExtract, error) {
	if relPath == "" {
		relPath = absPath
	}
	kind, limit, err := kindAndLimit(relPath)
	if err != nil {
		return FileExtract{RelPath: relPath, Kind: "unsupported", Status: StatusUnsupported}, err
	}
	f, err := os.Open(absPath)
	if err != nil {
		return FileExtract{RelPath: relPath, Kind: kind, Status: StatusUnsupported}, fail(StatusUnsupported, fmt.Sprintf("open: %v", err))
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return FileExtract{RelPath: relPath, Kind: kind, Status: StatusUnsupported}, fail(StatusUnsupported, fmt.Sprintf("stat: %v", err))
	}
	if !fi.Mode().IsRegular() {
		return FileExtract{RelPath: relPath, Kind: kind, Status: StatusUnsupported}, fail(StatusUnsupported, "not a regular file")
	}
	if fi.Size() > limit {
		return FileExtract{RelPath: relPath, Kind: kind, Status: StatusLimitExceeded}, fail(StatusLimitExceeded, "file size limit exceeded")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return FileExtract{RelPath: relPath, Kind: kind, Status: StatusUnsupported}, fail(StatusUnsupported, fmt.Sprintf("read: %v", err))
	}
	if int64(len(data)) > limit {
		return FileExtract{RelPath: relPath, Kind: kind, Status: StatusLimitExceeded}, fail(StatusLimitExceeded, "file size limit exceeded")
	}
	return ExtractBytes(relPath, data)
}

// ExtractBytes routes in-memory bytes to the appropriate zero-token extractor by extension.
func ExtractBytes(relPath string, data []byte) (FileExtract, error) {
	initExtractRegexes()
	kind, limit, err := kindAndLimit(relPath)
	if err != nil {
		return FileExtract{RelPath: relPath, Kind: "unsupported", Status: StatusUnsupported}, err
	}
	if int64(len(data)) > limit {
		return FileExtract{RelPath: relPath, Kind: kind, Status: StatusLimitExceeded}, fail(StatusLimitExceeded, "input size limit exceeded")
	}
	switch kind {
	case "markdown":
		return extractMarkdown(relPath, data)
	case "code":
		return extractCode(relPath, data)
	case "structured":
		return extractStructured(relPath, data)
	case "docx":
		return extractDOCX(relPath, data)
	case "pdf":
		pages, err := ExtractPDFBytes(data)
		fe := FileExtract{RelPath: relPath, Kind: "pdf", Status: DocumentStatus(pages, err), Pages: pages}
		for i, p := range pages {
			if p.Status == StatusOK && strings.TrimSpace(p.Text) != "" {
				clean := sanitizeTextBlock(p.Text)
				fe.Pages[i].Text = clean
				fe.Passages = append(fe.Passages, Passage{HeadingPath: fmt.Sprintf("Page %d", p.Page), Text: clean, Page: p.Page})
			}
		}
		return fe, err
	default:
		ps := chunkLines("", SanitizeLinesForPath(relPath, splitLines(data)), 1, targetPassageChars)
		st := StatusOK
		if len(ps) == 0 {
			st = StatusNoText
		}
		return FileExtract{RelPath: relPath, Kind: "text", Status: st, Passages: ps}, nil
	}
}

func kindAndLimit(relPath string) (string, int64, error) {
	base := path.Base(strings.ToLower(filepath.ToSlash(relPath)))
	if base == ".env" || strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".env") {
		return "structured", MaxTextFileBytes, nil
	}
	if base == "dockerfile" || strings.HasPrefix(base, "dockerfile.") || base == "makefile" || base == "gnumakefile" {
		return "code", MaxTextFileBytes, nil
	}
	switch path.Ext(base) {
	case ".md", ".markdown", ".mdx":
		return "markdown", MaxTextFileBytes, nil
	case ".go", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".py", ".ps1", ".psm1",
		".rs", ".java", ".kt", ".kts", ".cs", ".c", ".cc", ".cpp", ".cxx", ".h", ".hpp",
		".sql", ".sh", ".bash", ".zsh", ".tf", ".tfvars":
		return "code", MaxTextFileBytes, nil
	case ".yaml", ".yml", ".json", ".toml":
		return "structured", MaxTextFileBytes, nil
	case ".docx":
		return "docx", MaxDecompressedBytes, nil
	case ".pdf":
		return "pdf", MaxDecompressedBytes, nil
	case ".txt", ".rst", ".adoc":
		return "text", MaxTextFileBytes, nil
	}
	return "", 0, fail(StatusUnsupported, "unsupported extension")
}

func splitLines(data []byte) []string {
	s := strings.ReplaceAll(strings.ReplaceAll(string(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})), "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		return lines[:len(lines)-1]
	}
	return lines
}

var (
	extractRegexOnce     sync.Once
	pemRegexOnce         sync.Once
	kvPairRegexOnce      sync.Once
	multilineKVRegexOnce sync.Once
	envCallHeadRegexOnce sync.Once
	dockerEnvRegexOnce   sync.Once
	pemBeginRe           *regexp.Regexp
	pemEndRe             *regexp.Regexp
	sensitiveKeyRe       *regexp.Regexp
	envPlaceholderRe     *regexp.Regexp
	inlineQuotedKeyRe    *regexp.Regexp
	kvPairRe             *regexp.Regexp
	multilineKVOpenRe    *regexp.Regexp
	envCallHeadRe        *regexp.Regexp
	dockerEnvArgRe       *regexp.Regexp
	mdHTMLCommentRe      *regexp.Regexp
	safeKeySuffixes      = []string{
		"_len", "_length", "_ttl", "_timeout", "_count", "_name", "_path", "_file",
		"_url", "_enabled", "_mode", "_type", "_header", "_prefix", "_alg", "_algorithm",
		"_rate", "_threshold", "_policy",
	}
)

const (
	extractKVOpPat      = `(?:[ \t]*:[ \t]*[^=\r\n#"'` + "`" + `,;{}]{1,40}[ \t]*=[ \t]*|[ \t]+([A-Za-z_*&\[\]][A-Za-z0-9_.*&\[\]{}]{0,39})[ \t]*=[ \t]*|[ \t]*:[ \t]*(?:(?:&[A-Za-z0-9_-]+|![^ \t\r\n#]+)[ \t]+)*|[ \t]*(?::=|=)[ \t]*)`
	extractStrOpenerPat = `(?:[rRbBuUfF]{1,2})?(?:"""|''')|r#+"|` + "`" + `|(?:[rRbBuUfF]{1,2})?(?:"|')`
)

func initExtractRegexes() {
	extractRegexOnce.Do(func() {
		sensitiveKeyRe = regexp.MustCompile(`(?i)(?:^|_)(?:[a-z0-9]*(?:secret|password|passwd|passphrase)|pass_word|pass_wd|pass_phrase|pwd|token|private_?key|api_?key|access_?key|auth_?key|secret_?key|encryption_?key|signing_?key|master_?key|hmac_?key|jwt_?key|aes_?key|rsa_?key|ssh_?key|tls_?key|session_?key|client_?key|credential)(?:$|_)|(?:^|_)pass$`)
		envPlaceholderRe = regexp.MustCompile(`^\$(?:\{[A-Za-z_][A-Za-z0-9_]*\}|[A-Za-z_][A-Za-z0-9_]*)$`)
		inlineQuotedKeyRe = regexp.MustCompile(`["']([A-Za-z0-9_.\-]+)["'](\s*(?::=|[:=]))`)
		spacedUnitRe = regexp.MustCompile(`^([+-]?\d+(?:\.\d+)?)\s+(%|[A-Za-z]{1,8}(?:/[A-Za-z]{1,6})?)$`)
		compactUnitRe = regexp.MustCompile(`^([+-]?\d+(?:\.\d+)?)(%|[A-Za-z]{1,5})$`)
		tokenWordRe = regexp.MustCompile(`[a-z0-9]+`)
		mdHTMLCommentRe = regexp.MustCompile(`<!--[\s\S]*?-->`)
	})
}

func getPEMRegexes() (*regexp.Regexp, *regexp.Regexp) {
	pemRegexOnce.Do(func() {
		pemBeginRe = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
		pemEndRe = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	})
	return pemBeginRe, pemEndRe
}

func getKVPairRe() *regexp.Regexp {
	kvPairRegexOnce.Do(func() {
		kvPairRe = regexp.MustCompile(`(?i)(?:^|[({\s,;#\[])(?:export\s+|const\s+|var\s+|let\s+)?["']?([A-Za-z_][A-Za-z0-9_.\-]{0,63})["']?` + extractKVOpPat + `(?:\([ \t]*)*(?:[rRbBuUfF]{1,2})?("((?:\\[^\r\n]|[^"\\\r\n])*)"|'((?:\\[^\r\n]|[^'\\\r\n])*)'|` + "`" + `([^` + "`" + `\r\n]*)` + "`" + `|([^\s,;#{\[}\]\)\(][^\s,;#}\]\)]*))`)
	})
	return kvPairRe
}

func getMultilineKVOpenRe() *regexp.Regexp {
	multilineKVRegexOnce.Do(func() {
		multilineKVOpenRe = regexp.MustCompile(`(?i)(?:^|[({\s,;#\[])(?:export\s+|const\s+|var\s+|let\s+)?["']?([A-Za-z_][A-Za-z0-9_.\-]{0,63})["']?` + extractKVOpPat + `(?:\([ \t]*)*(?:(` + extractStrOpenerPat + `)|((?:(?:&[A-Za-z0-9_-]+|![^ \t\r\n#]+)[ \t]+)*[|>](?:[+-][1-9]|[1-9][+-]|[+-]|[1-9])?(?:[ \t]+#[^\r\n]*)?[ \t]*$)|(?:(?:&[A-Za-z0-9_-]+|![^ \t\r\n#]+)[ \t]*)?(?:[ \t]*#[^\r\n]*)?[ \t]*$)`)
	})
	return multilineKVOpenRe
}

func getEnvCallHeadRe() *regexp.Regexp {
	envCallHeadRegexOnce.Do(func() {
		envCallHeadRe = regexp.MustCompile(`(?i)\b(?:getenv|lookupenv|get_env|getstring|setdefault|environ\.get|flag\.string)[ \t]*\(`)
	})
	return envCallHeadRe
}

func getDockerEnvArgRe() *regexp.Regexp {
	dockerEnvRegexOnce.Do(func() {
		dockerEnvArgRe = regexp.MustCompile(`(?i)^\s*(?:ENV|ARG)\s+([A-Za-z_][A-Za-z0-9_]{0,63})\s+([^=#\r\n]+)$`)
	})
	return dockerEnvArgRe
}

func maybeHasSensitiveKeyHint(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "pass") || strings.Contains(low, "secret") ||
		strings.Contains(low, "token") || strings.Contains(low, "key") ||
		strings.Contains(low, "pwd") || strings.Contains(low, "cred") ||
		strings.Contains(low, "auth")
}

func maybeHasEnvCallHint(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "env") || strings.Contains(low, "getstring") ||
		strings.Contains(low, "setdefault") || strings.Contains(low, "flag.string")
}

// findHTMLTagEndLinear returns the index of the closing '>' of an HTML comment or inline HTML tag
// starting at s[start] == '<', ignoring '>' inside single- or double-quoted attribute values.
// Stopping on unquoted '<' (illegal inside HTML tags per CommonMark 6.6) and memoizing unclosed
// quotes keeps scanning strictly O(n) across large worst-case inputs.
func findHTMLTagEndLinear(s string, start, lastGT, lastCommentEnd int, failedQuote *[256]int) int {
	if start >= len(s) || s[start] != '<' {
		return -1
	}
	if strings.HasPrefix(s[start:], "<!--") {
		if lastCommentEnd < start+4 {
			return -1
		}
		if endC := strings.Index(s[start+4:], "-->"); endC >= 0 {
			return start + 4 + endC + 2
		}
		return -1
	}
	if start+1 >= len(s) || start >= lastGT {
		return -1
	}
	c1 := s[start+1]
	isTagStart := (c1 >= 'a' && c1 <= 'z') || (c1 >= 'A' && c1 <= 'Z') || c1 == '/' || c1 == '!' || c1 == '?'
	if !isTagStart {
		return -1
	}
	var quote byte
	quoteOpen := -1
	for j := start + 2; j < len(s); j++ {
		ch := s[j]
		if quote != 0 {
			if ch == quote {
				quote = 0
				quoteOpen = -1
			}
			continue
		}
		if ch == '<' {
			return -1
		}
		if ch == '"' || ch == '\'' {
			if failedQuote != nil && j >= failedQuote[ch] {
				return -1
			}
			quote = ch
			quoteOpen = j
			continue
		}
		if ch == '>' {
			return j
		}
	}
	if quote != 0 && failedQuote != nil && quoteOpen >= 0 && quoteOpen < failedQuote[quote] {
		failedQuote[quote] = quoteOpen
	}
	return -1
}

func stripHTMLTags(s string) string {
	if !strings.ContainsRune(s, '<') {
		return s
	}
	lastGT := strings.LastIndexByte(s, '>')
	if lastGT < 0 {
		return s
	}
	lastCommentEnd := strings.LastIndex(s, "-->")
	var failedQuote [256]int
	failedQuote['"'] = len(s)
	failedQuote['\''] = len(s)
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '<' {
			if end := findHTMLTagEndLinear(s, i, lastGT, lastCommentEnd, &failedQuote); end >= 0 {
				i = end + 1
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

type bareSegInfo struct {
	start, end    int
	lastUnmatchLP int      // rightmost unmatched '(' in [start, end), or -1
	firstUnmatchR int      // leftmost unmatched ')' in [start, end), or -1
	matchedLPBits []uint64 // 1 bit per byte in [start, end): '(' has a matching ')' (<=2 MiB for 16 MiB)
}

func (seg *bareSegInfo) isLPMatched(pos int) bool {
	if seg == nil || seg.matchedLPBits == nil || pos < seg.start || pos >= seg.end {
		return false
	}
	off := pos - seg.start
	return seg.matchedLPBits[off>>6]&(1<<(uint(off)&63)) != 0
}

// bareSegCache resolves bare inline-link destinations in O(n) total time with strictly bounded
// bitset memory (at most ~2 MiB for a 16 MiB balanced-paren destination, 0 bytes when no ')' exists).
type bareSegCache struct {
	s           string
	last        bareSegInfo
	hasLast     bool
	longByBlock map[int][2]*bareSegInfo // block (pos >> 10) -> up to 2 segments of len >= 1024
	wsStart     int
	wsEnd       int
}

func (c *bareSegCache) skipWS(k int) int {
	if k >= c.wsStart && k < c.wsEnd {
		return c.wsEnd
	}
	if k >= len(c.s) || (c.s[k] != ' ' && c.s[k] != '\t') {
		return k
	}
	start := k
	for k < len(c.s) && (c.s[k] == ' ' || c.s[k] == '\t') {
		k++
	}
	c.wsStart, c.wsEnd = start, k
	return k
}

func (c *bareSegCache) segmentContaining(k int) *bareSegInfo {
	if c.hasLast && k >= c.last.start && k < c.last.end {
		return &c.last
	}
	if c.longByBlock != nil {
		for _, ptr := range c.longByBlock[k>>10] {
			if ptr != nil && k >= ptr.start && k < ptr.end {
				return ptr
			}
		}
	}
	s := c.s
	n := len(s)
	segStart := k
	for segStart > 0 {
		prev := s[segStart-1]
		if prev == ' ' || prev == '\t' {
			// Check whether this whitespace byte is backslash-escaped.
			bs := 0
			for p := segStart - 2; p >= 0 && s[p] == '\\'; p-- {
				bs++
			}
			if bs%2 == 0 {
				break
			}
		}
		segStart--
	}
	segEnd := k
	for segEnd < n {
		if s[segEnd] == '\\' && segEnd+1 < n {
			segEnd += 2
			continue
		}
		if s[segEnd] == ' ' || s[segEnd] == '\t' {
			break
		}
		segEnd++
	}
	// Quick check for ')' in [segStart, segEnd): if none exists, avoid bitset/stack allocation entirely.
	hasRP := strings.IndexByte(s[segStart:segEnd], ')') >= 0
	info := bareSegInfo{
		start:         segStart,
		end:           segEnd,
		lastUnmatchLP: -1,
		firstUnmatchR: -1,
	}
	if !hasRP {
		for p := segStart; p < segEnd; p++ {
			if s[p] == '\\' && p+1 < segEnd {
				p++
				continue
			}
			if s[p] == '(' {
				info.lastUnmatchLP = p
			}
		}
	} else {
		var stack []int32
		segLen := segEnd - segStart
		info.matchedLPBits = make([]uint64, (segLen+63)>>6)
		for p := segStart; p < segEnd; p++ {
			if s[p] == '\\' && p+1 < segEnd {
				p++
				continue
			}
			if s[p] == '(' {
				stack = append(stack, int32(p))
			} else if s[p] == ')' {
				if len(stack) > 0 {
					openIdx := int(stack[len(stack)-1])
					stack = stack[:len(stack)-1]
					off := openIdx - segStart
					info.matchedLPBits[off>>6] |= 1 << (uint(off) & 63)
				} else if info.firstUnmatchR < 0 {
					info.firstUnmatchR = p
				}
			}
		}
		if len(stack) > 0 {
			info.lastUnmatchLP = int(stack[len(stack)-1])
		}
	}
	c.last = info
	c.hasLast = true
	if segEnd-segStart >= 1024 {
		ptr := new(bareSegInfo)
		*ptr = info
		if c.longByBlock == nil {
			c.longByBlock = map[int][2]*bareSegInfo{}
		}
		for b := segStart >> 10; b <= (segEnd-1)>>10; b++ {
			pair := c.longByBlock[b]
			if pair[0] == nil {
				pair[0] = ptr
			} else {
				pair[1] = ptr
			}
			c.longByBlock[b] = pair
		}
		return ptr
	}
	return &c.last
}

// stripMarkdownLinks strips Markdown inline links (`[label](dest "title")`), image links
// (`![alt](src)`), and reference links (`[label][ref]` / `[label][]`) of arbitrary nesting
// depth in a single O(n) stack pass with zero bracket maps and a bounded <=2 MiB bitset.
func stripMarkdownLinks(s string) string {
	if !strings.ContainsRune(s, '[') || !strings.ContainsRune(s, ']') {
		return s
	}
	lastHTMLGT := strings.LastIndexByte(s, '>')
	lastDestGT := lastHTMLGT
	lastRP := strings.LastIndexByte(s, ')')
	lastRB := strings.LastIndexByte(s, ']')
	lastCommentEnd := strings.LastIndex(s, "-->")
	var failedQuote [256]int
	failedQuote['"'] = len(s)
	failedQuote['\''] = len(s)
	var failedTitleQuote [256]int
	failedTitleQuote['"'] = len(s)
	failedTitleQuote['\''] = len(s)
	failedTitleQuote[')'] = len(s)

	var tickRuns map[int][]int32
	var tickCur map[int]int
	if strings.ContainsRune(s, '`') {
		tickRuns = map[int][]int32{}
		tickCur = map[int]int{}
		for k := 0; k < len(s); {
			if s[k] != '`' {
				k++
				continue
			}
			runLen := 1
			for k+runLen < len(s) && s[k+runLen] == '`' {
				runLen++
			}
			tickRuns[runLen] = append(tickRuns[runLen], int32(k))
			k += runLen
		}
	}

	bare := bareSegCache{s: s}
	out := make([]byte, 0, len(s))
	const bangBit uint32 = 1 << 31
	const posMask uint32 = bangBit - 1
	var openStack []uint32
	var removedBits []uint64
	anyRemoved := false

	markRemoved := func(outPos int, hasBang bool) {
		if removedBits == nil {
			removedBits = make([]uint64, (len(s)+63)>>6)
		}
		removedBits[outPos>>6] |= 1 << (uint(outPos) & 63)
		if hasBang && outPos+1 < len(out) {
			removedBits[(outPos+1)>>6] |= 1 << (uint(outPos+1) & 63)
		}
		anyRemoved = true
	}

	for i := 0; i < len(s); {
		if s[i] == '\\' && i+1 < len(s) {
			out = append(out, s[i], s[i+1])
			i += 2
			continue
		}
		if s[i] == '`' {
			ticks := 1
			for i+ticks < len(s) && s[i+ticks] == '`' {
				ticks++
			}
			runs := tickRuns[ticks]
			cur := tickCur[ticks]
			for cur < len(runs) && int(runs[cur]) <= i {
				cur++
			}
			tickCur[ticks] = cur
			if cur < len(runs) {
				closeEnd := int(runs[cur]) + ticks
				out = append(out, s[i:closeEnd]...)
				i = closeEnd
				continue
			}
			out = append(out, s[i:i+ticks]...)
			i += ticks
			continue
		}
		if s[i] == '<' {
			if endT := findHTMLTagEndLinear(s, i, lastHTMLGT, lastCommentEnd, &failedQuote); endT >= 0 {
				out = append(out, s[i:endT+1]...)
				i = endT + 1
				continue
			}
		}
		if s[i] == '!' && i+1 < len(s) && s[i+1] == '[' {
			if len(out) <= int(posMask) {
				openStack = append(openStack, uint32(len(out))|bangBit)
			}
			out = append(out, '!', '[')
			i += 2
			continue
		}
		if s[i] == '[' {
			if len(out) <= int(posMask) {
				openStack = append(openStack, uint32(len(out)))
			}
			out = append(out, '[')
			i++
			continue
		}
		if s[i] == ']' && len(openStack) > 0 {
			top := openStack[len(openStack)-1]
			openStack = openStack[:len(openStack)-1]
			openPos := int(top & posMask)
			hasBang := (top & bangBit) != 0
			if i+1 < len(s) {
				next := s[i+1]
				if next == '(' && i+2 <= lastRP {
					// CommonMark 6.3 inline link: optional whitespace, destination (<...> or bare
					// with balanced parentheses where apostrophes/quotes inside destination are literal),
					// then optional whitespace + optional title ("...", '...', or (...)), then ')'.
					destEnd := -1
					k := bare.skipWS(i + 2)
					validDest := true
					// Phase 1: parse destination.
					if k < len(s) && s[k] == '<' {
						if k < lastDestGT {
							k++
							closedAngle := false
							sawNestedLT := false
							for k < len(s) {
								if s[k] == '\\' && k+1 < len(s) {
									k += 2
									continue
								}
								// CommonMark 6.3: unescaped '<' is disallowed inside pointy link destinations.
								if s[k] == '<' {
									sawNestedLT = true
									break
								}
								if s[k] == '>' {
									k++
									closedAngle = true
									break
								}
								k++
							}
							if !closedAngle {
								if !sawNestedLT {
									lastDestGT = -1
								}
								validDest = false
							}
						} else {
							validDest = false
						}
					} else if k == i+2 && k < len(s) {
						seg := bare.segmentContaining(i + 1)
						if seg.isLPMatched(i + 1) {
							// Guaranteed to match a closing ')' within [k, seg.end), and advancing
							// i = destEnd + 1 ensures each matched span is scanned once (O(n)).
							depth := 0
							for scan := k; scan < seg.end; scan++ {
								if s[scan] == '\\' && scan+1 < seg.end {
									scan++
									continue
								}
								if s[scan] == '(' {
									depth++
								} else if s[scan] == ')' {
									if depth == 0 {
										destEnd = scan
										break
									}
									depth--
								}
							}
						} else if seg.end < len(s) && seg.lastUnmatchLP == i+1 {
							// Balanced bare destination followed by whitespace (possible optional title).
							k = seg.end
						} else {
							validDest = false
						}
					} else if k < len(s) {
						// Leading whitespace after '(': k is the start of a non-WS segment (depth 0).
						seg := bare.segmentContaining(k)
						if seg.firstUnmatchR >= 0 {
							destEnd = seg.firstUnmatchR
						} else if seg.end < len(s) && seg.lastUnmatchLP < 0 {
							k = seg.end
						} else {
							validDest = false
						}
					} else {
						validDest = false
					}
					// Phase 2: if destination ended before ')', skip whitespace and optional title.
					if validDest && destEnd < 0 {
						k = bare.skipWS(k)
						if k < len(s) && s[k] == ')' {
							destEnd = k
						} else if k < len(s) && (s[k] == '"' || s[k] == '\'' || s[k] == '(') {
							closeCh := s[k]
							if closeCh == '(' {
								closeCh = ')'
							}
							if k < failedTitleQuote[closeCh] {
								titleOpen := k
								k++
								closedTitle := false
								sawNestedOpenParen := false
								for k < len(s) {
									if s[k] == '\\' && k+1 < len(s) {
										k += 2
										continue
									}
									// CommonMark 6.3: unescaped '(' is disallowed inside (...) link titles.
									if closeCh == ')' && s[k] == '(' {
										sawNestedOpenParen = true
										break
									}
									if s[k] == closeCh {
										k++
										closedTitle = true
										break
									}
									k++
								}
								if !closedTitle {
									if !sawNestedOpenParen && titleOpen < failedTitleQuote[closeCh] {
										failedTitleQuote[closeCh] = titleOpen
									}
								} else {
									k = bare.skipWS(k)
									if k < len(s) && s[k] == ')' {
										destEnd = k
									}
								}
							}
						}
					}
					if destEnd >= 0 {
						markRemoved(openPos, hasBang)
						i = destEnd + 1
						continue
					}
				} else if next == '[' && i+2 <= lastRB {
					// CommonMark 6.5 reference link label `[label][ref]` or `[label][]`:
					// unescaped '[' is disallowed inside link labels; backslash escapes apply.
					refEnd := -1
					sawNestedLB := false
					for r := i + 2; r < len(s); r++ {
						if s[r] == '\\' && r+1 < len(s) {
							r++
							continue
						}
						if s[r] == '[' {
							sawNestedLB = true
							break
						}
						if s[r] == ']' {
							refEnd = r
							break
						}
					}
					if refEnd >= 0 {
						markRemoved(openPos, hasBang)
						i = refEnd + 1
						continue
					}
					if !sawNestedLB {
						lastRB = -1
					}
				}
			}
			out = append(out, ']')
			i++
			continue
		}
		out = append(out, s[i])
		i++
	}
	if !anyRemoved {
		return s
	}
	var b strings.Builder
	b.Grow(len(out))
	for idx := 0; idx < len(out); idx++ {
		if removedBits[idx>>6]&(1<<(uint(idx)&63)) == 0 {
			b.WriteByte(out[idx])
		}
	}
	return b.String()
}

func stripCommonMarkPunctEscapes(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			c := s[i+1]
			if (c >= '!' && c <= '/') || (c >= ':' && c <= '@') || (c >= '[' && c <= '`') || (c >= '{' && c <= '~') {
				b.WriteByte(c)
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func stripInvisibleKeyRunes(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '\u00ad', '\u200b', '\u200c', '\u200d', '\u2060', '\ufeff':
			return -1
		}
		return r
	}, s)
}

func isSensitiveKey(key string) bool {
	initExtractRegexes()
	// Keep original letter casing until AFTER HTML5 entity decoding so case-sensitive named
	// entities (`&ZeroWidthSpace;`, `&NonBreakingSpace;`, `&Tab;`, `&NewLine;`) decode accurately.
	norm := strings.TrimSpace(key)
	norm = mdHTMLCommentRe.ReplaceAllString(norm, "")
	norm = stripMarkdownLinks(norm)
	norm = stripHTMLTags(norm)
	if strings.ContainsRune(norm, '&') {
		norm = html.UnescapeString(norm)
	}
	norm = stripInvisibleKeyRunes(norm)
	normKey := func(in string) string {
		s := strings.ToLower(in)
		s = stripCommonMarkPunctEscapes(s)
		s = strings.NewReplacer("*", "", "`", "", "~", "", "[", "", "]", "", `"`, "", "'", "").Replace(s)
		s = strings.Trim(strings.TrimSpace(s), "_")
		if idx := strings.LastIndexByte(s, '.'); idx >= 0 {
			s = s[idx+1:]
		}
		// Collapse runs of hyphens, underscores, and Unicode whitespace into a single '_' so
		// `API  Key` or `API&NonBreakingSpace; Key` normalizes to `api_key` rather than `api__key`.
		var nb strings.Builder
		nb.Grow(len(s))
		prevUS := false
		for _, r := range s {
			if r == '-' || r == '_' || unicode.IsSpace(r) {
				if nb.Len() > 0 && !prevUS {
					nb.WriteByte('_')
					prevUS = true
				}
				continue
			}
			nb.WriteRune(r)
			prevUS = false
		}
		return strings.TrimRight(nb.String(), "_")
	}
	rawNorm := normKey(norm)
	camelNorm := normKey(splitCamelCaseWords(norm))
	if !sensitiveKeyRe.MatchString(camelNorm) && !sensitiveKeyRe.MatchString(rawNorm) {
		return false
	}
	for _, suf := range safeKeySuffixes {
		if strings.HasSuffix(camelNorm, suf) || strings.HasSuffix(rawNorm, suf) {
			return false
		}
	}
	return true
}

func isPlaceholderVal(val string) bool {
	initExtractRegexes()
	v := strings.TrimSpace(val)
	if v == "" || v == "true" || v == "false" ||
		strings.EqualFold(strings.Trim(v, "[]"), "redacted") ||
		strings.EqualFold(v, "none") || strings.EqualFold(v, "null") ||
		strings.EqualFold(v, "nil") || strings.EqualFold(v, "undefined") ||
		envPlaceholderRe.MatchString(v) {
		return true
	}
	return security.IsPlaceholder(v)
}

func isSecretValue(key, val, rawLine string) bool {
	if rawLine != "" && security.ContainsSecret(rawLine) {
		return true
	}
	v := strings.TrimSpace(val)
	if v != "" && security.ContainsSecret(v) {
		return true
	}
	k := strings.TrimSpace(key)
	if k != "" && v != "" {
		if security.ContainsSecret(k+"="+v) || security.ContainsSecret(k+`="`+v+`"`) {
			return true
		}
		if isSensitiveKey(k) && !isPlaceholderVal(v) {
			return true
		}
	}
	return false
}

func lineHasSecret(line string) bool {
	return lineHasSecretOpts(line, true, true)
}

func lineHasSecretOpts(line string, checkDelim, allowCodeDottedRef bool) bool {
	if security.ContainsSecret(line) {
		return true
	}
	hasAssignOp := strings.ContainsAny(line, ":=")
	hasSensHint := hasAssignOp && maybeHasSensitiveKeyHint(line)
	if hasSensHint && strings.ContainsAny(line, `"'`) {
		initExtractRegexes()
		if norm := inlineQuotedKeyRe.ReplaceAllString(line, "$1$2"); norm != line && security.ContainsSecret(norm) {
			return true
		}
	}
	if hasSensHint {
		initExtractRegexes()
		sub := func(idx []int, g int) string {
			s, e := idx[2*g], idx[2*g+1]
			if s < 0 || e < 0 {
				return ""
			}
			return line[s:e]
		}
		for _, idx := range getKVPairRe().FindAllStringSubmatchIndex(line, -1) {
			key := sub(idx, 1)
			if m2 := sub(idx, 2); m2 != "" {
				lowMod := "_" + strings.ToLower(strings.TrimSpace(m2))
				safeMod := false
				for _, suf := range safeKeySuffixes {
					if lowMod == suf {
						safeMod = true
						break
					}
				}
				if safeMod {
					continue
				}
			}
			m0 := sub(idx, 0)
			m4, m5, m6, m7 := sub(idx, 4), sub(idx, 5), sub(idx, 6), sub(idx, 7)
			quoted := m4 != "" || m5 != "" || m6 != ""
			val := firstNonEmpty(m4, m5, m6, m7)
			hasEqOp := security.IsCodeEqAssignMatch(line, idx[0], m0, val, "")
			if !quoted && (strings.HasPrefix(val, "=") || strings.ContainsAny(val, "()") || (hasEqOp && allowCodeDottedRef && !strings.Contains(m0, "!!str") && security.IsCodeDottedRef(val)) || strings.HasPrefix(val, "$")) {
				continue
			}
			if isSecretValue(key, val, "") {
				return true
			}
		}
	}
	if trimL := strings.TrimSpace(line); len(trimL) >= 5 && (trimL[0] == 'E' || trimL[0] == 'e' || trimL[0] == 'A' || trimL[0] == 'a') && maybeHasSensitiveKeyHint(trimL) {
		if m := getDockerEnvArgRe().FindStringSubmatch(line); m != nil {
			if isSecretValue(m[1], trimQuotes(strings.TrimSpace(m[2])), "") {
				return true
			}
		}
	}
	var singleMemo *sanitizeMemo
	if strings.ContainsRune(line, '(') && maybeHasEnvCallHint(line) && maybeHasSensitiveKeyHint(line) {
		initExtractRegexes()
		single := []string{line}
		locs := getEnvCallHeadRe().FindAllStringIndex(line, -1)
		if len(locs) > 1 {
			singleMemo = newSanitizeMemo(1)
		}
		for _, loc := range locs {
			if _, _, ok := evalEnvCallSpan(single, 0, loc[1], allowCodeDottedRef, singleMemo); ok {
				return true
			}
		}
	}
	if checkDelim && hasSensHint && (strings.Contains(line, `"""`) || strings.Contains(line, `'''`) || strings.Contains(line, `r#`) || strings.ContainsRune(line, '(')) {
		if singleMemo == nil {
			singleMemo = newSanitizeMemo(1)
		}
		if _, _, ok := detectMultilineSecretSpanFrom([]string{line}, 0, 0, allowCodeDottedRef, singleMemo); ok {
			return true
		}
	}
	return false
}

func splitCamelCaseWords(s string) string {
	runes := []rune(s)
	if len(runes) < 2 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i, r := range runes {
		if i > 0 && unicode.IsUpper(r) {
			prev := runes[i-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				b.WriteByte('_')
			}
		}
		b.WriteRune(r)
	}
	return b.String()
}

// SanitizeLines redacts PEM blocks, single-line secrets, YAML block/indented secret scalars,
// and multiline secret string literals (e.g. Go backtick raw strings, Python/TOML triple-quoted
// strings, Rust raw strings, multiline quoted strings) across lines while preserving exact
// 1-to-1 line numbering.
func SanitizeLines(lines []string) []string {
	return sanitizeLinesOpts(lines, true)
}

// SanitizeLinesForPath behaves like SanitizeLines and disables code dotted-reference
// exemptions for declarative data/config files (YAML, JSON, TOML, .env, INI, etc.)
// where unquoted dotted values are always literal scalars rather than code expressions.
func SanitizeLinesForPath(relPath string, lines []string) []string {
	return sanitizeLinesOpts(lines, !isConfigDataPath(relPath))
}

func isConfigDataPath(relPath string) bool {
	base := path.Base(strings.ToLower(filepath.ToSlash(relPath)))
	if base == ".env" || strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".env") {
		return true
	}
	switch path.Ext(base) {
	case ".yaml", ".yml", ".json", ".toml", ".ini", ".conf", ".cfg", ".properties", ".tfvars":
		return true
	}
	return false
}

func yamlIndentCols(s string) int {
	cols := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			cols++
		} else if s[i] == '\t' {
			cols += 4
		} else {
			break
		}
	}
	return cols
}

func yamlMappingKeyCol(line string, keyStart int) (int, bool) {
	if keyStart < 0 || keyStart > len(line) {
		return 0, false
	}
	pos := keyStart
	if pos > 0 && (line[pos-1] == '"' || line[pos-1] == '\'') {
		pos--
	}
	cols := 0
	for i := 0; i < pos; {
		switch line[i] {
		case ' ':
			cols++
			i++
		case '\t':
			cols += 4
			i++
		case '-':
			if i+1 < pos && (line[i+1] == ' ' || line[i+1] == '\t') {
				cols++
				i++
				continue
			}
			return 0, false
		default:
			return 0, false
		}
	}
	return cols, true
}

func isYAMLFlowMappingPrefix(line string, keyStart int) bool {
	if keyStart <= 0 || keyStart > len(line) {
		return false
	}
	pos := keyStart
	if pos > 0 && (line[pos-1] == '"' || line[pos-1] == '\'') {
		pos--
	}
	for pos > 0 && (line[pos-1] == ' ' || line[pos-1] == '\t') {
		pos--
	}
	return pos > 0 && (line[pos-1] == '{' || line[pos-1] == ',')
}

func parseYAMLFlowNextLineScalar(line string) (val string, endCol int) {
	if isYAMLMappingLine(strings.TrimSpace(line)) {
		return "", 0
	}
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	// Skip optional YAML `!tag` / `&anchor` prefixes on the continuation line.
	for i < len(line) && (line[i] == '!' || line[i] == '&') {
		for i < len(line) && line[i] != ' ' && line[i] != '\t' && line[i] != ',' && line[i] != '}' && line[i] != ']' && line[i] != '#' {
			i++
		}
		for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
	}
	if i >= len(line) || line[i] == '{' || line[i] == '[' || line[i] == '}' || line[i] == ']' || line[i] == ',' || line[i] == '#' {
		return "", 0
	}
	start := i
	for i < len(line) && line[i] != ',' && line[i] != '}' && line[i] != ']' && line[i] != '#' {
		i++
	}
	end := i
	for end > start && (line[end-1] == ' ' || line[end-1] == '\t') {
		end--
	}
	val = line[start:end]
	if strings.HasSuffix(val, ":") || (strings.ContainsAny(val, " \t") && !security.ContainsSecret(`password="`+val+`"`)) {
		return "", 0
	}
	return val, end
}

func isYAMLColonOperator(line string, keyEnd, opEnd int) bool {
	if keyEnd < 0 || opEnd > len(line) || keyEnd >= opEnd {
		return false
	}
	seg := line[keyEnd:opEnd]
	// Ignore any inline YAML `# ...` comment (e.g. `password: # owner=db`) when checking
	// whether the key-value operator itself is `:` rather than `=` or `:=`.
	if hash := strings.IndexByte(seg, '#'); hash >= 0 {
		seg = seg[:hash]
	}
	return strings.ContainsRune(seg, ':') && !strings.ContainsRune(seg, '=')
}

func isStandaloneAssignPrefix(line string, keyStart int) bool {
	if keyStart < 0 || keyStart > len(line) {
		return false
	}
	prefix := strings.TrimSpace(line[:keyStart])
	if prefix == "" || prefix == `"` || prefix == `'` {
		return true
	}
	prefix = strings.TrimRight(prefix, `"'`)
	prefix = strings.TrimSpace(prefix)
	switch strings.ToLower(prefix) {
	case "", "export", "const", "var", "let", "env", "arg", "-":
		return true
	}
	return false
}

func isYAMLMappingLine(trimmed string) bool {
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

func multilineCloserFor(opener string) string {
	// Rust raw string with hashes: r#" -> "#, r##" -> "##
	if strings.HasPrefix(opener, "r#") && strings.HasSuffix(opener, `"`) {
		return `"` + strings.Repeat("#", len(opener)-2)
	}
	// Strip optional Python string literal prefix letters (r, b, u, f, rb, br, rf, fr, case-insensitive).
	i := 0
	for i < len(opener) && opener[i] != '"' && opener[i] != '\'' && opener[i] != '`' {
		i++
	}
	return opener[i:]
}

func isSingleLineQuoteOpener(opener string) bool {
	c := multilineCloserFor(opener)
	return c == `"` || c == `'`
}

// findUnescapedCloser finds the byte index of closer in s, respecting backslash escapes
// for double/single-quoted and triple-quoted literals (and YAML ” escapes for single quotes).
// Go raw backticks and Rust r#+" literals do not interpret backslash escapes.
func findUnescapedCloser(s, opener, closer string) int {
	if opener == "`" || (strings.HasPrefix(opener, "r#") && strings.HasSuffix(opener, `"`)) {
		return strings.Index(s, closer)
	}
	if closer == `'` {
		for i := 0; i < len(s); i++ {
			if s[i] == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if s[i] == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				return i
			}
		}
		return -1
	}
	if closer == `"` {
		for i := 0; i < len(s); i++ {
			if s[i] == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if s[i] == '"' {
				return i
			}
		}
		return -1
	}
	// Triple-quoted strings (`"""` or `'''`): ignore escaped closing sequences (odd preceding backslashes).
	for off := 0; off < len(s); {
		pos := strings.Index(s[off:], closer)
		if pos < 0 {
			return -1
		}
		abs := off + pos
		bs := 0
		for j := abs - 1; j >= 0 && s[j] == '\\'; j-- {
			bs++
		}
		if bs%2 == 0 {
			return abs
		}
		off = abs + 1
	}
	return -1
}

type openerCloserTable struct {
	nextCloseLine  []int  // smallest k > i with unescaped closer for opener, or len(lines)
	closeCol       []int  // closeCol on line k (valid when line k itself has closer)
	closeBeforeSec []bool // whether prefix before closer on line k is secret/non-placeholder
}

type delimMemoEntry struct {
	endIdx      int
	closeCol    int
	closed      bool
	lastSecLine int // highest line index in (openLine, endIdx] containing secret/non-placeholder content, or -1
}

type delimPosKey struct {
	opener   string
	openLine int
}

type yamlSafeEntry struct {
	keyCol  int
	stopIdx int
}

// sanitizeMemo caches multiline, YAML block, and comment/blank skip lookups across a single
// sanitizeLines pass. Repeated multiline scans build O(N) per-opener reverse tables (and an
// O(N) max-segment-tree for arbitrary-hash-count Rust `r#+"` literals) so every subsequent
// scan is O(1) (or O(log N) for distinct Rust hash counts) with zero slice re-copying.
type rustClosePeak struct {
	cpos     int
	hashes   int
	nonEmpty bool
	trimLen  int
	firstCh  byte
}

type rustBeforeKey struct {
	line int
	cpos int
}

type envPosKey struct {
	line int
	col  int
}

type envCallMemoRes struct {
	endLine  int
	endCol   int
	isSecret bool
}

type strConcatMemoRes struct {
	matched          bool
	isMultiline      bool
	isLongSingleLine bool
	sensKey          bool
	hasSec           bool
	extraRaw         string
	head64           string
	tail64           string
	endLine          int
	endCol           int
}

type tailSkipRes struct {
	line    int
	col     int
	endLine int
	endCol  int
	hasSec  bool
}

type delimMatch struct {
	line   int
	col    int
	hasSec bool
}

type envValMemoRes struct {
	arg      envCallArg
	nextLine int
	nextCol  int
	ok       bool
	unclosed bool
}

type envArgMemoRes struct {
	arg      envCallArg
	nextLine int
	nextCol  int
	ok       bool
	unclosed bool
}

type singleLineStrMemo struct {
	closed  bool
	isLong  bool
	hasSec  bool
	sensKey bool
	raw     string
	head64  string
	tail64  string
	endCol  int
}

type sanitizeMemo struct {
	delimAt            map[delimPosKey]delimMemoEntry
	tailPartSec        map[envPosKey]bool
	openerScans        map[string]int
	openerTables       map[string]*openerCloserTable
	nextSecLine        []int // smallest k >= i where lineIsSecret(lines, k), or len(lines)
	rustScans          int
	rustSegBuilt       bool
	rustSegSize        int
	rustSegTree        []int // iterative max segment tree over max '#' run after '"' per line
	rustClosePeaks     map[int][]rustClosePeak
	rustBeforeSec      map[rustBeforeKey]bool
	longLineNextNonWS  map[int][]int // lazily built O(L) table on lines with >64 consecutive spaces/tabs
	singleLineStr      map[envPosKey]singleLineStrMemo
	envCallAfterOpen   map[envPosKey]envCallMemoRes
	envArgAt           map[envPosKey]envArgMemoRes
	envValAt           map[envPosKey]envValMemoRes
	strConcatAfter     map[envPosKey]strConcatMemoRes
	delimMatchesBuilt  bool
	delimMatches       map[envPosKey]delimMatch // O(total_bytes) stack-matched `(`/ `[` / `{` -> pos right after closer + container secret bit
	tailSkip           map[envPosKey]tailSkipRes
	yamlFlowBuilt      bool
	inYAMLFlow         []bool // whether brace depth > 0 entering line i
	yamlSafe           [2]yamlSafeEntry
	nextNonBlank       []int
	nextNonYAMLHash    []int
	nextNonCodeComment []int
	lineSec            []int8 // 0=unseen, 1=safe/placeholder, 2=non-placeholder/secret
}

// parseSingleLineString parses a single-line string literal starting at (lineIdx, col) with
// opener `pop`, caching by (lineIdx, col) on memo so repeated callers jumping to the same
// 64KB string argument scan it at most once in O(L) and hit O(1) thereafter.
func (m *sanitizeMemo) parseSingleLineString(lines []string, lineIdx, col int, pop string) singleLineStrMemo {
	key := envPosKey{line: lineIdx, col: col}
	if m != nil && m.singleLineStr != nil {
		if cached, ok := m.singleLineStr[key]; ok {
			return cached
		}
	}
	pln := lines[lineIdx]
	valStart := col + len(pop)
	closer := multilineCloserFor(pop)
	var res singleLineStrMemo
	if cpos := findUnescapedCloser(pln[valStart:], pop, closer); cpos >= 0 {
		partRaw := pln[valStart : valStart+cpos]
		res.closed = true
		res.endCol = valStart + cpos + len(closer)
		trimmed := strings.TrimSpace(partRaw)
		res.hasSec = trimmed != "" && (!isPlaceholderVal(trimmed) || security.ContainsSecret(partRaw))
		if len(partRaw) > 256 {
			res.isLong = true
			res.head64 = partRaw[:64]
			res.tail64 = partRaw[len(partRaw)-64:]
			if maybeHasSensitiveKeyHint(trimmed) {
				res.sensKey = isSensitiveKey(trimmed)
			}
		} else {
			res.raw = partRaw
		}
	}
	if m != nil {
		if m.singleLineStr == nil {
			m.singleLineStr = make(map[envPosKey]singleLineStrMemo, 8)
		}
		m.singleLineStr[key] = res
	}
	return res
}

// isSlashSlashCommentAt reports in O(1) time whether `//` at line[col:] starts a C/JS/Go
// line comment rather than Python floor-division (`20 // 2`, `20 // (1 +\n 1)`,
// `20 // n if n else 20`, `ölçü // 2`, `ölçü // 2`, `1. // 2`). Whenever a Unicode
// letter/digit/combining-mark or `_`/`)`/`]` (or float literal `.` after a digit)
// operand immediately precedes `//`, treat `//` as floor-division (never as a comment).
func isSlashSlashCommentAt(line string, col int) bool {
	if col+1 >= len(line) || line[col] != '/' || line[col+1] != '/' {
		return false
	}
	end := col
	for end > 0 {
		r, sz := utf8.DecodeLastRuneInString(line[:end])
		if !unicode.IsSpace(r) {
			if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || r == '_' || r == ')' || r == ']' {
				return false
			}
			if r == '.' && end-sz > 0 && line[end-sz-1] >= '0' && line[end-sz-1] <= '9' {
				return false
			}
			return true
		}
		end -= sz
	}
	return true
}

func isExprKeywordBeforeDelim(word string) bool {
	switch word {
	case "return", "or", "and", "not", "in", "is", "else", "if", "elif", "while", "yield", "await", "case", "assert", "raise":
		return true
	}
	return false
}

func concatHead64(a, b string) string {
	if len(a) >= 64 {
		return a[:64]
	}
	need := 64 - len(a)
	if len(b) <= need {
		return a + b
	}
	return a + b[:need]
}

func concatTail64(a, b string) string {
	if len(b) >= 64 {
		return b[len(b)-64:]
	}
	need := 64 - len(b)
	if len(a) <= need {
		return a + b
	}
	return a[len(a)-need:] + b
}

// mergeConcatParts associatively combines two adjacent string-concatenation summaries in strict
// O(1) time (bounded <=256-byte buffers), enabling exact O(N) reverse suffix memoization across
// arbitrarily long overlapping string-concatenation chains.
func mergeConcatParts(a, b strConcatMemoRes) strConcatMemoRes {
	if !b.matched {
		return a
	}
	if !a.matched {
		return b
	}
	var out strConcatMemoRes
	out.matched = true
	out.endLine = b.endLine
	out.endCol = b.endCol
	out.hasSec = a.hasSec || b.hasSec
	if !a.isMultiline && !b.isMultiline && len(a.extraRaw)+len(b.extraRaw) <= 256 {
		out.extraRaw = a.extraRaw + b.extraRaw
		out.head64 = concatHead64(out.extraRaw, "")
		out.tail64 = concatTail64("", out.extraRaw)
		return out
	}
	out.isMultiline = true
	aSingle := !a.isMultiline || a.isLongSingleLine
	bSingle := !b.isMultiline || b.isLongSingleLine
	out.isLongSingleLine = aSingle && bSingle
	out.head64 = concatHead64(a.head64, b.head64)
	out.tail64 = concatTail64(a.tail64, b.tail64)
	out.sensKey = a.sensKey || b.sensKey
	if out.isLongSingleLine && !out.sensKey {
		if !a.isMultiline && maybeHasSensitiveKeyHint(a.extraRaw) && isSensitiveKey(a.extraRaw) {
			out.sensKey = true
		}
		if !out.sensKey && !b.isMultiline && maybeHasSensitiveKeyHint(b.extraRaw) && isSensitiveKey(b.extraRaw) {
			out.sensKey = true
		}
		if !out.sensKey && a.tail64 != "" && b.head64 != "" {
			boundary := a.tail64 + b.head64
			if maybeHasSensitiveKeyHint(boundary) && isSensitiveKey(boundary) {
				out.sensKey = true
			}
		}
	}
	return out
}

func (m *sanitizeMemo) ensureDelimMatches(lines []string) {
	if m.delimMatchesBuilt {
		return
	}
	m.delimMatchesBuilt = true
	type stackItem struct {
		pos          envPosKey
		want         byte
		kind         uint8 // 0=')', 1=']', 2='}'
		isContainer  bool  // `{`, non-subscript `[`, or non-call `(`
		isSubscript  bool  // subscript `[` immediately after ident/digit/}`/]`/`)/quote
		hasSec       bool
		lastIdent    string // last identifier at this frame's depth (persists across newlines/comments)
		pendingKwVal bool   // true after `kw=` (where kw not in isNonValEnvKw) until `,`/`;`/close
		afterCmp     bool   // true right after `==`/`!=` until `,`/`;`/logical operator
	}
	var stack []stackItem
	var openCnt [3]int
	var inTriple string
	inTripleIsVal := false
	inTripleDepth := -1
	for li, ln := range lines {
		var sq byte
		sqStart := 0
		tripleLineStart := 0
		for i := 0; i < len(ln); i++ {
			if inTriple != "" {
				if ln[i] == '\\' && i+1 < len(ln) {
					i++
					continue
				}
				if strings.HasPrefix(ln[i:], inTriple) {
					if inTripleIsVal && inTripleDepth >= 0 && inTripleDepth < len(stack) && !stack[inTripleDepth].hasSec {
						seg := ln[tripleLineStart:i]
						trimmed := strings.TrimSpace(seg)
						if trimmed != "" && (!isPlaceholderVal(trimmed) || security.ContainsSecret(seg)) {
							// Skip dict key triple-quoted strings followed by `:` inside `{`.
							isDictKey := false
							if stack[inTripleDepth].kind == 2 {
								k := i + 3
								for k < len(ln) && (ln[k] == ' ' || ln[k] == '\t') {
									k++
								}
								isDictKey = k < len(ln) && ln[k] == ':'
							}
							if !isDictKey {
								stack[inTripleDepth].hasSec = true
							}
						}
					}
					inTriple = ""
					inTripleIsVal = false
					inTripleDepth = -1
					i += 2
				}
				continue
			}
			c := ln[i]
			if sq != 0 {
				if c == '\\' && i+1 < len(ln) {
					i++
					continue
				}
				if c == sq {
					if len(stack) > 0 {
						top := &stack[len(stack)-1]
						if !top.hasSec && !top.isSubscript {
							isDictKey := false
							if top.kind == 2 {
								k := i + 1
								for k < len(ln) && (ln[k] == ' ' || ln[k] == '\t') {
									k++
								}
								isDictKey = k < len(ln) && ln[k] == ':'
							}
							if !isDictKey && (top.isContainer || (top.pendingKwVal && !top.afterCmp)) {
								inner := ln[sqStart:i]
								trimmed := strings.TrimSpace(inner)
								if trimmed != "" && (!isPlaceholderVal(trimmed) || security.ContainsSecret(inner)) {
									top.hasSec = true
								}
							}
						}
						top.lastIdent = ""
					}
					sq = 0
				}
				continue
			}
			if c == '#' || (c == '/' && isSlashSlashCommentAt(ln, i)) {
				break
			}
			if strings.HasPrefix(ln[i:], `"""`) || strings.HasPrefix(ln[i:], `'''`) {
				inTriple = ln[i : i+3]
				tripleLineStart = i + 3
				inTripleIsVal = false
				inTripleDepth = -1
				if len(stack) > 0 {
					top := &stack[len(stack)-1]
					if !top.isSubscript && (top.isContainer || (top.pendingKwVal && !top.afterCmp)) {
						inTripleIsVal = true
						inTripleDepth = len(stack) - 1
					}
					top.lastIdent = ""
				}
				i += 2
				continue
			}
			if c == '"' || c == '\'' {
				sq = c
				sqStart = i + 1
				continue
			}
			// Track identifier tokens inside open frames so multiline keyword arguments like
			// `dict(\n prod=\n "S8n4W7pK"\n)` retain `kw=` state across newlines & comments.
			if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' {
				j := i + 1
				for j < len(ln) && ((ln[j] >= 'A' && ln[j] <= 'Z') || (ln[j] >= 'a' && ln[j] <= 'z') || (ln[j] >= '0' && ln[j] <= '9') || ln[j] == '_') {
					j++
				}
				if len(stack) > 0 {
					word := ln[i:j]
					top := &stack[len(stack)-1]
					// Ignore Python string literal prefixes (e.g. `r"`, `rf"""`) immediately before a quote.
					isStrPrefix := j < len(ln) && (ln[j] == '"' || ln[j] == '\'') && len(word) <= 2
					if !isStrPrefix {
						top.lastIdent = word
						if word == "or" || word == "else" {
							top.afterCmp = false
						}
					}
				}
				i = j - 1
				continue
			}
			// Detect standalone >=4-digit numeric literals (e.g. PIN `{"prod": 643921}` or `dict(prod=643921)`)
			// inside `{` value positions, non-subscript `[` list literals, or `kw=` value expressions.
			if c >= '0' && c <= '9' && len(stack) > 0 {
				top := &stack[len(stack)-1]
				j := i + 1
				for j < len(ln) && ln[j] >= '0' && ln[j] <= '9' {
					j++
				}
				if !top.hasSec && !top.isSubscript && ((top.isContainer && (top.kind == 1 || top.kind == 2)) || (top.pendingKwVal && !top.afterCmp)) {
					prevOK := i == 0 || !((ln[i-1] >= 'A' && ln[i-1] <= 'Z') || (ln[i-1] >= 'a' && ln[i-1] <= 'z') || (ln[i-1] >= '0' && ln[i-1] <= '9') || ln[i-1] == '_')
					nextOK := j >= len(ln) || !((ln[j] >= 'A' && ln[j] <= 'Z') || (ln[j] >= 'a' && ln[j] <= 'z') || ln[j] == '_')
					if prevOK && nextOK && j-i >= 4 {
						isDictKey := false
						if top.kind == 2 {
							k := j
							for k < len(ln) && (ln[k] == ' ' || ln[k] == '\t') {
								k++
							}
							isDictKey = k < len(ln) && ln[k] == ':'
						}
						if !isDictKey {
							top.hasSec = true
						}
					}
				}
				top.lastIdent = ""
				i = j - 1
				continue
			}
			if len(stack) > 0 {
				top := &stack[len(stack)-1]
				switch c {
				case '=':
					if i+1 < len(ln) && ln[i+1] == '=' {
						top.afterCmp = true
						top.lastIdent = ""
						i++
						continue
					}
					if i > 0 && (ln[i-1] == '!' || ln[i-1] == '<' || ln[i-1] == '>') {
						if ln[i-1] == '!' {
							top.afterCmp = true
						}
						top.lastIdent = ""
						continue
					}
					if top.lastIdent != "" && !isNonValEnvKw(strings.ToLower(top.lastIdent)) {
						top.pendingKwVal = true
						top.afterCmp = false
					} else {
						top.pendingKwVal = false
					}
					top.lastIdent = ""
					continue
				case ',', ';':
					top.pendingKwVal = false
					top.afterCmp = false
					top.lastIdent = ""
					continue
				case '+', '?', ':':
					top.afterCmp = false
					top.lastIdent = ""
					continue
				case ' ', '\t':
					continue
				}
			}
			switch c {
			case '(':
				isCall := false
				j := i - 1
				for j >= 0 && (ln[j] == ' ' || ln[j] == '\t') {
					j--
				}
				if j >= 0 && ((ln[j] >= 'A' && ln[j] <= 'Z') || (ln[j] >= 'a' && ln[j] <= 'z') || (ln[j] >= '0' && ln[j] <= '9') || ln[j] == '_') {
					wEnd := j + 1
					for j >= 0 && ((ln[j] >= 'A' && ln[j] <= 'Z') || (ln[j] >= 'a' && ln[j] <= 'z') || (ln[j] >= '0' && ln[j] <= '9') || ln[j] == '_') {
						j--
					}
					if !isExprKeywordBeforeDelim(ln[j+1 : wEnd]) {
						isCall = true
					}
				}
				if len(stack) > 0 {
					stack[len(stack)-1].lastIdent = ""
				}
				stack = append(stack, stackItem{pos: envPosKey{li, i}, want: ')', kind: 0, isContainer: !isCall})
				openCnt[0]++
			case '[':
				isSub := false
				j := i - 1
				for j >= 0 && (ln[j] == ' ' || ln[j] == '\t') {
					j--
				}
				if j >= 0 {
					b := ln[j]
					if b == '}' || b == ']' || b == ')' || b == '"' || b == '\'' {
						isSub = true
					} else if (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' {
						wEnd := j + 1
						for j >= 0 && ((ln[j] >= 'A' && ln[j] <= 'Z') || (ln[j] >= 'a' && ln[j] <= 'z') || (ln[j] >= '0' && ln[j] <= '9') || ln[j] == '_') {
							j--
						}
						if !isExprKeywordBeforeDelim(ln[j+1 : wEnd]) {
							isSub = true
						}
					}
				}
				if len(stack) > 0 {
					stack[len(stack)-1].lastIdent = ""
				}
				stack = append(stack, stackItem{pos: envPosKey{li, i}, want: ']', kind: 1, isContainer: !isSub, isSubscript: isSub})
				openCnt[1]++
			case '{':
				if len(stack) > 0 {
					stack[len(stack)-1].lastIdent = ""
				}
				stack = append(stack, stackItem{pos: envPosKey{li, i}, want: '}', kind: 2, isContainer: true})
				openCnt[2]++
			case ')', ']', '}':
				var kind uint8
				switch c {
				case ']':
					kind = 1
				case '}':
					kind = 2
				}
				// Guard with openCnt[kind] > 0 so unmatched closers never scan the stack (strict O(total_bytes)).
				if openCnt[kind] == 0 {
					continue
				}
				for k := len(stack) - 1; k >= 0; k-- {
					openCnt[stack[k].kind]--
					if stack[k].want == c {
						if m.delimMatches == nil {
							m.delimMatches = make(map[envPosKey]delimMatch, 16)
						}
						popped := stack[k]
						m.delimMatches[popped.pos] = delimMatch{line: li, col: i + 1, hasSec: popped.hasSec}
						if k > 0 && popped.hasSec && !popped.isSubscript {
							stack[k-1].hasSec = true
						}
						stack = stack[:k]
						break
					}
				}
			}
		}
		if inTriple != "" && inTripleIsVal && inTripleDepth >= 0 && inTripleDepth < len(stack) && !stack[inTripleDepth].hasSec {
			seg := ln[tripleLineStart:]
			trimmed := strings.TrimSpace(seg)
			if trimmed != "" && (!isPlaceholderVal(trimmed) || security.ContainsSecret(seg)) {
				stack[inTripleDepth].hasSec = true
			}
		}
	}
}

func (m *sanitizeMemo) matchDelimiterClose(lines []string, openLine, openCol int) (int, int, bool, bool) {
	if m != nil {
		m.ensureDelimMatches(lines)
		if dm, ok := m.delimMatches[envPosKey{openLine, openCol}]; ok {
			return dm.line, dm.col, dm.hasSec, true
		}
		return len(lines), 0, false, false
	}
	// Single-line memo==nil fallback (called only when memo is omitted).
	if openLine < 0 || openLine >= len(lines) || openCol < 0 || openCol >= len(lines[openLine]) {
		return len(lines), 0, false, false
	}
	ln := lines[openLine]
	openCh := ln[openCol]
	var want byte
	switch openCh {
	case '(':
		want = ')'
	case '[':
		want = ']'
	case '{':
		want = '}'
	default:
		return len(lines), 0, false, false
	}
	depth := 1
	var sq byte
	for i := openCol + 1; i < len(ln); i++ {
		c := ln[i]
		if sq != 0 {
			if c == '\\' && i+1 < len(ln) {
				i++
				continue
			}
			if c == sq {
				sq = 0
			}
			continue
		}
		if c == '#' || (c == '/' && isSlashSlashCommentAt(ln, i)) {
			break
		}
		if c == '"' || c == '\'' {
			sq = c
			continue
		}
		if c == openCh {
			depth++
		} else if c == want {
			depth--
			if depth == 0 {
				return openLine, i + 1, false, true
			}
		}
	}
	return len(lines), 0, false, false
}

func (m *sanitizeMemo) inYAMLFlowAt(lines []string, lineIdx int) bool {
	if lineIdx < 0 || lineIdx >= len(lines) {
		return false
	}
	if m != nil && m.yamlFlowBuilt {
		return m.inYAMLFlow[lineIdx]
	}
	flags := make([]bool, len(lines))
	var ft security.YAMLFlowTracker
	for li, ln := range lines {
		flags[li] = ft.Step(ln)
	}
	if m != nil {
		m.inYAMLFlow = flags
		m.yamlFlowBuilt = true
	}
	return flags[lineIdx]
}

// skipLineWS returns the first index >= col on lines[lineIdx] that is not ' ' or '\t',
// building an O(L) reverse table once per line whenever a >64-byte whitespace run is encountered
// so repeated skips on a shared long closing line stay strictly O(1).
func (m *sanitizeMemo) skipLineWS(lines []string, lineIdx, col int) int {
	ln := lines[lineIdx]
	if col >= len(ln) {
		return len(ln)
	}
	if m != nil && m.longLineNextNonWS != nil {
		if tbl, ok := m.longLineNextNonWS[lineIdx]; ok {
			return tbl[col]
		}
	}
	start := col
	for col < len(ln) && (ln[col] == ' ' || ln[col] == '\t') {
		col++
		if m != nil && col-start > 64 {
			tbl := make([]int, len(ln)+1)
			next := len(ln)
			tbl[len(ln)] = next
			for i := len(ln) - 1; i >= 0; i-- {
				if ln[i] != ' ' && ln[i] != '\t' {
					next = i
				}
				tbl[i] = next
			}
			if m.longLineNextNonWS == nil {
				m.longLineNextNonWS = make(map[int][]int, 2)
			}
			m.longLineNextNonWS[lineIdx] = tbl
			return tbl[start]
		}
	}
	return col
}

func newSanitizeMemo(n int) *sanitizeMemo {
	return &sanitizeMemo{}
}

func (m *sanitizeMemo) ensureNextSecLine(lines []string) []int {
	if m.nextSecLine != nil {
		return m.nextSecLine
	}
	n := len(lines)
	tbl := make([]int, n+1)
	next := n
	tbl[n] = n
	for i := n - 1; i >= 0; i-- {
		if m.lineIsSecret(lines, i) {
			next = i
		}
		tbl[i] = next
	}
	m.nextSecLine = tbl
	return tbl
}

func (m *sanitizeMemo) ensureOpenerTable(lines []string, opener, closer string) *openerCloserTable {
	if m.openerTables != nil {
		if tbl, ok := m.openerTables[opener]; ok {
			return tbl
		}
	}
	n := len(lines)
	tbl := &openerCloserTable{
		nextCloseLine:  make([]int, n),
		closeCol:       make([]int, n),
		closeBeforeSec: make([]bool, n),
	}
	nextClose := n
	for i := n - 1; i >= 0; i-- {
		tbl.nextCloseLine[i] = nextClose
		if cpos := findUnescapedCloser(lines[i], opener, closer); cpos >= 0 {
			tbl.closeCol[i] = cpos + len(closer)
			before := lines[i][:cpos]
			trimmed := strings.TrimSpace(before)
			if trimmed != "" && (security.ContainsSecret(before) || !isPlaceholderVal(trimmed)) {
				tbl.closeBeforeSec[i] = true
			}
			nextClose = i
		}
	}
	if m.openerTables == nil {
		m.openerTables = make(map[string]*openerCloserTable, 4)
	}
	m.openerTables[opener] = tbl
	return tbl
}

func maxRustCloseHashesOnLine(line string) int {
	best := 0
	for i := 0; i < len(line); i++ {
		if line[i] != '"' {
			continue
		}
		j := i + 1
		for j < len(line) && line[j] == '#' {
			j++
		}
		if run := j - (i + 1); run > best {
			best = run
		}
		i = j - 1
	}
	return best
}

func (m *sanitizeMemo) ensureRustSegTree(lines []string) {
	if m.rustSegBuilt {
		return
	}
	m.rustSegBuilt = true
	n := len(lines)
	size := 1
	for size < n {
		size <<= 1
	}
	tree := make([]int, 2*size)
	for i := 0; i < n; i++ {
		if strings.Contains(lines[i], `"#`) {
			tree[size+i] = maxRustCloseHashesOnLine(lines[i])
		}
	}
	for i := size - 1; i >= 1; i-- {
		a, b := tree[2*i], tree[2*i+1]
		if b > a {
			a = b
		}
		tree[i] = a
	}
	m.rustSegSize = size
	m.rustSegTree = tree
}

func (m *sanitizeMemo) lookupRustCloseOnLine(lines []string, closeLine, hashes int) (cpos int, beforeSec bool, ok bool) {
	if m.rustClosePeaks == nil {
		m.rustClosePeaks = make(map[int][]rustClosePeak, 4)
	}
	peaks, cached := m.rustClosePeaks[closeLine]
	if !cached {
		ln := lines[closeLine]
		maxH := 0
		firstNonWS := -1
		lastNonWS := -1
		for i := 0; i < len(ln); i++ {
			b := ln[i]
			if b == '"' && i+1 < len(ln) && ln[i+1] == '#' {
				j := i + 1
				for j < len(ln) && ln[j] == '#' {
					j++
				}
				h := j - (i + 1)
				if h > maxH {
					maxH = h
					var p rustClosePeak
					p.cpos = i
					p.hashes = h
					if firstNonWS >= 0 && lastNonWS >= firstNonWS {
						p.nonEmpty = true
						p.trimLen = lastNonWS - firstNonWS + 1
						p.firstCh = ln[firstNonWS]
					}
					peaks = append(peaks, p)
				}
			}
			if b != ' ' && b != '\t' && b != '\r' {
				if firstNonWS < 0 {
					firstNonWS = i
				}
				lastNonWS = i
			}
		}
		m.rustClosePeaks[closeLine] = peaks
	}
	idx := sort.Search(len(peaks), func(i int) bool { return peaks[i].hashes >= hashes })
	if idx >= len(peaks) {
		return -1, false, false
	}
	p := peaks[idx]
	if !p.nonEmpty {
		return p.cpos, false, true
	}
	// O(1) short-circuit: non-placeholder strings >128 bytes (except $var/{{...}}/<...>)
	// are always non-placeholder without scanning `before`.
	if p.trimLen > 128 && p.firstCh != '$' && p.firstCh != '{' && p.firstCh != '<' {
		return p.cpos, true, true
	}
	key := rustBeforeKey{line: closeLine, cpos: p.cpos}
	if m.rustBeforeSec != nil {
		if sec, found := m.rustBeforeSec[key]; found {
			return p.cpos, sec, true
		}
	}
	before := lines[closeLine][:p.cpos]
	trimmed := strings.TrimSpace(before)
	sec := trimmed != "" && (!isPlaceholderVal(trimmed) || security.ContainsSecret(before))
	if m.rustBeforeSec == nil {
		m.rustBeforeSec = make(map[rustBeforeKey]bool, 4)
	}
	m.rustBeforeSec[key] = sec
	return p.cpos, sec, true
}

// firstRustCloseAtOrAfter returns the smallest line index k >= startLine (k < n) containing
// `"` followed by at least `hashes` '#' characters, or n if none exists, in O(log N) time.
func (m *sanitizeMemo) firstRustCloseAtOrAfter(n, startLine, hashes int) int {
	if startLine >= n || m.rustSegSize == 0 {
		return n
	}
	size := m.rustSegSize
	tree := m.rustSegTree
	var find func(node, nl, nr int) int
	find = func(node, nl, nr int) int {
		if nr < startLine || nl >= n || tree[node] < hashes {
			return n
		}
		if nl == nr {
			return nl
		}
		mid := (nl + nr) >> 1
		if res := find(2*node, nl, mid); res < n {
			return res
		}
		return find(2*node+1, mid+1, nr)
	}
	return find(1, 0, size-1)
}

// nextNonSkippedLine advances from startIdx past blank lines (and optionally `#` / `//` comments)
// using a lazily built O(N) per-line table on memo so repeated or interleaved lookaheads are
// guaranteed O(1) per lookup with zero interval overwriting.
func (m *sanitizeMemo) nextNonSkippedLine(lines []string, startIdx int, skipHash, skipSlash bool) int {
	if startIdx >= len(lines) {
		return len(lines)
	}
	if startIdx < 0 {
		startIdx = 0
	}
	if m != nil {
		var tbl *[]int
		switch {
		case skipHash && skipSlash:
			tbl = &m.nextNonCodeComment
		case skipHash:
			tbl = &m.nextNonYAMLHash
		default:
			tbl = &m.nextNonBlank
		}
		if *tbl == nil {
			t := make([]int, len(lines))
			next := len(lines)
			for i := len(lines) - 1; i >= 0; i-- {
				tr := strings.TrimSpace(lines[i])
				if tr == "" || (skipHash && strings.HasPrefix(tr, "#")) || (skipSlash && strings.HasPrefix(tr, "//")) {
					t[i] = next
				} else {
					next = i
					t[i] = i
				}
			}
			*tbl = t
		}
		return (*tbl)[startIdx]
	}
	k := startIdx
	for k < len(lines) {
		t := strings.TrimSpace(lines[k])
		if t == "" || (skipHash && strings.HasPrefix(t, "#")) || (skipSlash && strings.HasPrefix(t, "//")) {
			k++
			continue
		}
		break
	}
	return k
}

func parseLeadingKwArgAt(line string, col int) (kwName string, nextCol int) {
	i := col
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	idStart := i
	if i < len(line) && ((line[i] >= 'A' && line[i] <= 'Z') || (line[i] >= 'a' && line[i] <= 'z') || line[i] == '_') {
		i++
		for i < len(line) && ((line[i] >= 'A' && line[i] <= 'Z') || (line[i] >= 'a' && line[i] <= 'z') || (line[i] >= '0' && line[i] <= '9') || line[i] == '_') {
			i++
		}
		idEnd := i
		ws := i
		for ws < len(line) && (line[ws] == ' ' || line[ws] == '\t') {
			ws++
		}
		if ws < len(line) && line[ws] == '=' && (ws+1 >= len(line) || line[ws+1] != '=') {
			ws++
			for ws < len(line) && (line[ws] == ' ' || line[ws] == '\t') {
				ws++
			}
			return line[idStart:idEnd], ws
		}
	}
	return "", idStart
}

func parseStringOpenerPrefix(s string) string {
	if len(s) == 0 {
		return ""
	}
	isPyPrefixByte := func(b byte) bool {
		return b == 'r' || b == 'R' || b == 'b' || b == 'B' || b == 'u' || b == 'U' || b == 'f' || b == 'F'
	}
	pLen := 0
	for pLen < 2 && pLen < len(s) && isPyPrefixByte(s[pLen]) {
		pLen++
	}
	if pLen > 0 && pLen < len(s) {
		after := s[pLen:]
		switch {
		case strings.HasPrefix(after, `"""`), strings.HasPrefix(after, `'''`):
			return s[:pLen+3]
		case strings.HasPrefix(after, `"`), strings.HasPrefix(after, `'`):
			return s[:pLen+1]
		}
	}
	switch {
	case strings.HasPrefix(s, `"""`):
		return `"""`
	case strings.HasPrefix(s, `'''`):
		return `'''`
	case strings.HasPrefix(s, "`") && !strings.HasPrefix(s, "```"):
		return "`"
	case strings.HasPrefix(s, `"`):
		return `"`
	case strings.HasPrefix(s, `'`):
		return `'`
	case strings.HasPrefix(s, "r#"):
		j := 1
		for j < len(s) && s[j] == '#' {
			j++
		}
		if j < len(s) && s[j] == '"' {
			return s[:j+1]
		}
	}
	return ""
}

type envCallArg struct {
	kwName           string
	quoted           bool
	val              string
	rawInner         string
	tail64           string
	isMultiline      bool
	isLongSingleLine bool
	isSensKey        bool
	hasMultilineSec  bool
	hasExprSec       bool
	endLine          int
	endCol           int
}

func isNonKeyEnvKw(kw string) bool {
	switch kw {
	case "default", "fallback", "value", "val", "def", "usage", "help", "description", "desc", "encoding":
		return true
	}
	return false
}

func isNonValEnvKw(kw string) bool {
	switch kw {
	case "key", "name", "env", "var", "variable", "usage", "help", "description", "desc", "encoding":
		return true
	}
	return false
}

// evalEnvCallSpan parses up to 4 positional/keyword arguments of an env-lookup or flag call
// starting right after `(` at (startLine, openCol), supporting both single-line and multiline
// calls as well as reversed/arbitrary keyword argument ordering (e.g.
// `os.getenv(default="Xk9mP2qz", key="DB_PASS")`) in strict O(1) amortized time via memo.
func evalEnvCallSpan(lines []string, startLine, openCol int, allowCodeDottedRef bool, memo *sanitizeMemo) (int, int, bool) {
	skipWS := func(lineIdx, col int) (int, int) {
		for lineIdx < len(lines) {
			ln := lines[lineIdx]
			col = memo.skipLineWS(lines, lineIdx, col)
			if col >= len(ln) || ln[col] == '#' || strings.HasPrefix(ln[col:], "//") {
				next := memo.nextNonSkippedLine(lines, lineIdx+1, true, true)
				if next >= len(lines) {
					return len(lines), 0
				}
				lineIdx = next
				col = 0
				continue
			}
			return lineIdx, col
		}
		return len(lines), 0
	}

	curLine, curCol := skipWS(startLine, openCol)
	if curLine >= len(lines) {
		return startLine, openCol, false
	}
	var openMemoKey envPosKey
	useOpenMemo := memo != nil && curLine > startLine
	if useOpenMemo {
		openMemoKey = envPosKey{line: curLine, col: curCol}
		if cached, ok := memo.envCallAfterOpen[openMemoKey]; ok {
			if !cached.isSecret {
				return startLine, openCol, false
			}
			return cached.endLine, cached.endCol, true
		}
	}
	finish := func(endLine, endCol int, isSecret bool) (int, int, bool) {
		if useOpenMemo {
			if memo.envCallAfterOpen == nil {
				memo.envCallAfterOpen = make(map[envPosKey]envCallMemoRes, 4)
			}
			memo.envCallAfterOpen[openMemoKey] = envCallMemoRes{endLine: endLine, endCol: endCol, isSecret: isSecret}
		}
		return endLine, endCol, isSecret
	}
	args := make([]envCallArg, 0, 3)
	callEndLine, callEndCol := -1, -1

	parseEnvValAt := func(valLine, valCol int) (envCallArg, int, int, bool, bool) {
		valKey := envPosKey{line: valLine, col: valCol}
		if memo != nil && memo.envValAt != nil {
			if cached, ok := memo.envValAt[valKey]; ok {
				return cached.arg, cached.nextLine, cached.nextCol, cached.ok, cached.unclosed
			}
		}
		saveVal := func(a envCallArg, nLine, nCol int, ok, unclosed bool) (envCallArg, int, int, bool, bool) {
			if memo != nil {
				if memo.envValAt == nil {
					memo.envValAt = make(map[envPosKey]envValMemoRes, 8)
				}
				memo.envValAt[valKey] = envValMemoRes{arg: a, nextLine: nLine, nextCol: nCol, ok: ok, unclosed: unclosed}
			}
			return a, nLine, nCol, ok, unclosed
		}
		cLine, cCol := valLine, valCol
		ln := lines[cLine]
		var arg envCallArg
		if op := parseStringOpenerPrefix(ln[cCol:]); op != "" {
			parseOneStringPart := func(first bool) bool {
				pln := lines[cLine]
				pop := parseStringOpenerPrefix(pln[cCol:])
				if pop == "" {
					return false
				}
				if sl := memo.parseSingleLineString(lines, cLine, cCol, pop); sl.closed {
					arg.quoted = true
					if sl.isLong {
						if !arg.isMultiline && arg.rawInner != "" {
							trimmed := strings.TrimSpace(arg.rawInner)
							if trimmed != "" && (!isPlaceholderVal(trimmed) || security.ContainsSecret(arg.rawInner)) {
								arg.hasMultilineSec = true
							}
						}
						if first {
							arg.isLongSingleLine = true
						}
						arg.isMultiline = true
						arg.tail64 = sl.tail64
						if sl.hasSec {
							arg.hasMultilineSec = true
						}
						if sl.sensKey {
							arg.isSensKey = true
						}
					} else {
						if first {
							arg.rawInner = sl.raw
						} else {
							arg.rawInner += sl.raw
						}
						arg.val = strings.Join(strings.Fields(arg.rawInner), " ")
						if arg.isMultiline && sl.hasSec {
							arg.hasMultilineSec = true
						}
					}
					arg.endLine = cLine
					arg.endCol = sl.endCol
					cCol = sl.endCol
					return true
				}
				valStart := cCol + len(pop)
				rejectUnc := isSingleLineQuoteOpener(pop)
				endIdx, closeCol, closed, hasSec := scanDelimitedMultiline(lines, cLine, pop, pln[valStart:], rejectUnc, memo)
				if rejectUnc && !closed {
					return false
				}
				arg.quoted = true
				if !arg.isMultiline && arg.rawInner != "" {
					trimmed := strings.TrimSpace(arg.rawInner)
					if trimmed != "" && (!isPlaceholderVal(trimmed) || security.ContainsSecret(arg.rawInner)) {
						arg.hasMultilineSec = true
					}
				}
				arg.isMultiline = true
				if hasSec {
					arg.hasMultilineSec = true
				}
				arg.endLine = endIdx
				arg.endCol = closeCol
				cLine = endIdx
				cCol = closeCol
				return true
			}
			if !parseOneStringPart(true) {
				return saveVal(arg, cLine, cCol, false, false)
			}
			// Consume arbitrary-length adjacent Python implicit string concatenations (`"a" "b"`,
			// `"a"\n"b"`) and `+`-joined string literals (`"a" + "b"`), keyed by the canonical
			// post-skipWS `(peekLine, peekCol)` of the NEXT string literal itself (after consuming
			// any leading `+`) so comment lines ending in `+` still share O(1) cache hits.
			peekLine, peekCol := skipWS(cLine, cCol)
			if peekLine < len(lines) && lines[peekLine][peekCol] == '+' {
				peekLine, peekCol = skipWS(peekLine, peekCol+1)
			}
			if peekLine < len(lines) && parseStringOpenerPrefix(lines[peekLine][peekCol:]) != "" {
				ccKey := envPosKey{line: peekLine, col: peekCol}
				var ccRes strConcatMemoRes
				if memo != nil && memo.strConcatAfter != nil {
					if cached, ok := memo.strConcatAfter[ccKey]; ok {
						ccRes = cached
						goto applyStrConcat
					}
				}
				{
					type concatStep struct {
						key  envPosKey
						part strConcatMemoRes
					}
					var steps []concatStep
					var tailAcc strConcatMemoRes
					sLine, sCol := peekLine, peekCol
					for partIdx := 0; ; partIdx++ {
						nLine, nCol := sLine, sCol
						if partIdx > 0 {
							nLine, nCol = skipWS(sLine, sCol)
							if nLine >= len(lines) {
								break
							}
							if lines[nLine][nCol] == '+' {
								nLine, nCol = skipWS(nLine, nCol+1)
								if nLine >= len(lines) {
									break
								}
							}
						}
						pln := lines[nLine]
						pop := parseStringOpenerPrefix(pln[nCol:])
						if pop == "" {
							break
						}
						pKey := envPosKey{line: nLine, col: nCol}
						if partIdx > 0 && memo != nil && memo.strConcatAfter != nil {
							if cached, ok := memo.strConcatAfter[pKey]; ok {
								tailAcc = cached
								break
							}
						}
						var part strConcatMemoRes
						if sl := memo.parseSingleLineString(lines, nLine, nCol, pop); sl.closed {
							part.matched = true
							part.hasSec = sl.hasSec
							part.endLine = nLine
							part.endCol = sl.endCol
							if sl.isLong {
								part.isMultiline = true
								part.isLongSingleLine = true
								part.sensKey = sl.sensKey
								part.head64 = sl.head64
								part.tail64 = sl.tail64
							} else {
								part.extraRaw = sl.raw
								part.head64 = concatHead64(sl.raw, "")
								part.tail64 = concatTail64("", sl.raw)
							}
							steps = append(steps, concatStep{key: pKey, part: part})
							sLine, sCol = nLine, sl.endCol
							continue
						}
						valStart := nCol + len(pop)
						rejectUnc := isSingleLineQuoteOpener(pop)
						endIdx, closeCol, closed, hasSec := scanDelimitedMultiline(lines, nLine, pop, pln[valStart:], rejectUnc, memo)
						if rejectUnc && !closed {
							break
						}
						part.matched = true
						part.isMultiline = true
						part.isLongSingleLine = false
						part.hasSec = hasSec
						part.endLine = endIdx
						part.endCol = closeCol
						steps = append(steps, concatStep{key: pKey, part: part})
						sLine, sCol = endIdx, closeCol
					}
					acc := tailAcc
					for i := len(steps) - 1; i >= 0; i-- {
						acc = mergeConcatParts(steps[i].part, acc)
						if memo != nil {
							if memo.strConcatAfter == nil {
								memo.strConcatAfter = make(map[envPosKey]strConcatMemoRes, len(steps))
							}
							memo.strConcatAfter[steps[i].key] = acc
						}
					}
					ccRes = acc
					if len(steps) == 0 && memo != nil {
						if memo.strConcatAfter == nil {
							memo.strConcatAfter = make(map[envPosKey]strConcatMemoRes, 4)
						}
						memo.strConcatAfter[ccKey] = ccRes
					}
				}
			applyStrConcat:
				if ccRes.matched {
					var headPart strConcatMemoRes
					headPart.matched = true
					headPart.isMultiline = arg.isMultiline
					headPart.isLongSingleLine = arg.isLongSingleLine
					headPart.sensKey = arg.isSensKey
					headPart.endLine = arg.endLine
					headPart.endCol = arg.endCol
					if arg.isMultiline {
						headPart.hasSec = arg.hasMultilineSec
						headPart.tail64 = arg.tail64
					} else {
						headPart.extraRaw = arg.rawInner
						headPart.head64 = concatHead64(arg.rawInner, "")
						headPart.tail64 = concatTail64("", arg.rawInner)
						trimmed := strings.TrimSpace(arg.rawInner)
						headPart.hasSec = trimmed != "" && (!isPlaceholderVal(trimmed) || security.ContainsSecret(arg.rawInner))
					}
					merged := mergeConcatParts(headPart, ccRes)
					arg.isMultiline = merged.isMultiline
					arg.isLongSingleLine = merged.isLongSingleLine
					arg.isSensKey = merged.sensKey
					arg.tail64 = merged.tail64
					if merged.isMultiline {
						arg.hasMultilineSec = merged.hasSec
					} else {
						arg.rawInner = merged.extraRaw
						arg.val = strings.Join(strings.Fields(merged.extraRaw), " ")
					}
					arg.endLine, arg.endCol = merged.endLine, merged.endCol
					cLine, cCol = merged.endLine, merged.endCol
				}
			}
			return saveVal(arg, cLine, cCol, true, false)
		}
		// Scan unquoted token/expression using stack-matched delimiters (`matchDelimiterClose`,
		// carrying container secret detection for multiline/single-line dicts/lists/tuples/kwargs)
		// and cached single-line quotes (`parseSingleLineString`). Fail fast on unclosed
		// delimiters without scanning trailing spaces so nested same-line calls stay O(L).
		tokStart := cCol
		startLn := cLine
		lastNonWS := tokStart
		unclosedDelim := false
		for cCol < len(ln) {
			c := ln[cCol]
			if pop := parseStringOpenerPrefix(ln[cCol:]); pop != "" {
				// Depth-0 literal inside an unquoted expression (e.g. `cfg.get("db_pass") or "secret"`,
				// `None if env == "dev" else "secret"`): skip `==`/`!=` comparisons, redact value literals.
				isCmp := false
				j := cCol - 1
				for j >= 0 && (ln[j] == ' ' || ln[j] == '\t') {
					j--
				}
				if j >= 1 && ln[j] == '=' && (ln[j-1] == '=' || ln[j-1] == '!') {
					isCmp = true
				}
				if sl := memo.parseSingleLineString(lines, cLine, cCol, pop); sl.closed {
					if !isCmp && sl.hasSec {
						arg.hasExprSec = true
					}
					cCol = sl.endCol
					if cLine == startLn {
						lastNonWS = cCol
					}
					continue
				}
				valStart := cCol + len(pop)
				rejectUnc := isSingleLineQuoteOpener(pop)
				endIdx, closeCol, closed, hasSec := scanDelimitedMultiline(lines, cLine, pop, ln[valStart:], rejectUnc, memo)
				if rejectUnc && !closed {
					unclosedDelim = true
					break
				}
				if !isCmp && hasSec {
					arg.hasExprSec = true
				}
				cLine, cCol = endIdx, closeCol
				if cLine == startLn {
					lastNonWS = cCol
				}
				if cLine >= len(lines) {
					break
				}
				ln = lines[cLine]
				continue
			}
			if c == '(' || c == '[' || c == '{' {
				mLine, mCol, hasSec, ok := memo.matchDelimiterClose(lines, cLine, cCol)
				if !ok {
					unclosedDelim = true
					break
				}
				if hasSec {
					arg.hasExprSec = true
				}
				cLine, cCol = mLine, mCol
				if cLine == startLn {
					lastNonWS = cCol
				}
				if cLine >= len(lines) {
					break
				}
				ln = lines[cLine]
				continue
			}
			if c == ')' || c == ']' || c == '}' || c == ',' || c == '#' || c == ';' || (c == '/' && isSlashSlashCommentAt(ln, cCol)) {
				break
			}
			if c == ' ' || c == '\t' {
				cCol = memo.skipLineWS(lines, cLine, cCol)
				continue
			}
			if cLine == startLn {
				lastNonWS = cCol + 1
			}
			cCol++
		}
		var rawTok string
		if !unclosedDelim && cLine == startLn && lastNonWS > tokStart {
			if lastNonWS-tokStart <= 256 {
				rawTok = ln[tokStart:lastNonWS]
			} else {
				// >256-byte unquoted token: evaluate once here in O(L) and cache in memo.envValAt.
				longTok := ln[tokStart:lastNonWS]
				if !strings.HasPrefix(longTok, "=") && !strings.ContainsAny(longTok, "()") && !strings.HasPrefix(longTok, "$") {
					if security.ContainsSecret(longTok) || !isPlaceholderVal(longTok) {
						arg.hasExprSec = true
					}
				}
			}
		}
		arg.quoted = false
		arg.val = rawTok
		arg.rawInner = rawTok
		arg.endLine = cLine
		arg.endCol = cCol
		return saveVal(arg, cLine, cCol, true, unclosedDelim)
	}

	parseEnvArgAt := func(argLine, argCol int) (envCallArg, int, int, bool, bool) {
		argKey := envPosKey{line: argLine, col: argCol}
		if memo != nil && memo.envArgAt != nil {
			if cached, ok := memo.envArgAt[argKey]; ok {
				return cached.arg, cached.nextLine, cached.nextCol, cached.ok, cached.unclosed
			}
		}
		saveArg := func(a envCallArg, nLine, nCol int, ok, unclosed bool) (envCallArg, int, int, bool, bool) {
			if memo != nil {
				if memo.envArgAt == nil {
					memo.envArgAt = make(map[envPosKey]envArgMemoRes, 8)
				}
				memo.envArgAt[argKey] = envArgMemoRes{arg: a, nextLine: nLine, nextCol: nCol, ok: ok, unclosed: unclosed}
			}
			return a, nLine, nCol, ok, unclosed
		}
		cLine, cCol := argLine, argCol
		kwName, afterKw := parseLeadingKwArgAt(lines[cLine], cCol)
		cCol = afterKw
		cLine, cCol = skipWS(cLine, cCol)
		if cLine >= len(lines) {
			return saveArg(envCallArg{}, cLine, cCol, false, false)
		}
		wrapParens := 0
		var wrapOpenPos [4]envPosKey
		for wrapParens < 4 && cLine < len(lines) && lines[cLine][cCol] == '(' {
			wrapOpenPos[wrapParens] = envPosKey{line: cLine, col: cCol}
			wrapParens++
			cCol++
			cLine, cCol = skipWS(cLine, cCol)
		}
		if cLine >= len(lines) {
			return saveArg(envCallArg{}, cLine, cCol, false, false)
		}
		arg, nextLine, nextCol, ok, unclosed := parseEnvValAt(cLine, cCol)
		if !ok {
			return saveArg(arg, nextLine, nextCol, false, unclosed)
		}
		arg.kwName = strings.ToLower(kwName)
		cLine, cCol = nextLine, nextCol
		if unclosed {
			return saveArg(arg, cLine, cCol, true, true)
		}
		for wrapParens > 0 {
			cLine, cCol = skipWS(cLine, cCol)
			if cLine < len(lines) && lines[cLine][cCol] == ')' {
				cCol++
				if cLine == arg.endLine && cCol > arg.endCol {
					arg.endCol = cCol
				}
				wrapParens--
				continue
			}
			break
		}
		cLine, cCol = skipWS(cLine, cCol)
		if cLine >= len(lines) {
			return saveArg(arg, cLine, cCol, true, false)
		}
		if wrapParens > 0 {
			// Jump straight past the outermost unconsumed wrapping `(` in O(1) via stack-matched delimiters.
			mLine, mCol, hasSec, mOK := memo.matchDelimiterClose(lines, wrapOpenPos[0].line, wrapOpenPos[0].col)
			if !mOK {
				return saveArg(arg, len(lines), 0, true, true)
			}
			if hasSec {
				arg.hasExprSec = true
			}
			if mLine > arg.endLine || (mLine == arg.endLine && mCol > arg.endCol) {
				arg.endLine = mLine
				arg.endCol = mCol
			}
			cLine, cCol = skipWS(mLine, mCol)
			if cLine >= len(lines) {
				return saveArg(arg, cLine, cCol, true, false)
			}
		}
		if lines[cLine][cCol] != ',' && lines[cLine][cCol] != ')' {
			// Skip trailing depth-0 expression tail (e.g. `.center(20 // 2)`, `.strip(\n)`,
			// arbitrary-length chained `.strip()\n.lower()\n...`). Every nested `(`, `[`, `{`
			// jumps in O(1) via `matchDelimiterClose` (terminating immediately if unclosed),
			// so `tailSkip` is strictly depth-0-only (`O(N)` space & time).
			bestEndLine, bestEndCol := arg.endLine, arg.endCol
			tailHasSec := false
			var visited []envPosKey
			for cLine < len(lines) {
				stepKey := envPosKey{line: cLine, col: cCol}
				if memo != nil && memo.tailSkip != nil {
					if cached, ok := memo.tailSkip[stepKey]; ok {
						if cached.endLine > bestEndLine || (cached.endLine == bestEndLine && cached.endCol > bestEndCol) {
							bestEndLine = cached.endLine
							bestEndCol = cached.endCol
						}
						if cached.hasSec {
							tailHasSec = true
						}
						cLine, cCol = cached.line, cached.col
						break
					}
				}
				if memo != nil {
					visited = append(visited, stepKey)
				}
				tln := lines[cLine]
				if cCol == 0 && (strings.HasPrefix(tln, "def ") || strings.HasPrefix(tln, "class ") || strings.HasPrefix(tln, "func ")) {
					break
				}
				hitStop := false
				tailUnclosed := false
				for cCol < len(tln) {
					c := tln[cCol]
					if pop := parseStringOpenerPrefix(tln[cCol:]); pop != "" {
						// Check whether this depth-0 string literal is preceded by a comparison (`==`/`!=`)
						// so `None if env == "dev" else None` stays safe while `None or "secret"` /
						// `None if env == "dev" else "secret"` redacts cleanly.
						isCmp := false
						j := cCol - 1
						for j >= 0 && (tln[j] == ' ' || tln[j] == '\t') {
							j--
						}
						if j >= 1 && tln[j] == '=' && (tln[j-1] == '=' || tln[j-1] == '!') {
							isCmp = true
						}
						if sl := memo.parseSingleLineString(lines, cLine, cCol, pop); sl.closed {
							if !isCmp && sl.hasSec {
								tailHasSec = true
							}
							if cLine > bestEndLine || (cLine == bestEndLine && sl.endCol > bestEndCol) {
								bestEndLine = cLine
								bestEndCol = sl.endCol
							}
							cCol = sl.endCol
							continue
						}
						valStart := cCol + len(pop)
						rejectUnc := isSingleLineQuoteOpener(pop)
						endIdx, closeCol, closed, hasSec := scanDelimitedMultiline(lines, cLine, pop, tln[valStart:], rejectUnc, memo)
						if rejectUnc && !closed {
							cCol = len(tln)
							continue
						}
						if !isCmp && hasSec {
							tailHasSec = true
						}
						if endIdx > bestEndLine || (endIdx == bestEndLine && closeCol > bestEndCol) {
							bestEndLine = endIdx
							bestEndCol = closeCol
						}
						cLine, cCol = endIdx, closeCol
						if cLine >= len(lines) {
							tailUnclosed = true
							break
						}
						tln = lines[cLine]
						continue
					}
					if c == '(' || c == '[' || c == '{' {
						mLine, mCol, hasSec, mOK := memo.matchDelimiterClose(lines, cLine, cCol)
						if !mOK {
							cLine, cCol = len(lines), 0
							tailUnclosed = true
							break
						}
						if hasSec {
							tailHasSec = true
						}
						if mLine > bestEndLine || (mLine == bestEndLine && mCol > bestEndCol) {
							bestEndLine = mLine
							bestEndCol = mCol
						}
						cLine, cCol = mLine, mCol
						if cLine >= len(lines) {
							tailUnclosed = true
							break
						}
						tln = lines[cLine]
						continue
					}
					if c == ')' || c == ']' || c == '}' || c == ',' || c == ';' {
						hitStop = true
						break
					}
					if c == '#' || (c == '/' && isSlashSlashCommentAt(tln, cCol)) {
						cCol = len(tln)
						break
					}
					if c == ' ' || c == '\t' {
						cCol = memo.skipLineWS(lines, cLine, cCol)
						continue
					}
					if cLine > bestEndLine || (cLine == bestEndLine && cCol+1 > bestEndCol) {
						bestEndLine = cLine
						bestEndCol = cCol + 1
					}
					cCol++
				}
				if hitStop || tailUnclosed {
					break
				}
				cLine, cCol = skipWS(cLine, cCol)
				if cLine >= len(lines) {
					break
				}
				if lines[cLine][cCol] == ',' || lines[cLine][cCol] == ')' || lines[cLine][cCol] == ';' {
					break
				}
			}
			cLine, cCol = skipWS(cLine, cCol)
			arg.endLine = bestEndLine
			arg.endCol = bestEndCol
			if tailHasSec {
				arg.hasExprSec = true
			}
			if memo != nil && len(visited) > 0 {
				if memo.tailSkip == nil {
					memo.tailSkip = make(map[envPosKey]tailSkipRes, len(visited))
				}
				res := tailSkipRes{line: cLine, col: cCol, endLine: bestEndLine, endCol: bestEndCol, hasSec: tailHasSec}
				for _, vk := range visited {
					memo.tailSkip[vk] = res
				}
			}
		}
		return saveArg(arg, cLine, cCol, true, false)
	}

	for argIdx := 0; argIdx < 4; argIdx++ {
		curLine, curCol = skipWS(curLine, curCol)
		if curLine >= len(lines) {
			break
		}
		if lines[curLine][curCol] == ')' {
			callEndLine, callEndCol = curLine, curCol+1
			break
		}
		arg, nextLine, nextCol, ok, unclosed := parseEnvArgAt(curLine, curCol)
		if !ok {
			break
		}
		args = append(args, arg)
		curLine, curCol = nextLine, nextCol
		if unclosed || curLine >= len(lines) {
			break
		}
		if lines[curLine][curCol] == ',' {
			curCol++
			continue
		}
		if lines[curLine][curCol] == ')' {
			callEndLine, callEndCol = curLine, curCol+1
			break
		}
		break
	}

	if len(args) < 2 {
		return finish(startLine, openCol, false)
	}
	for ki := range args {
		kArg := args[ki]
		if !kArg.quoted || (kArg.isMultiline && !kArg.isLongSingleLine) || isNonKeyEnvKw(kArg.kwName) {
			continue
		}
		keyName := kArg.val
		if kArg.isLongSingleLine {
			if !kArg.isSensKey {
				continue
			}
			keyName = "password"
		} else if !isSensitiveKey(keyName) {
			continue
		}
		for vi := range args {
			if vi == ki {
				continue
			}
			vArg := args[vi]
			if isNonValEnvKw(vArg.kwName) {
				continue
			}
			if kArg.kwName == "" && vArg.kwName == "" && !(ki == 0 && vi == 1) {
				continue
			}
			if kArg.kwName == "" && vArg.kwName != "" && ki != 0 {
				continue
			}
			isSec := false
			switch {
			case vArg.hasExprSec:
				isSec = true
			case vArg.isMultiline:
				isSec = vArg.hasMultilineSec
			case vArg.quoted:
				isSec = security.ContainsSecret(vArg.rawInner) || isSecretValue(keyName, vArg.val, "")
			default:
				v := vArg.val
				if v != "" && !strings.HasPrefix(v, "=") && !strings.ContainsAny(v, "()") &&
					(!allowCodeDottedRef || !security.IsCodeDottedRef(v)) && !strings.HasPrefix(v, "$") {
					isSec = isSecretValue(keyName, v, "")
				}
			}
			if isSec {
				endLine, endCol := kArg.endLine, kArg.endCol
				if vArg.endLine > endLine || (vArg.endLine == endLine && vArg.endCol > endCol) {
					endLine, endCol = vArg.endLine, vArg.endCol
				}
				if callEndLine > endLine || (callEndLine == endLine && callEndCol > endCol) {
					endLine = callEndLine
					endCol = callEndCol
				}
				return finish(endLine, endCol, true)
			}
		}
	}
	return finish(startLine, openCol, false)
}

func (m *sanitizeMemo) lineIsSecret(lines []string, k int) bool {
	if m != nil {
		if m.lineSec == nil {
			m.lineSec = make([]int8, len(lines))
		}
		if s := m.lineSec[k]; s != 0 {
			return s == 2
		}
	}
	line := lines[k]
	trimmed := strings.TrimSpace(line)
	sec := trimmed != "" && (security.ContainsSecret(line) || !isPlaceholderVal(trimmed))
	if m != nil {
		if sec {
			m.lineSec[k] = 2
		} else {
			m.lineSec[k] = 1
		}
	}
	return sec
}

// scanDelimitedMultiline scans from line openLine (starting with tail on openLine) through
// subsequent lines until closer is found or EOF (unbounded line/byte span so secrets beyond
// line 16, 1024 bytes, or 4096 bytes are never truncated). Every non-empty line is evaluated
// for placeholder status so a leading "example" line can never mask a real secret later in
// the literal. Memoized via sanitizeMemo for strict O(N) total time across the file.
func scanDelimitedMultiline(lines []string, openLine int, opener, tail string, rejectUnclosed bool, memo *sanitizeMemo) (endIdx, closeCol int, closed bool, hasSecretBody bool) {
	closer := multilineCloserFor(opener)
	if tail != "" {
		tailCol := len(lines[openLine]) - len(tail)
		tKey := envPosKey{line: openLine, col: tailCol}
		if memo != nil && memo.tailPartSec != nil {
			if sec, ok := memo.tailPartSec[tKey]; ok {
				hasSecretBody = sec
				goto afterTailInspect
			}
		}
		{
			trimmed := strings.TrimSpace(tail)
			sec := trimmed != "" && (!isPlaceholderVal(trimmed) || security.ContainsSecret(tail))
			hasSecretBody = sec
			if memo != nil {
				if memo.tailPartSec == nil {
					memo.tailPartSec = make(map[envPosKey]bool, 4)
				}
				memo.tailPartSec[tKey] = sec
			}
		}
	}
afterTailInspect:
	isRustRaw := strings.HasPrefix(opener, "r#")
	if memo != nil {
		if e, ok := memo.delimAt[delimPosKey{opener: opener, openLine: openLine}]; ok {
			if rejectUnclosed && !e.closed {
				return e.endIdx, e.closeCol, false, false
			}
			return e.endIdx, e.closeCol, e.closed, hasSecretBody || e.lastSecLine >= openLine+1
		}
		if isRustRaw {
			memo.rustScans++
			if memo.rustScans >= 2 {
				memo.ensureRustSegTree(lines)
				nextSec := memo.ensureNextSecLine(lines)
				hashes := len(opener) - 2
				n := len(lines)
				closeLine := memo.firstRustCloseAtOrAfter(n, openLine+1, hashes)
				if closeLine >= n {
					if rejectUnclosed {
						return n - 1, len(lines[n-1]), false, false
					}
					bodyHasSec := openLine+1 < n && nextSec[openLine+1] < n
					return n - 1, len(lines[n-1]), false, hasSecretBody || bodyHasSec
				}
				cpos, beforeSec, found := memo.lookupRustCloseOnLine(lines, closeLine, hashes)
				if !found {
					cpos = len(lines[closeLine])
				}
				bodyHasSec := beforeSec || (openLine+1 < closeLine && nextSec[openLine+1] < closeLine)
				return closeLine, cpos + len(closer), true, hasSecretBody || bodyHasSec
			}
		} else {
			if memo.openerScans == nil {
				memo.openerScans = make(map[string]int, 4)
			}
			memo.openerScans[opener]++
			if memo.openerScans[opener] >= 2 {
				tbl := memo.ensureOpenerTable(lines, opener, closer)
				nextSec := memo.ensureNextSecLine(lines)
				n := len(lines)
				closeLine := tbl.nextCloseLine[openLine]
				if closeLine >= n {
					if rejectUnclosed {
						return n - 1, len(lines[n-1]), false, false
					}
					bodyHasSec := openLine+1 < n && nextSec[openLine+1] < n
					return n - 1, len(lines[n-1]), false, hasSecretBody || bodyHasSec
				}
				bodyHasSec := tbl.closeBeforeSec[closeLine] || (openLine+1 < closeLine && nextSec[openLine+1] < closeLine)
				return closeLine, tbl.closeCol[closeLine], true, hasSecretBody || bodyHasSec
			}
		}
	}
	endIdx = openLine
	closeCol = len(lines[openLine])
	lastSecLine := -1
	for k := openLine + 1; k < len(lines); k++ {
		endIdx = k
		line := lines[k]
		if cpos := findUnescapedCloser(line, opener, closer); cpos >= 0 {
			before := line[:cpos]
			trimmed := strings.TrimSpace(before)
			if trimmed != "" && (security.ContainsSecret(before) || !isPlaceholderVal(trimmed)) {
				lastSecLine = k
			}
			closeCol = cpos + len(closer)
			closed = true
			break
		}
		if memo.lineIsSecret(lines, k) {
			lastSecLine = k
		}
		closeCol = len(line)
	}
	if lastSecLine >= openLine+1 {
		hasSecretBody = true
	}
	if memo != nil {
		if memo.delimAt == nil {
			memo.delimAt = make(map[delimPosKey]delimMemoEntry, 4)
		}
		memo.delimAt[delimPosKey{opener: opener, openLine: openLine}] = delimMemoEntry{
			endIdx:      endIdx,
			closeCol:    closeCol,
			closed:      closed,
			lastSecLine: lastSecLine,
		}
	}
	return endIdx, closeCol, closed, hasSecretBody
}

func scanYAMLIndentedBlock(lines []string, start, keyCol int, explicitBlock bool, memo *sanitizeMemo) (endIdx int, hasSecretBody bool, ok bool) {
	mode := 0
	if explicitBlock {
		mode = 1
	}
	if memo != nil {
		if e := memo.yamlSafe[mode]; start < e.stopIdx && keyCol >= e.keyCol {
			return start, false, false
		}
	}
	lastContent := start
	sawMapping := false
	stopIdx := len(lines)
	for k := start + 1; k < len(lines); k++ {
		if !explicitBlock && memo != nil {
			nk := memo.nextNonSkippedLine(lines, k, true, false)
			if nk >= len(lines) {
				break
			}
			k = nk
		}
		line := lines[k]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		// YAML 1.2 comments (`# ...`) may appear at any indentation (including column 0)
		// between a mapping key and its indented scalar value. Because lastContent only
		// advances on real indented content (indent > keyCol), trailing comments after
		// the block are never consumed unless further indented content follows.
		if strings.HasPrefix(trimmed, "#") && (!explicitBlock || lastContent == start || yamlIndentCols(line) <= keyCol) {
			if explicitBlock && yamlIndentCols(line) > keyCol {
				lastContent = k
				if memo.lineIsSecret(lines, k) {
					hasSecretBody = true
				}
			}
			continue
		}
		if yamlIndentCols(line) <= keyCol {
			stopIdx = k
			break
		}
		if !explicitBlock && isYAMLMappingLine(trimmed) {
			sawMapping = true
			stopIdx = k
			break
		}
		lastContent = k
		if memo.lineIsSecret(lines, k) {
			hasSecretBody = true
		}
	}
	if !hasSecretBody && !sawMapping && memo != nil && stopIdx > memo.yamlSafe[mode].stopIdx {
		memo.yamlSafe[mode] = yamlSafeEntry{keyCol: keyCol, stopIdx: stopIdx}
	}
	if lastContent == start || (!explicitBlock && sawMapping) {
		return start, false, false
	}
	return lastContent, hasSecretBody, true
}

func detectMultilineSecretSpanFrom(lines []string, start, colStart int, allowCodeDottedRef bool, memo *sanitizeMemo) (int, int, bool) {
	if start < 0 || start >= len(lines) || colStart < 0 || colStart >= len(lines[start]) {
		return start, colStart, false
	}
	l := lines[start]
	sub := l[colStart:]
	var matches [][]int
	if strings.ContainsAny(sub, ":=") && maybeHasSensitiveKeyHint(sub) {
		initExtractRegexes()
		matches = getMultilineKVOpenRe().FindAllStringSubmatchIndex(sub, -1)
	}
	var envMatches [][]int
	if strings.ContainsRune(sub, '(') && maybeHasEnvCallHint(sub) {
		initExtractRegexes()
		envMatches = getEnvCallHeadRe().FindAllStringIndex(sub, -1)
	}
	if len(matches) == 0 && len(envMatches) == 0 {
		return start, colStart, false
	}
	bestEnd := start
	bestCloseCol := colStart
	foundSecret := false
	recordSpan := func(endIdx, closeCol int) {
		if !foundSecret || endIdx > bestEnd || (endIdx == bestEnd && closeCol > bestCloseCol) {
			bestEnd = endIdx
			bestCloseCol = closeCol
			foundSecret = true
		}
	}
	parseOpenerAtLine := func(line string) (opener, tail string, tailOff int) {
		i := 0
		for i < len(line) && (line[i] == ' ' || line[i] == '\t' || line[i] == '(') {
			i++
		}
		if i >= len(line) {
			return "", "", 0
		}
		if op := parseStringOpenerPrefix(line[i:]); op != "" {
			return op, line[i+len(op):], i + len(op)
		}
		return "", "", 0
	}
	// 0. Single-line and multiline env-default / flag calls (`os.getenv("DB_PASS", "...")`,
	// `os.getenv(default="...", key="DB_PASS")`, multiline reversed or triple-quoted args).
	for _, rawIdx := range envMatches {
		if endIdx, closeCol, ok := evalEnvCallSpan(lines, start, rawIdx[1]+colStart, allowCodeDottedRef, memo); ok {
			recordSpan(endIdx, closeCol)
		}
	}

	for _, rawIdx := range matches {
		idx := make([]int, len(rawIdx))
		for j, v := range rawIdx {
			if v >= 0 {
				idx[j] = v + colStart
			} else {
				idx[j] = -1
			}
		}
		key := l[idx[2]:idx[3]]
		if !isSensitiveKey(key) {
			continue
		}
		if idx[4] >= 0 && idx[5] >= 0 {
			lowMod := "_" + strings.ToLower(strings.TrimSpace(l[idx[4]:idx[5]]))
			safeMod := false
			for _, suf := range safeKeySuffixes {
				if lowMod == suf {
					safeMod = true
					break
				}
			}
			if safeMod {
				continue
			}
		}
		opener := ""
		if idx[6] >= 0 && idx[7] >= 0 {
			opener = l[idx[6]:idx[7]]
		}
		yamlBlockHdr := ""
		if idx[8] >= 0 && idx[9] >= 0 {
			yamlBlockHdr = l[idx[8]:idx[9]]
		}
		tail := l[idx[1]:]

		// 1. Explicit YAML block scalar (`password: |-`, `dbPassword: >+2`, `secret: &s | # note`).
		if yamlBlockHdr != "" {
			if colStart != 0 || !isYAMLColonOperator(l, idx[3], idx[8]) {
				continue
			}
			keyCol, validYAML := yamlMappingKeyCol(l, idx[2])
			if !validYAML {
				continue
			}
			if endIdx, hasSec, ok := scanYAMLIndentedBlock(lines, start, keyCol, true, memo); ok && hasSec {
				recordSpan(endIdx, len(lines[endIdx]))
			}
			continue
		}

		// 2. Operator ended at EOL: inspect next non-blank line for a literal, indented YAML scalar,
		// or multiline YAML flow-mapping scalar (`db: {password:\n  prod.OAuth2Token}`).
		if opener == "" {
			keyCol, validYAML := yamlMappingKeyCol(l, idx[2])
			isYAMLColon := isYAMLColonOperator(l, idx[3], idx[1])
			isYAMLKeyLine := colStart == 0 && validYAML && isYAMLColon
			isYAMLFlowKey := !isYAMLKeyLine && isYAMLColon && isYAMLFlowMappingPrefix(l, idx[2])
			if !isYAMLKeyLine && !isYAMLFlowKey {
				// Avoid treating code expressions like `const password = !ok` or `var password = &cfg`
				// as an operator ending at EOL just because the regex allows optional YAML tags/anchors.
				opTail := l[idx[3]:idx[1]]
				if hash := strings.IndexByte(opTail, '#'); hash >= 0 {
					opTail = opTail[:hash]
				}
				if strings.ContainsAny(opTail, "!&") {
					continue
				}
			}
			nextIdx := memo.nextNonSkippedLine(lines, start+1, isYAMLKeyLine || isYAMLFlowKey, false)
			if nextIdx >= len(lines) {
				continue
			}
			if (isYAMLKeyLine || isYAMLFlowKey) && isYAMLMappingLine(strings.TrimSpace(lines[nextIdx])) {
				continue
			}
			nextOpener, nextTail, nextTailOff := parseOpenerAtLine(lines[nextIdx])
			if nextOpener != "" {
				closer := multilineCloserFor(nextOpener)
				if cpos := findUnescapedCloser(nextTail, nextOpener, closer); cpos >= 0 {
					val := strings.Join(strings.Fields(nextTail[:cpos]), " ")
					block := strings.Join(lines[start:nextIdx+1], "\n")
					if security.ContainsSecret(block) || isSecretValue(key, val, "") {
						recordSpan(nextIdx, nextTailOff+cpos+len(closer))
					}
					continue
				}
				rejectUnc := isSingleLineQuoteOpener(nextOpener) && (colStart != 0 || !isStandaloneAssignPrefix(l, idx[2]))
				endIdx, closeCol, closed, hasSec := scanDelimitedMultiline(lines, nextIdx, nextOpener, nextTail, rejectUnc, memo)
				if rejectUnc && !closed {
					continue
				}
				if hasSec {
					recordSpan(endIdx, closeCol)
				}
				continue
			}
			// YAML plain multiline scalar or sequence directly indented under `password:` (including
			// YAML tags/anchors like `password: !!str # owner=db`), plus same-indent YAML flow
			// mappings (`db: {\n  password:\n  prod.OAuth2Token}`).
			if isYAMLKeyLine {
				if endIdx, hasSec, ok := scanYAMLIndentedBlock(lines, start, keyCol, false, memo); ok && hasSec {
					recordSpan(endIdx, len(lines[endIdx]))
				} else if memo.inYAMLFlowAt(lines, start) {
					flowVal, flowEndCol := parseYAMLFlowNextLineScalar(lines[nextIdx])
					if flowVal != "" && isSecretValue(key, flowVal, "") {
						recordSpan(nextIdx, flowEndCol)
					}
				}
			} else if isYAMLFlowKey {
				flowVal, flowEndCol := parseYAMLFlowNextLineScalar(lines[nextIdx])
				if flowVal != "" && isSecretValue(key, flowVal, "") {
					recordSpan(nextIdx, flowEndCol)
				}
			}
			continue
		}

		// 3. Explicit string delimiter on line `start` (``, `"""`, `'''`, `r#+"`, `"`, `'`, or Python-prefixed).
		if opener == "`" && strings.HasPrefix(tail, "``") {
			continue
		}
		closer := multilineCloserFor(opener)
		if cpos := findUnescapedCloser(tail, opener, closer); cpos >= 0 {
			// Single-line literal (including `"""643921"""`, `r"""643921"""`, `('''643921''')`,
			// `r#"643921"#`, `"643921"`, `'643921'`, `` `643921` ``): check directly so
			// parenthesized, triple-quoted, and raw single-line secrets never slip past kvPairRe.
			val := strings.Join(strings.Fields(tail[:cpos]), " ")
			if security.ContainsSecret(tail[:cpos]) || isSecretValue(key, val, "") {
				recordSpan(start, idx[1]+cpos+len(closer))
			}
			continue
		}
		rejectUnc := isSingleLineQuoteOpener(opener) && (colStart != 0 || !isStandaloneAssignPrefix(l, idx[2]))
		endIdx, closeCol, closed, hasSec := scanDelimitedMultiline(lines, start, opener, tail, rejectUnc, memo)
		if endIdx == start {
			continue
		}
		if rejectUnc && !closed {
			continue
		}
		if hasSec {
			recordSpan(endIdx, closeCol)
		}
	}
	return bestEnd, bestCloseCol, foundSecret
}

func sanitizeLines(lines []string) []string {
	return sanitizeLinesOpts(lines, true)
}

func sanitizeLinesOpts(lines []string, allowCodeDottedRef bool) []string {
	out := make([]string, len(lines))
	memo := newSanitizeMemo(len(lines))
	inPEM := false
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		if inPEM {
			out[i] = "[REDACTED]"
			if strings.Contains(l, "-----END ") {
				pBeg, pEnd := getPEMRegexes()
				if endLoc := pEnd.FindStringIndex(l); endLoc != nil {
					inPEM = false
					if endLoc[1] < len(l) {
						if endIdx, closeCol, ok := detectMultilineSecretSpanFrom(lines, i, endLoc[1], allowCodeDottedRef, memo); ok {
							cur := i
							for {
								for k := cur; k <= endIdx; k++ {
									out[k] = "[REDACTED]"
								}
								if closeCol < len(lines[endIdx]) {
									rem := lines[endIdx][closeCol:]
									if strings.Contains(rem, "-----BEGIN ") && pBeg.MatchString(rem) {
										if !pEnd.MatchString(rem) {
											inPEM = true
										}
										i = endIdx
										break
									}
									if nextEnd, nextClose, ok2 := detectMultilineSecretSpanFrom(lines, endIdx, closeCol, allowCodeDottedRef, memo); ok2 && (nextEnd > endIdx || nextClose > closeCol) {
										cur = endIdx
										endIdx = nextEnd
										closeCol = nextClose
										continue
									}
								}
								i = endIdx
								break
							}
						}
					}
				}
			}
			continue
		}
		if strings.Contains(l, "-----BEGIN ") {
			pBeg, pEnd := getPEMRegexes()
			if pBeg.MatchString(l) {
				out[i] = "[REDACTED]"
				if !pEnd.MatchString(l) {
					inPEM = true
				}
				continue
			}
		}
		if endIdx, closeCol, redacted := detectMultilineSecretSpanFrom(lines, i, 0, allowCodeDottedRef, memo); redacted {
			cur := i
			for {
				for k := cur; k <= endIdx; k++ {
					out[k] = "[REDACTED]"
				}
				if closeCol < len(lines[endIdx]) {
					rem := lines[endIdx][closeCol:]
					if strings.Contains(rem, "-----BEGIN ") {
						pBeg, pEnd := getPEMRegexes()
						if pBeg.MatchString(rem) {
							if !pEnd.MatchString(rem) {
								inPEM = true
							}
							i = endIdx
							break
						}
					}
					if nextEnd, nextClose, ok := detectMultilineSecretSpanFrom(lines, endIdx, closeCol, allowCodeDottedRef, memo); ok && (nextEnd > endIdx || nextClose > closeCol) {
						cur = endIdx
						endIdx = nextEnd
						closeCol = nextClose
						continue
					}
				}
				i = endIdx
				break
			}
			continue
		}
		if lineHasSecretOpts(l, false, allowCodeDottedRef) {
			out[i] = "[REDACTED]"
			continue
		}
		out[i] = l
	}
	return out
}

func sanitizeTextBlock(s string) string {
	norm := strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	return strings.Join(sanitizeLines(strings.Split(norm, "\n")), "\n")
}

func fileStem(relPath string) string {
	base := path.Base(filepath.ToSlash(relPath))
	if strings.HasPrefix(base, ".env") {
		return "env"
	}
	return strings.TrimSuffix(base, path.Ext(base))
}

var (
	spacedUnitRe  *regexp.Regexp
	compactUnitRe *regexp.Regexp
	tokenWordRe   *regexp.Regexp
	compactUnits  = map[string]bool{
		"%": true, "ns": true, "us": true, "ms": true, "s": true, "sec": true, "m": true, "min": true, "h": true, "hr": true, "d": true, "w": true,
		"b": true, "kb": true, "mb": true, "gb": true, "tb": true, "kib": true, "mib": true, "gib": true, "tib": true,
		"hz": true, "khz": true, "mhz": true, "ghz": true, "px": true, "pt": true, "rps": true, "qps": true, "bps": true, "kbps": true, "mbps": true, "gbps": true,
	}
	scopeMap = map[string]string{
		"prod": "prod", "production": "prod", "staging": "staging", "stage": "staging",
		"dev": "dev", "development": "dev", "test": "test", "testing": "test",
		"linux": "linux", "windows": "windows", "darwin": "darwin", "macos": "darwin",
	}
)

func splitValueUnit(raw string) (string, string) {
	initExtractRegexes()
	s := strings.TrimSpace(raw)
	if m := spacedUnitRe.FindStringSubmatch(s); m != nil {
		return m[1], m[2]
	}
	if m := compactUnitRe.FindStringSubmatch(s); m != nil && compactUnits[strings.ToLower(m[2])] {
		return m[1], m[2]
	}
	return s, ""
}

// PathScope returns the environment that a file path suggests, such as "prod"
// for deploy/production/. The word can also mean something else there.
func PathScope(relPath string) string { return inferScope(relPath) }

func inferScope(hints ...string) string {
	initExtractRegexes()
	for _, h := range hints {
		for _, tok := range tokenWordRe.FindAllString(strings.ToLower(h), -1) {
			if sc, ok := scopeMap[tok]; ok {
				return sc
			}
		}
	}
	return ""
}

func chunkLines(heading string, lines []string, baseLine, maxChars int) []Passage {
	var out []Passage
	var cur []string
	curStart, curEnd, curLen := 0, 0, 0
	flush := func() {
		if len(cur) > 0 {
			out = append(out, Passage{HeadingPath: heading, Text: strings.Join(cur, "\n"), LineStart: curStart, LineEnd: curEnd})
			cur, curStart, curEnd, curLen = nil, 0, 0, 0
		}
	}
	for i := 0; i < len(lines); {
		for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
			i++
		}
		if i >= len(lines) {
			break
		}
		s := i
		for i < len(lines) && strings.TrimSpace(lines[i]) != "" {
			i++
		}
		blk, bStart, bEnd, bText := lines[s:i], baseLine+s, baseLine+i-1, strings.Join(lines[s:i], "\n")
		gap := 0
		if curLen > 0 {
			gap = bStart - curEnd - 1
			if gap < 1 {
				gap = 1
			}
			if curLen+gap+len(bText)+1 > maxChars {
				flush()
				gap = 0
			}
		}
		if len(bText) > maxChars && curLen == 0 {
			for j, l := range blk {
				if curLen > 0 && curLen+len(l)+1 > maxChars {
					flush()
				}
				if curStart == 0 {
					curStart = bStart + j
				}
				cur, curEnd, curLen = append(cur, l), bStart+j, curLen+len(l)+1
			}
			continue
		}
		if curStart == 0 {
			curStart = bStart
		} else {
			for g := 0; g < gap; g++ {
				cur = append(cur, "")
			}
			curLen += gap
		}
		cur, curEnd, curLen = append(cur, blk...), bEnd, curLen+len(bText)+1
	}
	flush()
	return out
}

func precomputeHeaderSensitivity(headers []string) ([]bool, bool) {
	flags := make([]bool, len(headers))
	anySens := false
	for i, h := range headers {
		if isSecretValue(h, "x", "") {
			flags[i] = true
			anySens = true
		}
	}
	return flags, anySens
}

func sanitizeTableCellsWithFlags(headers []string, headerSens []bool, cells []string) []string {
	safe := make([]string, len(cells))
	rowKeySens := false
	if len(cells) > 1 {
		rowKeySens = isSensitiveKey(cells[0])
	}
	for i, c := range cells {
		v := strings.TrimSpace(c)
		isSens := false
		if v != "" && !isPlaceholderVal(v) {
			if i < len(headerSens) && headerSens[i] {
				isSens = true
			} else if i > 0 && rowKeySens {
				isSens = true
			}
		}
		if !isSens && v != "" {
			if security.ContainsSecret(v) || lineHasSecret(c) {
				isSens = true
			} else if i < len(headers) && len(headers[i]) <= 128 && (security.ContainsSecret(headers[i]+"="+v) || security.ContainsSecret(headers[i]+`="`+v+`"`)) {
				isSens = true
			} else if i > 0 && len(cells[0]) <= 128 && (security.ContainsSecret(cells[0]+"="+v) || security.ContainsSecret(cells[0]+`="`+v+`"`)) {
				isSens = true
			}
		}
		if isSens {
			safe[i] = "[REDACTED]"
		} else {
			safe[i] = c
		}
	}
	return safe
}

func sanitizeTableCells(headers, cells []string) []string {
	flags, _ := precomputeHeaderSensitivity(headers)
	return sanitizeTableCellsWithFlags(headers, flags, cells)
}

func emitTableClaimsWithFlags(headers []string, headerSens []bool, cells []string, lineNo int, fallbackEntity, fallbackScope string) []RawClaim {
	if len(headers) < 2 || len(cells) < 2 {
		return nil
	}
	entity := firstNonEmpty(strings.TrimSpace(cells[0]), fallbackEntity)
	hdr0Sens := len(headerSens) > 0 && headerSens[0]
	if strings.Contains(entity, "[REDACTED]") ||
		(hdr0Sens && !isPlaceholderVal(entity)) ||
		lineHasSecret(entity) ||
		(len(headers[0]) <= 128 && isSecretValue(headers[0], entity, headers[0]+": "+entity)) {
		return nil
	}
	entity = sanitizeTextBlock(entity)
	entitySens := isSensitiveKey(entity)
	explicitScope, unitCol := "", ""
	for i := 1; i < len(headers) && i < len(cells); i++ {
		if len(headers[i]) > 32 {
			continue
		}
		if strings.Contains(cells[i], "[REDACTED]") || (i < len(headerSens) && headerSens[i]) || lineHasSecret(cells[i]) || isSecretValue(headers[i], cells[i], headers[i]+": "+cells[i]) {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(headers[i])) {
		case "scope", "env", "environment":
			explicitScope = sanitizeTextBlock(firstNonEmpty(inferScope(cells[i]), strings.ToLower(strings.TrimSpace(cells[i]))))
		case "unit", "units":
			unitCol = sanitizeTextBlock(strings.TrimSpace(cells[i]))
		}
	}
	var claims []RawClaim
	for i := 1; i < len(headers) && i < len(cells); i++ {
		attr := strings.TrimSpace(headers[i])
		if attr == "" || len(attr) > 120 || strings.Contains(attr, "[REDACTED]") {
			continue
		}
		low := strings.ToLower(attr)
		val := strings.TrimSpace(cells[i])
		if low == "scope" || low == "env" || low == "environment" || low == "unit" || low == "units" ||
			val == "" || val == "-" || strings.EqualFold(val, "n/a") || len(val) > 120 ||
			strings.Contains(val, "[REDACTED]") ||
			(i < len(headerSens) && headerSens[i] && !isPlaceholderVal(val)) ||
			(entitySens && !isPlaceholderVal(val)) ||
			lineHasSecret(attr) || lineHasSecret(val) ||
			isSecretValue(attr, val, attr+": "+val) {
			continue
		}
		v, u := splitValueUnit(val)
		if u == "" {
			u = unitCol
		}
		if lineHasSecret(v) || lineHasSecret(u) {
			continue
		}
		scope := firstNonEmpty(inferScope(attr), explicitScope, inferScope(entity, val), fallbackScope)
		if lineHasSecret(scope) {
			scope = ""
		}
		claims = append(claims, RawClaim{
			Entity: entity, Attribute: attr,
			Scope:    scope,
			ValueRaw: v, UnitRaw: u, SourceKind: "table", LineStart: lineNo, LineEnd: lineNo,
		})
	}
	return claims
}

func emitTableClaims(headers, cells []string, lineNo int, fallbackEntity, headingPath, relPath string) []RawClaim {
	flags, _ := precomputeHeaderSensitivity(headers)
	return emitTableClaimsWithFlags(headers, flags, cells, lineNo, fallbackEntity, inferScope(headingPath, relPath))
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
