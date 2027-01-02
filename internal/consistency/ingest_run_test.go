package consistency

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func ingestFixture(t *testing.T, files map[string]string) (root, meta string) {
	t.Helper()
	root, meta = testutil.TempDir(t), testutil.TempDir(t)
	for rel, text := range files {
		writeSource(t, root, rel, text)
	}
	return root, meta
}

func writeSource(t *testing.T, root, rel, text string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func approve(t *testing.T, root, meta string, o IngestPlanOpts) IngestPlan {
	t.Helper()
	if o.Mode == "" {
		o.Mode = IngestComplete
	}
	if o.Targets == nil {
		o.Targets = []string{"."}
	}
	p, err := PreviewIngest(root, meta, o)
	if err != nil {
		t.Fatal(err)
	}
	if p, err = StartIngest(root, meta, p.ID, o); err != nil {
		t.Fatal(err)
	}
	return p
}

// readAll takes every package of a run and returns their texts.
func readAll(t *testing.T, root, meta string, size int) (texts []string, spent int) {
	t.Helper()
	for received := 0; received < 500; received++ {
		p, err := NextIngestPackage(root, meta, received, size, "")
		if err != nil {
			t.Fatalf("package %d: %v", received+1, err)
		}
		if p.Done {
			return texts, p.Spent
		}
		if p.Tokens > size+packageOverhead || p.Number != received+1 {
			t.Fatalf("package %d has %d tokens, limit %d", p.Number, p.Tokens, size)
		}
		texts = append(texts, p.Text)
	}
	t.Fatal("the run never ends")
	return nil, 0
}

var (
	unitHeadRe = regexp.MustCompile(`^\[L(\d+)(?:-L\d+)?( .*)?\]$`)
	sharedRe   = regexp.MustCompile(`^\[L(\d+)-L(\d+) same text as (\S+) L(\d+)-L(\d+)\]$`)
	markDefRe  = regexp.MustCompile(`^(~\d+)= (.*)$`)
)

// restore rebuilds "path|line" to text from packages, the way a reader would.
func restore(t *testing.T, texts []string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, text := range texts {
		var file string
		line, marks := 0, map[string]string{}
		for _, l := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
			if rest, ok := strings.CutPrefix(l, "== "); ok {
				file, _, _ = strings.Cut(rest, " sha256:")
				line, marks = 0, map[string]string{}
				continue
			}
			if from, ok := strings.CutPrefix(l, "[identical copy of "); ok {
				for k, v := range out {
					if p, n, _ := strings.Cut(k, "|"); p == strings.TrimSuffix(from, "]") {
						out[file+"|"+n] = v
					}
				}
				continue
			}
			if m := sharedRe.FindStringSubmatch(l); m != nil {
				a, _ := strconv.Atoi(m[1])
				b, _ := strconv.Atoi(m[2])
				first, _ := strconv.Atoi(m[4])
				for i := a; i <= b; i++ {
					out[fmt.Sprintf("%s|%d", file, i)] = out[fmt.Sprintf("%s|%d", m[3], first+i-a)]
				}
				continue
			}
			if m := unitHeadRe.FindStringSubmatch(l); m != nil {
				line, _ = strconv.Atoi(m[1])
				continue
			}
			if m := markDefRe.FindStringSubmatch(l); m != nil {
				marks[m[1]], l = m[2], m[2]
			} else if v, ok := marks[l]; ok {
				l = v
			} else if strings.HasPrefix(l, "~~") || strings.HasPrefix(l, "~[") {
				l = l[1:]
			}
			out[fmt.Sprintf("%s|%d", file, line)] = l
			line++
		}
	}
	return out
}

func longManual(rows int) string {
	var b strings.Builder
	b.WriteString("# Long manual\n")
	for i := range rows {
		if i%25 == 0 {
			b.WriteString("ACME confidential page header\n")
		}
		fmt.Fprintf(&b, "Row %d: clean the enclosure before use, limit %d.%d V\n", i, i%60, i%10)
	}
	return b.String() + "ZirconLastParMarker\n"
}

