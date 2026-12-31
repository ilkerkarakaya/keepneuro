package consistency

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

// An ingest run hands sources to an assistant in packages. It starts only after
// a local preview, stops at a token limit, and continues inside a document
// where the last package ended. kn can limit only the text it hands out. It
// cannot see or limit the rest of the assistant's conversation.

const (
	IngestRunFile       = "ingest-run.json"
	DefaultIngestBudget = 100_000
	maxIngestRunBytes   = 16 << 20
	defaultPackageSize  = 12_000
	minPackageSize      = 1_000
)

var (
	// ErrIngestPlanChanged means that the preview no longer describes what
	// would be read.
	ErrIngestPlanChanged = errors.New("the sources, the scope or the limit changed since the preview")
	ErrNoIngestRun       = errors.New("no approved ingest run")
	ErrIngestBudget      = errors.New("the approved token limit is reached")
	ErrIngestAssistant   = errors.New("this run was approved for another assistant")
)

// IngestPlanOpts selects what a run reads.
type IngestPlanOpts struct {
	Targets   []string
	Budget    int
	Assistant string
	Code      bool // also read source code and configuration files
	Restart   bool // ignore the progress of earlier runs
	// Subjects selects a focused run about these subjects, most important
	// first. Without subjects a run reads the documents completely.
	Subjects []Subject
}

// IngestPlan is the preview of a run. It holds no source text.
type IngestPlan struct {
	ID              string         `json:"plan_id"`
	Assistant       string         `json:"assistant,omitempty"`
	Documents       int            `json:"documents"`
	Duplicates      int            `json:"identical_copies,omitempty"`
	Completed       int            `json:"already_read,omitempty"`
	EstimatedTokens int            `json:"estimated_tokens"`
	Packages        int            `json:"packages"`
	Budget          int            `json:"budget_tokens"`
	Pages           int            `json:"pdf_pages,omitempty"`
	PartialPages    int            `json:"pdf_pages_with_unreadable_characters,omitempty"`
	UnreadablePages int            `json:"pdf_pages_without_readable_text,omitempty"`
	CodeFiles       int            `json:"code_and_config_files_not_included,omitempty"`
	Skipped         map[string]int `json:"skipped,omitempty"`
	Folders         map[string]int `json:"tokens_by_folder,omitempty"`
	// CompleteTokens is what reading everything would need, in a focused run.
	CompleteTokens int      `json:"tokens_to_read_everything,omitempty"`
	Subjects       []string `json:"subjects,omitempty"`
	UpToDate       []string `json:"subjects_without_changes,omitempty"`
	NotCovered     []string `json:"subjects_left_out,omitempty"`
	// Review names subjects that were read before and have new or changed
	// sources now, with the wiki pages that speak about them.
	Review []string      `json:"subjects_to_review,omitempty"`
	Files  []PlannedFile `json:"-"` // for the local screen only
}

// PlannedFile is one line of the local preview.
type PlannedFile struct {
	Path   string
	Tokens int
	Note   string
}

type ingestPosition struct {
	Source int `json:"source"`
	Line   int `json:"line"`
}

type runSource struct {
	Path   string `json:"path"`
	SHA    string `json:"sha256"`
	SameAs string `json:"same_as,omitempty"`
	Lines  int    `json:"lines"`
	Start  int    `json:"start,omitempty"` // lines read by an earlier run
}

type pendingPackage struct {
	Number int            `json:"number"`
	End    ingestPosition `json:"end"`
	Size   int            `json:"size"`
	Tokens int            `json:"tokens"`
}

type readProgress struct {
	SHA       string `json:"sha256"`
	Extractor string `json:"extractor"`
	Lines     int    `json:"lines"`
	Received  int    `json:"received"`
}

type ingestRun struct {
	SchemaVersion int             `json:"schema_version"`
	ProjectRoot   string          `json:"project_root"`
	PlanID        string          `json:"plan_id"`
	Assistant     string          `json:"assistant,omitempty"`
	Extractor     string          `json:"extractor"`
	Approved      string          `json:"approved_at"`
	Budget        int             `json:"budget_tokens"`
	Spent         int             `json:"spent_tokens"`
	Sources       []runSource     `json:"sources"`
	At            ingestPosition  `json:"at"`
	Received      int             `json:"received_packages"`
	Pending       *pendingPackage `json:"pending,omitempty"`
	Subjects      []runSubject    `json:"subjects,omitempty"` // focused run, At.Source counts them
	// Known holds what each document said about a subject when an assistant
	// last received it. A new document with the subject changes it too.
	Known    map[string]map[string]string `json:"known_subjects,omitempty"`
	Blocks   map[string]string            `json:"blocks,omitempty"`   // shared text, see sharedText
	Progress map[string]readProgress      `json:"progress,omitempty"` // kept across runs
}

