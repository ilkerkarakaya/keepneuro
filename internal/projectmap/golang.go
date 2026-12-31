package projectmap

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path"
	"sort"
	"strings"
)

// Go files are connected by what their identifiers refer to. The type checker
// of the standard library resolves names, shadowing, aliases and methods.
// Imports from outside the project are replaced by empty packages, so nothing
// is downloaded or run, and errors about them are expected.

type goPackage struct {
	dir, name string
	files     []*goFile
	types     *types.Package
	info      *types.Info
	started   bool
	declared  map[string][]string // package-level names and methods to files
}

type goFile struct {
	path string
	ast  *ast.File
}

type goProject struct {
	fset     *token.FileSet
	modules  map[string]string // module path to directory
	packages map[string]*goPackage
	external map[string]*types.Package
}

// goUses returns the connections between the Go files of a project.
func goUses(files map[string][]byte) []Use {
	p := &goProject{token.NewFileSet(), map[string]string{}, map[string]*goPackage{}, map[string]*types.Package{}}
	tests := map[string][]*goFile{} // directory to its test files
	for _, f := range sortedPaths(files) {
		dir := path.Dir(f)
		if dir == "." {
			dir = ""
		}
		if path.Base(f) == "go.mod" {
			for _, line := range strings.Split(string(files[f]), "\n") {
				if m, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
					m, _, _ = strings.Cut(m, "//")
					p.modules[strings.Trim(strings.TrimSpace(m), "\"`")] = dir
				}
			}
		}
		if path.Ext(f) != ".go" {
			continue
		}
		tree, err := parser.ParseFile(p.fset, f, files[f], parser.SkipObjectResolution)
		if tree == nil || tree.Name == nil || err != nil && len(tree.Decls) == 0 {
			continue
		}
		gf := &goFile{f, tree}
		if strings.HasSuffix(f, "_test.go") {
			tests[dir] = append(tests[dir], gf)
			continue
		}
		pkg := p.packages[dir]
		switch {
		case pkg == nil:
			p.packages[dir] = &goPackage{dir: dir, name: tree.Name.Name, files: []*goFile{gf}}
		case tree.Name.Name == pkg.name:
			pkg.files = append(pkg.files, gf)
		default: // a helper program with "//go:build ignore"
			p.packages[f] = &goPackage{dir: f, name: tree.Name.Name, files: []*goFile{gf}}
		}
	}
	uses := useSet{}
	for _, key := range sortedPaths(p.packages) {
		pkg := p.packages[key]
		p.check(pkg)
		uses.collect(p, pkg, pkg.files)
	}
	for _, dir := range sortedPaths(tests) {
		byName := map[string][]*goFile{}
		for _, f := range tests[dir] {
			byName[f.ast.Name.Name] = append(byName[f.ast.Name.Name], f)
		}
		for _, name := range sortedPaths(byName) {
			t := &goPackage{dir: dir, name: name, files: byName[name]}
			if base := p.packages[dir]; base != nil && base.name == name {
				t.files = append(append([]*goFile{}, base.files...), t.files...)
			}
			p.check(t)
			uses.collect(p, t, byName[name])
		}
	}
	return uses.sorted()
}

// check resolves the names of a package once. It returns nil while the package
// is still being checked, which happens only with an import cycle.
func (p *goProject) check(pkg *goPackage) *types.Package {
	if pkg.started {
		return pkg.types
	}
	pkg.started = true
	pkg.info = &types.Info{Uses: map[*ast.Ident]types.Object{}}
	pkg.declared = map[string][]string{}
	trees := make([]*ast.File, len(pkg.files))
	for i, f := range pkg.files {
		trees[i] = f.ast
		for _, name := range declaredNames(f.ast) {
			pkg.declared[name] = append(pkg.declared[name], f.path)
		}
	}
	defer func() { _ = recover() }() // broken code must not stop the map
	conf := types.Config{Importer: goImporter{p}, Error: func(error) {}, FakeImportC: true, DisableUnusedImportCheck: true}
	pkg.types, _ = conf.Check("project/"+pkg.dir, p.fset, trees, pkg.info)
	return pkg.types
}

type goImporter struct{ p *goProject }