func TestIngestRunHandsOutEveryLine(t *testing.T) {
	shared := "# Shared\n" + strings.Repeat("The same supply note appears in two manuals and is long.\n", 1) + strings.Join([]string{"Input 5 to 60 V", "Output 3.3 V", "Load 500 mA", "Ripple 20 mV", "Frequency 400 kHz", "Temperature -40 to 125 °C"}, "\n") + "\n"
	files := map[string]string{
		"docs/a-long.md": longManual(1300), "docs/b.md": shared, "docs/c.md": "# Intro\nOther words first.\n\n" + shared,
		"docs/copy.md": longManual(1300), "docs/tilde.md": "# T\n~1\n~approx 5 V\n[L1-L2]\nx ─────────\n", "main.go": "package main\n",
	}
	root, meta := ingestFixture(t, files)
	plan := approve(t, root, meta, IngestPlanOpts{})
	if plan.Documents != 5 || plan.Duplicates != 1 || plan.CodeFiles != 1 {
		t.Fatalf("plan: %+v", plan)
	}
	texts, spent := readAll(t, root, meta, 3000)
	joined := strings.Join(texts, "")
	if !strings.Contains(joined, "ZirconLastParMarker") || strings.Contains(joined, "package main") {
		t.Fatal("the end of the long document is missing, or code was included")
	}
	if n := strings.Count(joined, "ACME confidential page header"); n > len(texts) {
		t.Errorf("the repeated header was printed %d times in %d packages", n, len(texts))
	}
	got := restore(t, texts)
	for rel, text := range files {
		if rel == "main.go" {
			continue
		}
		for i, want := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
			if v := got[fmt.Sprintf("%s|%d", rel, i+1)]; v != squeeze(want) {
				t.Fatalf("%s line %d: %q, want %q", rel, i+1, v, want)
			}
		}
	}
	// The preview used larger packages, so it can only be a little lower.
	if spent < plan.EstimatedTokens || float64(spent) > float64(plan.EstimatedTokens)*1.15 {
		t.Errorf("estimated %d, handed out %d", plan.EstimatedTokens, spent)
	}
	cov, err := IngestCoverage(root, meta, []string{"."})
	if err != nil || cov.Documents != 5 || cov.FullyReceived != 4 {
		t.Errorf("coverage: %+v %v", cov, err)
	}
	// A second preview has nothing left, until one file changes.
	if p, _ := PreviewIngest(root, meta, IngestPlanOpts{Mode: IngestComplete, Targets: []string{"."}}); p.Packages != 0 {
		t.Errorf("second preview: %+v", p)
	}
	writeSource(t, root, "docs/b.md", shared+"New line 7 V\n")
	if p, _ := PreviewIngest(root, meta, IngestPlanOpts{Mode: IngestComplete, Targets: []string{"."}}); p.EstimatedTokens == 0 || p.EstimatedTokens > 500 || p.Completed != 4 {
		t.Errorf("preview after one change: %+v", p)
	}
	if p, _ := PreviewIngest(root, meta, IngestPlanOpts{Mode: IngestComplete, Targets: []string{"."}, Restart: true}); p.EstimatedTokens < plan.EstimatedTokens {
		t.Errorf("restart: %+v", p)
	}
}

func TestIngestRunNeedsApprovalAndStopsAtLimit(t *testing.T) {
	root, meta := ingestFixture(t, map[string]string{"a.md": longManual(1300)})
	if _, err := NextIngestPackage(root, meta, 0, 0, ""); !errors.Is(err, ErrNoIngestRun) {
		t.Fatalf("a package without approval: %v", err)
	}
	o := IngestPlanOpts{Mode: IngestComplete, Targets: []string{"."}, Budget: 9000, Assistant: "claude"}
	p, err := PreviewIngest(root, meta, o)
	if err != nil {
		t.Fatal(err)
	}
	wider := o
	wider.Budget = 90000
	if _, err := StartIngest(root, meta, p.ID, wider); !errors.Is(err, ErrIngestPlanChanged) {
		t.Fatalf("the id also approved a larger limit: %v", err)
	}
	if _, err := StartIngest(root, meta, p.ID, o); err != nil {
		t.Fatal(err)
	}
	if _, err := NextIngestPackage(root, meta, 0, 0, "codex"); !errors.Is(err, ErrIngestAssistant) {
		t.Fatalf("another assistant: %v", err)
	}
	total, received := 0, 0
	for ; ; received++ {
		pkg, err := NextIngestPackage(root, meta, received, 2500, "claude")
		if errors.Is(err, ErrIngestBudget) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if total += pkg.Tokens; total > 9000 || pkg.Spent != total {
			t.Fatalf("spent %d of 9000, reported %d", total, pkg.Spent)
		}
	}
	if received < 3 {
		t.Fatalf("stopped after %d packages", received)
	}
	// A new approval continues after the parts that arrived.
	p2, err := PreviewIngest(root, meta, IngestPlanOpts{Mode: IngestComplete, Targets: []string{"."}})
	if err != nil || p2.EstimatedTokens >= p.EstimatedTokens-total/2 {
		t.Errorf("no progress was kept: before %d, now %d, %v", p.EstimatedTokens, p2.EstimatedTokens, err)
	}
}

