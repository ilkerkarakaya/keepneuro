package retrieval

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

// Ordinary words meet somewhere in every project. They must not bring project
// text into a general request, and the same words plus a name of the project
// must still find it.
func TestOrdinaryWordsNeedSomethingOfTheProject(t *testing.T) {
	root, err := workspace.ResolveRoot(testutil.TempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	write := func(rel, text string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 60 {
		text := fmt.Sprintf("# Record %d\n\nStation %d was visited.\n", i, i)
		if i%6 == 0 {
			text += "The current changes went in with a good message last week.\n"
		}
		if i%7 == 0 {
			text += "Hafta sonu için vardiya planı hazırlandı.\n"
		}
		if i%5 == 0 {
			text += "The local branch and the last commit are listed by date.\n"
		}
		write(fmt.Sprintf("log/record%d.md", i), text)
	}
	write("docs/pump.md", "# Pump station\n\nThe current changes of the Zephyrine pump are limited to 40 bar.\n")
	write("docs/LM5164.md", "# Converter\n\nThe LM5164 supply voltage is 6 V to 100 V.\n")
	write("docs/board.md", "# Board\n\nThe supply voltage is 48 V.\n")
	write("docs/handover.md", "# Weekend shift handover\n\nThe night crew signs the sheet.\n")
	st, err := index.Open(testutil.TempDir(t), root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Sync(context.Background(), root, true); err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]string{
		"Commit the current changes with a good message.":         "",
		"Bana hafta sonu için iki günlük bir gezi planı hazırla.": "",
		"List all local git branches sorted by last commit date.": "",
		"Which current changes does the Zephyrine pump allow?":    "docs/pump.md",
		"Which supply voltage does the LM5164 accept?":            "docs/LM5164.md",
		"How does the weekend shift handover work nowadays?":      "docs/handover.md",
		"Zephyrine bar": "docs/pump.md",
	} {
		r, err := Search(context.Background(), st, SearchOpts{Query: query, Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if len(r.Hits) > 0 {
			got = r.Hits[0].Path
		}
		if got != want {
			t.Errorf("%s\n got %q, want %q", query, got, want)
		}
	}
}
