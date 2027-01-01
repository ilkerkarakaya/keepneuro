package consistency

import (
	"fmt"
	"strings"
	"testing"
)

func focusFixture(t *testing.T) (root, meta string, opts IngestPlanOpts) {
	filler := strings.Repeat("Nothing about parts stands in this long paragraph of the handbook.\n", 5)
	var handbook strings.Builder
	for i := range 300 {
		fmt.Fprintf(&handbook, "General remark number %d of the handbook about office life.\n", i)
	}
	root, meta = ingestFixture(t, map[string]string{
		"docs/LM5164.md": "# LM5164 converter\n\n" + filler + "\n| Parameter | Min | Max | Unit |\n| --- | --- | --- | --- |\n| Input voltage | 6 | 100 | V |\n| Output current | 0 | 1 | A |\n\nThe absolute maximum of the EN pin is 100 V.\n",
		"docs/board.md":  "# Board\n\n" + filler + "The LM5164 input voltage is 48 V here.\nOrder code LM5164DDAR.\n" + filler,
		"docs/office.md": "# Office\n\n" + handbook.String(),
	})
	return root, meta, IngestPlanOpts{Mode: IngestSubjects, Targets: []string{"."}, Subjects: []Subject{{Name: "LM5164", Terms: []string{"LM5164"}}}}
}

func TestFocusedRunSelectsAcrossDocuments(t *testing.T) {
	root, meta, opts := focusFixture(t)
	plan := approve(t, root, meta, opts)
	if plan.Packages != 1 || plan.CompleteTokens < 4*plan.EstimatedTokens || len(plan.Subjects) != 1 {
		t.Fatalf("plan: %+v", plan)
	}
	texts, spent := readAll(t, root, meta, subjectTokens)
	if len(texts) != 1 || spent != plan.EstimatedTokens {
		t.Fatalf("%d packages, spent %d, estimated %d", len(texts), spent, plan.EstimatedTokens)
	}
	for _, want := range []string{"Subject: LM5164", "== docs/LM5164.md sha256:", "== docs/board.md sha256:", "| Input voltage | 6 | 100 | V |",
		"| Parameter | Min | Max | Unit |", "absolute maximum of the EN pin", "input voltage is 48 V here", "Ask kn recall"} {
		if !strings.Contains(texts[0], want) {
			t.Errorf("no %q in:\n%s", want, texts[0])
		}
	}
	if strings.Contains(texts[0], "office life") {
		t.Error("text without the subject was selected")
	}
	cov, err := IngestCoverage(root, meta, []string{"."})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range cov.Sources {
		if s.ReceivedLines != 0 {
			t.Errorf("selected lines count as a complete reading: %+v", s)
		}
		if want := s.Path != "docs/office.md"; (s.Subjects == 1) != want {
			t.Errorf("subjects of %s: %d", s.Path, s.Subjects)
		}
	}
}

