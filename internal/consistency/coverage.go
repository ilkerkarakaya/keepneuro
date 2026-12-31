package consistency

import (
	"errors"
	"io/fs"
	"os"
	"sort"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

// Note is a wiki page or memory record with the evidence that it cites.
type Note struct {
	Path, Title, Kind, Status, Body string
	Evidence                        []schema.EvidenceV2
}

const maxNotes = 5000

// ReadNotes reads the notes of a project. Ignored and unreadable files are left out.
func ReadNotes(projectRoot string) ([]Note, error) {
	srcs, err := openIngestRoot(projectRoot)
	if err != nil {
		return nil, err
	}
	defer srcs.Close()
	brain, err := schema.ResolveBrainDir(srcs.canonRoot)
	if err != nil {
		return nil, err
	}
	var out []Note
	for _, dir := range []string{brain + "/wiki", brain + "/memory"} {
		err := fs.WalkDir(srcs.root.FS(), dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			if !d.Type().IsRegular() || !isMarkdownRelPath(p) || len(out) >= maxNotes {
				return nil
			}
			if err := srcs.matcher.EnsurePath(p); err != nil || srcs.matcher.Match(p, false) {
				return nil
			}
			exact, raw, err := workspace.ReadNonIgnoredRegularFile(srcs.root, srcs.canonRoot, p, extract.MaxTextFileBytes, srcs.matcher)
			if err != nil {
				return nil
			}
			n, body, _ := splitNote(raw)
			note := Note{Path: exact, Title: strings.TrimSpace(n.Title), Kind: n.Kind, Status: n.Status, Body: body}
			for _, e := range n.Evidence {
				e.Path = cleanSlash(e.Path)
				note.Evidence = append(note.Evidence, schema.EvidenceV2(e))
			}
			out = append(out, note)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SourceCoverage says what happened to one document. The columns are separate
// on purpose: text that was handed to an assistant is not text that was
// understood, and one cited line does not cover its section.
type SourceCoverage struct {
	Path            string `json:"path"`
	Kind            string `json:"kind,omitempty"`
	Pages           int    `json:"pages,omitempty"`
	PartialPages    int    `json:"pages_with_unreadable_characters,omitempty"`
	UnreadablePages int    `json:"pages_without_readable_text,omitempty"`
	Lines           int    `json:"lines"`
	ReceivedLines   int    `json:"lines_received_by_assistant"`
	Subjects        int    `json:"subjects_with_selected_lines"`
	CitingNotes     int    `json:"citing_notes"`
	CitedPlaces     int    `json:"cited_places"`
	SameAs          string `json:"identical_copy_of,omitempty"`
	Problem         string `json:"problem,omitempty"`
	Next            string `json:"next,omitempty"`
}

// CoverageReport covers every document of the targets, without source text.
type CoverageReport struct {
	SchemaVersion int              `json:"schema_version"`
	Documents     int              `json:"documents"`
	FullyReceived int              `json:"fully_received"`
	Cited         int              `json:"cited"`
	Unreadable    int              `json:"unreadable"`
	Sources       []SourceCoverage `json:"sources"`
	Skipped       map[string]int   `json:"skipped,omitempty"`
}

// IngestCoverage reports how far the documents of a project were read and used.
func IngestCoverage(projectRoot, metaDir string, targets []string) (CoverageReport, error) {
	rep := CoverageReport{SchemaVersion: schema.SchemaVersion, Sources: []SourceCoverage{}}
	srcs, err := openIngestSources(projectRoot, targets)
	if err != nil {
		return rep, err
	}
	defer srcs.Close()
	run, err := loadIngestRun(srcs.canonRoot, metaDir)
	if err != nil {
		return rep, err
	}
	notes, err := ReadNotes(srcs.canonRoot)
	if err != nil {
		return rep, err
	}
	citing, places := map[string]map[string]bool{}, map[string]map[string]bool{}
	for _, n := range notes {
		for _, e := range n.Evidence {
			if citing[e.Path] == nil {
				citing[e.Path], places[e.Path] = map[string]bool{}, map[string]bool{}
			}
			citing[e.Path][n.Path] = true
			places[e.Path][evidenceLocation(e)] = true
		}
	}
	var files []string
	for _, c := range srcs.candidates {
		if isDocumentPath(c) {
			files = append(files, c)
		}
	}
	selected := map[string]int{}
	for _, docs := range run.Known {
		for d := range docs {
			selected[d]++
		}
	}
	first := map[string]string{}
	for i, l := range srcs.loadAll(files) {
		c := SourceCoverage{Path: files[i], Kind: l.src.Kind, Lines: len(l.src.stream()), Subjects: selected[files[i]], CitingNotes: len(citing[files[i]]), CitedPlaces: len(places[files[i]])}
		c.Pages, c.PartialPages, c.UnreadablePages = l.src.readablePages()
		if l.reason != "" {
			c.Problem = map[string]string{"empty": "no readable text", "unreadable": "cannot be read", "oversized": "too large"}[l.reason]
			if c.Problem == "" {
				c.Problem = l.reason
			}
			c.Next = "add a readable copy, for example a text PDF"
			rep.Unreadable++
		} else {
			c.SameAs = first[l.src.SourceSHA]
			if c.SameAs == "" {
				first[l.src.SourceSHA] = files[i]
			}
			if p := run.Progress[c.Path]; p.SHA == l.src.SourceSHA && p.Lines == c.Lines {
				c.ReceivedLines = p.Received
			}
			switch {
			case c.SameAs != "":
				c.Next = "covered by its copy"
			case c.ReceivedLines > 0 && c.ReceivedLines < c.Lines:
				c.Next = "kn ingest continues it"
			case c.ReceivedLines == 0 && c.Subjects == 0 && c.CitingNotes == 0:
				c.Next = "not read yet"
			}
			if c.ReceivedLines == c.Lines {
				rep.FullyReceived++
			}
		}
		if c.CitingNotes > 0 {
			rep.Cited++
		}
		rep.Documents++
		rep.Sources = append(rep.Sources, c)
	}
	sort.SliceStable(rep.Sources, func(i, j int) bool { return rep.Sources[i].Path < rep.Sources[j].Path })
	if len(srcs.skipped) > 0 {
		rep.Skipped = srcs.skipped
	}
	return rep, nil
}
