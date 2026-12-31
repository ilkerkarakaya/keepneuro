package adapter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

var openCodeBeforeConcurrentCheckFn func()

func normalizeIDEs(in []string) ([]string, error) {
	var out []string
	add := func(name string) {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	for _, raw := range in {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "":
			continue
		case "all":
			for _, p := range []string{"cursor", "vscode", "gemini", "opencode"} {
				add(p)
			}
		case "cursor":
			add("cursor")
		case "vscode", "vs-code", "copilot":
			add("vscode")
		case "gemini", "gemini-cli":
			add("gemini")
		case "opencode":
			add("opencode")
		case "windsurf":
			add("windsurf")
		default:
			return nil, fmt.Errorf("unknown ide %q (supported: cursor, vscode, gemini, opencode, windsurf, all)", raw)
		}
	}
	return out, nil
}

// applyIDEConfigs writes opt-in project-local MCP configurations (or emits the Windsurf
// user-global snippet) with full snapshot, ownership ledger, and user-entry preservation.
// ideOfConfig returns the --ide name that writes a project config file, or "".
func ideOfConfig(rel string) string {
	switch rel {
	case ".cursor/mcp.json":
		return "cursor"
	case ".vscode/mcp.json":
		return "vscode"
	case ".gemini/settings.json":
		return "gemini"
	}
	if strings.Contains(filepath.Base(rel), "opencode.json") {
		return "opencode"
	}
	return ""
}

func applyIDEConfigs(
	canonRoot, stateDir, bin, rootArg string,
	ides []string,
	ledger *workspace.OwnershipLedger,
	snapManagedRel func(string) (snapExpect, error),
	onWrittenRel func(string) func(string),
	rep *InitReport,
) ([]string, error) {
	var modified []string
	for _, ide := range ides {
		switch ide {
		case "cursor":
			rel := ".cursor/mcp.json"
			expect, err := snapManagedRel(rel)
			if err != nil {
				return modified, err
			}
			prev, alreadyOwned := ledger.Entries[rel]
			var warn, entryHash string
			err = mergeJSONFileWithEntry(canonRoot, stateDir, ledger, rel, "mcpServers.keepneuro", expect, onWrittenRel(rel), &entryHash, func(obj map[string]any, fileModified bool) (bool, string) {
				servers := ensureMap(obj, "mcpServers")
				if cur, exists := servers["keepneuro"]; exists {
					if msg := checkMCPEntryConflict(rel, "mcpServers.keepneuro", alreadyOwned, prev, cur, fileModified); msg != "" {
						warn = msg
						return false, warn
					}
				}
				ev := map[string]any{"command": bin, "args": []string{"mcp", "--root", rootArg}}
				entryHash = canonicalEntryHash(ev)
				servers["keepneuro"] = ev
				return true, ""
			})
			if err != nil {
				return modified, err
			}
			if warn != "" {
				rep.Warnings = append(rep.Warnings, warn)
			} else {
				modified = append(modified, rel)
			}

		case "vscode":
			rel := ".vscode/mcp.json"
			expect, err := snapManagedRel(rel)
			if err != nil {
				return modified, err
			}
			prev, alreadyOwned := ledger.Entries[rel]
			vsRoot := "${workspaceFolder}"
			if rootArg != "." {
				vsRoot = canonRoot
			}
			var warn, entryHash string
			err = mergeJSONFileWithEntry(canonRoot, stateDir, ledger, rel, "servers.keepneuro", expect, onWrittenRel(rel), &entryHash, func(obj map[string]any, fileModified bool) (bool, string) {
				servers := ensureMap(obj, "servers")
				if cur, exists := servers["keepneuro"]; exists {
					if msg := checkMCPEntryConflict(rel, "servers.keepneuro", alreadyOwned, prev, cur, fileModified); msg != "" {
						warn = msg
						return false, warn
					}
				}
				ev := map[string]any{
					"type":    "stdio",
					"command": bin,
					"args":    []string{"mcp", "--root", vsRoot},
				}
				entryHash = canonicalEntryHash(ev)
				servers["keepneuro"] = ev
				return true, ""
			})
			if err != nil {
				return modified, err
			}
			if warn != "" {
				rep.Warnings = append(rep.Warnings, warn)
			} else {
				modified = append(modified, rel)
			}

		case "gemini":
			rel := ".gemini/settings.json"
			expect, err := snapManagedRel(rel)
			if err != nil {
				return modified, err
			}
			prev, alreadyOwned := ledger.Entries[rel]
			var warn, entryHash string
			err = mergeJSONFileWithEntry(canonRoot, stateDir, ledger, rel, "mcpServers.keepneuro", expect, onWrittenRel(rel), &entryHash, func(obj map[string]any, fileModified bool) (bool, string) {
				servers := ensureMap(obj, "mcpServers")
				if cur, exists := servers["keepneuro"]; exists {
					if msg := checkMCPEntryConflict(rel, "mcpServers.keepneuro", alreadyOwned, prev, cur, fileModified); msg != "" {
						warn = msg
						return false, warn
					}
				}
				ev := map[string]any{"command": bin, "args": []string{"mcp", "--root", rootArg}}
				entryHash = canonicalEntryHash(ev)
				servers["keepneuro"] = ev
				return true, ""
			})
			if err != nil {
				return modified, err
			}
			if warn != "" {
				rep.Warnings = append(rep.Warnings, warn)
			} else {
				modified = append(modified, rel)
			}

		case "opencode":
			rel, err := resolveOpenCodeConfigRel(canonRoot)
			if err != nil {
				return modified, err
			}
			expect, err := snapManagedRel(rel)
			if err != nil {
				return modified, err
			}
			_, alreadyOwned := ledger.Entries[rel]
			entryVal := map[string]any{
				"type":    "local",
				"command": []string{bin, "mcp", "--root", rootArg},
				"enabled": true,
			}
			warn, err := mergeOpenCodeConfigFile(canonRoot, stateDir, ledger, rel, "mcp.keepneuro", alreadyOwned, entryVal, expect, onWrittenRel(rel))
			if err != nil {
				return modified, err
			}
			if warn != "" {
				rep.Warnings = append(rep.Warnings, warn)
			} else {
				modified = append(modified, rel)
			}

		case "windsurf":
			// Windsurf mcp_config.json is user-global across all workspaces; emit a project-unique
			// copy-paste snippet keyed by slug + short project ID rather than mutating global config silently.
			id6 := workspace.ProjectID(canonRoot)
			if len(id6) > 6 {
				id6 = id6[:6]
			}
			mcpKey := "keepneuro-" + sanitizeProjectSlug(filepath.Base(canonRoot)) + "-" + id6
			rep.WindsurfMCPMsg = fmt.Sprintf(
				`Add to ~/.codeium/windsurf/mcp_config.json (Windsurf): {"mcpServers":{%s:{"command":%s,"args":["mcp","--root",%s]}}}`,
				strconv.Quote(mcpKey), strconv.Quote(bin), strconv.Quote(canonRoot),
			)
		}
	}
	return modified, nil
}