func emptyIngestRun(root string) *ingestRun {
	return &ingestRun{SchemaVersion: schema.SchemaVersion, ProjectRoot: root, Progress: map[string]readProgress{}, Known: map[string]map[string]string{}}
}

func loadIngestRun(root, metaDir string) (*ingestRun, error) {
	p := filepath.Join(metaDir, IngestRunFile)
	fi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return emptyIngestRun(root), nil
	}
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxIngestRunBytes {
		return nil, fmt.Errorf("invalid ingest progress file %q", p)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	run := &ingestRun{}
	if json.Unmarshal(raw, run) != nil || run.SchemaVersion != schema.SchemaVersion || !workspace.SameCanonicalRoot(run.ProjectRoot, root) {
		return nil, fmt.Errorf("the ingest progress file %q is damaged or belongs to another project. Remove it and preview again", p)
	}
	if run.Progress == nil {
		run.Progress = map[string]readProgress{}
	}
	if run.Known == nil {
		run.Known = map[string]map[string]string{}
	}
	if run.Blocks == nil {
		run.Blocks = map[string]string{}
	}
	return run, nil
}

func (r *ingestRun) save(metaDir string) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(metaDir, 0o700); err != nil {
		return err
	}
	return workspace.WriteFileAtomic(filepath.Join(metaDir, IngestRunFile), append(raw, '\n'), 0o600)
}

func textTokens(n int) int { return (2*n + 6) / 7 }

func textHash(s string) string { return sha256HexBytes([]byte(s))[:16] }

// sourceLoader reads sources of a run and checks that they did not change.
type sourceLoader func(runSource) ([]streamLine, error)

func (r *ingestRun) loader(srcs *ingestSources) sourceLoader {
	cache := map[string][]streamLine{}
	return func(rs runSource) ([]streamLine, error) {
		if lines, ok := cache[rs.Path]; ok {
			return lines, nil
		}
		s, _, reason := srcs.load(rs.Path)
		lines := s.stream()
		if reason != "" || s.SourceSHA != rs.SHA || len(lines) != rs.Lines {
			return nil, fmt.Errorf("%w: %s", ErrIngestPlanChanged, rs.Path)
		}
		cache[rs.Path] = lines
		return lines, nil
	}
}

func isDocumentPath(rel string) bool {
	switch strings.ToLower(path.Ext(rel)) {
	case ".md", ".markdown", ".mdx", ".pdf", ".docx", ".txt", ".rst", ".adoc":
		return true
	}
	return false
}

type loadedSource struct {
	src    IngestSource
	reason string
}

// loadAll reads files in parallel and keeps their order.
func (s *ingestSources) loadAll(files []string) []loadedSource {
	out := make([]loadedSource, len(files))
	var wg sync.WaitGroup
	next := make(chan int)
	for range min(runtime.NumCPU(), 8, max(1, len(files))) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				out[i].src, _, out[i].reason = s.load(files[i])
			}
		}()
	}
	for i := range files {
		next <- i
	}
	close(next)
	wg.Wait()
	return out
}

// readablePages counts the pages of a PDF, those with unreadable characters
// and those without any readable text.
func (s IngestSource) readablePages() (all, partial, unreadable int) {
	for _, p := range s.pages {
		switch {
		case p.Text == "":
			unreadable++
		case p.Status == extract.StatusGlyphLoss:
			partial++
		}
	}
	return len(s.pages), partial, unreadable
}

type plannedRun struct {
	plan     IngestPlan
	sources  []runSource
	subjects []runSubject
	size     int
}

