package projectmap

import (
	"encoding/json"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/ilkerkarakaya/keepneuro/internal/lazy"
)

// Languages without a type checker are connected by their import statements.
// An import is what the code itself declares, so nothing is guessed. A target
// that does not lead to one project file is left out.

var (
	importsOnce  sync.Once
	pyFromRe     *regexp.Regexp
	pyImportRe   *regexp.Regexp
	pyStringRe   *regexp.Regexp
	jsFromRe     *regexp.Regexp
	jsCallRe     *regexp.Regexp
	blockRe      *regexp.Regexp
	lineRe       *regexp.Regexp
	cIncludeRe   *regexp.Regexp
	javaImportRe *regexp.Regexp
)

func initImports() {
	importsOnce.Do(func() {
		pyStringRe = regexp.MustCompile(`(?s)""".*?"""|'''.*?'''`)
		pyFromRe = regexp.MustCompile(`(?m)^[ \t]*from[ \t]+(\.*[\w.]*)[ \t]+import[ \t]+(\([^)]*\)|[^\n#;]+)`)
		pyImportRe = regexp.MustCompile(`(?m)^[ \t]*import[ \t]+([\w., \t]+)`)
		blockRe = regexp.MustCompile(`(?s)/\*.*?\*/`)
		lineRe = regexp.MustCompile(`(?m)^[ \t]*//.*$`)
		jsFromRe = regexp.MustCompile(`(?m)^[ \t]*(?:import|export)\b([^;'"]*?)\bfrom[ \t\n]*["']([^"'\n]+)["']|^[ \t]*import[ \t]*["']([^"'\n]+)["']`)
		jsCallRe = regexp.MustCompile(`\b(?:require|import)\([ \t\n]*["']([^"'\n]+)["'][ \t\n]*\)`)
		cIncludeRe = regexp.MustCompile(`(?m)^[ \t]*#[ \t]*include[ \t]*"([^"\n]+)"`)
		javaImportRe = regexp.MustCompile(`(?m)^[ \t]*import[ \t]+(?:static[ \t]+)?([\w.]+)`)
	})
}

type importFinder struct {
	files map[string][]byte
	base  map[string][]string // file name to paths, for includes and packages
	alias map[string]map[string][]string
}