func resolveOpenCodeConfigRel(canonRoot string) (string, error) {
	jsonPath := filepath.Join(canonRoot, "opencode.json")
	jsoncPath := filepath.Join(canonRoot, "opencode.jsonc")
	_, errJSON := initLstatFn(jsonPath)
	_, errJSONC := initLstatFn(jsoncPath)
	hasJSON := errJSON == nil
	hasJSONC := errJSONC == nil
	if hasJSON && hasJSONC {
		return "", errors.New("ambiguous OpenCode config: both opencode.json and opencode.jsonc exist")
	}
	if hasJSONC {
		return "opencode.jsonc", nil
	}
	return "opencode.json", nil
}

func parseJSONCBytes(raw []byte) (map[string]any, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return map[string]any{}, nil
	}
	cleaned, err := stripJSONCCommentsAndTrailingCommas(raw)
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(cleaned))) == 0 {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(cleaned))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("unexpected trailing tokens after JSONC object")
	}
	if obj == nil {
		return map[string]any{}, nil
	}
	return obj, nil
}

func mergeOpenCodeConfigFile(canonRoot, stateDir string, ledger *workspace.OwnershipLedger, rel, marker string, alreadyOwned bool, entryVal map[string]any, expect snapExpect, onWritten func(string)) (string, error) {
	abs, err := resolveNoSymlink(canonRoot, rel)
	if err != nil {
		return "", err
	}
	raw, readErr := os.ReadFile(abs)
	existed := true
	if errors.Is(readErr, os.ErrNotExist) {
		existed = false
	} else if readErr != nil {
		return "", readErr
	}
	if expect.checked {
		if existed != expect.existed || (existed && sha256Bytes(raw) != expect.preHash) {
			return "", fmt.Errorf("concurrent modification detected in %s; refusing to overwrite", rel)
		}
	}
	var obj map[string]any
	if !existed || len(strings.TrimSpace(string(raw))) == 0 {
		obj = map[string]any{}
	} else {
		obj, err = parseJSONCBytes(raw)
		if err != nil {
			return "", err
		}
		// Validate managed key uniqueness BEFORE checking ownership so duplicate "mcp"/"keepneuro"
		// keys are rejected fail-closed even when an existing user entry is present.
		if err := validateOpenCodeManagedKeysUnique(raw); err != nil {
			return "", err
		}
	}
	prevEntry, hasPrev := ledger.Entries[rel]
	filePerm := resolveManagedWritePerm(abs, existed, prevEntry, hasPrev)
	fileModified := false
	if existed && hasPrev {
		if prevPost := extractPostHash(prevEntry.BlockMarker); prevPost != "" && sha256Bytes(raw) != prevPost {
			fileModified = true
		}
	}
	if mcpMap, ok := obj["mcp"].(map[string]any); ok {
		if cur, exists := mcpMap["keepneuro"]; exists {
			if msg := checkMCPEntryConflict(rel, "mcp.keepneuro", alreadyOwned, prevEntry, cur, fileModified); msg != "" {
				return msg, nil
			}
		}
	}
	preHash, err := savePreBackupSnapshot(stateDir, ledger, rel, existed, raw)
	if err != nil {
		return "", err
	}

	prevCreatedMCP := false
	if ex, ok := ledger.Entries[rel]; ok && strings.Contains(ex.BlockMarker, "created_mcp") {
		prevCreatedMCP = true
	}

	var out []byte
	finalMarker := marker
	if existed && len(strings.TrimSpace(string(raw))) > 0 && strings.HasSuffix(strings.ToLower(rel), ".jsonc") {
		spliced, createdMCP, serr := spliceJSONCOpenCodeMCP(raw, entryVal)
		if serr != nil {
			return "", serr
		}
		if _, verr := parseJSONCBytes(spliced); verr != nil {
			return "", fmt.Errorf("lossless jsonc splice validation failed: %w", verr)
		}
		if createdMCP || prevCreatedMCP {
			finalMarker = marker + ":created_mcp"
		}
		out = spliced
	} else {
		_, existedMCP := obj["mcp"]
		mcpMap := ensureMap(obj, "mcp")
		mcpMap["keepneuro"] = entryVal
		b, merr := json.MarshalIndent(obj, "", "  ")
		if merr != nil {
			return "", merr
		}
		if !existedMCP || prevCreatedMCP {
			finalMarker = marker + ":created_mcp"
		}
		out = append(b, '\n')
	}
	// Guard against concurrent modification/creation between our single-snapshot read and publish.
	if openCodeBeforeConcurrentCheckFn != nil {
		openCodeBeforeConcurrentCheckFn()
	}
	preReadHash := ""
	if existed {
		preReadHash = sha256Bytes(raw)
	}
	if expect.root != nil {
		if err := workspace.WriteFileAtomicInRoot(expect.root, canonRoot, rel, out, filePerm, !existed, preReadHash); err != nil {
			return "", err
		}
	} else {
		if existed {
			if cur, cerr := os.ReadFile(abs); cerr != nil || sha256Bytes(cur) != preReadHash {
				return "", fmt.Errorf("concurrent modification detected in %s; refusing to overwrite", rel)
			}
		} else if _, serr := os.Lstat(abs); !errors.Is(serr, os.ErrNotExist) {
			return "", fmt.Errorf("concurrent creation detected in %s; refusing to overwrite", rel)
		}
		if err := workspace.WriteFileAtomic(abs, out, filePerm); err != nil {
			return "", err
		}
	}
	postHash := sha256Bytes(out)
	if onWritten != nil {
		onWritten(postHash)
	}
	var savedPerm uint32
	if existed || filePerm != 0o644 {
		savedPerm = uint32(filePerm)
	}
	return "", recordManagedEntryFull(stateDir, ledger, rel, preHash, finalMarker, postHash, savedPerm, canonicalEntryHash(entryVal))
}