// focus replaces the plan of a complete reading by packages about subjects.
func (p *plannedRun) focus(root string, opts IngestPlanOpts, known map[string]map[string]string, bySource map[string][]streamLine) error {
	p.plan.CompleteTokens = p.plan.EstimatedTokens
	p.plan.EstimatedTokens, p.plan.Packages, p.plan.Completed, p.plan.Folders = 0, 0, 0, nil
	for i := range p.plan.Files {
		p.plan.Files[i].Tokens = 0
		if strings.HasPrefix(p.plan.Files[i].Note, "continues") || strings.HasPrefix(p.plan.Files[i].Note, "already") {
			p.plan.Files[i].Note = ""
		}
	}
	lines := make([][]streamLine, len(p.sources))
	for i := range p.sources {
		p.sources[i].Start = 0
		lines[i] = bySource[p.sources[i].Path]
	}
	load := func(rs runSource) ([]streamLine, error) { return bySource[rs.Path], nil }
	total := min(opts.Budget, max(p.plan.CompleteTokens/focusShare, subjectTokens))
	type due struct {
		sub    Subject
		rs     runSubject
		text   string
		tokens int
	}
	build := func(sub Subject, limit int) (due, error) {
		rs := focusSubject(sub, p.sources, lines, limit-packageOverhead)
		text, err := focusText(rs, p.sources, load)
		return due{sub, rs, text, textTokens(len(text)) + packageOverhead}, err
	}
	var all []due
	for _, sub := range opts.Subjects {
		d, err := build(sub, subjectTokens)
		if err != nil {
			return err
		}
		switch {
		case len(d.rs.Spans) == 0:
		case !opts.Restart && maps.Equal(known[sub.Name], d.rs.Docs):
			p.plan.UpToDate = append(p.plan.UpToDate, sub.Name)
		default:
			all = append(all, d)
		}
	}
	// All packages shrink together. The least connected subjects are left out
	// only when the others would become too small to be useful.
	needs := func(limit int) (sum int) {
		for _, d := range all {
			sum += min(d.tokens, limit)
		}
		return sum
	}
	for len(all) > 1 && needs(minSubjectTokens) > total {
		last := all[len(all)-1]
		p.plan.NotCovered = append([]string{last.sub.Name}, p.plan.NotCovered...)
		all = all[:len(all)-1]
	}
	limit := subjectTokens
	for limit > minPackageSize && needs(limit) > total {
		limit -= 50
	}
	var notes []Note
	for _, d := range all {
		if d.tokens > limit {
			var err error
			if d, err = build(d.sub, limit); err != nil {
				return err
			}
		}
		if before := known[d.sub.Name]; before != nil && !maps.Equal(before, d.rs.Docs) {
			if notes == nil {
				var err error
				if notes, err = ReadNotes(root); err != nil {
					return err
				}
			}
			p.plan.Review = append(p.plan.Review, reviewLine(d.sub, before, d.rs.Docs, notes))
		}
		p.subjects = append(p.subjects, d.rs)
		p.plan.Subjects = append(p.plan.Subjects, d.sub.Name)
		p.plan.EstimatedTokens += d.tokens
		p.plan.Packages++
	}
	return nil
}

