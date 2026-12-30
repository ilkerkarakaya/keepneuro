package extract

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/ilkerkarakaya/keepneuro/internal/security"
)

var codeRegexOnce sync.Once

func extractCode(relPath string, data []byte) (FileExtract, error) {
	initExtractRegexes()
	initCodeRegexes()
	lines := splitLines(data)
	safeLines := SanitizeLinesForPath(relPath, lines)
	fe := FileExtract{RelPath: relPath, Kind: "code", Status: StatusOK, Passages: chunkLines(relPath, safeLines, 1, targetPassageChars)}
	base := path.Base(strings.ToLower(filepath.ToSlash(relPath)))
	switch {
	case base == "dockerfile" || strings.HasPrefix(base, "dockerfile."):
		fe.Symbols, fe.Claims = scanLineCode(relPath, lines, safeLines, dockerLangSpec)
	case base == "makefile" || base == "gnumakefile":
		fe.Symbols, fe.Claims = scanLineCode(relPath, lines, safeLines, makeLangSpec)
	default:
		switch strings.ToLower(path.Ext(base)) {
		case ".go":
			fe.Symbols, fe.Claims = extractGoCode(relPath, data)
		case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs":
			fe.Symbols, fe.Claims = scanLineCode(relPath, lines, safeLines, tsLangSpec)
		case ".py":
			fe.Symbols, fe.Claims = scanLineCode(relPath, lines, safeLines, pyLangSpec)
		case ".ps1", ".psm1":
			fe.Symbols, fe.Claims = scanLineCode(relPath, lines, safeLines, psLangSpec)
		case ".rs":
			fe.Symbols, fe.Claims = scanLineCode(relPath, lines, safeLines, rustLangSpec)
		case ".java", ".kt", ".kts", ".cs":
			fe.Symbols, fe.Claims = scanLineCode(relPath, lines, safeLines, jvmCSharpLangSpec)
		case ".c", ".cc", ".cpp", ".cxx", ".h", ".hpp":
			fe.Symbols, fe.Claims = scanLineCode(relPath, lines, safeLines, cLangSpec)
		case ".sql":
			fe.Symbols, fe.Claims = scanLineCode(relPath, lines, safeLines, sqlLangSpec)
		case ".sh", ".bash", ".zsh":
			fe.Symbols, fe.Claims = scanLineCode(relPath, lines, safeLines, shLangSpec)
		case ".tf", ".tfvars":
			fe.Symbols, fe.Claims = scanLineCode(relPath, lines, safeLines, tfLangSpec)
		}
	}
	if len(fe.Passages) == 0 && len(fe.Symbols) == 0 {
		fe.Status = StatusNoText
	}
	return fe, nil
}