func (im goImporter) Import(name string) (*types.Package, error) {
	for mod, dir := range im.p.modules {
		rest, ok := strings.CutPrefix(name, mod)
		if !ok || rest != "" && rest[0] != '/' {
			continue
		}
		if pkg := im.p.packages[strings.Trim(path.Join(dir, rest), "/")]; pkg != nil {
			if t := im.p.check(pkg); t != nil {
				return t, nil
			}
		}
	}
	if t := im.p.external[name]; t != nil {
		return t, nil
	}
	base := path.Base(name)
	if len(base) > 1 && base[0] == 'v' && strings.Trim(base[1:], "0123456789") == "" {
		base = path.Base(path.Dir(name))
	}
	base, _, _ = strings.Cut(strings.TrimPrefix(base, "go-"), ".")
	t := types.NewPackage(name, strings.ReplaceAll(base, "-", ""))
	t.MarkComplete()
	im.p.external[name] = t
	return t, nil
}

type useSet map[[3]string]*Use

// collect records which names of other files the given files refer to.
func (u useSet) collect(p *goProject, pkg *goPackage, from []*goFile) {
	own := map[string]bool{}
	for _, f := range from {
		own[f.path] = true
	}
	for id, obj := range pkg.info.Uses {
		if obj == nil || obj.Pkg() == nil || !obj.Pos().IsValid() {
			continue
		}
		if _, isImport := obj.(*types.PkgName); isImport {
			continue
		}
		at := p.fset.Position(id.Pos())
		target := p.fset.Position(obj.Pos()).Filename
		if !own[at.Filename] || target == "" {
			continue
		}
		// A name can have one declaration per platform. All of them count.
		targets := []string{target}
		home := pkg
		if obj.Pkg() != pkg.types {
			home = p.packages[strings.TrimPrefix(obj.Pkg().Path(), "project/")]
		}
		if home != nil {
			if all := home.declared[objectKey(obj)]; len(all) > 1 {
				targets = all
			}
		}
		for _, t := range targets {
			if t == at.Filename {
				continue
			}
			k := [3]string{at.Filename, t, obj.Name()}
			if x := u[k]; x != nil {
				x.Count++
				x.Line = min(x.Line, at.Line)
			} else {
				u[k] = &Use{From: at.Filename, To: t, Name: obj.Name(), Line: at.Line, Count: 1}
			}
		}
	}
}

// declaredNames lists package-level names, and methods as "Type.Method".
func declaredNames(f *ast.File) []string {
	var out []string
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil {
				out = append(out, d.Name.Name)
			} else if len(d.Recv.List) > 0 {
				if t := receiverName(d.Recv.List[0].Type); t != "" {
					out = append(out, t+"."+d.Name.Name)
				}
			}
		case *ast.GenDecl:
			for _, s := range d.Specs {
				switch s := s.(type) {
				case *ast.TypeSpec:
					out = append(out, s.Name.Name)
				case *ast.ValueSpec:
					for _, n := range s.Names {
						out = append(out, n.Name)
					}
				}
			}
		}
	}
	return out
}

func receiverName(e ast.Expr) string {
	for {
		switch x := e.(type) {
		case *ast.StarExpr:
			e = x.X
		case *ast.ParenExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.Ident:
			return x.Name
		default:
			return ""
		}
	}
}

// objectKey names an object the way declaredNames does. It is empty for fields
// and local objects, which have only one declaration.
func objectKey(o types.Object) string {
	if f, ok := o.(*types.Func); ok {
		if recv := f.Signature().Recv(); recv != nil {
			t := recv.Type()
			if ptr, ok := t.(*types.Pointer); ok {
				t = ptr.Elem()
			}
			if n, ok := t.(*types.Named); ok {
				return n.Obj().Name() + "." + f.Name()
			}
			return ""
		}
	}
	if o.Parent() == o.Pkg().Scope() {
		return o.Name()
	}
	return ""
}

func (u useSet) sorted() []Use {
	out := make([]Use, 0, len(u))
	for _, x := range u {
		out = append(out, *x)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.From != b.From {
			return a.From < b.From
		}
		if a.To != b.To {
			return a.To < b.To
		}
		return a.Name < b.Name
	})
	return out
}