func validateOpenCodeManagedKeysUnique(src []byte) error {
	rootOpen, err := skipJSONCWS(src, 0)
	if err != nil {
		return err
	}
	if rootOpen >= len(src) || src[rootOpen] != '{' {
		return errors.New("JSONC root must be an object")
	}
	_, rootMembers, err := scanJSONCObjectMembers(src, rootOpen)
	if err != nil {
		return err
	}
	ri, hasMCP, err := findUniqueJSONCMember(rootMembers, "mcp")
	if err != nil {
		return err
	}
	if hasMCP && src[rootMembers[ri].valStart] == '{' {
		_, mcpMembers, merr := scanJSONCObjectMembers(src, rootMembers[ri].valStart)
		if merr != nil {
			return merr
		}
		if _, _, kerr := findUniqueJSONCMember(mcpMembers, "keepneuro"); kerr != nil {
			return kerr
		}
	}
	return nil
}

type jsoncMember struct {
	key      string
	keyStart int
	keyEnd   int
	valStart int
	valEnd   int
	commaPos int // -1 if no trailing comma
}

func skipJSONCWS(src []byte, i int) (int, error) {
	for i < len(src) {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		if c == '/' && i+1 < len(src) {
			if src[i+1] == '/' {
				i += 2
				for i < len(src) && src[i] != '\n' {
					i++
				}
				continue
			}
			if src[i+1] == '*' {
				i += 2
				closed := false
				for i+1 < len(src) {
					if src[i] == '*' && src[i+1] == '/' {
						i += 2
						closed = true
						break
					}
					i++
				}
				if !closed {
					return i, errors.New("unterminated block comment in JSONC")
				}
				continue
			}
		}
		break
	}
	return i, nil
}

