package projectmap

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/consistency"
	"github.com/ilkerkarakaya/keepneuro/internal/extract"
	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/lazy"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

// Node kinds.
const (
	Document = "document"
	NoteKind = "note"
	Part     = "part"
	Code     = "code"
)

// Link kinds. Cites, Links and Uses are stated by the files themselves.
// Mentions only means that a name occurs in a text, which can be a coincidence.
const (
	Cites = "cites"
	// CitedOlder is a citation of a document that has changed since. It is
	// history and no evidence, so paths do not use it.
	CitedOlder = "cites an older version of"
	Links      = "links to"
	Uses       = "uses"
	Mentions   = "mentions"
	Variant    = "variant of"
)

// Node is a document, note, code file or part name.
type Node struct {
	ID, Kind, Title string
	Status          string // of a note, or a reading problem of a document
}

// Link connects two nodes. Where lists places in the From file.
type Link struct {
	From, To, Kind string
	Where          []string
	Names          []string // used code names
	Count          int
}

// Graph is the map of one project.
type Graph struct {
	Nodes map[string]*Node
	Links []*Link
	// Limits says what was left out, for example very large projects.
	Limits []string
	near   map[string][]*Link
	digest *consistency.Digest
}

const (
	maxCodeFiles     = 6000
	maxCodeFileBytes = 1 << 20
	maxCodeBytes     = 128 << 20
	maxParts         = 80
	maxPlaces        = 4
)

type linkKey struct{ from, to, kind string }

type builder struct {
	g     *Graph
	links map[linkKey]*Link
}

func (b *builder) node(id, kind, title string) *Node {
	if n := b.g.Nodes[id]; n != nil {
		return n
	}
	n := &Node{ID: id, Kind: kind, Title: title}
	b.g.Nodes[id] = n
	return n
}

func (b *builder) link(from, to, kind, where, name string, count int) {
	if from == to || b.g.Nodes[from] == nil || b.g.Nodes[to] == nil {
		return
	}
	k := linkKey{from, to, kind}
	l := b.links[k]
	if l == nil {
		l = &Link{From: from, To: to, Kind: kind}
		b.links[k] = l
		b.g.Links = append(b.g.Links, l)
	}
	l.Count += count
	if where != "" && len(l.Where) < maxPlaces && !slices.Contains(l.Where, where) {
		l.Where = append(l.Where, where)
	}
	if name != "" && !slices.Contains(l.Names, name) {
		l.Names = append(l.Names, name)
	}
}

type passage struct {
	heading, body string
	line, end     int
	page          int
}

