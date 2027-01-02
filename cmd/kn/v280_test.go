package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ilkerkarakaya/keepneuro/internal/adapter"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func (p cliProject) hook(prompt string) string {
	p.t.Helper()
	in, err := json.Marshal(map[string]string{"session_id": "s", "turn_id": "t", "prompt": prompt, "cwd": p.root})
	if err != nil {
		p.t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	// A hook says nothing when it needs longer than 250 ms, as on a busy machine.
	for try := 0; out.Len() == 0 && try < 10; try++ {
		if rc := run([]string{"hook", "claude", "UserPromptSubmit", "--root", p.root}, bytes.NewReader(in), &out, &stderr); rc != 0 {
			p.t.Fatalf("hook: %d %s", rc, stderr.String())
		}
	}
	return out.String()
}

func (p cliProject) recall(query string) schema.RecallResultV2 {
	p.t.Helper()
	var r schema.RecallResultV2
	if err := json.Unmarshal([]byte(p.command(0, "recall", "--strict", "--json", query)), &r); err != nil {
		p.t.Fatal(err)
	}
	return r
}

func (p cliProject) mcpRecall(query string) string {
	p.t.Helper()
	server, client := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(p.t.Context())
	done := make(chan error, 1)
	go func() { done <- adapter.ServeMCPWithOpts(ctx, p.root, false, server) }()
	defer func() { cancel(); <-done }()
	s, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, client, nil)
	if err != nil {
		p.t.Fatal(err)
	}
	defer s.Close()
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "kn_recall", Arguments: map[string]any{"query": query}})
	if err != nil {
		p.t.Fatal(err)
	}
	text, ok := res.Content[0].(*mcp.TextContent)
	if !ok || res.IsError {
		p.t.Fatalf("mcp: %+v", res)
	}
	return text.Text
}