func scanJSONCString(src []byte, i int) (int, error) {
	if i >= len(src) || src[i] != '"' {
		return i, errors.New("expected JSON string")
	}
	i++
	esc := false
	for i < len(src) {
		c := src[i]
		if esc {
			esc = false
		} else if c == '\\' {
			esc = true
		} else if c == '"' {
			return i + 1, nil
		}
		i++
	}
	return i, errors.New("unterminated JSON string")
}

func scanJSONCValue(src []byte, i int) (int, error) {
	i, err := skipJSONCWS(src, i)
	if err != nil {
		return i, err
	}
	if i >= len(src) {
		return i, errors.New("unexpected EOF in JSONC value")
	}
	switch src[i] {
	case '"':
		return scanJSONCString(src, i)
	case '{', '[':
		openCh := src[i]
		closeCh := byte('}')
		if openCh == '[' {
			closeCh = ']'
		}
		depth := 1
		i++
		for i < len(src) && depth > 0 {
			var serr error
			i, serr = skipJSONCWS(src, i)
			if serr != nil {
				return i, serr
			}
			if i >= len(src) {
				break
			}
			switch src[i] {
			case '"':
				i, serr = scanJSONCString(src, i)
				if serr != nil {
					return i, serr
				}
			case openCh:
				depth++
				i++
			case closeCh:
				depth--
				i++
			default:
				i++
			}
		}
		if depth != 0 {
			return i, errors.New("unterminated JSONC container")
		}
		return i, nil
	default:
		start := i
		for i < len(src) {
			c := src[i]
			if c == ',' || c == '}' || c == ']' || c == ' ' || c == '\t' || c == '\r' || c == '\n' || (c == '/' && i+1 < len(src) && (src[i+1] == '/' || src[i+1] == '*')) {
				break
			}
			i++
		}
		if i == start {
			return i, errors.New("invalid JSONC primitive value")
		}
		return i, nil
	}
}