func importUses(files map[string][]byte) []Use {
	initImports()
	f := &importFinder{files, map[string][]string{}, map[string]map[string][]string{}}
	for _, p := range sortedPaths(files) {
		f.base[path.Base(p)] = append(f.base[path.Base(p)], p)
		if path.Base(p) == "tsconfig.json" || path.Base(p) == "jsconfig.json" {
			f.readAliases(p)
		}
	}
	uses := useSet{}
	for _, from := range sortedPaths(files) {
		text := string(files[from])
		add := func(to, name string, at int) {
			if to == "" || to == from {
				return
			}
			k := [3]string{from, to, name}
			line := 1 + strings.Count(text[:at], "\n")
			if u := uses[k]; u != nil {
				u.Count++
			} else {
				uses[k] = &Use{From: from, To: to, Name: name, Line: line, Count: 1}
			}
		}
		switch strings.ToLower(path.Ext(from)) {
		case ".py", ".pyi":
			f.python(from, &text, add)
		case ".js", ".jsx", ".mjs", ".cjs", ".ts", ".tsx", ".mts", ".cts", ".vue", ".svelte":
			f.script(from, &text, add)
		case ".c", ".h", ".cc", ".cpp", ".cxx", ".hpp", ".hh", ".ino":
			text = blank(blockRe, text)
			for _, m := range cIncludeRe.FindAllStringSubmatchIndex(text, -1) {
				inc := text[m[2]:m[3]]
				to := f.exists(path.Join(path.Dir(from), inc))
				if to == "" {
					to = f.only(inc)
				}
				add(to, path.Base(inc), m[2])
			}
		case ".java", ".kt", ".kts":
			text = blank(blockRe, text)
			for _, m := range javaImportRe.FindAllStringSubmatchIndex(text, -1) {
				name := text[m[2]:m[3]]
				// A static import names a member of the class.
				for n := name; strings.Contains(n, "."); n = n[:strings.LastIndexByte(n, '.')] {
					rel := strings.ReplaceAll(n, ".", "/")
					if to := cmpOr(f.only(rel+".java"), f.only(rel+".kt")); to != "" {
						add(to, n[strings.LastIndexByte(n, '.')+1:], m[2])
						break
					}
				}
			}
		}
	}
	return uses.sorted()
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// blank removes matches but keeps every line where it is.
func blank(re *regexp.Regexp, s string) string {
	return re.ReplaceAllStringFunc(s, func(m string) string { return strings.Repeat("\n", strings.Count(m, "\n")) })
}

func (f *importFinder) exists(p string) string {
	if p = path.Clean(p); f.files[p] != nil {
		return p
	}
	return ""
}

// only returns the one project file whose path ends with rel.
func (f *importFinder) only(rel string) string {
	rel = strings.TrimPrefix(path.Clean(rel), "/")
	found := ""
	for _, p := range f.base[path.Base(rel)] {
		if p == rel || strings.HasSuffix(p, "/"+rel) {
			if found != "" {
				return ""
			}
			found = p
		}
	}
	return found
}

func (f *importFinder) pythonModule(dir, module string) string {
	p := path.Join(dir, strings.ReplaceAll(module, ".", "/"))
	for _, c := range []string{p + ".py", p + "/__init__.py", p + ".pyi"} {
		if to := f.exists(c); to != "" {
			return to
		}
	}
	return ""
}

// pythonAbsolute looks for a module from the importing file upward, and in a
// src folder on the way, the way a project puts its folders on the path.
func (f *importFinder) pythonAbsolute(from, module string) (dir, to string) {
	for d := path.Dir(from); ; d = path.Dir(d) {
		for _, root := range []string{d, path.Join(d, "src")} {
			// Inside a package "import abc" means the standard library, even
			// when the package has its own abc.py.
			if f.exists(path.Join(root, "__init__.py")) != "" {
				continue
			}
			if to := f.pythonModule(root, module); to != "" {
				return root, to
			}
		}
		if d == "." || d == "/" {
			return "", ""
		}
	}
}

func (f *importFinder) python(from string, text *string, add func(to, name string, at int)) {
	*text = blank(pyStringRe, *text)
	s := *text
	for _, m := range pyImportRe.FindAllStringSubmatchIndex(s, -1) {
		for _, part := range strings.Split(s[m[2]:m[3]], ",") {
			if w := strings.Fields(part); len(w) > 0 {
				_, to := f.pythonAbsolute(from, w[0])
				add(to, w[0], m[2])
			}
		}
	}
	for _, m := range pyFromRe.FindAllStringSubmatchIndex(s, -1) {
		module := s[m[2]:m[3]]
		names := strings.Split(strings.Trim(regexp.MustCompile(`#[^\n]*`).ReplaceAllString(s[m[4]:m[5]], ""), "() \t\r\n\\"), ",")
		rest := strings.TrimLeft(module, ".")
		dir, target := "", ""
		if dots := len(module) - len(rest); dots > 0 {
			dir = path.Dir(from)
			for ; dots > 1; dots-- {
				dir = path.Dir(dir)
			}
			target = f.exists(path.Join(dir, "__init__.py"))
			if rest != "" {
				target = f.pythonModule(dir, rest)
			}
		} else {
			dir, target = f.pythonAbsolute(from, rest)
			if target == "" { // a folder without __init__.py is still a package
				for _, n := range names {
					if w := strings.Fields(n); len(w) > 0 {
						_, to := f.pythonAbsolute(from, rest+"."+w[0])
						add(to, w[0], m[2])
					}
				}
				continue
			}
		}
		for _, n := range names {
			w := strings.Fields(strings.Trim(n, "\\"))
			if len(w) == 0 {
				continue
			}
			module := strings.TrimPrefix(rest+"."+w[0], ".")
			if to := f.pythonModule(dir, module); to != "" {
				add(to, w[0], m[2]) // "from package import module"
			} else {
				add(target, w[0], m[2])
			}
		}
	}
}

var scriptEndings = []string{"", ".ts", ".tsx", ".d.ts", ".js", ".jsx", ".mjs", ".cjs", ".mts", ".cts", ".vue", ".svelte", ".json", "/index.ts", "/index.tsx", "/index.js", "/index.jsx", "/index.mjs"}

func (f *importFinder) scriptFile(p string) string {
	for _, e := range scriptEndings {
		if to := f.exists(p + e); to != "" {
			return to
		}
	}
	// TypeScript sources import the compiled name.
	for _, e := range [][2]string{{".js", ".ts"}, {".js", ".tsx"}, {".jsx", ".tsx"}, {".mjs", ".mts"}, {".cjs", ".cts"}} {
		if stem, ok := strings.CutSuffix(p, e[0]); ok {
			if to := f.exists(stem + e[1]); to != "" {
				return to
			}
		}
	}
	return ""
}

func (f *importFinder) resolveScript(from, spec string) string {
	spec, _, _ = strings.Cut(spec, "?")
	if strings.HasPrefix(spec, ".") {
		return f.scriptFile(path.Join(path.Dir(from), spec))
	}
	for d := path.Dir(from); ; d = path.Dir(d) {
		for pattern, targets := range f.alias[d] {
			before, after, star := strings.Cut(pattern, "*")
			if !star && spec != pattern || !strings.HasPrefix(spec, before) || !strings.HasSuffix(spec, after) || len(spec) < len(before)+len(after) {
				continue
			}
			for _, t := range targets {
				if to := f.scriptFile(strings.Replace(t, "*", spec[len(before):len(spec)-len(after)], 1)); to != "" {
					return to
				}
			}
		}
		if d == "." || d == "/" {
			return ""
		}
	}
}

var importWordRe = lazy.Regexp(`[A-Za-z_$][\w$]*`)

func (f *importFinder) script(from string, text *string, add func(to, name string, at int)) {
	*text = blank(lineRe, blank(blockRe, *text))
	s := *text
	for _, m := range jsFromRe.FindAllStringSubmatchIndex(s, -1) {
		if m[4] < 0 {
			spec := s[m[6]:m[7]]
			add(f.resolveScript(from, spec), path.Base(spec), m[6])
			continue
		}
		to := f.resolveScript(from, s[m[4]:m[5]])
		named := false
		for _, part := range strings.FieldsFunc(s[m[2]:m[3]], func(r rune) bool { return r == ',' || r == '{' || r == '}' }) {
			w := slices.DeleteFunc(importWordRe().FindAllString(part, -1), func(x string) bool { return x == "type" || x == "typeof" })
			if len(w) > 0 && w[0] != "as" {
				add(to, w[0], m[4])
				named = true
			}
		}
		if !named {
			add(to, path.Base(s[m[4]:m[5]]), m[4])
		}
	}
	for _, m := range jsCallRe.FindAllStringSubmatchIndex(s, -1) {
		spec := s[m[2]:m[3]]
		add(f.resolveScript(from, spec), path.Base(spec), m[2])
	}
}

// stripJSONComments removes comments, but not "@/*" inside a string.
func stripJSONComments(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '"':
			start := i
			for i++; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' {
					i++
				}
			}
			b.WriteString(s[start:min(i+1, len(s))])
		case strings.HasPrefix(s[i:], "//"):
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case strings.HasPrefix(s[i:], "/*"):
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return b.String()
			}
			i += end + 3
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

var trailingCommaRe = lazy.Regexp(`,(\s*[}\]])`)

// readAliases reads compilerOptions.paths, for example "@/*": ["./src/*"].
func (f *importFinder) readAliases(p string) {
	var c struct {
		Options struct {
			BaseURL string              `json:"baseUrl"`
			Paths   map[string][]string `json:"paths"`
		} `json:"compilerOptions"`
	}
	text := stripJSONComments(string(f.files[p]))
	if json.Unmarshal([]byte(trailingCommaRe().ReplaceAllString(text, "$1")), &c) != nil {
		return
	}
	dir := path.Join(path.Dir(p), c.Options.BaseURL)
	out := map[string][]string{}
	for k, targets := range c.Options.Paths {
		for _, t := range targets {
			out[k] = append(out[k], path.Join(dir, t))
		}
	}
	if c.Options.BaseURL != "" {
		out["*"] = append(out["*"], path.Join(dir, "*"))
	}
	if len(out) > 0 {
		f.alias[path.Dir(p)] = out
	}
}