// A note can cite a correct quote and draw a wrong value from it. Such a value
// must not reach an assistant as verified, on any way.
func TestWrongValueFromACorrectQuoteIsNotVerified(t *testing.T) {
	const question = "JTF8540 actuator operating voltage measurement safety review"
	for name, tc := range map[string]struct {
		source, value string
		right         bool
		above         string // in the source, but not in the quote
		claim         string // instead of "The JTF8540 actuator operating voltage is VALUE."
	}{
		"not in the quote":          {"The JTF8540 actuator operating voltage is 3.3 V.", "9000 V", false, "", ""},
		"damage limit in the title": {"The JTF8540 actuator operating voltage rating is 9 V.", "9 V", false, "## Absolute Maximum Ratings\n", ""},
		"damage limit":              {"The JTF8540 actuator operating voltage is 3.3 V. Absolute maximum is 9 V.", "9 V", false, "", ""},
		"minutes":                   {"The JTF8540 actuator operating voltage is 3.3 V after 9 minutes.", "9 V", false, "", ""},
		"another part":              {"The JTF8540 actuator operating voltage is 3.3 V. The JTF8541 uses 9 V.", "9 V", false, "", ""},
		"another sign":              {"The JTF8540 actuator operating voltage is -9 V.", "9 V", false, "", ""},
		"another property":          {"The JTF8540 actuator input voltage is 9 V.", "9 V", false, "", "The JTF8540 actuator output voltage is 9 V."},
		"typical, not maximum":      {"The JTF8540 actuator typical operating voltage is 3.3 V.", "3.3 V", false, "", "The JTF8540 actuator maximum operating voltage is 3.3 V."},
		"another condition":         {"The JTF8540 actuator operating voltage is 3.3 V at 25 °C. The JTF8540 actuator operating voltage is 2.8 V at 85 °C.", "3.3 V", false, "", "The JTF8540 actuator operating voltage is 3.3 V at 85 °C."},
		"longer part number":        {"The JTF85400 actuator operating voltage is 9 V.", "9 V", false, "", ""},
		"forbidden value":           {"The JTF8540 actuator operating voltage must not be 9 V.", "9 V", false, "", ""},
		"next to an estimate":       {"The JTF8540 actuator operating voltage is 3.3 V.", "97 V", false, "", "The JTF8540 actuator operating voltage is 97 V. Estimated power is 5 W."},
		"Turkish":                   {"JTF8540 actuator operating voltage: giriş gerilimi 9 V olarak ölçüldü.", "9 V", false, "", "JTF8540 actuator çıkış gerilimi 9 V olarak ölçüldü."},
		"right, same condition":     {"The JTF8540 actuator operating voltage is 3.3 V at 25 °C. The JTF8540 actuator operating voltage is 2.8 V at 85 °C.", "2.8 V", true, "", "The JTF8540 actuator operating voltage is 2.8 V at 85 °C."},
		"right, maximum of a table": {"| Part | Parameter | Min | Typ | Max | Unit |\n| --- | --- | --- | --- | --- | --- |\n| JTF8540 | Actuator operating voltage | 2 | 3 | 4 | V |", "4 V", true, "", "The JTF8540 actuator maximum operating voltage is 4 V."},
		"right":                     {"The JTF8540 actuator operating voltage is 3.3 V.", "3.3 V", true, "", ""},
		"right, converted":          {"The JTF8540 actuator operating voltage is 3.3 V.", "3300 mV", true, "", ""},
		"right, from a table":       {"| Part | Parameter | Typ | Unit |\n| --- | --- | --- | --- |\n| JTF8540 | Actuator operating voltage | 3.3 | V |", "3.3 V", true, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			p := reviewProject(t)
			source := "# JTF8540 calibration\n" + tc.above + tc.source + "\n"
			start := 2 + strings.Count(tc.above, "\n")
			p.write("docs/actuator.md", source)
			for i, word := range []string{"kitchen", "garden", "library", "holiday", "invoice", "bicycle"} {
				p.write(fmt.Sprintf("docs/other%d.md", i), "# About the "+word+"\n\nA text about the "+word+" and its colours.\n")
			}
			p.command(0, "init", "--harness", "claude", "--project-hooks")
			sha, _, _ := workspace.HashEvidenceBytes("docs/actuator.md", []byte(source))
			claim := "The JTF8540 actuator operating voltage is " + tc.value + "."
			if tc.claim != "" {
				claim = tc.claim
			}
			end := strings.Count(source, "\n")
			batch, err := json.Marshal(map[string]any{"schema_version": 3, "target_rel_path": ".brain/wiki/review.md", "title": "JTF8540 safety review", "kind": "finding", "body": claim,
				"evidence": []any{map[string]any{"path": "docs/actuator.md", "sha256": sha, "line_start": start, "line_end": end, "excerpt": tc.source}}})
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(t.TempDir(), "batch.json")
			if err := os.WriteFile(file, batch, 0o600); err != nil {
				t.Fatal(err)
			}
			var out, warnings bytes.Buffer
			if rc := run([]string{"ingest", "--apply", file, "--root", p.root}, nil, &out, &warnings); rc != 0 {
				t.Fatalf("apply: %d %s", rc, warnings.String())
			}
			// The same page without a quote, as someone writes it by hand.
			p.write(".brain/wiki/byhand.md", fmt.Sprintf("---\ntitle: JTF8540 review by hand\nevidence:\n    - path: docs/actuator.md\n      line_start: %d\n      line_end: %d\n      sha256: %s\n---\n\n# JTF8540 review by hand\n\n%s\n", start, end, sha, claim))
			p.command(0, "sync")
			if strings.Contains(warnings.String(), tc.value) == tc.right {
				t.Errorf("warning on apply: %q", warnings.String())
			}
			if check := p.command(0, "check"); strings.Contains(check, "review.md") == tc.right || strings.Contains(check, "byhand.md") == tc.right {
				t.Errorf("kn check:\n%s", check)
			}
			pages := 0
			for _, h := range p.recall(question).Hits {
				if strings.HasPrefix(h.Path, ".brain/wiki/") && strings.Contains(h.Snippet, claim) {
					pages++
					if h.Verified != tc.right || (len(h.UnsupportedValues) == 0) != tc.right {
						t.Errorf("recall: %s verified=%v unsupported=%v", h.Path, h.Verified, h.UnsupportedValues)
					}
				}
			}
			if pages == 0 {
				t.Error("recall does not return the page")
			}
			answer := p.mcpRecall(question)
			if !strings.Contains(answer, "docs/actuator.md") || strings.Contains(answer, `"unsupported_values"`) == tc.right {
				t.Errorf("mcp: %s", answer)
			}
			text := p.hook(question)
			if strings.Contains(text, claim) != tc.right {
				t.Errorf("the hook delivers the claim: %s", text)
			}
			if !tc.right && !strings.Contains(text, "docs/actuator.md") {
				t.Errorf("the hook does not deliver the source instead: %s", text)
			}
		})
	}
}