func scanJSONCObjectMembers(src []byte, openBrace int) (closeBrace int, members []jsoncMember, err error) {
	if openBrace < 0 || openBrace >= len(src) || src[openBrace] != '{' {
		return -1, nil, errors.New("expected '{' for JSONC object")
	}
	i := openBrace + 1
	for {
		i, err = skipJSONCWS(src, i)
		if err != nil {
			return -1, nil, err
		}
		if i >= len(src) {
			return -1, nil, errors.New("unterminated JSONC object")
		}
		if src[i] == '}' {
			return i, members, nil
		}
		keyStart := i
		keyEnd, serr := scanJSONCString(src, i)
		if serr != nil {
			return -1, nil, serr
		}
		var key string
		if uerr := json.Unmarshal(src[keyStart:keyEnd], &key); uerr != nil {
			return -1, nil, uerr
		}
		i, err = skipJSONCWS(src, keyEnd)
		if err != nil {
			return -1, nil, err
		}
		if i >= len(src) || src[i] != ':' {
			return -1, nil, errors.New("expected ':' after JSONC key")
		}
		valStart, err := skipJSONCWS(src, i+1)
		if err != nil {
			return -1, nil, err
		}
		valEnd, err := scanJSONCValue(src, valStart)
		if err != nil {
			return -1, nil, err
		}
		i, err = skipJSONCWS(src, valEnd)
		if err != nil {
			return -1, nil, err
		}
		commaPos := -1
		if i < len(src) && src[i] == ',' {
			commaPos = i
			i++
		}
		members = append(members, jsoncMember{
			key:      key,
			keyStart: keyStart,
			keyEnd:   keyEnd,
			valStart: valStart,
			valEnd:   valEnd,
			commaPos: commaPos,
		})
	}
}

func detectLineEnding(src []byte) string {
	if bytes.Contains(src, []byte("\r\n")) {
		return "\r\n"
	}
	return "\n"
}

func lineIndentAt(src []byte, pos int) string {
	lineStart := pos
	for lineStart > 0 && src[lineStart-1] != '\n' {
		lineStart--
	}
	end := lineStart
	for end < len(src) && (src[end] == ' ' || src[end] == '\t') {
		end++
	}
	return string(src[lineStart:end])
}

func formatIndentedJSON(v any, indent, nl string) ([]byte, error) {
	b, err := json.MarshalIndent(v, indent, "  ")
	if err != nil {
		return nil, err
	}
	if nl != "\n" {
		b = bytes.ReplaceAll(b, []byte("\n"), []byte(nl))
	}
	return b, nil
}

func spliceJSONCInsertMember(src []byte, openBrace, closeBrace int, members []jsoncMember, key string, val any, nl string) ([]byte, error) {
	parentIndent := lineIndentAt(src, closeBrace)
	memberIndent := parentIndent + "  "
	if len(members) > 0 {
		if ind := lineIndentAt(src, members[0].keyStart); ind != "" {
			memberIndent = ind
		}
	}
	valBytes, err := formatIndentedJSON(val, memberIndent, nl)
	if err != nil {
		return nil, err
	}
	keyJSON, err := json.Marshal(key)
	if err != nil {
		return nil, err
	}

	// Find insertion point right before any horizontal whitespace preceding closeBrace.
	insertPos := closeBrace
	for insertPos > openBrace+1 && (src[insertPos-1] == ' ' || src[insertPos-1] == '\t') {
		insertPos--
	}
	needLeadingNL := insertPos > 0 && src[insertPos-1] != '\n'

	var out bytes.Buffer
	out.Grow(len(src) + len(valBytes) + 64)
	if len(members) > 0 && members[len(members)-1].commaPos < 0 {
		commaInsert := members[len(members)-1].valEnd
		out.Write(src[:commaInsert])
		out.WriteByte(',')
		out.Write(src[commaInsert:insertPos])
	} else {
		out.Write(src[:insertPos])
	}
	if needLeadingNL {
		out.WriteString(nl)
	}
	out.WriteString(memberIndent)
	out.Write(keyJSON)
	out.WriteString(": ")
	out.Write(valBytes)
	out.WriteString(nl)
	out.WriteString(parentIndent)
	out.Write(src[closeBrace:])
	return out.Bytes(), nil
}

func findUniqueJSONCMember(members []jsoncMember, key string) (idx int, found bool, err error) {
	idx = -1
	for i, m := range members {
		if m.key == key {
			if found {
				return -1, false, fmt.Errorf("duplicate %q key in JSONC object", key)
			}
			idx = i
			found = true
		}
	}
	return idx, found, nil
}

func jsoncSliceHasComment(b []byte) bool {
	inStr, esc := false, false
	for i := 0; i < len(b); i++ {
		c := b[i]
		if inStr {
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			continue
		}
		if c == '/' && i+1 < len(b) && (b[i+1] == '/' || b[i+1] == '*') {
			return true
		}
	}
	return false
}