// planIngest reads the sources locally and works out what a run would hand out.
func planIngest(projectRoot, metaDir string, opts IngestPlanOpts) (*plannedRun, *ingestRun, *ingestSources, error) {
	if opts.Budget == 0 {
		opts.Budget = DefaultIngestBudget
	}
	if opts.Budget < minPackageSize {
		return nil, nil, nil, fmt.Errorf("the token limit must be at least %d", minPackageSize)
	}
	srcs, err := openIngestSources(projectRoot, opts.Targets)
	if err != nil {
		return nil, nil, nil, err
	}
	fail := func(err error) (*plannedRun, *ingestRun, *ingestSources, error) {
		srcs.Close()
		return nil, nil, nil, err
	}
	old, err := loadIngestRun(srcs.canonRoot, metaDir)
	if err != nil {
		return fail(err)
	}
	named := map[string]bool{}
	for _, t := range opts.Targets {
		named[cleanSlash(t)] = true
	}
	p := &plannedRun{size: min(defaultPackageSize, opts.Budget)}
	var files []string
	for _, c := range srcs.candidates {
		if opts.Code || isDocumentPath(c) || named[c] {
			files = append(files, c)
		} else {
			p.plan.CodeFiles++
		}
	}
	results := srcs.loadAll(files)
	first, done := map[string]string{}, map[string]bool{}
	bySource := map[string][]streamLine{}
	for i, rel := range files {
		s := results[i].src
		pages, partial, bad := s.readablePages()
		p.plan.Pages += pages
		p.plan.PartialPages += partial
		p.plan.UnreadablePages += bad
		if r := results[i].reason; r != "" {
			srcs.skip(r)
			p.plan.Files = append(p.plan.Files, PlannedFile{rel, 0, "not read: " + r})
			continue
		}
		p.plan.Documents++
		lines := s.stream()
		rs := runSource{Path: s.SourcePath, SHA: s.SourceSHA, Lines: len(lines), SameAs: first[s.SourceSHA]}
		note := ""
		if rs.SameAs != "" {
			p.plan.Duplicates++
			note = "identical copy of " + rs.SameAs
			if o := first[s.SourceSHA]; done[o] {
				rs.Start = rs.Lines // the text is known already
				p.plan.Completed++
			}
		} else {
			first[s.SourceSHA] = s.SourcePath
			bySource[s.SourcePath] = lines
			if pr, ok := old.Progress[rs.Path]; ok && !opts.Restart && pr.SHA == rs.SHA && pr.Extractor == schema.AppVersion && pr.Lines == rs.Lines {
				rs.Start = min(pr.Received, rs.Lines)
			}
			switch {
			case rs.Start == rs.Lines:
				p.plan.Completed++
				done[rs.Path] = true
				note = "already read"
			case rs.Start > 0:
				note = fmt.Sprintf("continues after line %d of %d", rs.Start, rs.Lines)
			}
			if bad > 0 {
				note = strings.TrimPrefix(note+fmt.Sprintf(", %d of %d pages have no readable text", bad, pages), ", ")
			}
		}
		p.sources = append(p.sources, rs)
		p.plan.Files = append(p.plan.Files, PlannedFile{Path: rel, Note: note})
	}
	if len(srcs.skipped) > 0 {
		p.plan.Skipped = srcs.skipped
	}

	// Build every package once, so that the estimate is what a run hands out.
	pos, blocks := ingestPosition{}, map[string]string{}
	perFile := map[string]int{}
	for pos.Source < len(p.sources) {
		from := pos
		text, end, added, err := buildPackage(p.sources, blocks, pos, p.size, func(rs runSource) ([]streamLine, error) { return bySource[rs.Path], nil })
		if err != nil {
			return fail(err)
		}
		if text == "" && end == from {
			break
		}
		if text != "" {
			p.plan.Packages++
			p.plan.EstimatedTokens += textTokens(len(text)) + packageOverhead
			for _, part := range strings.Split("\n"+text, "\n== ")[1:] {
				name, _, _ := strings.Cut(part, " sha256:")
				perFile[name] += textTokens(len(part))
			}
		}
		for h, at := range added {
			blocks[h] = at
		}
		pos = end
	}
	for i := range p.plan.Files {
		f := &p.plan.Files[i]
		if f.Tokens = perFile[f.Path]; f.Tokens > 0 {
			if p.plan.Folders == nil {
				p.plan.Folders = map[string]int{}
			}
			dir, _, nested := strings.Cut(f.Path, "/")
			if !nested {
				dir = "."
			}
			p.plan.Folders[dir] += f.Tokens
		}
	}
	if len(opts.Subjects) > 0 {
		if err := p.focus(srcs.canonRoot, opts, old.Known, bySource); err != nil {
			return fail(err)
		}
	}
	p.plan.Budget, p.plan.Assistant = opts.Budget, opts.Assistant
	id, err := json.Marshal([]any{srcs.canonRoot, schema.AppVersion, opts.Budget, opts.Assistant, opts.Code, opts.Restart, p.sources, p.subjects})
	if err != nil {
		return fail(err)
	}
	p.plan.ID = textHash(string(id))[:12]
	return p, old, srcs, nil
}

const packageOverhead = 75 // the status line around each package

// PreviewIngest works out what a run would read. It changes nothing.
func PreviewIngest(projectRoot, metaDir string, opts IngestPlanOpts) (IngestPlan, error) {
	p, _, srcs, err := planIngest(projectRoot, metaDir, opts)
	if err != nil {
		return IngestPlan{}, err
	}
	srcs.Close()
	return p.plan, nil
}

func lockIngest(metaDir string) (func(), error) {
	if err := os.MkdirAll(metaDir, 0o700); err != nil {
		return nil, err
	}
	return workspace.AcquireLock(filepath.Join(metaDir, "ingest.lock"), 5*time.Second)
}

// StartIngest records the user's approval of a previewed plan.
func StartIngest(projectRoot, metaDir, planID string, opts IngestPlanOpts) (IngestPlan, error) {
	unlock, err := lockIngest(metaDir)
	if err != nil {
		return IngestPlan{}, err
	}
	defer unlock()
	p, old, srcs, err := planIngest(projectRoot, metaDir, opts)
	if err != nil {
		return IngestPlan{}, err
	}
	defer srcs.Close()
	if p.plan.ID != planID {
		return p.plan, ErrIngestPlanChanged
	}
	run := emptyIngestRun(srcs.canonRoot)
	run.PlanID, run.Assistant, run.Extractor, run.Budget = p.plan.ID, opts.Assistant, schema.AppVersion, p.plan.Budget
	run.Approved, run.Sources, run.Blocks, run.Progress = time.Now().UTC().Format(time.RFC3339), p.sources, map[string]string{}, old.Progress
	run.Subjects, run.Known = p.subjects, old.Known
	if opts.Restart && p.subjects == nil {
		for _, s := range p.sources {
			delete(run.Progress, s.Path)
		}
	}
	return p.plan, run.save(metaDir)
}