// The map shows files, ignore rules and citations as they are now.
func TestMapForgetsOutdatedEvidence(t *testing.T) {
	p := reviewProject(t)
	source := "# JTF8540 calibration\nThe JTF8540 actuator voltage is 3.3 V.\n"
	p.write("docs/actuator.md", source)
	p.write("docs/other.md", "# JTF8540 trials\nJTF8540 history.\n")
	p.write("docs/third.md", "# JTF8540 order\nJTF8540 price.\n")
	p.command(0, "init", "--harness", "none")
	sha, _, _ := workspace.HashEvidenceBytes("docs/actuator.md", []byte(source))
	note := ".brain/wiki/review.md"
	p.write(note, "---\ntitle: Review\nevidence:\n    - path: docs/actuator.md\n      line_start: 2\n      line_end: 2\n      sha256: "+sha+"\n      excerpt: voltage is 3.3 V\n---\n\n# Review\n\nIt runs on 3.3 V.\n")
	coverage := func() string { return p.command(0, "ingest", "--coverage", "docs") }
	if got := p.command(0, "map", "path", note, "docs/actuator.md"); !strings.Contains(got, "cites docs/actuator.md L2") {
		t.Fatalf("current citation: %s", got)
	}
	if got := coverage(); !strings.Contains(got, "cited by 1 note(s)") {
		t.Errorf("coverage: %s", got)
	}

	p.write("docs/actuator.md", "# JTF8540 update\nThe JTF8540 actuator runs on 4 V.\n") // no sync
	if got := p.command(0, "map", "path", note, "docs/actuator.md"); !strings.Contains(got, "No connection found") {
		t.Errorf("an outdated citation is a path: %s", got)
	}
	if got := p.command(0, "map", "explain", "docs/actuator.md"); !strings.Contains(got, "Notes that cite an older version:\n- "+note) || strings.Contains(got, "Cited by notes") || !strings.Contains(got, "runs on 4 V") {
		t.Errorf("explain after a change: %s", got)
	}
	if got := coverage(); !strings.Contains(got, "cited by 0 note(s), 1 note(s) cite an older version") {
		t.Errorf("coverage after a change: %s", got)
	}
	if got := p.command(0, "check"); !strings.Contains(got, "written from an older version of: docs/actuator.md") {
		t.Errorf("kn check does not mention the change: %s", got)
	}
	if got := p.command(0, "ingest"); !strings.Contains(got, "Cites a document that has changed since: "+note) {
		t.Errorf("kn ingest does not mention the change: %s", got)
	}

	p.write(".gitignore", "docs/actuator.md\n") // no sync
	var out, stderr bytes.Buffer
	if rc := run([]string{"map", "explain", "docs/actuator.md", "--root", p.root}, nil, &out, &stderr); rc != 1 || strings.Contains(out.String(), "actuator") {
		t.Errorf("an ignored file is still in the map: %d %s", rc, out.String())
	}
	if got := p.command(0, "map", "explain", "JTF8540"); strings.Contains(got, "actuator.md") {
		t.Errorf("an ignored file is still listed: %s", got)
	}
	p.command(0, "ingest")
	cards := 0
	err := filepath.WalkDir(filepath.Join(p.root, ".brain", "_kn_map"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		cards++
		if strings.Contains(string(raw), "actuator.md") {
			t.Errorf("%s names an ignored file", path)
		}
		return err
	})
	if err != nil || cards == 0 {
		t.Errorf("cards: %d %v", cards, err)
	}
}