func spliceJSONCOpenCodeMCP(src []byte, entryVal map[string]any) ([]byte, bool, error) {
	nl := detectLineEnding(src)
	rootOpen, err := skipJSONCWS(src, 0)
	if err != nil {
		return nil, false, err
	}
	if rootOpen >= len(src) || src[rootOpen] != '{' {
		return nil, false, errors.New("JSONC root must be an object")
	}
	rootClose, rootMembers, err := scanJSONCObjectMembers(src, rootOpen)
	if err != nil {
		return nil, false, err
	}
	mcpIdx, hasMCP, err := findUniqueJSONCMember(rootMembers, "mcp")
	if err != nil {
		return nil, false, err
	}
	if hasMCP {
		m := rootMembers[mcpIdx]
		if src[m.valStart] == '{' {
			mcpClose, mcpMembers, merr := scanJSONCObjectMembers(src, m.valStart)
			if merr != nil {
				return nil, false, merr
			}
			knIdx, hasKN, kerr := findUniqueJSONCMember(mcpMembers, "keepneuro")
			if kerr != nil {
				return nil, false, kerr
			}
			if hasKN {
				km := mcpMembers[knIdx]
				ind := lineIndentAt(src, km.keyStart)
				if ind == "" {
					ind = "    "
				}
				valBytes, ferr := formatIndentedJSON(entryVal, ind, nl)
				if ferr != nil {
					return nil, false, ferr
				}
				var out bytes.Buffer
				out.Write(src[:km.valStart])
				out.Write(valBytes)
				out.Write(src[km.valEnd:])
				return out.Bytes(), false, nil
			}
			out, serr := spliceJSONCInsertMember(src, m.valStart, mcpClose, mcpMembers, "keepneuro", entryVal, nl)
			return out, false, serr
		}
		// Existing "mcp" value is non-object (e.g. null); replace its value directly.
		ind := lineIndentAt(src, m.keyStart)
		if ind == "" {
			ind = "  "
		}
		valBytes, ferr := formatIndentedJSON(map[string]any{"keepneuro": entryVal}, ind, nl)
		if ferr != nil {
			return nil, false, ferr
		}
		var out bytes.Buffer
		out.Write(src[:m.valStart])
		out.Write(valBytes)
		out.Write(src[m.valEnd:])
		return out.Bytes(), false, nil
	}
	out, serr := spliceJSONCInsertMember(src, rootOpen, rootClose, rootMembers, "mcp", map[string]any{"keepneuro": entryVal}, nl)
	return out, true, serr
}

func deleteJSONCMemberSlice(src []byte, members []jsoncMember, idx int) []byte {
	m := members[idx]
	start := m.keyStart
	lineStart := start
	for lineStart > 0 && src[lineStart-1] != '\n' {
		lineStart--
	}
	if len(bytes.TrimSpace(src[lineStart:start])) == 0 {
		start = lineStart
	}
	end := m.valEnd
	var preservedBetween []byte
	if m.commaPos >= 0 {
		if jsoncSliceHasComment(src[m.valEnd:m.commaPos]) {
			preservedBetween = src[m.valEnd:m.commaPos]
		}
		end = m.commaPos + 1
	}
	// Consume trailing horizontal spaces and a single newline if nothing else (like a comment) sits on the line.
	trail := end
	for trail < len(src) && (src[trail] == ' ' || src[trail] == '\t') {
		trail++
	}
	if trail < len(src) && src[trail] == '\r' {
		trail++
	}
	if trail < len(src) && src[trail] == '\n' {
		end = trail + 1
	}

	// If deleting the last member and the previous member ended with a comma, strip that trailing comma so output stays strict JSON too.
	if idx == len(members)-1 && idx > 0 && members[idx-1].commaPos >= 0 {
		prevComma := members[idx-1].commaPos
		var out bytes.Buffer
		out.Write(src[:prevComma])
		out.Write(src[prevComma+1 : start])
		if len(preservedBetween) > 0 {
			out.Write(preservedBetween)
		}
		out.Write(src[end:])
		return out.Bytes()
	}
	var out bytes.Buffer
	out.Write(src[:start])
	if len(preservedBetween) > 0 {
		out.Write(preservedBetween)
	}
	out.Write(src[end:])
	return out.Bytes()
}

