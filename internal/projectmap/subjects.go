package projectmap

import (
	"cmp"
	"path"
	"slices"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/consistency"
)

// Subjects proposes what wiki pages can be about: names that several documents
// share, and folders whose documents share no name. The most connected come
// first. Folders are only proposed for documents that no name covers.
func (g *Graph) Subjects() []consistency.Subject {
	type candidate struct {
		consistency.Subject
		weight int
	}
	var out []candidate
	covered := map[string]bool{}
	for _, id := range sortedPaths(g.Nodes) {
		n := g.Nodes[id]
		if n.Kind != Part {
			continue
		}
		base, docs, titles := "", 0, 0
		terms := []string{n.Title}
		for _, l := range g.near[id] {
			switch {
			case l.Kind == Variant && l.From == id:
				base = l.To
			case l.Kind == Variant:
				terms = append(terms, g.Nodes[l.From].Title)
			case g.Nodes[l.From].Kind == Document:
				docs++
				covered[l.From] = true
				if strings.Contains(strings.ToLower(path.Base(l.From)), strings.ToLower(n.Title)) {
					titles++
				}
			}
		}
		if base != "" {
			continue // read together with the shorter name
		}
		out = append(out, candidate{consistency.Subject{Name: n.Title, Terms: terms}, docs + 5*titles})
	}
	folders := map[string][]string{}
	for _, id := range sortedPaths(g.Nodes) {
		if g.Nodes[id].Kind == Document && !covered[id] {
			dir := path.Dir(id)
			if dir == "." {
				dir = "project root"
			}
			folders[dir] = append(folders[dir], id)
		}
	}
	for _, dir := range sortedPaths(folders) {
		out = append(out, candidate{consistency.Subject{Name: dir, Docs: folders[dir]}, 2 * len(folders[dir])})
	}
	slices.SortStableFunc(out, func(a, b candidate) int { return cmp.Compare(b.weight, a.weight) })
	subjects := make([]consistency.Subject, len(out))
	for i, c := range out {
		subjects[i] = c.Subject
	}
	return subjects
}
