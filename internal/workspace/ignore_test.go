package workspace

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestIgnoreMatcherDefaults(t *testing.T) {
	root := testutil.TempDir(t)
	m, err := NewIgnoreMatcher(root)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher: %v", err)
	}

	tests := []struct {
		path  string
		isDir bool
		want  bool
	}{
		{".git", true, true},
		{".git/config", false, true},
		{"node_modules", true, true},
		{"node_modules/pkg/index.js", false, true},
		{"sub/node_modules/pkg/a.js", false, true},
		{".venv/lib/site.py", false, true},
		{"venv/bin/activate", false, true},
		{"pkg/__pycache__/mod.pyc", false, true},
		{"dist/bundle.js", false, true},
		{"build/output.o", false, true},
		{"target/debug/app", false, true},
		{".next/static/chunk.js", false, true},
		{"vendor/mod/file.go", false, true},
		{"data/cache.sqlite", false, true},
		{"data/cache.sqlite3", false, true},
		{"app.db", false, true},
		{"bin/kn.exe", false, true},
		{"lib.dll", false, true},
		{"lib.so", false, true},
		{"lib.dylib", false, true},
		{"assets/logo.png", false, true},
		{"assets/pic.jpg", false, true},
		{"assets/pic.jpeg", false, true},
		{"assets/anim.gif", false, true},
		{"assets/hero.webp", false, true},
		{"media/demo.mp4", false, true},
		{"releases/v2.zip", false, true},
		// Must NOT ignore documents or source files
		{"docs/architecture.pdf", false, false},
		{"docs/proposal.docx", false, false},
		{"cmd/kn/main.go", false, false},
		{"README.md", false, false},
		{"brain/config.yaml", false, false},
	}

	for _, tc := range tests {
		if got := m.Match(tc.path, tc.isDir); got != tc.want {
			t.Errorf("Match(%q, isDir=%v) = %v, want %v", tc.path, tc.isDir, got, tc.want)
		}
	}
}

func TestIgnoreMatcherGitignoreAndBrainIgnore(t *testing.T) {
	root := testutil.TempDir(t)
	gitignore := `
# Comment line
*.log
!important.log
/root-only.txt
logs/
**/generated/*.go
a/**/b.txt
foo**/bar
docs/*.pdf
notes/?.txt
`
	brainIgnore := `
# Un-ignore specific PDF despite .gitignore
!docs/spec.pdf
# Re-ignore important.log via last-match-wins
important.log
# Un-ignore dist directory first, re-ignore its contents, then un-ignore one file (gitignore semantics)
!dist/
dist/*
!dist/public.md
# Negating a child inside an ignored dir without un-ignoring the dir stays ignored
!build/orphan.txt
# Negating a directory must not un-ignore binaries or .git inside it
!src/
`
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(gitignore), 0o600); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "brain"), 0o755); err != nil {
		t.Fatalf("mkdir brain: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "brain", ".brain-ignore"), []byte(brainIgnore), 0o600); err != nil {
		t.Fatalf("write .brain-ignore: %v", err)
	}

	m, err := NewIgnoreMatcher(root)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher: %v", err)
	}

	tests := []struct {
		name  string
		path  string
		isDir bool
		want  bool
	}{
		{"wildcard log ignored", "app.log", false, true},
		{"nested log ignored", "sub/app.log", false, true},
		{"brain-ignore re-ignores negated log", "important.log", false, true},
		{"root anchored matches root", "root-only.txt", false, true},
		{"root anchored skips nested", "sub/root-only.txt", false, false},
		{"dir-only matches dir", "logs", true, true},
		{"dir-only matches child", "logs/today.txt", false, true},
		{"dir-only does not match regular file", "logs", false, false},
		{"double-star prefix matches root depth", "generated/foo.go", false, true},
		{"double-star prefix matches deep", "pkg/api/generated/foo.go", false, true},
		{"double-star middle zero segments", "a/b.txt", false, true},
		{"double-star middle multiple segments", "a/x/y/b.txt", false, true},
		{"double-star middle non-match", "ax/b.txt", false, false},
		{"inline double-star before slash matches slash", "foo/bar", false, true},
		{"inline double-star before slash matches same segment", "foox/bar", false, true},
		{"inline double-star before slash does not cross slash", "foox/y/bar", false, false},
		{"inline double-star before slash rejects foobar", "foobar", false, false},
		{"gitignore pdf ignored", "docs/draft.pdf", false, true},
		{"brain-ignore un-ignores pdf", "docs/spec.pdf", false, false},
		{"question mark single char", "notes/1.txt", false, true},
		{"question mark rejects two chars", "notes/12.txt", false, false},
		{"brain-ignore un-ignores dist dir", "dist", true, false},
		{"brain-ignore un-ignores dist public file", "dist/public.md", false, false},
		{"dist wildcard still ignores other files", "dist/bundle.js", false, true},
		{"negated child under still-ignored build dir stays ignored", "build/orphan.txt", false, true},
		{"negated src dir does not un-ignore exe", "src/tool.exe", false, true},
		{"negated src dir does not un-ignore nested .git", "src/.git/config", false, true},
	}
	if runtime.GOOS == "windows" {
		tests = append(tests,
			struct {
				name  string
				path  string
				isDir bool
				want  bool
			}{"windows backslash in node_modules", `node_modules\pkg\index.js`, false, true},
			struct {
				name  string
				path  string
				isDir bool
				want  bool
			}{"windows backslash un-ignored pdf", `docs\spec.pdf`, false, false},
			struct {
				name  string
				path  string
				isDir bool
				want  bool
			}{"windows backslash double-star", `a\x\y\b.txt`, false, true},
		)
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := m.Match(tc.path, tc.isDir); got != tc.want {
				t.Errorf("Match(%q, isDir=%v) = %v, want %v", tc.path, tc.isDir, got, tc.want)
			}
		})
	}
}