func extractGoCode(relPath string, data []byte) ([]Symbol, []RawClaim) {
	fset := token.NewFileSet()
	file, _ := parser.ParseFile(fset, relPath, data, parser.SkipObjectResolution)
	if file == nil {
		return nil, nil
	}
	pkg, scope := fileStem(relPath), inferScope(relPath)
	if file.Name != nil && file.Name.Name != "" {
		pkg = file.Name.Name
	}
	var syms []Symbol
	var claims []RawClaim
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.ImportSpec:
					if s.Path != nil {
						imp, err := strconv.Unquote(s.Path.Value)
						if err != nil {
							imp = strings.Trim(s.Path.Value, `"`)
						}
						syms = append(syms, Symbol{Name: imp, Kind: "import", Signature: "import " + s.Path.Value, Line: fset.Position(s.Pos()).Line})
					}
				case *ast.TypeSpec:
					if s.Name == nil {
						continue
					}
					kindStr := formatASTNode(fset, s.Type)
					if _, ok := s.Type.(*ast.StructType); ok {
						kindStr = "struct"
					} else if _, ok := s.Type.(*ast.InterfaceType); ok {
						kindStr = "interface"
					}
					sig := "type " + s.Name.Name + " " + kindStr
					if sanitizeTextBlock(sig) != sig {
						sig = "type " + s.Name.Name
					}
					syms = append(syms, Symbol{Name: s.Name.Name, Kind: "type", Signature: sig, Line: fset.Position(s.Pos()).Line})
				case *ast.ValueSpec:
					kind := "var"
					if d.Tok == token.CONST {
						kind = "const"
					}
					for i, name := range s.Names {
						if name == nil || name.Name == "_" {
							continue
						}
						ln := fset.Position(name.Pos()).Line
						sig := kind + " " + name.Name
						if i < len(s.Values) {
							raw, scalar := goScalarLiteral(s.Values[i])
							vs := formatASTNode(fset, s.Values[i])
							secret := (scalar && isSecretValue(name.Name, raw, "")) ||
								isSecretValue(name.Name, vs, "") ||
								(isSensitiveKey(name.Name) && goExprHasNonPlaceholderLiteral(s.Values[i])) ||
								goExprHasSecret(s.Values[i]) ||
								(vs != "" && sanitizeTextBlock(vs) != vs)
							if vs != "" && !secret {
								sig += " = " + vs
							}
							if kind == "const" && scalar && len(raw) <= 120 && !secret {
								v, u := splitValueUnit(raw)
								claims = append(claims, RawClaim{Entity: pkg, Attribute: name.Name, Scope: scope, ValueRaw: v, UnitRaw: u, SourceKind: "code", LineStart: ln, LineEnd: ln})
							}
						}
						syms = append(syms, Symbol{Name: name.Name, Kind: kind, Signature: sig, Line: ln})
					}
				}
			}
		case *ast.FuncDecl:
			if d.Name == nil {
				continue
			}
			kind := "func"
			if d.Recv != nil && len(d.Recv.List) > 0 {
				kind = "method"
			}
			stub := *d
			stub.Body, stub.Doc = nil, nil
			sig := formatASTNode(fset, &stub)
			if sanitizeTextBlock(sig) != sig {
				sig = kind + " " + d.Name.Name
			}
			syms = append(syms, Symbol{Name: d.Name.Name, Kind: kind, Signature: sig, Line: fset.Position(d.Pos()).Line})
		}
	}
	seenEnv := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel == nil || (sel.Sel.Name != "Getenv" && sel.Sel.Name != "LookupEnv") {
			return true
		}
		if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if key, err := strconv.Unquote(lit.Value); err == nil && key != "" {
				ln := fset.Position(call.Pos()).Line
				if k := key + ":" + strconv.Itoa(ln); !seenEnv[k] {
					seenEnv[k] = true
					syms = append(syms, Symbol{Name: key, Kind: "env", Signature: key, Line: ln})
				}
			}
		}
		return true
	})
	return syms, claims
}

func formatASTNode(fset *token.FileSet, node any) string {
	var buf bytes.Buffer
	if printer.Fprint(&buf, fset, node) != nil {
		return ""
	}
	return strings.TrimSpace(buf.String())
}

func goScalarLiteral(expr ast.Expr) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind == token.INT || e.Kind == token.FLOAT {
			return e.Value, true
		}
		if e.Kind == token.STRING {
			s, err := strconv.Unquote(e.Value)
			return s, err == nil && !strings.Contains(s, "\n")
		}
	case *ast.UnaryExpr:
		if e.Op == token.SUB || e.Op == token.ADD {
			if lit, ok := e.X.(*ast.BasicLit); ok && (lit.Kind == token.INT || lit.Kind == token.FLOAT) {
				return e.Op.String() + lit.Value, true
			}
		}
	case *ast.Ident:
		if e.Name == "true" || e.Name == "false" {
			return e.Name, true
		}
	}
	return "", false
}

func goASTKeyName(expr ast.Expr) string {
	switch k := expr.(type) {
	case *ast.Ident:
		return k.Name
	case *ast.BasicLit:
		if k.Kind == token.STRING {
			if unq, err := strconv.Unquote(k.Value); err == nil {
				return unq
			}
		}
	}
	return ""
}

