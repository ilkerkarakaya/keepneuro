package scripts_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// Only internal/release may use the network. README.md and SECURITY.md
// promise it.
func TestOnlyTheReleaseCheckUsesTheNetwork(t *testing.T) {
	files := 0
	for _, dir := range []string{"../cmd", "../internal", "../skills", "../scripts"} {
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			files++
			f, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			for _, imp := range f.Imports {
				name := strings.Trim(imp.Path.Value, `"`)
				if (name == "net" || strings.HasPrefix(name, "net/") && name != "net/url") && filepath.ToSlash(filepath.Dir(p)) != "../internal/release" {
					t.Errorf("%s imports %s", p, name)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if files < 50 {
		t.Fatalf("looked at only %d files", files)
	}
}