// A document above 4 MiB is in the index, so a note about it must be found,
// and kn status must not call its evidence incomplete.
func TestNoteAboutALargeDocument(t *testing.T) {
	p := reviewProject(t)
	p.write("docs/large.txt", "The obsidianite evictor allows 3 segments.\n"+strings.Repeat(strings.Repeat("-", 99)+"\n", 50_000))
	for i, word := range []string{"kitchen", "garden", "library", "holiday", "invoice", "bicycle"} {
		p.write(fmt.Sprintf("docs/other%d.md", i), "# About the "+word+"\n\nA text about the "+word+" and its colours.\n")
	}
	p.command(0, "init", "--harness", "claude", "--project-hooks")
	p.command(0, "remember", "The obsidianite evictor quarantines three segments.", "--kind", "decision", "--evidence", "docs/large.txt")
	if s := p.command(0, "status"); strings.Contains(s, "evidence_incomplete") {
		t.Errorf("status:\n%s", s)
	}
	const question = "How many segments does the obsidianite evictor quarantine?"
	hits := p.recall(question).Hits
	if len(hits) == 0 || !hits[0].Verified || !strings.Contains(p.hook(question), "quarantines three segments") {
		t.Errorf("the note is not delivered: %+v", hits)
	}
}

// The size of a source must not decide whether a wrong value is noticed.
func TestLimitsTitleCountsInLargeSources(t *testing.T) {
	const question = "JTF8540 actuator operating voltage measurement safety review"
	const quote, claim = "The JTF8540 actuator operating voltage rating is 9 V.", "The JTF8540 actuator operating voltage is 9 V."
	for _, tc := range []struct {
		size  int
		title string
		right bool
	}{
		{4 << 20, "Absolute Maximum Ratings", false},
		{4<<20 + 1, "Absolute Maximum Ratings", false},
		{5 << 20, "Limiting values", false},
		{5 << 20, "Recommended Operating Conditions", true},
	} {
		t.Run(fmt.Sprint(tc.size, tc.title), func(t *testing.T) {
			p := reviewProject(t)
			text := "# JTF8540 calibration\n## " + tc.title + "\n" + quote + "\n\n## Appendix\n"
			text += strings.Repeat(strings.Repeat("-", 99)+"\n", tc.size/100)
			text = text[:tc.size]
			p.write("docs/actuator.md", text)
			for _, word := range []string{"garden", "home", "kitchen", "library", "bicycle", "holiday"} {
				p.write("docs/"+word+".md", "# Background "+word+"\n\nA text about the "+word+" and its colours.\n")
			}
			p.command(0, "init", "--harness", "claude", "--project-hooks")
			sha, _, _ := workspace.HashEvidenceBytes("docs/actuator.md", []byte(text))
			batch, err := json.Marshal(map[string]any{"schema_version": 3, "target_rel_path": ".brain/wiki/review.md", "title": "JTF8540 safety review", "kind": "finding", "body": claim,
				"evidence": []any{map[string]any{"path": "docs/actuator.md", "sha256": sha, "line_start": 3, "line_end": 3, "excerpt": quote}}})
			if err != nil {
				t.Fatal(err)
			}
			p.write("batch.json", string(batch))
			p.command(0, "ingest", "--apply", filepath.Join(p.root, "batch.json"))
			found := false
			for _, h := range p.recall(question).Hits {
				if h.Path == ".brain/wiki/review.md" {
					if found = true; h.Verified != tc.right {
						t.Errorf("verified=%v", h.Verified)
					}
				}
			}
			if !found {
				t.Error("the note was not found")
			}
			// With the race detector a hook has no time for such a file and says nothing.
			if out := p.hook(question); out != "" && (!strings.Contains(out, "docs/actuator.md") || strings.Contains(out, claim) != tc.right) {
				t.Errorf("hook:\n%s", out)
			}
		})
	}
}
