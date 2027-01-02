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
	Evidence                        []NoteEvidence
}

// States of a citation. A note can cite a document that has changed since.
const (
	EvidenceCurrent  = ""         // the document still has the cited content
	EvidenceChanged  = "changed"  // the document is different now
	EvidenceMissing  = "missing"  // it was removed, or the ignore rules exclude it
	EvidenceUnpinned = "unpinned" // the note names no hash to compare with
)

// NoteEvidence is a citation and whether its source is still the same.
type NoteEvidence struct {
	schema.EvidenceV2
	State string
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
	now := map[string]string{} // path to current hash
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
				if e.SHA256 == "" {
					e.SHA256 = n.hash(e.Path)
				}
				note.Evidence = append(note.Evidence, NoteEvidence{schema.EvidenceV2(e), srcs.evidenceState(now, e.Path, e.SHA256)})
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

// evidenceState compares a citation with the file as it is now, under the
// ignore rules as they are now.
func (s *ingestSources) evidenceState(now map[string]string, rel, sha string) string {
	current, seen := now[rel]
	if !seen {
		if _, raw, err := workspace.ReadNonIgnoredRegularFile(s.root, s.canonRoot, rel, extract.MaxDecompressedBytes, s.matcher); err == nil {
			current, _, _ = workspace.HashEvidenceBytes(rel, raw)
		}
		now[rel] = current
	}
	switch {
	case current == "":
		return EvidenceMissing
	case strings.TrimSpace(sha) == "":
		return EvidenceUnpinned
	case !strings.EqualFold(strings.TrimSpace(sha), current):
		return EvidenceChanged
	}
	return EvidenceCurrent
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
	Withheld        int    `json:"withheld_sections,omitempty"`
	Lines           int    `json:"lines"`
	ReceivedLines   int    `json:"lines_received_by_assistant"`
	Subjects        int    `json:"subjects_with_selected_lines"`
	OldSubjects     int    `json:"subjects_selected_from_an_older_version,omitempty"`
	CitingNotes     int    `json:"citing_notes"`
	OutdatedNotes   int    `json:"notes_citing_an_older_version,omitempty"`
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
	Copies        int              `json:"identical_copies"` // their text counts once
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
	citing, places, outdated := map[string]map[string]bool{}, map[string]map[string]bool{}, map[string]map[string]bool{}
	for _, n := range notes {
		for _, e := range n.Evidence {
			if e.State == EvidenceChanged || e.State == EvidenceMissing {
				if outdated[e.Path] == nil {
					outdated[e.Path] = map[string]bool{}
				}
				outdated[e.Path][n.Path] = true
				continue
			}
			if citing[e.Path] == nil {
				citing[e.Path], places[e.Path] = map[string]bool{}, map[string]bool{}
			}
			citing[e.Path][n.Path] = true
			places[e.Path][evidenceLocation(e.EvidenceV2)] = true
		}
	}
	var files []string
	for _, c := range srcs.candidates {
		if isDocumentPath(c) {
			files = append(files, c)
		}
	}
	selected := map[string][]string{} // the version of the document for each subject
	for _, docs := range run.Selected {
		for d, sha := range docs {
			selected[d] = append(selected[d], sha)
		}
	}
	first := map[string]string{}
	for i, l := range srcs.loadAll(files) {
		c := SourceCoverage{Path: files[i], Kind: l.src.Kind, Withheld: l.src.withheld, Lines: len(l.src.stream()), CitingNotes: len(citing[files[i]]), CitedPlaces: len(places[files[i]]), OutdatedNotes: len(outdated[files[i]])}
		for _, sha := range selected[files[i]] {
			if sha == l.src.SourceSHA {
				c.Subjects++
			} else {
				c.OldSubjects++
			}
		}
		c.Pages, c.PartialPages, c.UnreadablePages = l.src.readablePages()
		if l.reason != "" {
			c.Problem = map[string]string{"empty": "no readable text", "unreadable": "cannot be read", "oversized": "too large", "withheld": "held back, it looks like a secret or an instruction to an assistant"}[l.reason]
			if c.Problem == "" {
				c.Problem = l.reason
			}
			if c.Next = "add a readable copy, for example a text PDF"; l.reason == "withheld" {
				c.Next = "read it yourself"
			}
			rep.Unreadable++
		} else {
			c.SameAs = first[l.src.SourceSHA]
			if c.SameAs == "" {
				first[l.src.SourceSHA] = files[i]
			} else {
				rep.Copies++
			}
			if p := run.Progress[c.Path]; p.SHA == l.src.SourceSHA && p.Lines == c.Lines {
				c.ReceivedLines = p.Received
			}
			switch {
			case c.SameAs != "":
				c.Next = "covered by its copy"
			case c.OutdatedNotes > 0:
				c.Next = "it changed after a note cited it, review that note"
			case c.ReceivedLines > 0 && c.ReceivedLines < c.Lines:
				c.Next = "kn ingest --deep --all continues it"
			case c.OldSubjects > 0 && c.Subjects == 0 && c.ReceivedLines == 0:
				c.Next = "it changed after lines were selected, preview kn ingest --deep again"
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