func TestNewIgnoreMatcherForeignBrainFile(t *testing.T) {
	root := testutil.TempDir(t)
	// A regular file named "brain" must not cause NewIgnoreMatcher to fail (ENOTDIR/not-exist).
	if err := os.WriteFile(filepath.Join(root, "brain"), []byte("foreign file"), 0o600); err != nil {
		t.Fatalf("write foreign brain file: %v", err)
	}
	m, err := NewIgnoreMatcher(root)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher with regular file brain: %v", err)
	}
	if !m.Match(".git/config", false) || m.Match("README.md", false) {
		t.Fatal("default ignore rules did not work with foreign brain file")
	}
}

func TestIgnoreMatcherReadsConfigYAMLExclude(t *testing.T) {
	t.Run("honors_exclude_patterns_and_brain_ignore_negation", func(t *testing.T) {
		root := testutil.TempDir(t)
		if err := os.MkdirAll(filepath.Join(root, "brain"), 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := "schema_version: 2\nexclude:\n  - generated/**\n  - '*.bak'\n"
		if err := os.WriteFile(filepath.Join(root, "brain", "config.yaml"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "brain", ".brain-ignore"), []byte("!generated/keep.md\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := NewIgnoreMatcher(root)
		if err != nil {
			t.Fatalf("NewIgnoreMatcher: %v", err)
		}
		if !m.Match("generated/out.go", false) {
			t.Fatalf("expected generated/out.go to be ignored via brain/config.yaml exclude")
		}
		if !m.Match("docs/old.bak", false) {
			t.Fatalf("expected docs/old.bak to be ignored via brain/config.yaml exclude")
		}
		if m.Match("generated/keep.md", false) {
			t.Fatalf("expected brain/.brain-ignore negation to override brain/config.yaml exclude")
		}
		if m.Match("src/main.go", false) {
			t.Fatalf("expected src/main.go not ignored")
		}
	})

	t.Run("fails_closed_on_malformed_or_oversized_config_yaml", func(t *testing.T) {
		root := testutil.TempDir(t)
		if err := os.MkdirAll(filepath.Join(root, "brain"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "brain", "config.yaml"), []byte("exclude: [unclosed\n\t:::bad"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewIgnoreMatcher(root); err == nil {
			t.Fatal("expected NewIgnoreMatcher to fail closed on malformed brain/config.yaml")
		}
		if _, err := NewIgnoreMatcherForPaths(root, []string{"README.md"}); err == nil {
			t.Fatal("expected NewIgnoreMatcherForPaths to fail closed on malformed brain/config.yaml")
		}
		// Oversized >64 KiB brain/config.yaml must also fail closed.
		oversized := strings.Repeat("# comment\n", 8000)
		if err := os.WriteFile(filepath.Join(root, "brain", "config.yaml"), []byte(oversized), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewIgnoreMatcher(root); err == nil {
			t.Fatal("expected NewIgnoreMatcher to fail closed on oversized brain/config.yaml")
		}
		if _, err := NewIgnoreMatcherForPaths(root, []string{"README.md"}); err == nil {
			t.Fatal("expected NewIgnoreMatcherForPaths to fail closed on oversized brain/config.yaml")
		}
	})

	t.Run("glob_doublestar_skips_dir_unless_negated", func(t *testing.T) {
		root := testutil.TempDir(t)
		if err := os.MkdirAll(filepath.Join(root, "brain"), 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := "schema_version: 2\nexclude:\n  - generated/**\n  - cache/**\n"
		if err := os.WriteFile(filepath.Join(root, "brain", "config.yaml"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "brain", ".brain-ignore"), []byte("!cache/keep.md\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := NewIgnoreMatcher(root)
		if err != nil {
			t.Fatalf("NewIgnoreMatcher: %v", err)
		}
		if !m.Match("generated", true) {
			t.Fatal("expected generated/** to match directory 'generated' for WalkDir SkipDir when un-negated")
		}
		if m.Match("cache", true) {
			t.Fatal("expected cache/** NOT to skip directory 'cache' when later negation !cache/keep.md exists")
		}
		if !m.Match("cache/drop.go", false) || m.Match("cache/keep.md", false) {
			t.Fatal("expected cache/drop.go ignored and cache/keep.md allowed")
		}
	})
}

func TestIgnoreMatcherFailClosedNestedGitignore(t *testing.T) {
	t.Run("EnsurePath_persists_ancestor_error_for_subsequent_candidates", func(t *testing.T) {
		root := testutil.TempDir(t)
		subDir := filepath.Join(root, "secret_sub")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		oversized := strings.Repeat("*.tmp\n", (maxIgnoreFileBytes/6)+100)
		if err := os.WriteFile(filepath.Join(subDir, ".gitignore"), []byte(oversized), 0o600); err != nil {
			t.Fatal(err)
		}
		rh, err := os.OpenRoot(root)
		if err != nil {
			t.Fatal(err)
		}
		defer rh.Close()
		m, err := NewIgnoreMatcherForRoot(rh, root, nil)
		if err != nil {
			t.Fatalf("NewIgnoreMatcherForRoot: %v", err)
		}
		if err := m.EnsurePath("secret_sub/a.go"); err == nil {
			t.Fatal("expected first EnsurePath in oversized .gitignore subdir to fail closed")
		}
		if err := m.EnsurePath("secret_sub/b.go"); err == nil {
			t.Fatal("expected second EnsurePath in same oversized .gitignore subdir to ALSO fail closed")
		}
		if err := m.EnsurePath("secret_sub/nested/c.go"); err == nil {
			t.Fatal("expected nested EnsurePath under oversized .gitignore subdir to ALSO fail closed")
		}
	})

	t.Run("NewIgnoreMatcher_excludes_entire_subtree_on_oversized_nested_gitignore", func(t *testing.T) {
		root := testutil.TempDir(t)
		subDir := filepath.Join(root, "locked_sub")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		oversized := strings.Repeat("*.tmp\n", (maxIgnoreFileBytes/6)+100)
		if err := os.WriteFile(filepath.Join(subDir, ".gitignore"), []byte(oversized), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := NewIgnoreMatcher(root)
		if err != nil {
			t.Fatalf("NewIgnoreMatcher: %v", err)
		}
		if !m.Match("locked_sub", true) || !m.Match("locked_sub/a.go", false) {
			t.Fatal("expected entire subtree with oversized nested .gitignore to be excluded fail-closed")
		}
		if m.Match("README.md", false) {
			t.Fatal("unrelated root file should remain allowed")
		}
	})

	t.Run("default_ignore_blocks_sensitive_key_and_tfvars_files", func(t *testing.T) {
		root := testutil.TempDir(t)
		m, err := NewIgnoreMatcher(root)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{"prod.tfvars", "infra/secrets.tfvars", "tls/server.pem", "certs/app.key", "ssh/id_rsa", "ssh/id_ed25519", ".npmrc", ".pypirc", "gcp/credentials.json"} {
			if !m.Match(p, false) {
				t.Errorf("expected sensitive file %q to be excluded by default", p)
			}
		}
	})
}

func TestIgnoreMatcherNestedGitignoreAndEnvDefaults(t *testing.T) {
	root := testutil.TempDir(t)
	apiDir := filepath.Join(root, "services", "api")
	webDir := filepath.Join(root, "services", "web")
	if err := os.MkdirAll(apiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(webDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, ".gitignore"), []byte("*.local.log\nsecret_notes.md\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	fullM, err := NewIgnoreMatcher(root)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher: %v", err)
	}
	pathM, err := NewIgnoreMatcherForPaths(root, []string{"services/api/debug.local.log", "services/web/debug.local.log", "services/api/secret_notes.md"})
	if err != nil {
		t.Fatalf("NewIgnoreMatcherForPaths: %v", err)
	}

	for name, m := range map[string]*IgnoreMatcher{"full": fullM, "forPaths": pathM} {
		// Live .env* ignored; templates allowed.
		for _, ignored := range []string{".env", ".env.local", ".env.production", "services/api/.env", "package-lock.json", "web/app.min.js"} {
			if !m.Match(ignored, false) {
				t.Errorf("[%s] expected %q to be ignored by default", name, ignored)
			}
		}
		for _, allowed := range []string{".env.example", ".env.sample", ".env.template", "services/api/.env.example"} {
			if m.Match(allowed, false) {
				t.Errorf("[%s] expected template %q NOT to be ignored", name, allowed)
			}
		}
		// Nested .gitignore scopes strictly to services/api/
		if !m.Match("services/api/debug.local.log", false) || !m.Match("services/api/secret_notes.md", false) {
			t.Errorf("[%s] expected nested services/api/.gitignore rules to match", name)
		}
		if m.Match("services/web/debug.local.log", false) || m.Match("services/web/secret_notes.md", false) {
			t.Errorf("[%s] nested services/api/.gitignore must NOT affect services/web/", name)
		}
	}

	// Regression: bare '*' allowlist pattern ('*' + '!keep.md') and '!sub' parent-before-child precedence.
	allowRoot := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(allowRoot, ".gitignore"), []byte("*\n!keep.md\n!sub/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(allowRoot, "!sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, ".gitignore"), []byte("secret.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	am, err := NewIgnoreMatcher(allowRoot)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher(allowRoot): %v", err)
	}
	if !am.Match("private.txt", false) {
		t.Fatal("bare '*' pattern must ignore private.txt")
	}
	if am.Match("keep.md", false) {
		t.Fatal("negated '!keep.md' must override bare '*'")
	}

	// Regression: gitignore(5) backslash escapes (README\.md, docs/spec\.md, foo\ bar, trailing\ , secret\*\.txt, foo[\]]bar, foo[\d]bar).
	escRoot := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(escRoot, ".gitignore"), []byte("README\\.md\ndocs/spec\\.md\nfoo\\ bar.txt\ntrail\\ \nsecret\\*\\.txt\nfoo[\\]]bar.txt\nfoo[\\d]bar.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	em, err := NewIgnoreMatcher(escRoot)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher(escRoot): %v", err)
	}
	for _, wantIgnored := range []string{"README.md", "sub/README.md", "docs/spec.md", "foo bar.txt", "trail ", "secret*.txt", "foo]bar.txt", "foodbar.txt"} {
		if !em.Match(wantIgnored, false) {
			t.Errorf("expected backslash-escaped gitignore rule to ignore %q", wantIgnored)
		}
	}
	for _, mustNotIgnore := range []string{"secretX.txt", "foo5bar.txt"} {
		if em.Match(mustNotIgnore, false) {
			t.Errorf("escaped gitignore rule must NOT match %q", mustNotIgnore)
		}
	}

	// Regression: gitignore(5) / fnmatch(3) FNM_PATHNAME — negated bracket class `[!x]`
	// must NEVER match '/' to cross directory boundaries in anchored `!` un-ignore rules.
	negRoot := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(negRoot, ".gitignore"), []byte("secrets*\ndash*\n!/secrets[!x]bar.txt\n!/dash[!-a]bar.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nm, err := NewIgnoreMatcher(negRoot)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher(negRoot): %v", err)
	}
	if !nm.Match("secrets/bar.txt", false) {
		t.Fatal("anchored negated class `!/secrets[!x]bar.txt` must NOT match '/' and un-ignore secrets/bar.txt")
	}
	if nm.Match("secretsabar.txt", false) {
		t.Fatal("anchored negated class `!/secrets[!x]bar.txt` should still un-ignore secretsabar.txt")
	}
	if !nm.Match("dash/bar.txt", false) || !nm.Match("dash-bar.txt", false) || !nm.Match("dashabar.txt", false) {
		t.Fatal("anchored negated class `!/dash[!-a]bar.txt` must NOT match '/', '-', or 'a'")
	}
	if nm.Match("dashzbar.txt", false) {
		t.Fatal("anchored negated class `!/dash[!-a]bar.txt` should match literal non-'/' non-'-' non-'a'")
	}

	// Regression: fnmatch(3) FNM_PATHNAME — positive bracket ranges spanning '/' (e.g. `[.-0]`, `[/]`)
	// must NEVER match '/' to re-include ignored files across directory boundaries.
	posRoot := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(posRoot, ".gitignore"), []byte("*.txt\n!/docs[.-0]bar.txt\n!/only[/]slash.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pm, err := NewIgnoreMatcher(posRoot)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher(posRoot): %v", err)
	}
	if !pm.Match("docs/bar.txt", false) {
		t.Fatal("positive range `!/docs[.-0]bar.txt` must NOT match '/' and un-ignore docs/bar.txt")
	}
	if pm.Match("docs.bar.txt", false) || pm.Match("docs0bar.txt", false) {
		t.Fatal("positive range `!/docs[.-0]bar.txt` must still match '.' and '0'")
	}
	if !pm.Match("only/slash.txt", false) {
		t.Fatal("positive class `!/only[/]slash.txt` must NOT match '/'")
	}

	// Regression: gitignore(5) — `**` crosses '/' ONLY as `**/`, `/**/`, `/**`, or standalone `**`.
	// Mid-segment `**` (`docs**.md`, `internal**/markdown.go`) behaves like regular `*` (`[^/]*`).
	starRoot := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(starRoot, ".gitignore"), []byte("*.md\n*.go\n!/docs**.md\n!/internal**/markdown.go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sm, err := NewIgnoreMatcher(starRoot)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher(starRoot): %v", err)
	}
	if !sm.Match("docs/ADAPTERS.md", false) {
		t.Fatal("mid-segment `!/docs**.md` must NOT cross '/' to un-ignore docs/ADAPTERS.md")
	}
	if sm.Match("docs-notes.md", false) {
		t.Fatal("mid-segment `!/docs**.md` should match docs-notes.md in root")
	}
	if !sm.Match("internal/extract/markdown.go", false) {
		t.Fatal("mid-segment `!/internal**/markdown.go` must NOT cross '/' to un-ignore internal/extract/markdown.go")
	}
	if sm.Match("internalX/markdown.go", false) {
		t.Fatal("mid-segment `!/internal**/markdown.go` should match internalX/markdown.go")
	}

	// Regression: Git wildmatch treats full segments of >=2 '*' (`***/`, `/***/`, `/***`) identically
	// to `**`, while mid-segment `***` (`docs***.md`) stays within a single path segment.
	triRoot := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(triRoot, ".gitignore"), []byte("***/markdown.go\na/***/b\nz/***\ndocs***.md\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tm, err := NewIgnoreMatcher(triRoot)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher(triRoot): %v", err)
	}
	for _, wantIgnored := range []string{"internal/extract/markdown.go", "markdown.go", "a/b", "a/x/y/b", "z/x/y", "docsfoo.md", "dir\nname/markdown.go", "a/line1\nline2/b", "z/foo\nbar"} {
		if !tm.Match(wantIgnored, false) {
			t.Errorf("expected Git wildmatch triple-star rule to ignore %q", wantIgnored)
		}
	}
	if tm.Match("docs/a.md", false) {
		t.Fatal("mid-segment `docs***.md` must NOT cross '/' to match docs/a.md")
	}

	// Regression: UTF-8 BOM at the start of .gitignore must be stripped like Git, AND
	// nested .gitignore directories with trailing '\n' must keep exact basePrefix without TrimSpace drift.
	bomRoot := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(bomRoot, ".gitignore"), append([]byte{0xEF, 0xBB, 0xBF}, []byte("private/***\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	bm, err := NewIgnoreMatcher(bomRoot)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher(bomRoot): %v", err)
	}
	if !bm.Match("private/secret.txt", false) {
		t.Fatal("UTF-8 BOM prefixed .gitignore first rule `private/***` must ignore private/secret.txt")
	}
	stagedBM, err := NewIgnoreMatcherFromStaged(bomRoot, map[string][]byte{
		".gitignore":       append([]byte{0xEF, 0xBB, 0xBF}, []byte("bomdir/***\n")...),
		"dir\n/.gitignore": []byte("secret.txt\n"),
	})
	if err != nil {
		t.Fatalf("NewIgnoreMatcherFromStaged(bomRoot): %v", err)
	}
	if !stagedBM.Match("bomdir/a.txt", false) {
		t.Fatal("staged UTF-8 BOM .gitignore first rule must ignore bomdir/a.txt")
	}
	if !stagedBM.Match("dir\n/secret.txt", false) {
		t.Fatal("nested .gitignore under directory with trailing '\\n' must match dir\\n/secret.txt")
	}
	// Verify EnsureDirFromRoot preserves trailing '\n' in dirRel without TrimSpace drift.
	nlFixtureDir := filepath.Join(bomRoot, "sub-nl-fixture")
	if err := os.MkdirAll(nlFixtureDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nlFixtureDir, ".gitignore"), []byte("secret.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rh, err := os.OpenRoot(bomRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer rh.Close()
	lazyM, err := NewIgnoreMatcherForRoot(rh, bomRoot, nil)
	if err != nil {
		t.Fatal(err)
	}
	subRH, err := os.OpenRoot(nlFixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	defer subRH.Close()
	subFI, err := os.Stat(nlFixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := lazyM.EnsureDirFromRoot(subRH, subFI, "dir\n"); err != nil {
		t.Fatalf("EnsureDirFromRoot(dir\\n): %v", err)
	}
	if !lazyM.Match("dir\n/secret.txt", false) {
		t.Fatal("EnsureDirFromRoot must preserve trailing '\\n' so Match(\"dir\\n/secret.txt\") applies nested rule")
	}
	if lazyM.Match("dir/secret.txt", false) {
		t.Fatal("EnsureDirFromRoot(\"dir\\n\") must NOT leak rules onto trimmed path \"dir/secret.txt\"")
	}

	// Sol Tur-26 P1-3: IgnoreMatcher.GitInfoExcludeSignature() must expose the exact SHA-256
	// of the .git/info/exclude bytes loaded into that matcher (single read, zero TOCTOU).
	geRoot := testutil.TempDir(t)
	if err := os.MkdirAll(filepath.Join(geRoot, ".git", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(geRoot, ".git", "info", "exclude"), []byte("docs/local-only.md\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	geM, err := NewIgnoreMatcher(geRoot)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher(geRoot): %v", err)
	}
	wantSig := GitInfoExcludeSignature(geRoot)
	if wantSig == "" || geM.GitInfoExcludeSignature() != wantSig {
		t.Fatalf("IgnoreMatcher.GitInfoExcludeSignature() = %q, want %q", geM.GitInfoExcludeSignature(), wantSig)
	}
	// Mutating .git/info/exclude AFTER matcher creation must NOT change the loaded matcher's signature.
	if err := os.WriteFile(filepath.Join(geRoot, ".git", "info", "exclude"), []byte("docs/other.md\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if geM.GitInfoExcludeSignature() != wantSig {
		t.Fatalf("matcher signature drifted after post-load edit: got %q, want %q", geM.GitInfoExcludeSignature(), wantSig)
	}

	// Sol Tur-27 P1-2: a directory excluded by .git/info/exclude (`/private/`) and re-included
	// by brain/.brain-ignore (`!/private/`) MUST still have its nested private/.gitignore loaded
	// during NewIgnoreMatcher so full Sync honors private/.gitignore rules (e.g. notes.md).
	reinclRoot := testutil.TempDir(t)
	if err := os.MkdirAll(filepath.Join(reinclRoot, ".git", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(reinclRoot, "brain"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(reinclRoot, "private"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reinclRoot, ".git", "info", "exclude"), []byte("/private/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reinclRoot, "brain", ".brain-ignore"), []byte("!/private/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reinclRoot, "private", ".gitignore"), []byte("notes.md\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reinclM, err := NewIgnoreMatcher(reinclRoot)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher(reinclRoot): %v", err)
	}
	if reinclM.Match("private", true) {
		t.Fatal("expected private/ re-included by brain/.brain-ignore !/private/")
	}
	if !reinclM.Match("private/notes.md", false) {
		t.Fatal("expected private/.gitignore rule notes.md to ignore private/notes.md after re-inclusion")
	}
	if reinclM.Match("private/keep.md", false) {
		t.Fatal("expected private/keep.md NOT ignored")
	}

	// Sol Tur-28: POSIX character classes inside gitignore bracket expressions (`mark[[:alpha:]][oa]wn.go`,
	// `[[:punct:]]` never matching `/`, `[![:alpha:]]`) must compile and match per gitignore(5)/wildmatch.
	posixRoot := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(posixRoot, ".gitignore"), []byte("mark[[:alpha:]][oa]wn.go\nsep[[:punct:]]file.txt\nnum[![:alpha:]].dat\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	posixM, err := NewIgnoreMatcher(posixRoot)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher(posixRoot): %v", err)
	}
	if !posixM.Match("internal/extract/markdown.go", false) {
		t.Fatal("expected mark[[:alpha:]][oa]wn.go to match markdown.go")
	}
	if posixM.Match("internal/extract/markdwn.go", false) {
		t.Fatal("expected mark[[:alpha:]][oa]wn.go NOT to match markdwn.go")
	}
	if !posixM.Match("sep-file.txt", false) {
		t.Fatal("expected sep[[:punct:]]file.txt to match sep-file.txt")
	}
	if posixM.Match("sep/file.txt", false) {
		t.Fatal("expected sep[[:punct:]]file.txt NOT to match '/' across path separator")
	}
	if !posixM.Match("num7.dat", false) || posixM.Match("numa.dat", false) || posixM.Match("num/.dat", false) {
		t.Fatal("expected num[![:alpha:]].dat to match num7.dat and reject numa.dat and num/.dat")
	}

	// Sol Tur-29 P1-2: byte-oriented Git wildmatch(3) UTF-8 semantics (`private/[![:alpha:]][![:alpha:]].md`
	// and `??.md` match 2-byte UTF-8 `é` (`0xC3 0xA9`) byte-by-byte identically to Git).
	utf8Root := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(utf8Root, ".gitignore"), []byte("private/[![:alpha:]][![:alpha:]].md\nwild/??.md\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	utf8M, err := NewIgnoreMatcher(utf8Root)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher(utf8Root): %v", err)
	}
	if !utf8M.Match("private/\u00e9.md", false) {
		t.Fatal("expected private/[![:alpha:]][![:alpha:]].md to match 2-byte UTF-8 private/é.md per Git wildmatch")
	}
	if utf8M.Match("private/a.md", false) || utf8M.Match("private/ab.md", false) {
		t.Fatal("expected private/[![:alpha:]][![:alpha:]].md NOT to match ASCII alpha filenames")
	}
	if !utf8M.Match("wild/\u00e9.md", false) || utf8M.Match("wild/a.md", false) {
		t.Fatal("expected wild/??.md to match 2-byte UTF-8 wild/é.md and reject 1-byte wild/a.md")
	}

	// Sol Tur-30 P1-4: ASCII-only case folding in case-insensitive mode must NOT collapse
	// 3-byte UTF-8 Kelvin sign U+212A ('K') into 1-byte 'k' before byte-level wildmatch.
	ciM := &IgnoreMatcher{caseInsensitive: true, loadErrs: map[string]error{}}
	if err := ciM.addPatterns("", []string{"private/???.md", "/docs/private/**", "!/docs/privat[e]/keep.md"}); err != nil {
		t.Fatalf("addPatterns ciM: %v", err)
	}
	if !ciM.Match("private/\u212a.md", false) {
		t.Fatal("expected private/???.md to match 3-byte UTF-8 private/K.md even in case-insensitive mode")
	}
	// Sol Tur-30 P1-5: treePrefix SkipDir optimization on `/docs/private/**` MUST NOT shadow
	// glob-bearing negation `!/docs/privat[e]/keep.md`.
	if ciM.Match("docs/private", true) {
		t.Fatal("expected docs/private NOT skipped as dir when later glob negation !/docs/privat[e]/keep.md exists")
	}
	if ciM.Match("docs/private/keep.md", false) {
		t.Fatal("expected docs/private/keep.md re-included by !/docs/privat[e]/keep.md")
	}
	if !ciM.Match("docs/private/drop.md", false) {
		t.Fatal("expected docs/private/drop.md still ignored by /docs/private/**")
	}

	// Sol Tur-31 P1-5: case-insensitive bracket range `[A-z]` MUST preserve ASCII range 65..122
	// (including '_' = 95) instead of collapsing to `[a-z]`.
	rangeM := &IgnoreMatcher{caseInsensitive: true, loadErrs: map[string]error{}}
	if err := rangeM.addPatterns("", []string{"private/[A-z].md"}); err != nil {
		t.Fatalf("addPatterns [A-z]: %v", err)
	}
	if !rangeM.Match("private/_.md", false) {
		t.Fatal("expected private/[A-z].md to match private/_.md in case-insensitive mode")
	}

	// Sol Tur-31 P1-6: nested ignore cache keys MUST use ASCII-only folding so `k` and `K` (U+212A)
	// never collide in loadedDirs/EnsurePath.
	kelvinRoot := testutil.TempDir(t)
	if err := os.MkdirAll(filepath.Join(kelvinRoot, "k"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(kelvinRoot, "\u212a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kelvinRoot, "\u212a", ".gitignore"), []byte("secret.md\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	kRH, err := os.OpenRoot(kelvinRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer kRH.Close()
	kM, err := NewIgnoreMatcherForRoot(kRH, kelvinRoot, []string{"k/a.md"})
	if err != nil {
		t.Fatalf("NewIgnoreMatcherForRoot(kelvinRoot): %v", err)
	}
	kM.caseInsensitive = true
	if err := kM.EnsurePath("\u212a/secret.md"); err != nil {
		t.Fatalf("EnsurePath(K/secret.md): %v", err)
	}
	if !kM.Match("\u212a/secret.md", false) {
		t.Fatal("expected EnsurePath to load K/.gitignore independently of cached directory 'k'")
	}

	// Sol Tur-31 P1-7: root `/docs/private/**` MUST still allow NewIgnoreMatcher to discover nested
	// `docs/private/.gitignore` negation `!keep.md` so full Sync matches path-based loading.
	nestedNegRoot := testutil.TempDir(t)
	if err := os.MkdirAll(filepath.Join(nestedNegRoot, "docs", "private"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedNegRoot, ".gitignore"), []byte("/docs/private/**\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedNegRoot, "docs", "private", ".gitignore"), []byte("!keep.md\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nnM, err := NewIgnoreMatcher(nestedNegRoot)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher(nestedNegRoot): %v", err)
	}
	if nnM.Match("docs/private", true) {
		t.Fatal("expected docs/private NOT skipped as dir when docs/private/.gitignore contains !keep.md")
	}
	if nnM.Match("docs/private/keep.md", false) {
		t.Fatal("expected docs/private/keep.md re-included by nested docs/private/.gitignore !keep.md")
	}
	if !nnM.Match("docs/private/drop.md", false) {
		t.Fatal("expected docs/private/drop.md still ignored by /docs/private/**")
	}

	// Sol Tur-31 P1-8: gitignore(5) trims only unescaped trailing ASCII spaces (' '), NOT literal trailing tabs ('\t').
	tabM := &IgnoreMatcher{loadErrs: map[string]error{}}
	if err := tabM.addPatterns("", []string{"trailtab\t"}); err != nil {
		t.Fatalf("addPatterns trailtab: %v", err)
	}
	if !tabM.Match("trailtab\t", false) || tabM.Match("trailtab", false) {
		t.Fatal("expected trailing literal tab preserved in gitignore pattern (matches 'trailtab\\t', not 'trailtab')")
	}

	// Sol Tur-32 P1-5: `/reports/**/` (dirOnly) MUST NOT set treePrefix='reports' or ignore
	// direct files under reports/ (`reports/overview.md`), while still ignoring subdirectories (`reports/sub/...`).
	dirGlobM := &IgnoreMatcher{loadErrs: map[string]error{}}
	if err := dirGlobM.addPatterns("", []string{"/reports/**/"}); err != nil {
		t.Fatalf("addPatterns /reports/**/: %v", err)
	}
	if dirGlobM.Match("reports", true) {
		t.Fatal("expected /reports/**/ NOT to match 'reports' dir itself")
	}
	if dirGlobM.Match("reports/overview.md", false) {
		t.Fatal("expected /reports/**/ NOT to ignore direct child file reports/overview.md")
	}
	if !dirGlobM.Match("reports/sub", true) || !dirGlobM.Match("reports/sub/detail.md", false) {
		t.Fatal("expected /reports/**/ to still ignore subdirectories and their contents")
	}
}
