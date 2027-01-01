package projectmap

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"
)

// Card is one generated Markdown page of the map. Rel is relative to the map
// folder. Cards hold names, places, links and quoted lines with values.
type Card struct {
	Rel, Body string
}

const (
	maxDocumentCards = 400
	maxCodeCards     = 200
	maxCardLinks     = 15
)

// Cards renders the map for Obsidian. mapDir is the vault path of the map
// folder and brainDir is the vault root.
func (g *Graph) Cards(mapDir, brainDir string) ([]Card, []string) {
	c := &cardWriter{g: g, mapDir: mapDir, brain: brainDir + "/", at: map[string]string{}, used: map[string]bool{}}
	var docs, parts []*Node
	for _, id := range sortedPaths(g.Nodes) {
		n := g.Nodes[id]
		switch {
		case n.Kind == Document && (len(g.near[id]) > 0 || g.hasKeyLines(id)):
			docs = append(docs, n)
		case n.Kind == Part:
			parts = append(parts, n)
		}
	}
	byLinks := func(a, b *Node) int { return cmp.Or(cmp.Compare(c.weight(b), c.weight(a)), cmp.Compare(a.ID, b.ID)) }
	slices.SortFunc(docs, byLinks)
	limits := slices.Clone(g.Limits)
	if len(docs) > maxDocumentCards {
		limits = append(limits, fmt.Sprintf("%d documents with few links have no card", len(docs)-maxDocumentCards))
		docs = docs[:maxDocumentCards]
	}
	folders := g.codeFolders()
	if len(folders) > maxCodeCards {
		limits = append(limits, fmt.Sprintf("%d code folders have no card", len(folders)-maxCodeCards))
		folders = folders[:maxCodeCards]
	}
	// Names first, so that every link can point to a card that exists.
	for _, n := range parts {
		c.name(n.ID, "parts", n.Title)
	}
	for _, n := range docs {
		c.name(n.ID, "documents", path.Base(n.ID))
	}
	for _, f := range folders {
		c.name("folder:"+f.dir, "code", strings.ReplaceAll(cmpOr(f.dir, "(project root)"), "/", "."))
	}
	var out []Card
	for _, n := range parts {
		out = append(out, Card{c.at[n.ID] + ".md", c.part(n)})
	}
	for _, n := range docs {
		out = append(out, Card{c.at[n.ID] + ".md", c.document(n)})
	}
	for _, f := range folders {
		out = append(out, Card{c.at["folder:"+f.dir] + ".md", c.code(f)})
	}
	return out, limits
}

type cardWriter struct {
	g      *Graph
	mapDir string
	brain  string
	at     map[string]string // node to card path without .md
	used   map[string]bool
}

func (c *cardWriter) weight(n *Node) int {
	w := 0
	for _, l := range c.g.near[n.ID] {
		if l.Kind == Cites {
			w += 10
		}
		w++
	}
	return w
}

// name picks a file name that works on every system and is not used yet.
func (c *cardWriter) name(id, folder, title string) {
	title = strings.Map(func(r rune) rune {
		if r < 0x20 || strings.ContainsRune(`<>:"/\|?*#^[]%`, r) || unicode.Is(unicode.Cf, r) {
			return '-'
		}
		return r
	}, title)
	if r := []rune(title); len(r) > 80 {
		title = string(r[:80])
	}
	title = strings.Trim(title, " .")
	for i := 1; ; i++ {
		p := folder + "/" + title
		if i > 1 {
			p = fmt.Sprintf("%s (%d)", p, i)
		}
		if key := strings.ToLower(p); !c.used[key] {
			c.used[key] = true
			c.at[id] = p
			return
		}
	}
}

func inline(s string) string {
	return strings.NewReplacer("|", "-", "[", "(", "]", ")", "\n", " ", "`", "'").Replace(s)
}

// ref links to the card or note of a node, or prints its path.
func (c *cardWriter) ref(id string) string {
	n := c.g.Nodes[id]
	if at := c.at[id]; at != "" {
		return fmt.Sprintf("[[%s/%s|%s]]", c.mapDir, at, inline(n.Title))
	}
	if n.Kind == NoteKind && strings.HasPrefix(id, c.brain) {
		return fmt.Sprintf("[[%s|%s]]", strings.TrimSuffix(strings.TrimPrefix(id, c.brain), ".md"), inline(n.Title))
	}
	return "`" + inline(id) + "`"
}

func (c *cardWriter) list(b *strings.Builder, title string, links []*Link, other func(*Link) string) {
	if len(links) == 0 {
		return
	}
	slices.SortStableFunc(links, func(x, y *Link) int {
		return cmp.Or(cmp.Compare(y.Count, x.Count), cmp.Compare(other(x), other(y)))
	})
	fmt.Fprintf(b, "\n## %s\n\n", title)
	for i, l := range links {
		if i == maxCardLinks {
			fmt.Fprintf(b, "- %d more, see `kn map explain`\n", len(links)-i)
			break
		}
		at := ""
		if len(l.Where) > 0 {
			at = ": " + strings.Join(l.Where, ", ")
		}
		fmt.Fprintf(b, "- %s%s\n", c.ref(other(l)), at)
	}
}

func (c *cardWriter) pick(id, kind string, out bool, only ...string) []*Link {
	var links []*Link
	for _, l := range c.g.near[id] {
		if l.Kind != kind || (l.From == id) != out {
			continue
		}
		other := l.To
		if !out {
			other = l.From
		}
		if len(only) == 0 || slices.Contains(only, c.g.Nodes[other].Kind) {
			links = append(links, l)
		}
	}
	return links
}