func TestIngestRunRepeatsUnconfirmedPackage(t *testing.T) {
	root, meta := ingestFixture(t, map[string]string{"a.md": longManual(900)})
	approve(t, root, meta, IngestPlanOpts{})
	first, err := NextIngestPackage(root, meta, 0, 2000, "")
	if err != nil {
		t.Fatal(err)
	}
	again, err := NextIngestPackage(root, meta, 0, 2000, "")
	if err != nil || again.Text != first.Text || again.Number != 1 || again.Spent != 2*first.Tokens {
		t.Fatalf("repeat: number=%d spent=%d err=%v", again.Number, again.Spent, err)
	}
	if _, err := NextIngestPackage(root, meta, 7, 2000, ""); err == nil {
		t.Fatal("a package that was never handed out was confirmed")
	}
	if cov, _ := IngestCoverage(root, meta, []string{"."}); cov.Sources[0].ReceivedLines != 0 {
		t.Errorf("an unconfirmed package counts as received: %+v", cov.Sources[0])
	}
	writeSource(t, root, "a.md", longManual(901))
	if _, err := NextIngestPackage(root, meta, 1, 2000, ""); !errors.Is(err, ErrIngestPlanChanged) {
		t.Fatalf("a changed source was read on: %v", err)
	}
}

// Every byte of a line that is longer than a package must arrive, and only then
// may the document count as read.
func TestIngestRunHandsOutHugeLines(t *testing.T) {
	var rows strings.Builder
	for i := range 4000 {
		fmt.Fprintf(&rows, `{"id":%d,"volt":3.3},`, i)
	}
	part := regexp.MustCompile(`^\[L2 part (\d+) of (\d+)\b`)
	for name, line := range map[string]string{
		"words":    strings.Repeat("Allowed temperature is subject to calibration. ", 3000) + "ENDMARK at 81 °C.",
		"no space": strings.Repeat("ığüşöç€", 9000) + "ENDMARK",
		"json":     `{"rows":[` + rows.String() + `{"id":"ENDMARK"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			root, meta := ingestFixture(t, map[string]string{"a.txt": "First.\n" + line + "\nlast line\n"})
			opts := IngestPlanOpts{Mode: IngestComplete, Targets: []string{"."}, Budget: 200_000}
			var got strings.Builder
			next, packages := 1, 0
			for _, pause := range []bool{true, false} { // stop in the middle, then go on with a new approval
				approve(t, root, meta, opts)
				for received := 0; ; received++ {
					p, err := NextIngestPackage(root, meta, received, 1200, "")
					if err != nil {
						t.Fatal(err)
					}
					if rep, err := IngestCoverage(root, meta, []string{"."}); err != nil || rep.FullyReceived != 0 && !p.Done {
						t.Fatalf("the document counts as read before its end: %+v %v", rep, err)
					}
					if p.Done || pause && received == 3 {
						break
					}
					packages++
					marks, take := map[string]string{}, false
					for _, l := range strings.Split(p.Text, "\n") {
						if m := part.FindStringSubmatch(l); m != nil {
							if m[1] != strconv.Itoa(next) {
								t.Fatalf("part %s came, part %d was next", m[1], next)
							}
							next++
							take = true
							continue
						}
						if d := markDefRe.FindStringSubmatch(l); d != nil {
							marks[d[1]], l = d[2], d[2]
						} else if v, ok := marks[l]; ok {
							l = v
						}
						if take {
							got.WriteString(l)
						}
						take = false
					}
					if strings.Contains(p.Text, "last line") && !strings.Contains(got.String(), "ENDMARK") {
						t.Fatal("the next line came before the end of the long one")
					}
				}
			}
			if got.String() != line {
				t.Errorf("received %d of %d bytes in %d packages", got.Len(), len(line), packages)
			}
			if p, err := PreviewIngest(root, meta, opts); err != nil || p.Packages != 0 {
				t.Errorf("after everything was read: %+v %v", p, err)
			}
		})
	}
}

// The same package number always stands for the same text. A repeat that does
// not fit into the limit any more stops instead of shrinking.
func TestIngestRunRepeatNeverShrinks(t *testing.T) {
	root, meta := ingestFixture(t, map[string]string{"a.md": longManual(1300)})
	approve(t, root, meta, IngestPlanOpts{Budget: 5000})
	first, err := NextIngestPackage(root, meta, 0, 3000, "")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := NextIngestPackage(root, meta, 0, 3000, ""); !errors.Is(err, ErrIngestBudget) || again.Text != "" || again.Spent != first.Spent {
		t.Fatalf("repeat above the limit: %d tokens, %v", again.Tokens, err)
	}
	second, err := NextIngestPackage(root, meta, 1, 3000, "") // it did arrive
	if err != nil || second.Number != 2 || second.Spent > 5000 {
		t.Fatalf("after the late confirmation: %+v %v", second, err)
	}
	lines := restore(t, []string{first.Text, second.Text})
	for i := 1; i <= len(lines); i++ {
		if _, ok := lines[fmt.Sprintf("a.md|%d", i)]; !ok {
			t.Fatalf("line %d of %d is missing", i, len(lines))
		}
	}
}

// A plan id approves what was shown. With other files or another limit it must
// not go on as if the new choice had been approved.
func TestRepeatedApprovalNeedsTheSameChoice(t *testing.T) {
	root, meta := ingestFixture(t, map[string]string{"old.md": "Old material at 8 V.\n", "new.md": "New material at 7 V.\n"})
	o := IngestPlanOpts{Mode: IngestComplete, Targets: []string{"old.md"}, Budget: 5000, Assistant: "claude"}
	p := approve(t, root, meta, o)
	for name, change := range map[string]func(*IngestPlanOpts){
		"files":     func(o *IngestPlanOpts) { o.Targets = []string{"new.md"} },
		"limit":     func(o *IngestPlanOpts) { o.Budget = 6000 },
		"assistant": func(o *IngestPlanOpts) { o.Assistant = "codex" },
		"topic": func(o *IngestPlanOpts) {
			o.Mode, o.Subjects = IngestTopics, []Subject{{Name: "material", Terms: []string{"material"}}}
		},
	} {
		other := o
		change(&other)
		if _, err := StartIngest(root, meta, p.ID, other); !errors.Is(err, ErrIngestPlanChanged) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := StartIngest(root, meta, p.ID, o); err != nil {
		t.Errorf("the same approval again: %v", err)
	}
	if pkg, err := NextIngestPackage(root, meta, 0, 0, "claude"); err != nil || !strings.Contains(pkg.Text, "8 V") || strings.Contains(pkg.Text, "7 V") {
		t.Errorf("the approved plan is gone: %+v %v", pkg, err)
	}
}

// Lines that were selected from an older version do not cover the new one.
func TestCoverageSeparatesOldSelections(t *testing.T) {
	root, meta := ingestFixture(t, map[string]string{"a.md": "# JTF8540\nJTF8540 operating limit 4 V.\n", "b.md": "# Other\nJTF8540 needs 2 A.\n"})
	opts := IngestPlanOpts{Mode: IngestTopics, Subjects: []Subject{{Name: "JTF8540", Terms: []string{"JTF8540"}}}}
	approve(t, root, meta, opts)
	if _, err := NextIngestPackage(root, meta, 0, 0, ""); err != nil {
		t.Fatal(err)
	}
	writeSource(t, root, "a.md", "# JTF8540\nJTF8540 operating limit 8 V.\n")
	if _, err := NextIngestPackage(root, meta, 1, 0, ""); err != nil {
		t.Fatal(err)
	}
	rep, err := IngestCoverage(root, meta, []string{"."})
	if err != nil || len(rep.Sources) != 2 {
		t.Fatalf("%+v %v", rep, err)
	}
	a, b := rep.Sources[0], rep.Sources[1]
	if a.Subjects != 0 || a.OldSubjects != 1 || !strings.Contains(a.Next, "changed") || b.Subjects != 1 || b.OldSubjects != 0 {
		t.Errorf("a: %+v\nb: %+v", a, b)
	}
}

func TestApplyCompletesShortHash(t *testing.T) {
	root, meta := ingestFixture(t, map[string]string{"a.md": "Supply is 3.3 V.\n"})
	approve(t, root, meta, IngestPlanOpts{})
	p, err := NextIngestPackage(root, meta, 0, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(p.Text, "sha256:")
	sha, _, _ := strings.Cut(rest, "\n")
	apply := func(sha string) error {
		body := fmt.Sprintf(`{"schema_version":3,"target_rel_path":".brain/wiki/a.md","title":"A","kind":"topic","body":"Supply is 3.3 V.","evidence":[{"path":"a.md","line_start":1,"line_end":1,"sha256":%q,"excerpt":"Supply is 3.3 V"}]}`, sha)
		_, err := ApplyIngestBatch(root, []byte(body))
		return err
	}
	if err := apply("0123456789abcdef"); err == nil {
		t.Fatal("a wrong short hash was accepted")
	}
	if err := apply(sha[:8]); err == nil {
		t.Fatal("a very short hash was accepted")
	}
	if err := apply(sha); err != nil || len(sha) != shortSHA {
		t.Fatalf("short hash %q: %v", sha, err)
	}
	raw, _ := os.ReadFile(filepath.Join(root, ".brain", "wiki", "a.md"))
	if m := regexp.MustCompile(`sha256: ([0-9a-f]+)\n +excerpt`).FindSubmatch(raw); m == nil || len(m[1]) != 64 {
		t.Fatalf("the page must store the full hash:\n%s", raw)
	}
}

func TestEmptyPlanNeverHandsOutText(t *testing.T) {
	root, meta := ingestFixture(t, map[string]string{"manual.md": "# Blue actuator\nThe pressure is 5 V. Sentinel42.\n"})
	complete := IngestPlanOpts{Mode: IngestComplete, Targets: []string{"."}}
	topic := func(words ...string) IngestPlanOpts {
		return IngestPlanOpts{Mode: IngestTopics, Targets: []string{"."}, Subjects: []Subject{{Name: words[0], Terms: words}}}
	}
	preview := func(o IngestPlanOpts) IngestPlan {
		t.Helper()
		p, err := PreviewIngest(root, meta, o)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	rejected := func(name string, o IngestPlanOpts) {
		t.Helper()
		p := preview(o)
		if p.Packages != 0 || p.EstimatedTokens != 0 || p.Mode != o.Mode {
			t.Fatalf("%s: %+v", name, p)
		}
		if p.ID == preview(complete).ID {
			t.Errorf("%s has the id of a complete reading", name)
		}
		if _, err := StartIngest(root, meta, p.ID, o); !errors.Is(err, ErrIngestEmpty) {
			t.Errorf("%s was approved: %v", name, err)
		}
		if _, err := StartIngest(root, meta, p.ID, complete); err == nil {
			t.Errorf("%s: its id approved a complete reading", name)
		}
		if pkg, err := NextIngestPackage(root, meta, 0, 0, ""); pkg.Text != "" || err == nil {
			t.Errorf("%s: text was handed out: %q %v", name, pkg.Text, err)
		}
	}
	rejected("a topic that no document mentions", topic("NoMatch"))
	rejected("no subjects at all", IngestPlanOpts{Mode: IngestSubjects, Targets: []string{"."}})
	if _, err := PreviewIngest(root, meta, IngestPlanOpts{Targets: []string{"."}}); err == nil {
		t.Error("a plan without a mode was accepted")
	}

	approve(t, root, meta, topic("pressure"))
	readAll(t, root, meta, subjectTokens)
	p := preview(topic("pressure"))
	if len(p.UpToDate) != 1 {
		t.Errorf("an unchanged topic: %+v", p)
	}
	if _, err := StartIngest(root, meta, p.ID, topic("pressure")); !errors.Is(err, ErrIngestEmpty) {
		t.Errorf("an unchanged topic was approved: %v", err)
	}
	if pkg, err := NextIngestPackage(root, meta, 0, 0, ""); pkg.Text != "" || err != nil || !pkg.Done {
		t.Errorf("after the run: %+v %v", pkg, err)
	}

	// An empty plan leaves a waiting run alone.
	approve(t, root, meta, complete)
	first, err := NextIngestPackage(root, meta, 0, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	p = preview(topic("NoMatch"))
	if p.Unfinished == "" {
		t.Error("the preview does not mention the waiting run")
	}
	if _, err := StartIngest(root, meta, p.ID, topic("NoMatch")); !errors.Is(err, ErrIngestEmpty) {
		t.Error(err)
	}
	if again, err := NextIngestPackage(root, meta, 0, 0, ""); err != nil || again.Text != first.Text {
		t.Errorf("the waiting run changed: %v", err)
	}
}

func TestRepeatedApprovalKeepsTheLimit(t *testing.T) {
	root, meta := ingestFixture(t, map[string]string{"a.md": longManual(200)})
	o := IngestPlanOpts{Mode: IngestComplete, Targets: []string{"."}, Budget: 3000, Assistant: "claude"}
	p := approve(t, root, meta, o)
	if p.Spent != 0 {
		t.Fatalf("new plan: %+v", p)
	}
	first, err := NextIngestPackage(root, meta, 0, 0, "claude")
	if err != nil {
		t.Fatal(err)
	}
	again, err := StartIngest(root, meta, p.ID, o)
	if err != nil || again.Spent != first.Spent || again.Budget != 3000 {
		t.Fatalf("repeated approval: %+v %v", again, err)
	}
	if _, err := NextIngestPackage(root, meta, 0, 0, "claude"); !errors.Is(err, ErrIngestBudget) {
		t.Errorf("the limit started again: %v", err)
	}
	// Only a new preview can approve more, and it has another id.
	p2, err := PreviewIngest(root, meta, o)
	if err != nil || p2.ID == p.ID || p2.Unfinished == "" {
		t.Fatalf("new preview: %+v %v", p2, err)
	}
	if _, err := StartIngest(root, meta, p2.ID, o); err != nil {
		t.Fatal(err)
	}
	if got, err := NextIngestPackage(root, meta, 0, 0, "claude"); err != nil || got.Spent != first.Tokens {
		t.Errorf("after the new approval: spent %d, %v", got.Spent, err)
	}
	for _, other := range []string{"codex", ""} {
		if got, err := NextIngestPackage(root, meta, 0, 0, other); !errors.Is(err, ErrIngestAssistant) || got.Text != "" {
			t.Errorf("assistant %q continued the run of claude: %v", other, err)
		}
	}
}

func TestSmallestLimitStillWorks(t *testing.T) {
	root, meta := ingestFixture(t, map[string]string{"a.md": "# A\nOne short line with 5 V.\n", "b.md": longManual(300)})
	for _, tc := range []struct {
		budget int
		target string
		ok     bool
	}{{999, "a.md", false}, {1000, "a.md", false}, {MinIngestBudget - 1, "a.md", false}, {MinIngestBudget, "a.md", true}, {MinIngestBudget, "b.md", true}} {
		o := IngestPlanOpts{Mode: IngestComplete, Targets: []string{tc.target}, Budget: tc.budget}
		p, err := PreviewIngest(root, meta, o)
		if (err == nil) != tc.ok {
			t.Fatalf("limit %d: %v", tc.budget, err)
		}
		if !tc.ok {
			continue
		}
		if _, err := StartIngest(root, meta, p.ID, o); err != nil {
			t.Fatal(err)
		}
		if pkg, err := NextIngestPackage(root, meta, 0, 0, ""); err != nil || pkg.Text == "" || pkg.Spent > tc.budget {
			t.Errorf("%s with limit %d: %d tokens, %v", tc.target, tc.budget, pkg.Spent, err)
		}
	}
}
