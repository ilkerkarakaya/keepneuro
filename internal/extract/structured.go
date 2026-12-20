package extract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

var (
	structuredRegexOnce sync.Once
	envKeyRe            *regexp.Regexp
	tomlSectionRe       *regexp.Regexp
)

func initStructuredRegexes() {
	structuredRegexOnce.Do(func() {
		envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
		tomlSectionRe = regexp.MustCompile(`^\s*\[\[?([^\[\]]+)\]\]?\s*$`)
	})
}

func extractStructured(relPath string, data []byte) (FileExtract, error) {
	initExtractRegexes()
	initStructuredRegexes()
	lines := splitLines(data)
	fe := FileExtract{RelPath: relPath, Kind: "structured", Status: StatusOK}
	base := path.Base(strings.ToLower(filepath.ToSlash(relPath)))
	ext := path.Ext(base)
	switch {
	case base == ".env" || strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".env"):
		safeLines := SanitizeLinesForPath(relPath, lines)
		var cleanLines []string
		fe.Symbols, fe.Claims, cleanLines = extractEnv(relPath, lines, safeLines)
		fe.Passages = chunkLines(relPath, cleanLines, 1, targetPassageChars)
	case ext == ".yaml" || ext == ".yml":
		fe.Claims = extractYAML(relPath, data)
		fe.Passages = chunkLines(relPath, SanitizeLinesForPath(relPath, lines), 1, targetPassageChars)
	case ext == ".json":
		fe.Claims = extractJSON(relPath, data)
		fe.Passages = chunkLines(relPath, SanitizeLinesForPath(relPath, lines), 1, targetPassageChars)
	case ext == ".toml":
		fe.Claims = extractTOML(relPath, lines)
		fe.Passages = chunkLines(relPath, SanitizeLinesForPath(relPath, lines), 1, targetPassageChars)
	}
	if len(fe.Passages) == 0 && len(fe.Claims) == 0 && len(fe.Symbols) == 0 {
		fe.Status = StatusNoText
	}
	return fe, nil
}

func emitStructuredClaim(claims *[]RawClaim, relPath string, keyPath []string, rawVal string, line int) {
	val := strings.TrimSpace(rawVal)
	if len(keyPath) == 0 || val == "" || len(val) > 120 || strings.Contains(val, "\n") {
		return
	}
	attr := strings.TrimSpace(keyPath[len(keyPath)-1])
	if attr == "" {
		return
	}
	entity := fileStem(relPath)
	if len(keyPath) >= 2 {
		entity = strings.Join(keyPath[:len(keyPath)-1], ".")
	}
	fullKey := strings.Join(keyPath, ".")
	if isSecretValue(attr, val, fullKey+": "+val) || isSecretValue(fullKey, val, "") {
		return
	}
	v, u := splitValueUnit(val)
	*claims = append(*claims, RawClaim{
		Entity: entity, Attribute: attr, Scope: inferScope(relPath, fullKey),
		ValueRaw: v, UnitRaw: u, SourceKind: "structured", LineStart: line, LineEnd: line,
	})
}

func extractYAML(relPath string, data []byte) []RawClaim {
	var claims []RawClaim
	dec := yaml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})))
	for {
		var node yaml.Node
		if err := dec.Decode(&node); err != nil {
			break
		}
		walkYAMLNode(&node, nil, relPath, &claims)
	}
	return claims
}

func walkYAMLNode(n *yaml.Node, pathParts []string, relPath string, claims *[]RawClaim) {
	if n == nil || n.Kind == yaml.AliasNode {
		return
	}
	switch n.Kind {
	case yaml.DocumentNode:
		for _, c := range n.Content {
			walkYAMLNode(c, pathParts, relPath, claims)
		}
	case yaml.MappingNode:
		seen := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := strings.TrimSpace(n.Content[i].Value)
			if k == "" || seen[k] {
				continue
			}
			seen[k] = true
			next := append(append([]string(nil), pathParts...), k)
			walkYAMLNode(n.Content[i+1], next, relPath, claims)
		}
	case yaml.SequenceNode:
		for idx, c := range n.Content {
			if c.Kind == yaml.MappingNode && len(pathParts) > 0 {
				next := append([]string(nil), pathParts...)
				next[len(next)-1] = fmt.Sprintf("%s[%d]", next[len(next)-1], idx)
				walkYAMLNode(c, next, relPath, claims)
			}
		}
	case yaml.ScalarNode:
		if n.Tag != "!!null" {
			emitStructuredClaim(claims, relPath, pathParts, n.Value, n.Line)
		}
	}
}

func extractJSON(relPath string, data []byte) []RawClaim {
	clean := bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	lineStarts := []int{0}
	for i, b := range clean {
		if b == '\n' {
			lineStarts = append(lineStarts, i+1)
		}
	}
	dec := json.NewDecoder(bytes.NewReader(clean))
	dec.UseNumber()
	var claims []RawClaim
	if tok, err := dec.Token(); err == nil {
		walkJSONToken(dec, tok, lineStarts, nil, relPath, &claims)
	}
	return claims
}

func offsetToLine(lineStarts []int, off int) int {
	if off > 0 {
		off--
	}
	if idx := sort.SearchInts(lineStarts, off+1); idx >= 1 {
		return idx
	}
	return 1
}