func from(l *Link) string { return l.From }
func to(l *Link) string   { return l.To }

func (c *cardWriter) part(n *Node) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\nA name that several documents share. The places below only show where it is written.\n", inline(n.Title))
	c.list(&b, "Notes", c.pick(n.ID, Mentions, false, NoteKind), from)
	c.keyLines(&b, n.ID, partDigestTokens)
	c.list(&b, "Documents", c.pick(n.ID, Mentions, false, Document), from)
	c.list(&b, "Longer forms", c.pick(n.ID, Variant, false), from)
	c.list(&b, "Longer form of", c.pick(n.ID, Variant, true), to)
	return b.String()
}

func (c *cardWriter) document(n *Node) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n`%s`\n", inline(n.Title), inline(n.ID))
	if n.Status != "" {
		fmt.Fprintf(&b, "\nReading: %s\n", n.Status)
	}
	cited := c.pick(n.ID, Cites, false)
	if len(cited) == 0 {
		b.WriteString("\nNo note cites this document yet.\n")
	}
	c.list(&b, "Notes that cite it", cited, from)
	c.list(&b, "Notes that cite an older version", c.pick(n.ID, CitedOlder, false), from)
	c.keyLines(&b, n.ID, documentDigestTokens)
	c.list(&b, "Links to", c.pick(n.ID, Links, true), to)
	c.list(&b, "Linked from", c.pick(n.ID, Links, false), from)
	c.list(&b, "Names in it", c.pick(n.ID, Mentions, true), to)
	return b.String()
}

type codeFolder struct {
	dir            string
	files          int
	uses, usedBy   map[string]int
	names          map[string]map[string]bool // name to files outside that use it
	notes          map[string]bool
	declaredInside map[string]string
}

func (g *Graph) codeFolders() []codeFolder {
	at := map[string]*codeFolder{}
	dirOf := func(p string) string {
		if d := path.Dir(p); d != "." {
			return d
		}
		return ""
	}
	for _, id := range sortedPaths(g.Nodes) {
		if g.Nodes[id].Kind != Code {
			continue
		}
		d := dirOf(id)
		if at[d] == nil {
			at[d] = &codeFolder{d, 0, map[string]int{}, map[string]int{}, map[string]map[string]bool{}, map[string]bool{}, map[string]string{}}
		}
		at[d].files++
	}
	for _, l := range g.Links {
		target := g.Nodes[l.To]
		if target.Kind != Code {
			continue
		}
		t := at[dirOf(l.To)]
		if g.Nodes[l.From].Kind == NoteKind {
			t.notes[l.From] = true
			continue
		}
		if l.Kind != Uses {
			continue
		}
		f := at[dirOf(l.From)]
		if f != t {
			f.uses[t.dir]++
			t.usedBy[f.dir]++
		}
		for _, n := range l.Names {
			if t.names[n] == nil {
				t.names[n] = map[string]bool{}
			}
			t.names[n][l.From] = true
			t.declaredInside[n] = l.To
		}
	}
	var out []codeFolder
	for _, d := range sortedPaths(at) {
		if f := at[d]; len(f.uses)+len(f.usedBy)+len(f.notes) > 0 {
			out = append(out, *f)
		}
	}
	slices.SortStableFunc(out, func(a, b codeFolder) int { return cmp.Compare(len(b.usedBy)+len(b.uses), len(a.usedBy)+len(a.uses)) })
	return out
}

func (c *cardWriter) code(f codeFolder) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n%d code files in `%s`\n", inline(cmpOr(f.dir, "Project root")), f.files, inline(cmpOr(f.dir, ".")))
	folders := func(title string, m map[string]int) {
		if len(m) == 0 {
			return
		}
		dirs := sortedPaths(m)
		slices.SortStableFunc(dirs, func(x, y string) int { return cmp.Compare(m[y], m[x]) })
		fmt.Fprintf(&b, "\n## %s\n\n", title)
		for i, d := range dirs {
			if i == maxCardLinks {
				fmt.Fprintf(&b, "- %d more\n", len(dirs)-i)
				break
			}
			if at := c.at["folder:"+d]; at != "" {
				fmt.Fprintf(&b, "- [[%s/%s|%s]]\n", c.mapDir, at, inline(cmpOr(d, "Project root")))
			} else {
				fmt.Fprintf(&b, "- `%s`\n", inline(cmpOr(d, ".")))
			}
		}
	}
	if len(f.notes) > 0 {
		b.WriteString("\n## Notes\n\n")
		for _, n := range sortedPaths(f.notes) {
			b.WriteString("- " + c.ref(n) + "\n")
		}
	}
	folders("Used by", f.usedBy)
	folders("Uses", f.uses)
	if len(f.names) > 0 {
		names := sortedPaths(f.names)
		slices.SortStableFunc(names, func(x, y string) int { return cmp.Compare(len(f.names[y]), len(f.names[x])) })
		b.WriteString("\n## Most used names\n\n")
		for _, n := range names[:min(len(names), 12)] {
			fmt.Fprintf(&b, "- `%s` in %d files, declared in `%s`\n", inline(n), len(f.names[n]), inline(path.Base(f.declaredInside[n])))
		}
	}
	return b.String()
}