func stripOpenCodeMCPJSONCLossless(src []byte, removeEmptyMCP bool) ([]byte, bool, error) {
	rootOpen, err := skipJSONCWS(src, 0)
	if err != nil {
		return nil, false, err
	}
	if rootOpen >= len(src) || src[rootOpen] != '{' {
		return nil, false, nil
	}
	_, rootMembers, err := scanJSONCObjectMembers(src, rootOpen)
	if err != nil {
		return nil, false, err
	}
	ri, hasMCP, merr := findUniqueJSONCMember(rootMembers, "mcp")
	if merr != nil {
		return nil, false, merr
	}
	if !hasMCP || src[rootMembers[ri].valStart] != '{' {
		return nil, false, nil
	}
	m := rootMembers[ri]
	mcpClose, mcpMembers, merr := scanJSONCObjectMembers(src, m.valStart)
	if merr != nil {
		return nil, false, merr
	}
	ki, hasKN, kerr := findUniqueJSONCMember(mcpMembers, "keepneuro")
	if kerr != nil {
		return nil, false, kerr
	}
	if !hasKN {
		return nil, false, nil
	}
	km := mcpMembers[ki]
	var updated []byte
	canDropMCP := removeEmptyMCP && len(mcpMembers) == 1 &&
		!jsoncSliceHasComment(src[m.valStart+1:km.keyStart]) &&
		!jsoncSliceHasComment(src[km.valEnd:mcpClose])
	if canDropMCP {
		updated = deleteJSONCMemberSlice(src, rootMembers, ri)
	} else {
		updated = deleteJSONCMemberSlice(src, mcpMembers, ki)
	}
	parsed, perr := parseJSONCBytes(updated)
	if perr != nil {
		return nil, false, perr
	}
	if mcpMap, ok := parsed["mcp"].(map[string]any); ok {
		if _, still := mcpMap["keepneuro"]; still {
			return nil, false, errors.New("lossless jsonc strip did not remove mcp.keepneuro")
		}
	}
	return updated, true, nil
}

func stripJSONCCommentsAndTrailingCommas(in []byte) ([]byte, error) {
	// Pass 1: strip // and /* */ comments while preserving string literals.
	var noComments bytes.Buffer
	noComments.Grow(len(in))
	inStr, esc := false, false
	for i := 0; i < len(in); i++ {
		c := in[i]
		if inStr {
			noComments.WriteByte(c)
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			noComments.WriteByte(c)
			continue
		}
		if c == '/' && i+1 < len(in) {
			if in[i+1] == '/' {
				i += 2
				for i < len(in) && in[i] != '\n' {
					i++
				}
				if i < len(in) {
					noComments.WriteByte('\n')
				}
				continue
			}
			if in[i+1] == '*' {
				i += 2
				closed := false
				for i+1 < len(in) {
					if in[i] == '*' && in[i+1] == '/' {
						i++
						closed = true
						break
					}
					i++
				}
				if !closed {
					return nil, errors.New("unterminated block comment in JSONC")
				}
				continue
			}
		}
		noComments.WriteByte(c)
	}
	// Pass 2: strip trailing commas before } or ] outside strings.
	src := noComments.Bytes()
	var out bytes.Buffer
	out.Grow(len(src))
	inStr, esc = false, false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inStr {
			out.WriteByte(c)
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			out.WriteByte(c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(src) && (src[j] == ' ' || src[j] == '\t' || src[j] == '\r' || src[j] == '\n') {
				j++
			}
			if j < len(src) && (src[j] == '}' || src[j] == ']') {
				continue
			}
		}
		out.WriteByte(c)
	}
	return out.Bytes(), nil
}

func stripVSCodeMCP(obj map[string]any) bool {
	servers, ok := obj["servers"].(map[string]any)
	if !ok {
		return false
	}
	if _, exists := servers["keepneuro"]; !exists {
		return false
	}
	delete(servers, "keepneuro")
	if len(servers) == 0 {
		delete(obj, "servers")
	}
	return true
}

func stripOpenCodeMCP(obj map[string]any) bool {
	mcpMap, ok := obj["mcp"].(map[string]any)
	if !ok {
		return false
	}
	if _, exists := mcpMap["keepneuro"]; !exists {
		return false
	}
	delete(mcpMap, "keepneuro")
	if len(mcpMap) == 0 {
		delete(obj, "mcp")
	}
	return true
}
