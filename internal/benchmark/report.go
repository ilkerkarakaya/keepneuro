package benchmark

import (
	"fmt"
	"io"
	"strings"
)

// WriteSearch prints the result of the test without a model.
func WriteSearch(w io.Writer, r SearchReport) {
	t := r.Total()
	if t.Questions == 0 {
		fmt.Fprintln(w, "This project has too few unique symbols, section titles or sentences to build questions.")
		return
	}
	fmt.Fprintf(w, "Search test, no model used (%d files, %d questions built from this project)\n\n", r.Files, t.Questions)
	row := func(k, v string) { fmt.Fprintf(w, "  %-34s %s\n", k, v) }
	row("Right file found", fmt.Sprintf("%d of %d", t.Found, t.Questions))
	for _, k := range []struct{ id, label string }{{KindSymbol, "names of functions and types"}, {KindTitle, "section titles"}, {KindText, "words from a sentence"}} {
		if v := r.Kinds[k.id]; v.Questions > 0 {
			row("  "+k.label, fmt.Sprintf("%d of %d", v.Found, v.Questions))
		}
	}
	row("Unrelated prompts left alone", fmt.Sprintf("%d of %d", r.Unrelated-r.UnrelatedHits, r.Unrelated))
	row("Search time, median / slowest", fmt.Sprintf("%.0f / %.0f ms", r.MedianMS, r.SlowestMS))
	if t.Found > 0 {
		row("Text sent to the assistant", fmt.Sprintf("about %s tokens per question", thousands(r.EvidenceTokens)))
		row("Opening the same file instead", fmt.Sprintf("about %s tokens per question", thousands(r.OpenFileTokens)))
	}
	fmt.Fprintln(w, "\nToken numbers are estimates. An assistant may open several files or only part of one.")
}

// WriteLive prints the comparison of the setups.
func WriteLive(w io.Writer, a Assistant, ss []Session, setups []string) {
	complete := completeQuestions(ss, len(setups))
	noun := "questions"
	if len(complete) == 1 {
		noun = "question"
	}
	fmt.Fprintf(w, "\nLive test with %s, %d %s answered in every setup\n\n", a.Name, len(complete), noun)
	if len(complete) == 0 {
		fmt.Fprintln(w, "  No question was answered in every setup, so there is nothing to compare.")
	} else {
		sums := make([]Session, len(setups))
		right := make([]int, len(setups))
		for i, setup := range setups {
			for _, s := range ss {
				if s.Setup == setup && complete[s.Question] {
					sums[i].Tokens += s.Tokens
					sums[i].Seconds += s.Seconds
					sums[i].ToolCalls += s.ToolCalls
					if s.RightSource {
						right[i]++
					}
				}
			}
		}
		line := func(label string, cell func(i int) string) {
			fmt.Fprintf(w, "  %-22s", label)
			for i := range setups {
				fmt.Fprintf(w, "%18s", cell(i))
			}
			fmt.Fprintln(w)
		}
		line("", func(i int) string { return setups[i] })
		line("Tokens", func(i int) string { return thousands(sums[i].Tokens) })
		line("Time", func(i int) string { return fmt.Sprintf("%.0f s", sums[i].Seconds) })
		line("Files opened, searches", func(i int) string { return fmt.Sprint(sums[i].ToolCalls) })
		line("Named the right file", func(i int) string { return fmt.Sprintf("%d of %d", right[i], len(complete)) })
		for i, setup := range setups {
			if setup == WithKeepNeuro || sums[i].Tokens == 0 {
				continue
			}
			d := float64(sums[0].Tokens)/float64(sums[i].Tokens)*100 - 100
			word := "fewer"
			if d > 0 {
				word = "more"
			}
			fmt.Fprintf(w, "\n  KeepNeuro used %.0f%% %s tokens than %q.", max(d, -d), word, setup)
		}
		fmt.Fprintln(w)
	}
	evidence, asked := 0, 0
	for _, s := range ss {
		if s.Error != "" {
			fmt.Fprintf(w, "  Question %d, %s: %s\n", s.Question, s.Setup, s.Error)
		}
		if s.Setup == WithKeepNeuro {
			asked++
			if s.Evidence {
				evidence++
			}
		}
	}
	if evidence == 0 && asked > 0 {
		fmt.Fprintf(w, "\n  KeepNeuro added no text to any question. If this is unexpected, check `kn install --status`.\n")
	}
	for _, setup := range setups {
		if setup == BuiltInMemory {
			fmt.Fprintf(w, "\n%q is what the assistant has already saved about this project. It can be empty.", setup)
		}
	}
	fmt.Fprintf(w, "\nThis is a small sample and results vary between runs. Larger tests: https://github.com/ilkerkarakaya/keepneuro/blob/main/docs/BENCHMARKS.md\n")
}

// completeQuestions returns the questions that every setup answered.
func completeQuestions(ss []Session, setups int) map[int]bool {
	n := map[int]int{}
	for _, s := range ss {
		if s.Error == "" {
			n[s.Question]++
		}
	}
	out := map[int]bool{}
	for q, c := range n {
		if c == setups {
			out[q] = true
		}
	}
	return out
}

func thousands(n int) string {
	s := fmt.Sprint(n)
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return b.String()
}
