package adapter

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

// Claude Code and most editors save by replacing the file, which changes its
// identity without a move. User content stays and our integration goes.
func TestDeinitStripsHooksFromReplacedFiles(t *testing.T) {
	isolateMachineStateBase(t)
	root := testutil.TempDir(t)
	if _, err := Init(context.Background(), root, InitOpts{Harnesses: []string{"claude"}, ProjectHooks: true, AgentsBridge: true,
		BinaryPath: fakeProgram(t, filepath.Join(root, "kn"))}); err != nil {
		t.Fatal(err)
	}
	for rel, edit := range map[string]func(string) string{
		".claude/settings.local.json": func(s string) string {
			return strings.Replace(s, "{", `{"permissions":{"allow":["Bash(ls:*)"]},`, 1)
		},
		"AGENTS.md": func(s string) string { return s + "\n# Team note\n" },
	} {
		p := filepath.Join(root, filepath.FromSlash(rel))
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, p+".new", edit(string(raw)))
		if err := os.Rename(p+".new", p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Deinit(root, true); err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]string{".claude/settings.local.json": "Bash(ls:*)", "AGENTS.md": "# Team note"} {
		got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil || !strings.Contains(string(got), want) || strings.Contains(string(got), "keepneuro") {
			t.Errorf("%s: want only user content, got %q, err=%v", rel, got, err)
		}
	}
}

func TestDeinitAfterMoveOwnership(t *testing.T) {
	const settings = ".claude/settings.local.json"
	const bridge = "AGENTS.md"
	files := []string{settings, bridge}
	for _, tc := range []struct {
		name     string
		project  bool
		original map[string]string
		remove   bool
	}{
		{name: "external", remove: true},
		{name: "project", project: true, remove: true},
		{name: "preexisting empty files", original: map[string]string{settings: "{ }\r\n", bridge: ""}},
		{name: "user content", original: map[string]string{
			settings: `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"user-tool"}]}]}}`,
			bridge:   "Team policy without a final newline",
		}},
		{name: "without another init", remove: true},
		{name: "without another init, project", project: true, remove: true},
		{name: "without another init, user content", original: map[string]string{
			settings: `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"user-tool"}]}]}}`,
			bridge:   "Team policy without a final newline",
		}},
		{name: "lost ledger"},
		{name: "legacy ledger"},
		{name: "identical replacement"},
		{name: "edited before move"},
		{name: "edited after reinit"},
		{name: "replacement after preview", original: map[string]string{settings: "{}"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateMachineStateBase(t)
			base := testutil.TempDir(t)
			if !tc.project {
				t.Setenv("KEEPNEURO_STATE_DIR", filepath.Join(base, "state"))
			}
			root := filepath.Join(base, "before")
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			path := func(rel string) string { return filepath.Join(root, filepath.FromSlash(rel)) }
			read := func(rel string) string {
				t.Helper()
				b, err := os.ReadFile(path(rel))
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			replaceFiles := func() {
				t.Helper()
				for _, rel := range files {
					raw := read(rel)
					if err := os.Rename(path(rel), path(rel)+".old"); err != nil {
						t.Fatal(err)
					}
					writeTestFile(t, path(rel), raw)
				}
			}
			initProject := func() InitReport {
				t.Helper()
				rep, err := Init(context.Background(), root, InitOpts{
					Harnesses: []string{"claude"}, ProjectHooks: true, AgentsBridge: true,
					BinaryPath: fakeProgram(t, filepath.Join(base, "kn")),
				})
				if err != nil {
					t.Fatal(err)
				}
				return rep
			}
			for rel, raw := range tc.original {
				writeTestFile(t, path(rel), raw)
			}
			first := initProject()
			if (first.StateMode == "project") != tc.project {
				t.Fatalf("unexpected state mode %q", first.StateMode)
			}
			switch tc.name {
			case "lost ledger":
				if err := os.Remove(filepath.Join(first.MetaDir, "ownership.json")); err != nil {
					t.Fatal(err)
				}
			case "legacy ledger":
				for rel, marker := range map[string]string{settings: "keepneuro-v2", bridge: "<!-- keepneuro-v2:start -->|lf"} {
					if err := workspace.RecordOwnershipEntry(first.MetaDir, workspace.OwnershipEntry{
						Path: rel, ManagedBy: "keepneuro-v2", BlockMarker: marker + "|post=" + sha256Bytes([]byte(read(rel))),
					}); err != nil {
						t.Fatal(err)
					}
				}
			case "identical replacement":
				replaceFiles()
			case "edited before move":
				for _, rel := range files {
					writeTestFile(t, path(rel), read(rel)+" \n")
				}
			}
			dest := filepath.Join(base, "after")
			if err := os.Rename(root, dest); err != nil {
				t.Fatal(err)
			}
			root = dest
			if !strings.HasPrefix(tc.name, "without another init") {
				initProject()
				initProject()
			} // Repeating init must neither lose nor manufacture ownership.
			if tc.name == "edited after reinit" {
				for _, rel := range files {
					writeTestFile(t, path(rel), read(rel)+" \n")
				}
			}
			before := map[string]string{settings: read(settings), bridge: read(bridge)}
			preview, err := Deinit(root, false)
			if err != nil {
				t.Fatal(err)
			}
			for _, rel := range files {
				if read(rel) != before[rel] {
					t.Fatalf("preview changed %s", rel)
				}
				wantRemove := tc.remove || (tc.name == "replacement after preview" && rel == bridge)
				if slices.Contains(preview.Planned, "remove "+rel) != wantRemove {
					t.Errorf("unexpected preview for %s: %v", rel, preview.Planned)
				}
			}
			if tc.name == "replacement after preview" {
				replaceFiles()
			}
			applied, err := Deinit(root, true)
			if err != nil {
				t.Fatal(err)
			}
			for _, rel := range files {
				if slices.Contains(applied.Removed, rel) != tc.remove {
					t.Errorf("unexpected removal report for %s: %v", rel, applied.Planned)
				}
				if tc.remove {
					if _, err := os.Lstat(path(rel)); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("generated %s left behind: %v", rel, err)
					}
					continue
				}
				got := read(rel)
				if strings.Contains(got, "keepneuro-v2") {
					t.Errorf("managed integration remained in %s: %s", rel, got)
				}
				if want, ok := tc.original[rel]; ok && got != want {
					t.Errorf("changed user bytes in %s: got %q, want %q", rel, got, want)
				}
			}
		})
	}
}