// IngestPackageText is one package and the state of its run.
type IngestPackageText struct {
	Number, Tokens, Spent, Budget int
	Text                          string
	Done                          bool
}

// NextIngestPackage confirms the package that the assistant received and hands
// out the next one. Without a confirmation it repeats the last package, so an
// interrupted transfer is never counted as read. Repeats count toward the limit.
func NextIngestPackage(projectRoot, metaDir string, received, size int, assistant string) (IngestPackageText, error) {
	var out IngestPackageText
	unlock, err := lockIngest(metaDir)
	if err != nil {
		return out, err
	}
	defer unlock()
	srcs, err := openIngestRoot(projectRoot)
	if err != nil {
		return out, err
	}
	defer srcs.Close()
	run, err := loadIngestRun(srcs.canonRoot, metaDir)
	if err != nil {
		return out, err
	}
	if run.PlanID == "" {
		return out, ErrNoIngestRun
	}
	if run.Extractor != schema.AppVersion {
		return out, fmt.Errorf("%w: kn was updated", ErrIngestPlanChanged)
	}
	if assistant != "" && run.Assistant != "" && assistant != run.Assistant {
		return out, ErrIngestAssistant
	}
	load := run.loader(srcs)
	if received > 0 {
		if run.Pending == nil || run.Pending.Number != received {
			if received != run.Received {
				return out, fmt.Errorf("package %d was not handed out", received)
			}
		} else if run.Subjects != nil {
			s := run.Subjects[run.At.Source]
			run.Known[s.Name] = s.Docs
			run.At, run.Received, run.Pending = run.Pending.End, received, nil
			if err := run.save(metaDir); err != nil {
				return out, err
			}
		} else {
			_, end, added, err := buildPackage(run.Sources, run.Blocks, run.At, run.Pending.Size, load)
			if err != nil {
				return out, err
			}
			if end != run.Pending.End {
				return out, ErrIngestPlanChanged
			}
			for h, at := range added {
				run.Blocks[h] = at
			}
			run.At, run.Received, run.Pending = end, received, nil
			run.recordProgress()
			if err := run.save(metaDir); err != nil {
				return out, err
			}
		}
	}
	out.Budget, out.Spent, out.Number = run.Budget, run.Spent, run.Received+1
	if run.Subjects != nil {
		if run.At.Source >= len(run.Subjects) {
			out.Done = true
			return out, nil
		}
		text, err := focusText(run.Subjects[run.At.Source], run.Sources, load)
		if err != nil {
			return out, err
		}
		tokens := textTokens(len(text)) + packageOverhead
		if run.Spent+tokens > run.Budget {
			return out, ErrIngestBudget
		}
		run.Spent += tokens
		run.Pending = &pendingPackage{Number: out.Number, End: ingestPosition{Source: run.At.Source + 1}, Tokens: tokens}
		out.Text, out.Tokens, out.Spent = text, tokens, run.Spent
		return out, run.save(metaDir)
	}
	want := size
	if want <= 0 {
		want = defaultPackageSize
	}
	if run.Pending != nil {
		want = run.Pending.Size
	}
	if left := run.Budget - run.Spent - packageOverhead; want > left {
		want = left
	}
	finished := func() bool {
		for i := run.At.Source; i < len(run.Sources); i++ {
			s := run.Sources[i]
			line := s.Start
			if i == run.At.Source {
				line = max(line, run.At.Line)
			}
			if s.SameAs == "" && line < s.Lines {
				return false
			}
		}
		return true
	}
	if finished() {
		out.Done = true
		return out, nil
	}
	if want < minPackageSize {
		return out, ErrIngestBudget
	}
	text, end, _, err := buildPackage(run.Sources, run.Blocks, run.At, want, load)
	if err != nil {
		return out, err
	}
	out.Text, out.Tokens = text, textTokens(len(text))+packageOverhead
	run.Spent += out.Tokens
	run.Pending = &pendingPackage{Number: out.Number, End: end, Size: want, Tokens: out.Tokens}
	out.Spent = run.Spent
	return out, run.save(metaDir)
}

// recordProgress remembers how far each source was read, for later runs.
func (r *ingestRun) recordProgress() {
	for i := 0; i <= r.At.Source && i < len(r.Sources); i++ {
		s := r.Sources[i]
		if s.SameAs != "" {
			continue
		}
		read := s.Lines
		if i == r.At.Source {
			read = max(s.Start, r.At.Line)
		}
		if read > 0 {
			r.Progress[s.Path] = readProgress{s.SHA, r.Extractor, s.Lines, read}
		}
	}
}
