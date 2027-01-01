package projectmap

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ilkerkarakaya/keepneuro/internal/consistency"
	"github.com/ilkerkarakaya/keepneuro/internal/lazy"
)

// The digest adds the values and limits of the sources to the map. All lines
// are quotes with their place. No model is involved.

const (
	// Nobody pays for these: the pages are for people and are never sent.
	partDigestTokens     = 3000
	documentDigestTokens = 2500
	explainDigestTokens  = 750
	explainQuoteBytes    = 220
	cardQuoteBytes       = 500
)

var listMarkRe = lazy.Regexp(`^\s*(?:(?:[-*+>]|#{1,6})\s+)*`)

// The frames of drawn tables and diagrams.
var drawnRe = lazy.Regexp(`[\s…]*[│┃┤├┬┴┼─━═║╔╗╚╝┌┐└┘╠╣╦╩╬]+[\s…│┃┤├┬┴┼─━═║╔╗╚╝┌┐└┘╠╣╦╩╬]*`)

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
func quoteLine(s string, limit int) string {
	if strings.Count(s, "|") >= 2 {
		cells := strings.Split(strings.Trim(strings.TrimSpace(s), "|"), "|")
		kept := cells[:0]
		for _, c := range cells {
			if c = strings.TrimSpace(c); c == "" {
				c = "–" // otherwise a maximum would move below "Min"
			}
			kept = append(kept, c)
		}
		s = strings.Join(kept, " ; ")
	}
	s = strings.Trim(drawnRe().ReplaceAllString(s, " ; "), " ;")
	s = strings.NewReplacer("[", "(", "]", ")", "`", "'", "<", "‹", ">", "›", "\n", " ").Replace(listMarkRe().ReplaceAllString(s, ""))
	if len(s) > limit {
		s = s[:limit]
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
			b.WriteString("- " + quoteLine(n, cardQuoteBytes) + "\n")
		}
	}
	if len(lines) == 0 {
		return
	}
	b.WriteString("\n## Values and limits\n")
	doc, section := id, "\x00" // not the title of any line
	for _, l := range lines {
		if l.Path != doc {
			fmt.Fprintf(b, "\n### %s\n", c.ref(l.Path))
			doc, section = l.Path, "\x00"
		}
		if quoteLine(l.Section, cardQuoteBytes) == quoteLine(l.Text, cardQuoteBytes) {
			continue
		}
		if l.Section != section {
			section = l.Section
			if title := quoteLine(section, cardQuoteBytes); title != "" {
				fmt.Fprintf(b, "\n**%s**\n\n", strings.ReplaceAll(title, "*", ""))
			} else {
				b.WriteString("\n")
			}
		}
		fmt.Fprintf(b, "- %s: %s\n", l.Place, quoteLine(l.Text, cardQuoteBytes))
	}
}
