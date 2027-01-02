package adapter

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/consistency"
	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func TestMapCardsNeverOverwriteEdits(t *testing.T) {
	base := testutil.TempDir(t)
	repo, state := filepath.Join(base, "repo"), filepath.Join(base, "state")
	t.Setenv("KEEPNEURO_STATE_DIR", state)
	write := func(rel, text string) {
		t.Helper()
		p := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(rel string) string {
		b, _ := os.ReadFile(filepath.Join(repo, filepath.FromSlash(rel)))
		return string(b)
	}
	write("docs/LM5164.md", "# LM5164\n\nLM5164 text.\n")
	write("docs/board.md", "# Board\n\nUses LM5164.\n")
	write("docs/SMBJ51A.md", "# SMBJ51A\n\nSMBJ51A text.\n")
	write("docs/tvs.md", "# Tvs\n\nUses SMBJ51A.\n")
	initRep, err := Init(context.Background(), repo, InitOpts{Harnesses: []string{"none"}})
	if err != nil {
		t.Fatal(err)
	}
	sync := func() {
		t.Helper()
		root, _ := workspace.ResolveRoot(repo)
		st, err := index.Open(initRep.StateDir, root)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := st.Sync(context.Background(), root, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, ".brain", "_kn_map")); !os.IsNotExist(err) {
		t.Fatal("kn init must not create cards on its own")
	}
	rep, err := SetupObsidian(repo, ObsidianOpts{Map: true})
	if err != nil || rep.NameCards != 2 || rep.CardsWritten == 0 {
		t.Fatalf("first run: %+v %v", rep, err)
	}
	if rep, _ = SetupObsidian(repo, ObsidianOpts{Map: true}); rep.CardsWritten != 0 || len(rep.Written) != 0 {
		t.Fatalf("a second run wrote files again: %+v", rep)
	}
	sync()
	root, _ := workspace.ResolveRoot(repo)
	st, err := index.OpenReadOnly(initRep.StateDir, root)
	if err != nil {
		t.Fatal(err)
	}
	var indexed int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM files WHERE path LIKE '%_kn_map%'`).Scan(&indexed); err != nil || indexed != 0 {
		t.Errorf("%d map files are searchable, %v", indexed, err)
	}
	_ = st.Close()
	if p, err := consistency.PreviewIngest(root, state, consistency.IngestPlanOpts{Mode: consistency.IngestComplete, Targets: []string{".brain/_kn_map"}}); err == nil && p.Documents != 0 {
		t.Errorf("map files can be ingested: %+v", p)
	}
	const hub, card, gone = ".brain/_kn_map.md", ".brain/_kn_map/parts/LM5164.md", ".brain/_kn_map/parts/SMBJ51A.md"
	for _, rel := range []string{hub, card} {
		write(rel, read(rel)+"my own line\n")
	}
	write("docs/board.md", "# Board\n\nUses LM5164 twice: LM5164.\n\nMore LM5164.\n")
	if err := os.Remove(filepath.Join(repo, "docs", "tvs.md")); err != nil {
		t.Fatal(err)
	}
	write(".brain/wiki/new.md", "---\ntitle: New\nevidence:\n    - path: docs/board.md\n---\n\nText.\n")
	sync()
	if rep, err = SetupObsidian(repo, ObsidianOpts{Map: true}); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{hub, card} {
		if !strings.HasSuffix(read(rel), "my own line\n") {
			t.Errorf("%s lost an edit", rel)
		}
	}
	if read(gone) != "" || rep.CardsRemoved == 0 {
		t.Errorf("the card of a name that is no longer shared stayed: %+v", rep)
	}
	if !strings.Contains(read(".brain/_kn_map/documents/board.md.md"), "[[wiki/new|New]]") {
		t.Error("an untouched card was not updated")
	}
	if read(".brain/_kn_map/.gitignore") != "*\n" {
		t.Error("cards must stay out of Git")
	}
	if _, err := Deinit(repo, false); err != nil || read(".brain/_kn_map/documents/board.md.md") == "" {
		t.Fatalf("a deinit preview changed cards: %v", err)
	}
	if _, err := Deinit(repo, true); err != nil {
		t.Fatal(err)
	}
	if read(".brain/_kn_map/documents/board.md.md") != "" || !strings.HasSuffix(read(card), "my own line\n") {
		t.Error("deinit must remove its own cards and keep edited ones")
	}
}

func TestOldHubIsUpdatedOnlyWhenUntouched(t *testing.T) {
	old := obsidianIndexMarker + "\n# Project Brain Map\n\nOpen this `.brain/` folder as an Obsidian vault and press **Ctrl+G** / **Cmd+G** to explore the live knowledge graph.\nRefresh this map anytime with `kn obsidian` (zero LLM calls; excluded from KeepNeuro hook retrieval).\n\n## Wiki Pages\n\n- [[wiki/a|A]]\n\n## Shared-Source Clusters\n\n- `docs/`: [[wiki/a|A]] · [[wiki/b|B]]\n\n"
	hub := strings.Replace(old, "- [[wiki/a|A]]\n", "- [[wiki/a|A]]\n- [[wiki/b|B]]\n", 1) // a page was added since
	hub = strings.Replace(hub, "[[wiki/b|B]]\n\n", "[[wiki/b|B]] · [[wiki/c|C]]\n\n", 1)
	if !isUntouchedOldHub([]byte(old), hub) || !isUntouchedOldHub([]byte(strings.ReplaceAll(old, "\n", "\r\n")), hub) {
		t.Error("the hub of kn 2.7 was not recognized")
	}
	for _, edit := range []string{old + "my note\n", strings.Replace(old, "- [[wiki/a|A]]\n", "- [[wiki/a|A]] important\n", 1), "# Mine\n",
		strings.Replace(old, "- [[wiki/a|A]]\n", "- [[wiki/a|A]]\n- [[wiki/PersonalAddition]]\n", 1), strings.Replace(old, "[[wiki/a|A]]\n", "[[wiki/a|My name for A]]\n", 1),
		// A remark inside a line that kn wrote is a remark too.
		strings.Replace(old, "hook retrieval).", "hook retrieval). TEAM-ANNOTATION", 1), strings.Replace(old, "knowledge graph.", "knowledge graph. Ask Ada first.", 1),
		strings.Replace(old, "as an Obsidian vault", "on the team drive as an Obsidian vault", 1), strings.Replace(old, "A]] · [[wiki/b", "A]] (main) · [[wiki/b", 1),
		strings.Replace(old, "- `docs/`:", "- `docs/ from the customer`:", 1), strings.Replace(old, "## Wiki Pages", "## Wiki Pages of our team", 1)} {
		if isUntouchedOldHub([]byte(edit), hub) {
			t.Errorf("an edited hub would be replaced:\n%s", edit)
		}
	}
	if !isUntouchedMapFile(sealMapFile("# A\n")) || isUntouchedMapFile(append(sealMapFile("# A\n"), 'x')) || isUntouchedMapFile([]byte("# A\n")) {
		t.Error("checksum")
	}
}