func TestNewDocumentMakesSubjectDueAgain(t *testing.T) {
	root, meta, opts := focusFixture(t)
	approve(t, root, meta, opts)
	readAll(t, root, meta, subjectTokens)
	writeSource(t, root, ".brain/wiki/lm5164.md", "---\ntitle: Converter\nevidence:\n    - path: docs/LM5164.md\n---\n\nThe LM5164 accepts 100 V.\n")
	preview := func() IngestPlan {
		t.Helper()
		p, err := PreviewIngest(root, meta, opts)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := preview(); p.Packages != 0 || len(p.UpToDate) != 1 {
		t.Fatalf("nothing changed: %+v", p)
	}
	writeSource(t, root, "docs/lunch.md", "# Lunch\n\nSoup costs 5 V of nothing.\n")
	if p := preview(); p.Packages != 0 {
		t.Fatalf("an unrelated document hands the text out again: %+v", p)
	}
	// The old documents stay the same. Only a correction from the maker is new.
	writeSource(t, root, "docs/errata.md", "# Errata\n\nThe LM5164 input voltage is 80 V at most.\n")
	p := preview()
	if p.Packages != 1 || len(p.Review) != 1 || !strings.Contains(p.Review[0], "1 new") || !strings.Contains(p.Review[0], ".brain/wiki/lm5164.md") {
		t.Fatalf("a new document about the subject: %+v", p)
	}
	approve(t, root, meta, opts)
	texts, _ := readAll(t, root, meta, subjectTokens)
	if !strings.Contains(texts[0], "Possible disagreements") || !strings.Contains(texts[0], "input voltage: 48 V in docs/board.md L8, 80 V in docs/errata.md L3") {
		t.Errorf("the different values are not pointed out:\n%s", texts[0])
	}
}

func TestFocusedRunStaysInItsShare(t *testing.T) {
	files := map[string]string{}
	var subjects []Subject
	for s := range 12 {
		name := fmt.Sprintf("PART%d00", s+1)
		subjects = append(subjects, Subject{Name: name, Terms: []string{name}})
		for d := range 3 {
			var b strings.Builder
			fmt.Fprintf(&b, "# Report %d on %s\n\n", d, name)
			for i := range 400 {
				fmt.Fprintf(&b, "Sample %d of %s reads %d.%d V at %d mA.\n", i, name, i, d, i*3+d)
			}
			files[fmt.Sprintf("docs/%s-%d.md", name, d)] = b.String()
		}
	}
	root, meta := ingestFixture(t, files)
	p, err := PreviewIngest(root, meta, IngestPlanOpts{Mode: IngestSubjects, Targets: []string{"."}, Subjects: subjects})
	if err != nil {
		t.Fatal(err)
	}
	if p.EstimatedTokens > p.CompleteTokens/4 || len(p.Subjects)+len(p.NotCovered) != 12 || len(p.Subjects) < 3 {
		t.Errorf("focused %d of %d tokens, subjects %d, left out %d", p.EstimatedTokens, p.CompleteTokens, len(p.Subjects), len(p.NotCovered))
	}
	small, err := PreviewIngest(root, meta, IngestPlanOpts{Mode: IngestSubjects, Targets: []string{"."}, Subjects: subjects, Budget: 9000})
	if err != nil || small.EstimatedTokens > 9000 || len(small.NotCovered) <= len(p.NotCovered) {
		t.Errorf("limit 9000: %+v %v", small, err)
	}
}

func TestLostSubjectIsReported(t *testing.T) {
	root, meta, opts := focusFixture(t)
	approve(t, root, meta, opts)
	readAll(t, root, meta, subjectTokens)
	writeSource(t, root, "docs/LM5164.md", "# Revised\n\nNo part is named here.\n")
	writeSource(t, root, "docs/board.md", "# Revised\n\nNo part is named here.\n")
	for name, o := range map[string]IngestPlanOpts{
		"named by the user":  {Mode: IngestTopics, Targets: []string{"."}, Subjects: opts.Subjects},
		"no longer proposed": {Mode: IngestSubjects, Targets: []string{"."}},
	} {
		if name == "no longer proposed" {
			writeSource(t, root, ".brain/wiki/lm5164.md", "---\ntitle: Converter\n---\n\nThe LM5164 accepts 100 V.\n")
		}
		p, err := PreviewIngest(root, meta, o)
		if err != nil {
			t.Fatal(err)
		}
		if p.Packages != 0 || len(p.Lost) != 1 {
			t.Errorf("%s: %+v", name, p)
		}
	}
}

func TestDigestPutsLimitsOfTheOwnDocumentFirst(t *testing.T) {
	d := NewDigest([]IngestSource{
		{SourcePath: "board.md", SourceSHA: "1", Chunks: []IngestChunk{{Heading: "Board", LineStart: 1, LineEnd: 3, Text: "# Board\n\nThe LM5164 supply voltage is 48 V here."}}},
		{SourcePath: "LM5164.md", SourceSHA: "2", Chunks: []IngestChunk{{Heading: "LM5164", LineStart: 1, LineEnd: 9,
			Text: "# LM5164\n\nMeasured at 24 V, 12 V, 5 V, 3 A, 2 A and 1 A.\n\n## Absolute Maximum Ratings\n| Pin | Value | Unit |\n| --- | --- | --- |\n| VIN | 100 | V |\n│ LM5164 │"}}},
		{SourcePath: "errata.md", SourceSHA: "3", Chunks: []IngestChunk{{Heading: "Errata", LineStart: 1, LineEnd: 3, Text: "# Errata\n\nThe LM5164 supply voltage is 80 V at most."}}},
	})
	lines, different := d.Subject(Subject{Name: "LM5164", Terms: []string{"LM5164"}}, 700)
	var got []string
	for _, l := range lines {
		got = append(got, l.Path+" "+l.Place+": "+l.Text)
	}
	all := strings.Join(got, "\n")
	if limit, other := strings.Index(all, "LM5164.md L8: | VIN | 100 | V |"), strings.Index(all, "board.md L3:"); limit < 0 || other < limit {
		t.Errorf("the limits of the own document are not first:\n%s", all)
	}
	if strings.Contains(all, "│") {
		t.Errorf("a drawn box is no fact:\n%s", all)
	}
	if len(different) != 1 || different[0] != "supply voltage: 48 V in board.md L3, 80 V in errata.md L3" {
		t.Errorf("different values: %q", different)
	}
}
