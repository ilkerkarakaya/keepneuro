package projectmap

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func buildGraph(t *testing.T, files map[string]string) *Graph {
	t.Helper()
	root, err := workspace.ResolveRoot(testutil.TempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	for rel, text := range files {
		sha, _, _ := workspace.HashEvidenceBytes("docs/LM5164.md", []byte(files["docs/LM5164.md"]))
		text = strings.ReplaceAll(text, "LM5164-SHA", sha)
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err := index.Open(testutil.TempDir(t), root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Sync(context.Background(), root, true); err != nil {
		t.Fatal(err)
	}
	g, err := Build(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

var sampleProject = map[string]string{
	"docs/LM5164.md":       "# LM5164 converter\n\nThe LM5164 accepts 100 V. Order code LM5164DDAR.\n",
	"docs/board.md":        "# Board with LM5164DDAR\n\nU7 is an LM5164DDAR. See [the converter](LM5164.md) and `cmd/main.go`.\nR1012 sits next to it.\n",
	"docs/other.md":        "# Other board\n\nR1012 is a shunt here. SMBJ51A protects it.\n",
	"docs/tvs.md":          "# SMBJ51A\n\nThe SMBJ51A clamps at 82.4 V.\n",
	"secret/LM5164-x.md":   "# LM5164\nprivate\n",
	".gitignore":           "secret/\n",
	"go.mod":               "module example.com/x\n",
	"cmd/main.go":          "package main\n\nimport \"example.com/x/lib\"\n\nfunc main() { lib.Run() }\n",
	"lib/lib.go":           "package lib\n\nfunc Run() {}\n",
	".brain/wiki/power.md": "---\ntitle: Power supply\nevidence:\n    - path: docs/LM5164.md\n      line_start: 3\n      line_end: 3\n      sha256: LM5164-SHA\n      excerpt: accepts 100 V\n    - path: secret/LM5164-x.md\n---\n\nThe LM5164 feeds everything. See [[wiki/tvs]] and `lib/lib.go`.\n",
	".brain/wiki/tvs.md":   "---\ntitle: Protection\nstatus: superseded\nevidence:\n    - docs/tvs.md\n---\n\nThe SMBJ51A limits the input.\n",
}

func TestGraphConnectsWhatFilesState(t *testing.T) {
	g := buildGraph(t, sampleProject)
	for id := range g.Nodes {
		if strings.Contains(id, "secret") || strings.Contains(id, "R1012") {
			t.Errorf("unexpected node %s", id)
		}
	}
	text, ok := g.Explain("lm5164", 8)
	for _, want := range []string{"LM5164 (part)", "docs/LM5164.md L1, L3", `.brain/wiki/power.md "Power supply"`, "Longer forms:\n- LM5164DDAR"} {
		if !ok || !strings.Contains(text, want) {
			t.Errorf("explain lacks %q:\n%s", want, text)
		}
	}
	if text, _ := g.Explain("docs/LM5164.md", 8); !strings.Contains(text, "Cited by notes:\n- .brain/wiki/power.md \"Power supply\" L3") || !strings.Contains(text, "Linked from:\n- docs/board.md L3") {
		t.Errorf("document:\n%s", text)
	}
	if text, _ := g.Explain("Run", 8); !strings.Contains(text, "declared in lib/lib.go") || !strings.Contains(text, "cmd/main.go L5") {
		t.Errorf("code name:\n%s", text)
	}
	if text, _ := g.Explain("Protection", 8); !strings.Contains(text, "[superseded]") {
		t.Errorf("status of a note is hidden:\n%s", text)
	}
	if _, ok := g.Explain("nothing-like-this", 8); ok {
		t.Error("explained an unknown name")
	}
}

func TestPathKeepsCoincidencesApart(t *testing.T) {
	g := buildGraph(t, sampleProject)
	path := func(a, b string, names bool) string {
		x, y := g.Find(a), g.Find(b)
		if len(x) != 1 || len(y) != 1 {
			t.Fatalf("%s: %v, %s: %v", a, x, b, y)
		}
		if p := g.Path(x[0], y[0], names); p != nil {
			return g.DescribePath(x[0], p)
		}
		return ""
	}
	if got := path("docs/LM5164.md", "docs/tvs.md", false); !strings.Contains(got, "is cited by .brain/wiki/power.md") || !strings.Contains(got, "links to .brain/wiki/tvs.md") || !strings.Contains(got, "cites docs/tvs.md") {
		t.Errorf("stated path:\n%s", got)
	}
	// other.md and tvs.md only share the name SMBJ51A.
	if got := path("docs/other.md", "docs/tvs.md", false); got != "" {
		t.Errorf("a shared name counts as a stated connection:\n%s", got)
	}
	if got := path("docs/other.md", "docs/tvs.md", true); !strings.Contains(got, "mentions SMBJ51A") {
		t.Errorf("path over names:\n%s", got)
	}
}

func TestCardsLinkOnlyToExistingPages(t *testing.T) {
	g := buildGraph(t, sampleProject)
	cards, _ := g.Cards("_kn_map", ".brain")
	pages := map[string]bool{"wiki/power": true, "wiki/tvs": true}
	all := ""
	for _, c := range cards {
		pages["_kn_map/"+strings.TrimSuffix(c.Rel, ".md")] = true
		all += c.Rel + "\n" + c.Body
		if strings.Contains(c.Body, "private") {
			t.Errorf("card %s quotes an ignored file", c.Rel)
		}
	}
	for _, m := range wikiLinkRe().FindAllStringSubmatch(all, -1) {
		if !pages[m[1]] {
			t.Errorf("broken link %s", m[1])
		}
	}
	for _, want := range []string{"parts/LM5164.md", "documents/LM5164.md.md", "code/lib.md", "[[wiki/power|Power supply]]: L3", "`Run` in 1 files", "## Values and limits\n\n- L3: The SMBJ51A clamps at 82.4 V."} {
		if !strings.Contains(all, want) {
			t.Errorf("no %q in the cards:\n%s", want, all)
		}
	}
	again, _ := g.Cards("_kn_map", ".brain")
	for i := range cards {
		if cards[i] != again[i] {
			t.Fatalf("card %s changes between runs", cards[i].Rel)
		}
	}
}
