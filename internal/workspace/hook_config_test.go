package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func writeHookConfig(t testing.TB, root, dir, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, dir, "config.yaml"), []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestHookConfigFreshnessAndAmbiguity(t *testing.T) {
	for _, dir := range []string{schema.DefaultBrainDir, schema.LegacyBrainDir} {
		t.Run(dir, func(t *testing.T) {
			root := testutil.TempDir(t)
			rh, err := os.OpenRoot(root)
			if err != nil {
				t.Fatal(err)
			}
			defer rh.Close()
			check := func(excluded bool) {
				t.Helper()
				cfg, err := schema.LoadConfigWithLookup(root, nil)
				if err != nil || (len(cfg.Exclude) > 0) != excluded {
					t.Fatalf("config mismatch: %+v %v", cfg, err)
				}
				for _, factory := range []func() (*IgnoreMatcher, error){
					func() (*IgnoreMatcher, error) { return NewIgnoreMatcherForRoot(rh, root, nil) },
					func() (*IgnoreMatcher, error) { return NewIgnoreMatcher(root) },
				} {
					matcher, err := factory()
					if err != nil || matcher.Match("private.md", false) != excluded {
						t.Fatalf("exclusion mismatch: %v", err)
					}
				}
			}
			writeHookConfig(t, root, dir, "schema_version: 2\n")
			check(false)
			writeHookConfig(t, root, dir, "schema_version: 2\nexclude: [private.md]\n")
			check(true)
			writeHookConfig(t, root, dir, "schema_version: 2\nexclude: [\n")
			if _, err := NewIgnoreMatcherForRoot(rh, root, nil); err == nil {
				t.Fatal("malformed config accepted")
			}
			writeHookConfig(t, root, dir, "schema_version: 2\n")
			check(false)
			other := schema.LegacyBrainDir
			if dir == other {
				other = schema.DefaultBrainDir
			}
			writeHookConfig(t, root, other, "schema_version: 2\n")
			if _, err := schema.LoadConfigWithLookup(root, nil); !errors.Is(err, schema.ErrAmbiguousBrainDir) {
				t.Fatalf("config ambiguity: %v", err)
			}
			if _, err := NewIgnoreMatcherForRoot(rh, root, nil); !errors.Is(err, schema.ErrAmbiguousBrainDir) {
				t.Fatalf("matcher ambiguity: %v", err)
			}
		})
	}
}

func BenchmarkHookConfigAndIgnores(b *testing.B) {
	root := testutil.TempDir(b)
	writeHookConfig(b, root, schema.DefaultBrainDir, "schema_version: 2\nexclude: [private.md]\n")
	rh, err := os.OpenRoot(root)
	if err != nil {
		b.Fatal(err)
	}
	defer rh.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := schema.LoadConfigWithLookup(root, nil); err != nil {
			b.Fatal(err)
		}
		m, err := NewIgnoreMatcherForRoot(rh, root, nil)
		if err != nil || !m.Match("private.md", false) {
			b.Fatalf("config not enforced: %v", err)
		}
	}
}