// Build reads the index and the notes and connects them. It never calls a
// model and does not run project code.
func Build(ctx context.Context, store *index.Store) (*Graph, error) {
	b := &builder{&Graph{Nodes: map[string]*Node{}}, map[linkKey]*Link{}}
	docs := map[string][]passage{}
	code := map[string]bool{}
	hashes := map[string]string{}
	rh, err := os.OpenRoot(store.CanonicalRoot())
	if err != nil {
		return nil, err
	}
	defer rh.Close()
	matcher, err := workspace.NewIgnoreMatcherForRoot(rh, store.CanonicalRoot(), nil)
	if err != nil {
		return nil, err
	}
	// The index can be older than the files and the ignore rules.
	visible := func(rel string) bool {
		if matcher.EnsurePath(rel) != nil || matcher.Match(rel, false) {
			return false
		}
		fi, err := rh.Lstat(filepath.FromSlash(rel))
		return err == nil && fi.Mode().IsRegular()
	}
	rows, err := store.DB().QueryContext(ctx, `SELECT path, kind, status, sha256 FROM files WHERE derived = 0 AND sha256 != '' ORDER BY path`)
	if err != nil {
		return nil, err
	}
	err = each(rows, func() error {
		var p, kind, status, sha string
		if err := rows.Scan(&p, &kind, &status, &sha); err != nil {
			return err
		}
		if !visible(p) {
			return nil
		}
		hashes[p] = sha
		switch kind {
		case "markdown", "pdf", "docx", "text":
			n := b.node(p, Document, path.Base(p))
			if kind == "pdf" && status != extract.StatusOK {
				n.Status = map[string]string{extract.StatusGlyphLoss: "some characters are unreadable", extract.StatusNoText: "no readable text"}[status]
				if n.Status == "" {
					n.Status = "not readable: " + status
				}
			}
			docs[p] = nil
		case "code":
			code[p] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	rows, err = store.DB().QueryContext(ctx, `SELECT p.file_path, p.heading, p.body, p.line_start, p.line_end, p.page FROM passages p JOIN files f ON f.path = p.file_path
		WHERE f.derived = 0 AND f.kind IN ('markdown','pdf','docx','text') ORDER BY p.file_path, p.id`)
	if err != nil {
		return nil, err
	}
	err = each(rows, func() error {
		var f string
		var p passage
		if err := rows.Scan(&f, &p.heading, &p.body, &p.line, &p.end, &p.page); err != nil {
			return err
		}
		if _, ok := docs[f]; ok {
			docs[f] = append(docs[f], p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	notes, err := consistency.ReadNotes(store.CanonicalRoot())
	if err != nil {
		return nil, err
	}
	for _, n := range notes {
		title := n.Title
		if title == "" {
			title = strings.TrimSuffix(path.Base(n.Path), ".md")
		}
		b.node(n.Path, NoteKind, title).Status = strings.ToLower(n.Status)
	}
	if err := b.addCode(store.CanonicalRoot(), code); err != nil {
		return nil, err
	}
	for _, n := range notes {
		for _, e := range n.Evidence {
			switch e.State {
			case consistency.EvidenceCurrent:
				b.link(n.Path, e.Path, Cites, placeOf(e.LineStart, e.Page), "", 1)
			case consistency.EvidenceUnpinned: // the place may have moved
				b.link(n.Path, e.Path, Cites, "", "", 1)
			default:
				b.link(n.Path, e.Path, CitedOlder, "", "", 1)
			}
		}
		b.textLinks(n.Path, []passage{{body: n.Body}})
	}
	for _, d := range sortedPaths(docs) {
		b.textLinks(d, docs[d])
	}
	b.addParts(docs, notes)
	b.g.finish()
	var texts []consistency.IngestSource
	for _, d := range sortedPaths(docs) {
		s := consistency.IngestSource{SourcePath: d, SourceSHA: hashes[d]}
		for _, p := range docs[d] {
			s.Chunks = append(s.Chunks, consistency.IngestChunk{Heading: p.heading, LineStart: p.line, LineEnd: p.end, Page: p.page, Text: p.body})
		}
		texts = append(texts, s)
	}
	b.g.digest = consistency.NewDigest(texts)
	return b.g, nil
}

func each(rows *sql.Rows, fn func() error) error {
	defer rows.Close()
	for rows.Next() {
		if err := fn(); err != nil {
			return err
		}
	}
	return rows.Err()
}

func placeOf(line, page int) string {
	switch {
	case page > 0:
		return fmt.Sprintf("p%d", page)
	case line > 0:
		return fmt.Sprintf("L%d", line)
	}
	return ""
}

// addCode reads the indexed source files through the ignore guard. go.mod and
// tsconfig.json are not indexed but tell where imports lead.
func (b *builder) addCode(root string, code map[string]bool) error {
	if len(code) == 0 {
		return nil
	}
	rh, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer rh.Close()
	matcher, err := workspace.NewIgnoreMatcherForRoot(rh, root, nil)
	if err != nil {
		return err
	}
	read := func(rel string) []byte {
		_, raw, err := workspace.ReadNonIgnoredRegularFile(rh, root, rel, maxCodeFileBytes, matcher)
		if err != nil {
			return nil
		}
		return raw
	}
	files := map[string][]byte{}
	settings := map[string]bool{}
	total, left := 0, 0
	for _, p := range sortedPaths(code) {
		if len(files) >= maxCodeFiles || total >= maxCodeBytes {
			left++
			continue
		}
		raw := read(p)
		if raw == nil {
			left++
			continue
		}
		files[p] = raw
		total += len(raw)
		b.node(p, Code, path.Base(p))
		names := map[string][]string{".go": {"go.mod"}, ".ts": {"tsconfig.json"}, ".tsx": {"tsconfig.json"}, ".js": {"jsconfig.json"}, ".jsx": {"jsconfig.json"}}[path.Ext(p)]
		for _, name := range names {
			for d := path.Dir(p); ; d = path.Dir(d) {
				s := path.Join(d, name)
				if settings[s] {
					break
				}
				settings[s] = true
				if raw := read(s); raw != nil {
					files[s] = raw
				}
				if d == "." || d == "/" {
					break
				}
			}
		}
	}
	if left > 0 {
		b.g.Limits = append(b.g.Limits, fmt.Sprintf("%d code files are not in the map because of its size limits", left))
	}
	for _, u := range CodeUses(files) {
		b.link(u.From, u.To, Uses, placeOf(u.Line, 0), u.Name, u.Count)
	}
	return nil
}

var (
	mdLinkRe   = lazy.Regexp(`\]\(<?([^)<>#?\s]+)[^)]*\)`)
	wikiLinkRe = lazy.Regexp(`\[\[([^\]|#\n]+)`)
	filePathRe = lazy.Regexp(`[\w.-]+(?:/[\w.-]+)+\.\w{1,8}\b`)
)

// textLinks follows links and exact project paths that a text writes out.
func (b *builder) textLinks(from string, text []passage) {
	brain, _, _ := strings.Cut(from, "/")
	for _, p := range text {
		at := func(offset int) string {
			if p.line > 0 {
				return placeOf(p.line+strings.Count(p.body[:offset], "\n"), 0)
			}
			return placeOf(0, p.page)
		}
		for _, m := range mdLinkRe().FindAllStringSubmatchIndex(p.body, -1) {
			target := strings.ReplaceAll(p.body[m[2]:m[3]], "%20", " ")
			if !strings.Contains(target, "://") {
				b.link(from, path.Join(path.Dir(from), target), Links, at(m[0]), "", 1)
			}
		}
		for _, m := range wikiLinkRe().FindAllStringSubmatchIndex(p.body, -1) {
			target := strings.TrimSuffix(strings.TrimSpace(p.body[m[2]:m[3]]), ".md") + ".md"
			if schema.IsBrainDirName(brain) {
				target = path.Join(brain, target)
			}
			b.link(from, target, Links, at(m[0]), "", 1)
		}
		for _, m := range filePathRe().FindAllStringIndex(p.body, -1) {
			b.link(from, p.body[m[0]:m[1]], Links, at(m[0]), "", 1)
		}
	}
}

var (
	// Names with a digit, such as LM5164 or SMBJ51A, and names such as
	// PyroGuard. Ordinary words never match.
	partRe = lazy.Regexp(`[A-Z][A-Za-z]{0,7}\d[A-Z0-9]*(?:-[A-Z0-9]+)*|[A-Z][a-z]+(?:[A-Z][a-z0-9]+)+`)
	// R101 on one board is not R101 on another board.
	designatorRe = lazy.Regexp(`^(?:R|C|L|D|Q|U|J|K|F|X|Y|T|TP|SW|FB|RV|CN|IC|LED|JP|H|M|P|GPIO|PA|PB|PC|PD|PF|ADC|PWM|TIM|CH|USART|SPI|I2C)\d+[A-Z]?$`)
	// Packages, encodings and buses connect everything and explain nothing.
	genericRe = lazy.Regexp(`^(?:SOT|SOD|SOIC|SOP|SSOP|TSSOP|MSOP|QFN|DFN|WQFN|VQFN|LQFP|TQFP|BGA|DO|TO|SO|SMA|SMB|SMC|SHA|MD|UTF|ISO|IEC|EN|IP|RFC|RS|USB|HTTP|TLS|SSL|IPV|MP|H|X|ARM|CORTEX|BT|COVID|FR|V|REV|MSL|IPC|JEDEC|JESD|AEC)-?\d`)
	rangeRe   = lazy.Regexp(`^[A-Z]{1,4}\d+-[A-Z]{0,4}\d+$`)
	brandRe   = lazy.Regexp(`^(?:GitHub|JavaScript|TypeScript|PowerShell|MacOs|VsCode|YouTube|LinkedIn|OpenAi|ChatGpt)$`)
)

func partNames(s string) [][2]int {
	var out [][2]int
	for _, m := range partRe().FindAllStringIndex(s, -1) {
		if m[0] > 0 && isNameByte(s[m[0]-1]) || m[1] < len(s) && (isNameByte(s[m[1]]) && s[m[1]] != '-' && s[m[1]] != '.') {
			continue
		}
		out = append(out, [2]int{m[0], m[1]})
	}
	return out
}

func isNameByte(c byte) bool {
	return c == '_' || c == '/' || c == '-' || c == '.' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

func isPartName(s string) bool {
	return len(s) >= 5 && len(s) <= 40 && !designatorRe().MatchString(s) && !genericRe().MatchString(strings.ToUpper(s)) && !rangeRe().MatchString(s) && !brandRe().MatchString(s)
}

// PartID is the node id of a part name.
func PartID(name string) string { return "part:" + name }

// addParts finds names that several documents share. A name needs a title or a
// file name that carries it, otherwise it is a passing remark.
func (b *builder) addParts(docs map[string][]passage, notes []consistency.Note) {
	type found struct {
		places map[string][]string // document to places
		count  map[string]int
		titles map[string]bool
	}
	all := map[string]*found{}
	get := func(name string) *found {
		f := all[name]
		if f == nil {
			f = &found{map[string][]string{}, map[string]int{}, map[string]bool{}}
			all[name] = f
		}
		return f
	}
	for _, d := range sortedPaths(docs) {
		stem := strings.ReplaceAll(strings.TrimSuffix(path.Base(d), path.Ext(d)), "_", " ")
		for _, m := range partNames(stem) {
			get(stem[m[0]:m[1]]).titles[d] = true
		}
		for _, p := range docs[d] {
			for _, m := range partNames(p.heading) {
				get(p.heading[m[0]:m[1]]).titles[d] = true
			}
			for _, m := range partNames(p.body) {
				f := get(p.body[m[0]:m[1]])
				f.count[d]++
				if len(f.places[d]) >= maxPlaces {
					continue
				}
				at := placeOf(0, p.page)
				if p.page == 0 && p.line > 0 {
					at = placeOf(p.line+strings.Count(p.body[:m[0]], "\n"), 0)
				}
				if !slices.Contains(f.places[d], at) {
					f.places[d] = append(f.places[d], at)
				}
			}
		}
	}
	var names []string
	for name, f := range all {
		for d := range f.titles {
			if f.count[d] == 0 {
				f.count[d] = 1
			}
		}
		if isPartName(name) && len(f.titles) > 0 && len(f.count) >= 2 {
			names = append(names, name)
		}
	}
	rank := func(n string) int { return len(all[n].titles)*3 + len(all[n].count) }
	slices.SortFunc(names, func(a, c string) int { return cmp.Or(cmp.Compare(rank(c), rank(a)), cmp.Compare(a, c)) })
	if len(names) > maxParts {
		b.g.Limits = append(b.g.Limits, fmt.Sprintf("%d less common names have no card", len(names)-maxParts))
		names = names[:maxParts]
	}
	for _, name := range names {
		id := PartID(name)
		b.node(id, Part, name)
		for _, d := range sortedPaths(all[name].count) {
			b.link(d, id, Mentions, "", "", all[name].count[d])
			b.links[linkKey{d, id, Mentions}].Where = all[name].places[d]
		}
	}
	for _, name := range names {
		// LM5164DDAR is an order code of LM5164. They stay two names.
		if hasDigit(name) {
			base := ""
			for _, other := range names {
				if len(other) >= 5 && len(other) > len(base) && other != name && hasDigit(other) && strings.HasPrefix(name, other) {
					base = other
				}
			}
			if base != "" {
				b.link(PartID(name), PartID(base), Variant, "", "", 1)
			}
		}
	}
	for _, n := range notes {
		text := n.Title + "\n" + n.Body
		for _, m := range partNames(text) {
			b.link(n.Path, PartID(text[m[0]:m[1]]), Mentions, "", "", 1)
		}
	}
}

func hasDigit(s string) bool { return strings.ContainsAny(s, "0123456789") }

func (g *Graph) finish() {
	slices.SortStableFunc(g.Links, func(a, b *Link) int {
		return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.To, b.To))
	})
	g.near = map[string][]*Link{}
	for _, l := range g.Links {
		slices.Sort(l.Names)
		g.near[l.From] = append(g.near[l.From], l)
		g.near[l.To] = append(g.near[l.To], l)
	}
}

// Around returns all links of a node.
func (g *Graph) Around(id string) []*Link { return g.near[id] }