func walkJSONToken(dec *json.Decoder, tok json.Token, lineStarts []int, pathParts []string, relPath string, claims *[]RawClaim) {
	switch t := tok.(type) {
	case json.Delim:
		if t == '{' {
			for dec.More() {
				kTok, err := dec.Token()
				key, ok := kTok.(string)
				if err != nil || !ok {
					return
				}
				vTok, err := dec.Token()
				if err != nil {
					return
				}
				walkJSONToken(dec, vTok, lineStarts, append(append([]string(nil), pathParts...), key), relPath, claims)
			}
			_, _ = dec.Token()
		} else if t == '[' {
			for idx := 0; dec.More(); idx++ {
				vTok, err := dec.Token()
				if err != nil {
					return
				}
				if d, ok := vTok.(json.Delim); ok {
					var next []string
					if d == '{' && len(pathParts) > 0 {
						next = append([]string(nil), pathParts...)
						next[len(next)-1] = fmt.Sprintf("%s[%d]", next[len(next)-1], idx)
					}
					walkJSONToken(dec, d, lineStarts, next, relPath, claims)
				}
			}
			_, _ = dec.Token()
		}
	case string:
		emitStructuredClaim(claims, relPath, pathParts, t, offsetToLine(lineStarts, int(dec.InputOffset())))
	case json.Number:
		emitStructuredClaim(claims, relPath, pathParts, t.String(), offsetToLine(lineStarts, int(dec.InputOffset())))
	case bool:
		emitStructuredClaim(claims, relPath, pathParts, strconv.FormatBool(t), offsetToLine(lineStarts, int(dec.InputOffset())))
	}
}

func extractTOML(relPath string, lines []string) []RawClaim {
	initExtractRegexes()
	var claims []RawClaim
	var section []string
	inMulti := ""
	for i, raw := range lines {
		if inMulti != "" {
			if strings.Contains(raw, inMulti) {
				inMulti = ""
			}
			continue
		}
		line := strings.TrimSpace(stripHashComment(raw))
		if line == "" {
			continue
		}
		if m := tomlSectionRe.FindStringSubmatch(line); m != nil {
			section = section[:0]
			for _, p := range strings.Split(strings.TrimSpace(m[1]), ".") {
				if t := trimQuotes(p); t != "" {
					section = append(section, t)
				}
			}
			continue
		}
		if eq := strings.IndexByte(line, '='); eq > 0 {
			key, val := trimQuotes(line[:eq]), strings.TrimSpace(line[eq+1:])
			for _, mq := range []string{`"""`, `'''`} {
				if strings.HasPrefix(val, mq) {
					if !strings.Contains(val[3:], mq) {
						inMulti = mq
					}
					val = ""
					break
				}
			}
			if key != "" && val != "" && !strings.HasPrefix(val, "[") && !strings.HasPrefix(val, "{") {
				emitStructuredClaim(&claims, relPath, append(append([]string(nil), section...), key), trimQuotes(val), i+1)
			}
		}
	}
	return claims
}

func extractEnv(relPath string, lines, safeLines []string) ([]Symbol, []RawClaim, []string) {
	initExtractRegexes()
	initStructuredRegexes()
	var syms []Symbol
	var claims []RawClaim
	clean, fileScope := make([]string, len(lines)), inferScope(relPath)
	copy(clean, safeLines)
	inMultilineQuote := byte(0)
	inMultilineSecret := false
	for i, raw := range lines {
		if inMultilineQuote != 0 {
			if inMultilineSecret {
				clean[i] = "[REDACTED]"
			}
			if findUnescapedCloser(raw, string(inMultilineQuote), string(inMultilineQuote)) >= 0 {
				inMultilineQuote = 0
				inMultilineSecret = false
			}
			continue
		}
		trim := strings.TrimSpace(raw)
		if trim == "" || strings.HasPrefix(trim, "#") {
			continue
		}
		work := strings.TrimSpace(strings.TrimPrefix(trim, "export "))
		eq := strings.IndexByte(work, '=')
		key := ""
		if eq > 0 {
			key = strings.TrimSpace(work[:eq])
		}
		if eq <= 0 || !envKeyRe.MatchString(key) {
			continue
		}
		rhs := strings.TrimSpace(work[eq+1:])
		if len(rhs) > 0 && (rhs[0] == '"' || rhs[0] == '\'') {
			q := rhs[0]
			if findUnescapedCloser(rhs[1:], string(q), string(q)) < 0 {
				// Multiline .env value opening on this line; fail closed if key is sensitive
				// or sanitizeLines already redacted this span.
				inMultilineQuote = q
				inMultilineSecret = isSensitiveKey(key) || (i < len(safeLines) && safeLines[i] != lines[i])
				ln := i + 1
				syms = append(syms, Symbol{Name: key, Kind: "env", Signature: key, Line: ln})
				if inMultilineSecret {
					clean[i] = key + "=[REDACTED]"
				}
				continue
			}
		}
		val, ln := trimQuotes(stripHashComment(work[eq+1:])), i+1
		syms = append(syms, Symbol{Name: key, Kind: "env", Signature: key, Line: ln})
		if (i < len(safeLines) && safeLines[i] != lines[i]) || isSecretValue(key, val, raw) {
			clean[i] = key + "=[REDACTED]"
			continue
		}
		if val == "" || len(val) > 120 {
			continue
		}
		v, u := splitValueUnit(val)
		claims = append(claims, RawClaim{
			Entity: "env", Attribute: key, Scope: firstNonEmpty(fileScope, inferScope(key)),
			ValueRaw: v, UnitRaw: u, SourceKind: "structured", LineStart: ln, LineEnd: ln,
		})
	}
	return syms, claims, clean
}

func stripHashComment(s string) string {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
			} else if c == quote {
				quote = 0
			}
		} else if c == '"' || c == '\'' {
			quote = c
		} else if c == '#' {
			return s[:i]
		}
	}
	return s
}
