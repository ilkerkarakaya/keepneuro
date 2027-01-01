package projectmap

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ilkerkarakaya/keepneuro/internal/consistency"
)

// The digest adds the values and limits of the sources to the map. All lines
// are quotes with their place. No model is involved.

const (
	partDigestTokens     = 1500
	documentDigestTokens = 700
	explainDigestTokens  = 750
	maxQuoteBytes        = 220
)

func (g *Graph) terms(id string) []string {
	terms := []string{g.Nodes[id].Title}
	for _, l := range g.near[id] {
		if l.Kind == Variant && l.To == id {
			terms = append(terms, g.Nodes[l.From].Title)
		}
	}
	return terms
}

// keyLines returns quoted lines about a part name or of a document, and where
// documents give different values for the part.
func (g *Graph) keyLines(id string, limit int) ([]consistency.DigestLine, []string) {
	if g.digest == nil {
		return nil, nil
	}
	switch n := g.Nodes[id]; n.Kind {
	case Part:
		return g.digest.Subject(consistency.Subject{Name: n.Title, Terms: g.terms(id)}, limit)
	case Document:
		return g.digest.Document(id, limit), nil
	}
	return nil, nil
}

func (g *Graph) hasKeyLines(id string) bool {
	lines, _ := g.keyLines(id, 200)
	return len(lines) > 0
}

// Differences counts the part names with different values and returns them.
func (g *Graph) Differences() map[string][]string {
	out := map[string][]string{}
	for id, n := range g.Nodes {
		if n.Kind == Part {
			if notes := g.digest.Differences(consistency.Subject{Name: n.Title, Terms: g.terms(id)}); len(notes) > 0 {
				out[n.Title] = notes
			}
		}
	}
	return out
}

// OutdatedNotes lists notes that cite a document which has changed since.
func (g *Graph) OutdatedNotes() []string {
	var out []string
	for _, l := range g.Links {
		if l.Kind == CitedOlder && !slices.Contains(out, l.From) {
			out = append(out, l.From)
		}
	}
	return out
}

// quoteLine writes a source line so that Markdown does not change it. The
// cells of a table row are separated by semicolons.
func quoteLine(s string) string {
	if strings.Count(s, "|") >= 2 {
		cells := strings.Split(strings.Trim(strings.TrimSpace(s), "|"), "|")
		kept := cells[:0]
		for _, c := range cells {
			if c = strings.TrimSpace(c); c != "" {
				kept = append(kept, c)
			}
		}
		s = strings.Join(kept, " ; ")
	}
	s = strings.NewReplacer("[", "(", "]", ")", "`", "'", "<", "‹", ">", "›", "\n", " ").Replace(strings.TrimLeft(s, "#-*> "))
	if len(s) > maxQuoteBytes {
		s = s[:maxQuoteBytes]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
		s += " ..."
	}
	return s
}

func (c *cardWriter) keyLines(b *strings.Builder, id string, limit int) {
	lines, notes := c.g.keyLines(id, limit)
	if len(notes) > 0 {
		b.WriteString("\n## Different values\n\nDifferent conditions can explain them.\n\n")
		for _, n := range notes {
			b.WriteString("- " + quoteLine(n) + "\n")
		}
	}
	if len(lines) == 0 {
		return
	}
	b.WriteString("\n## Values and limits\n\n")
	last := ""
	for _, l := range lines {
		if c.g.Nodes[id].Kind != Document && l.Path != last {
			fmt.Fprintf(b, "\n%s\n\n", c.ref(l.Path))
			last = l.Path
		}
		fmt.Fprintf(b, "- %s: %s\n", l.Place, quoteLine(l.Text))
	}
}