func isGoEnvLookupCall(call *ast.CallExpr) bool {
	// Only exempt single-argument stdlib-style env lookups (e.g. `os.Getenv("DB_PASSWORD")`).
	// Multi-argument helpers like `env.Getenv("DB_PASSWORD", "default-secret")` carry a
	// fallback literal in Args[1:] that MUST still be scanned for secrets.
	if call == nil || len(call.Args) != 1 {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil {
		return false
	}
	switch sel.Sel.Name {
	case "Getenv", "LookupEnv":
		return true
	}
	return false
}

func goExprHasNonPlaceholderLiteral(expr ast.Expr) bool {
	if expr == nil {
		return false
	}
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		if call, ok := n.(*ast.CallExpr); ok && isGoEnvLookupCall(call) {
			return false
		}
		lit, ok := n.(*ast.BasicLit)
		if !ok {
			return true
		}
		switch lit.Kind {
		case token.STRING:
			val := lit.Value
			if unq, err := strconv.Unquote(lit.Value); err == nil {
				val = unq
			}
			val = strings.Join(strings.Fields(val), " ")
			if val != "" && !isPlaceholderVal(val) {
				found = true
				return false
			}
		case token.INT, token.FLOAT, token.CHAR:
			if strings.TrimSpace(lit.Value) != "" && lit.Value != "0" {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

// goExprHasSecret inspects Go AST composite literals, map literals, and string literals
// so struct/map fields with sensitive keys (e.g. `Config{Password: "\n643921\n"}` or
// `map[string]string{"dbPassword": "643921"}`) can never leak into `symbols.signature`.
func goExprHasSecret(expr ast.Expr) bool {
	if expr == nil {
		return false
	}
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		switch x := n.(type) {
		case *ast.KeyValueExpr:
			key := goASTKeyName(x.Key)
			if key != "" && isSensitiveKey(key) && goExprHasNonPlaceholderLiteral(x.Value) {
				found = true
				return false
			}
		case *ast.CallExpr:
			// Catch 2-arg fallback helpers like `env.Getenv("DB_PASSWORD", "643921")` or
			// `flag.String("password", "643921", "usage")` even when assigned to a non-sensitive var name.
			if len(x.Args) >= 2 {
				if key := goASTKeyName(x.Args[0]); key != "" && isSensitiveKey(key) && goExprHasNonPlaceholderLiteral(x.Args[1]) {
					found = true
					return false
				}
			}
		case *ast.BasicLit:
			if x.Kind == token.STRING {
				if unq, err := strconv.Unquote(x.Value); err == nil && security.ContainsSecret(unq) {
					found = true
					return false
				}
			}
		}
		return true
	})
	return found
}

type symRule struct {
	re   *regexp.Regexp
	kind string
}

type langSpec struct {
	commentMode string
	rules       []symRule
	constRe     *regexp.Regexp
	envRe       *regexp.Regexp
}

var (
	tsLangSpec        langSpec
	pyLangSpec        langSpec
	psLangSpec        langSpec
	rustLangSpec      langSpec
	jvmCSharpLangSpec langSpec
	cLangSpec         langSpec
	sqlLangSpec       langSpec
	shLangSpec        langSpec
	tfLangSpec        langSpec
	dockerLangSpec    langSpec
	makeLangSpec      langSpec
)

func initCodeRegexes() {
	codeRegexOnce.Do(func() {
		tsLangSpec = langSpec{
			commentMode: "c",
			rules: []symRule{
				{regexp.MustCompile(`^\s*import\s+(?:.*?\s+from\s+)?['"]([^'"]+)['"]`), "import"},
				// A named function declaration is unambiguous at the opening
				// parenthesis, even when the parameters span several lines.
				{regexp.MustCompile(`^\s*(?:export\s+)?(?:default\s+)?(?:async\s+)?function\s+([A-Za-z_$][\w$]*)\s*\(`), "func"},
				{regexp.MustCompile(`^\s*(?:export\s+)?(?:default\s+)?(?:abstract\s+)?class\s+([A-Za-z_$][\w$]*)`), "class"},
				{regexp.MustCompile(`^\s*(?:export\s+)?(?:interface|type)\s+([A-Za-z_$][\w$]*)`), "type"},
				{regexp.MustCompile(`^\s*(?:export\s+)?(?:const|let)\s+([A-Za-z_$][\w$]*)(?:\s*:\s*[^=]+)?\s*=\s*(?:async\s+)?\([^)]*\)(?:\s*:\s*[^=]+)?\s*=>`), "func"},
			},
			constRe: regexp.MustCompile(`^\s*(?:export\s+)?const\s+([A-Za-z_$][\w$]*)(?:\s*:\s*[^=]+)?\s*=\s*([+-]?\d+(?:\.\d+)?|"[^"\n]{0,120}"|'[^'\n]{0,120}'|true|false)\s*;?\s*$`),
			envRe:   regexp.MustCompile(`(?:process\.env\.([A-Za-z_][A-Za-z0-9_]*)|process\.env\[['"]([A-Za-z_][A-Za-z0-9_]*)['"]\]|import\.meta\.env\.([A-Za-z_][A-Za-z0-9_]*))`),
		}
		pyLangSpec = langSpec{
			commentMode: "py",
			rules: []symRule{
				{regexp.MustCompile(`^\s*import\s+([A-Za-z_][\w.]*)`), "import"},
				{regexp.MustCompile(`^\s*from\s+([A-Za-z_.][\w.]*)\s+import\s+`), "import"},
				{regexp.MustCompile(`^(?:async\s+)?def\s+([A-Za-z_]\w*)\s*(\([^)]*\)(?:\s*->\s*[^:]+)?)`), "func"},
				{regexp.MustCompile(`^class\s+([A-Za-z_]\w*)`), "class"},
			},
			constRe: regexp.MustCompile(`^([A-Z][A-Z0-9_]+)\s*(?::\s*[^=]+)?=\s*([+-]?\d+(?:\.\d+)?|"[^"\n]{0,120}"|'[^'\n]{0,120}'|True|False)\s*$`),
			envRe:   regexp.MustCompile(`os\.(?:getenv|environ\.get)\(\s*['"]([A-Za-z_][A-Za-z0-9_]*)['"]|os\.environ\[\s*['"]([A-Za-z_][A-Za-z0-9_]*)['"]\s*\]`),
		}
		psLangSpec = langSpec{
			commentMode: "ps",
			rules: []symRule{
				{regexp.MustCompile(`(?i)^\s*function\s+([A-Za-z_][\w-:]*)`), "func"},
				{regexp.MustCompile(`(?i)^\s*class\s+([A-Za-z_]\w*)`), "class"},
			},
			envRe: regexp.MustCompile(`(?i)\$env:([A-Za-z_][A-Za-z0-9_]*)`),
		}
		rustLangSpec = langSpec{
			commentMode: "c",
			rules: []symRule{
				{regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?use\s+([A-Za-z_][\w:]+)`), "import"},
				{regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?(?:unsafe\s+)?fn\s+([A-Za-z_]\w*)`), "func"},
				{regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?(?:struct|enum|trait|type)\s+([A-Za-z_]\w*)`), "type"},
				{regexp.MustCompile(`^\s*impl(?:<[^>]+>)?\s+(?:[A-Za-z_][\w:<>]*\s+for\s+)?([A-Za-z_]\w*)`), "type"},
			},
			constRe: regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?(?:const|static)\s+([A-Z][A-Z0-9_]+)\s*:\s*[^=]+=\s*([+-]?\d+(?:\.\d+)?|"[^"\n]{0,120}"|true|false)\s*;`),
			envRe:   regexp.MustCompile(`(?:std::)?env::(?:var|var_os)\(\s*"([A-Za-z_][A-Za-z0-9_]*)"\s*\)|option_env!\(\s*"([A-Za-z_][A-Za-z0-9_]*)"\s*\)`),
		}
		jvmCSharpLangSpec = langSpec{
			commentMode: "c",
			rules: []symRule{
				{regexp.MustCompile(`^\s*(?:import|using)\s+(?:static\s+)?([A-Za-z_][\w.]+)`), "import"},
				{regexp.MustCompile(`^\s*(?:(?:public|private|protected|internal|abstract|final|sealed|static|data|open|partial)\s+)*(?:class|interface|enum|record|object|struct)\s+([A-Za-z_]\w*)`), "class"},
				{regexp.MustCompile(`^\s*(?:(?:public|private|protected|internal|override|suspend|inline|operator|internal)\s+)*fun\s+(?:<[^>]+>\s+)?([A-Za-z_]\w*)\s*\(`), "func"},
				{regexp.MustCompile(`^\s*(?:(?:public|private|protected|internal|static|final|synchronized|async|virtual|override|abstract)\s+)+[A-Za-z_][\w<>,.\[\]?]*\s+([A-Za-z_]\w*)\s*\(`), "func"},
			},
			constRe: regexp.MustCompile(`^\s*(?:(?:public|private|protected|internal|static|final|const|readonly|val)\s+)+(?:[A-Za-z_][\w<>?]*\s+)?([A-Z][A-Z0-9_]+)\s*=\s*([+-]?\d+(?:\.\d+)?|"[^"\n]{0,120}"|true|false)\s*;?`),
			envRe:   regexp.MustCompile(`(?:System\.getenv|Environment\.GetEnvironmentVariable)\(\s*"([A-Za-z_][A-Za-z0-9_]*)"\s*\)`),
		}
		cLangSpec = langSpec{
			commentMode: "c",
			rules: []symRule{
				{regexp.MustCompile(`^\s*#include\s+[<"]([^>"]+)[>"]`), "import"},
				{regexp.MustCompile(`^\s*(?:typedef\s+)?(?:struct|class|enum|namespace)\s+([A-Za-z_]\w*)`), "type"},
				{regexp.MustCompile(`^(?:static\s+|inline\s+|extern\s+|virtual\s+|constexpr\s+)*[A-Za-z_][\w:*&<>\s]*?\b([A-Za-z_]\w*)\s*\([^;]*\)\s*(?:const\s*)?(?:\{|$)`), "func"},
			},
			constRe: regexp.MustCompile(`^\s*#define\s+([A-Z][A-Z0-9_]+)\s+([+-]?\d+(?:\.\d+)?|"[^"\n]{0,120}")\s*$`),
			envRe:   regexp.MustCompile(`\b(?:std::)?getenv\(\s*"([A-Za-z_][A-Za-z0-9_]*)"\s*\)`),
		}
		sqlLangSpec = langSpec{
			commentMode: "sql",
			rules: []symRule{
				{regexp.MustCompile(`(?i)^\s*CREATE\s+(?:OR\s+REPLACE\s+)?(?:TEMP(?:ORARY)?\s+)?(?:UNIQUE\s+)?(?:TABLE|VIEW|MATERIALIZED\s+VIEW|INDEX|FUNCTION|PROCEDURE|TRIGGER)\s+(?:IF\s+NOT\s+EXISTS\s+)?["` + "`" + `\[]?([A-Za-z_][\w.$]*)`), "type"},
			},
		}
		shLangSpec = langSpec{
			commentMode: "hash",
			rules: []symRule{
				{regexp.MustCompile(`^\s*function\s+([A-Za-z_][\w-]*)`), "func"},
				{regexp.MustCompile(`^\s*([A-Za-z_][\w-]*)\s*\(\)\s*\{?`), "func"},
			},
			constRe: regexp.MustCompile(`^\s*(?:export\s+|readonly\s+)?([A-Z][A-Z0-9_]+)=([+-]?\d+(?:\.\d+)?|"[^"\n]{0,120}"|'[^'\n]{0,120}'|true|false)\s*$`),
			envRe:   regexp.MustCompile(`\$\{([A-Z][A-Z0-9_]{2,})(?:[:?+-][^}]*)?\}`),
		}
		tfLangSpec = langSpec{
			commentMode: "hash",
			rules: []symRule{
				{regexp.MustCompile(`^\s*(?:resource|data)\s+"[^"]+"\s+"([A-Za-z_][\w-]*)"`), "type"},
				{regexp.MustCompile(`^\s*(?:module|variable|output)\s+"([A-Za-z_][\w-]*)"`), "var"},
			},
		}
		dockerLangSpec = langSpec{
			commentMode: "hash",
			rules: []symRule{
				{regexp.MustCompile(`(?i)^\s*FROM\s+\S+(?:\s+AS\s+([A-Za-z_][\w-]*))?`), "type"},
				{regexp.MustCompile(`(?i)^\s*(?:ENV|ARG)\s+([A-Za-z_][A-Za-z0-9_]*)`), "env"},
			},
			constRe: regexp.MustCompile(`(?i)^\s*(?:ENV|ARG)\s+([A-Z][A-Z0-9_]+)[=\s]+([+-]?\d+(?:\.\d+)?|"[^"\n]{0,120}"|\S{1,60})\s*$`),
		}
		makeLangSpec = langSpec{
			commentMode: "hash",
			rules: []symRule{
				{regexp.MustCompile(`^([A-Za-z_][\w.-]*)\s*:(?:[^=]|$)`), "func"},
			},
			constRe: regexp.MustCompile(`^([A-Z][A-Z0-9_]+)\s*[:?+]?=\s*([+-]?\d+(?:\.\d+)?|"[^"\n]{0,120}"|\S{1,60})\s*$`),
		}
	})
}

func scanLineCode(relPath string, lines, safeLines []string, spec langSpec) ([]Symbol, []RawClaim) {
	var syms []Symbol
	var claims []RawClaim
	entity, scope, inBlock, inDoc, pyQuote := fileStem(relPath), inferScope(relPath), false, "", byte(0)
	for i, raw := range lines {
		line := raw
		switch spec.commentMode {
		case "c":
			line, inBlock = stripCComments(raw, inBlock)
		case "py":
			trim := strings.TrimSpace(raw)
			if inDoc != "" || pyQuote != 0 {
				_, inDoc, pyQuote = stripPyHashCommentAndUpdateDoc(raw, inDoc, pyQuote)
				continue
			}
			if strings.HasPrefix(trim, `"""`) || strings.HasPrefix(trim, `'''`) {
				_, inDoc, pyQuote = stripPyHashCommentAndUpdateDoc(raw, "", 0)
				continue
			}
			line, inDoc, pyQuote = stripPyHashCommentAndUpdateDoc(raw, "", 0)
		case "ps":
			trim := strings.TrimSpace(raw)
			if inBlock {
				if strings.Contains(trim, "#>") {
					inBlock = false
				}
				continue
			}
			if strings.HasPrefix(trim, "<#") {
				inBlock = !strings.Contains(trim[2:], "#>")
				continue
			}
			line = stripHashComment(raw)
		case "hash":
			line = stripHashComment(raw)
		case "sql":
			if idx := strings.Index(raw, "--"); idx >= 0 {
				line = raw[:idx]
			}
		}
		trim := strings.TrimSpace(line)
		if trim == "" {
			continue
		}
		ln, matched := i+1, false
		for _, r := range spec.rules {
			if m := r.re.FindStringSubmatch(line); m != nil {
				sig := trim
				if (i < len(safeLines) && safeLines[i] != lines[i]) || lineHasSecret(sig) {
					sig = m[1]
				}
				syms = append(syms, Symbol{Name: m[1], Kind: r.kind, Signature: sig, Line: ln})
				matched = true
				break
			}
		}
		if !matched && spec.constRe != nil {
			if m := spec.constRe.FindStringSubmatch(line); m != nil {
				val := trimQuotes(m[2])
				syms = append(syms, Symbol{Name: m[1], Kind: "const", Signature: m[1], Line: ln})
				if (i >= len(safeLines) || safeLines[i] == lines[i]) && !isSecretValue(m[1], val, line) {
					v, u := splitValueUnit(val)
					claims = append(claims, RawClaim{Entity: entity, Attribute: m[1], Scope: scope, ValueRaw: v, UnitRaw: u, SourceKind: "code", LineStart: ln, LineEnd: ln})
				}
			}
		}
		if spec.envRe != nil {
			for _, m := range spec.envRe.FindAllStringSubmatch(line, -1) {
				if name := firstNonEmpty(m[1:]...); name != "" {
					syms = append(syms, Symbol{Name: name, Kind: "env", Signature: name, Line: ln})
				}
			}
		}
	}
	return syms, claims
}

func stripPyHashCommentAndUpdateDoc(raw, inDoc string, sq byte) (string, string, byte) {
	for i := 0; i < len(raw); i++ {
		if inDoc != "" {
			if raw[i] == '\\' && i+1 < len(raw) {
				i++
				continue
			}
			if strings.HasPrefix(raw[i:], inDoc) {
				inDoc = ""
				i += 2
			}
			continue
		}
		c := raw[i]
		if sq != 0 {
			if c == '\\' && i+1 < len(raw) {
				i++
				continue
			}
			if c == sq {
				sq = 0
			}
			continue
		}
		if c == '#' {
			return raw[:i], "", 0
		}
		if strings.HasPrefix(raw[i:], `"""`) {
			inDoc = `"""`
			i += 2
			continue
		}
		if strings.HasPrefix(raw[i:], `'''`) {
			inDoc = `'''`
			i += 2
			continue
		}
		if c == '"' || c == '\'' {
			sq = c
		}
	}
	if sq != 0 {
		// In Python, a single-quoted/double-quoted string continues onto the next line ONLY
		// when the line ends with an odd number of trailing backslashes (ignoring '\r').
		trimmed := strings.TrimRight(raw, "\r")
		bs := 0
		for j := len(trimmed) - 1; j >= 0 && trimmed[j] == '\\'; j-- {
			bs++
		}
		if bs%2 == 0 {
			sq = 0
		}
	}
	return raw, inDoc, sq
}

func stripCComments(line string, inBlock bool) (string, bool) {
	var out strings.Builder
	var quote byte
	for i := 0; i < len(line); i++ {
		if inBlock {
			if i+1 < len(line) && line[i] == '*' && line[i+1] == '/' {
				inBlock = false
				i++
			}
			continue
		}
		c := line[i]
		if quote != 0 {
			out.WriteByte(c)
			if c == '\\' && i+1 < len(line) {
				i++
				out.WriteByte(line[i])
			} else if c == quote {
				quote = 0
			}
		} else if c == '"' || c == '\'' || c == '`' {
			quote = c
			out.WriteByte(c)
		} else if i+1 < len(line) && c == '/' && line[i+1] == '/' {
			break
		} else if i+1 < len(line) && c == '/' && line[i+1] == '*' {
			inBlock = true
			i++
		} else {
			out.WriteByte(c)
		}
	}
	return out.String(), inBlock
}

func trimQuotes(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}
