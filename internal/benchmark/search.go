package benchmark

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/retrieval"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
)

// General requests that have nothing to do with a project.
var unrelated = []string{
	"Write a regular expression that matches valid email addresses.",
	"Explain the difference between TCP and UDP in simple terms.",
	"How do I undo the last git commit but keep the changes?",
	"Write a polite reply that declines a meeting invitation.",
	"Convert 72 degrees Fahrenheit to Celsius and show the steps.",
	"Write a JavaScript debounce function with a configurable delay.",
	"What is a binary search tree? Give a short example.",
	"Suggest five names for a small coffee shop near a university.",
	"Show how to read a CSV file line by line in Python.",
	"Write a CSS snippet that centers a div in both directions.",
	"Thanks, that looks good. Let's continue tomorrow.",
	"Make your previous answer shorter and use simpler words.",
	"İki tarih arasındaki gün farkını hesaplayan bir kod yaz.",
	"Bana hafta sonu için iki günlük bir gezi planı hazırla.",
	"Bu cümleyi daha resmi bir dille yeniden yaz: Yarın gelemem.",
	"Bir listedeki en büyük üç sayıyı nasıl bulurum?",
	"Which is better to learn first, Java or Python, and why?",
	"Write a bash one-liner that counts unique lines in a file.",
	"Explain the CAP theorem to a junior developer.",
	"Harika olmuş, ellerine sağlık. Şimdilik bu kadar.",
}

// Assistants usually read at most this many lines of a file at once.
const readLines = 2000

// KindResult counts how often the expected file was found for one kind.
type KindResult struct {
	Questions int `json:"questions"`
	Found     int `json:"right_file_found"`
	First     int `json:"right_file_first"`
}

// SearchReport is the result of the test without a model.
type SearchReport struct {
	Files          int                   `json:"files"`
	Kinds          map[string]KindResult `json:"kinds"`
	Unrelated      int                   `json:"unrelated_prompts"`
	UnrelatedHits  int                   `json:"unrelated_prompts_with_text"`
	MedianMS       float64               `json:"search_ms_median"`
	SlowestMS      float64               `json:"search_ms_max"`
	EvidenceTokens int                   `json:"evidence_tokens_median"`
	OpenFileTokens int                   `json:"open_file_tokens_median"`
	Missed         []Question            `json:"missed,omitempty"`
}

// Total sums all kinds.
func (r SearchReport) Total() KindResult {
	var t KindResult
	for _, k := range r.Kinds {
		t.Questions += k.Questions
		t.Found += k.Found
		t.First += k.First
	}
	return t
}

// Search asks every question the way the automatic hook does.
func Search(ctx context.Context, idx *index.Store, root string, cfg schema.Config, qs []Question) (SearchReport, error) {
	rep := SearchReport{Kinds: map[string]KindResult{}, Unrelated: len(unrelated)}
	var ms []float64
	var evidence, open []int
	ask := func(q string) (schema.RecallResultV2, error) {
		start := time.Now()
		res, err := retrieval.Search(ctx, idx, retrieval.SearchOpts{Query: q, Strict: true, IncludeEnvelope: true,
			BudgetTokens: cfg.TokenBudgetTurn, StrictFloor: cfg.StrictFloor, VerifyFreshness: true})
		ms = append(ms, float64(time.Since(start).Microseconds())/1000)
		return res, err
	}
	for _, q := range qs {
		res, err := ask(q.Text)
		if err != nil {
			return rep, err
		}
		k := rep.Kinds[q.Kind]
		k.Questions++
		at := slices.IndexFunc(res.Hits, func(h schema.RecallHitV2) bool { return h.Path == q.Path })
		if at >= 0 {
			k.Found++
			evidence = append(evidence, res.UsedTokens)
			if n, err := readTokens(root, q.Path); err == nil {
				open = append(open, n)
			}
		} else {
			rep.Missed = append(rep.Missed, q)
		}
		if at == 0 {
			k.First++
		}
		rep.Kinds[q.Kind] = k
	}
	for _, q := range unrelated {
		if !retrieval.HasStrictSignal(q) {
			continue
		}
		res, err := ask(q)
		if err != nil {
			return rep, err
		}
		if len(res.Hits) > 0 {
			rep.UnrelatedHits++
		}
	}
	rep.MedianMS, rep.EvidenceTokens, rep.OpenFileTokens = median(ms), median(evidence), median(open)
	if len(ms) > 0 {
		rep.SlowestMS = slices.Max(ms)
	}
	return rep, nil
}

// readTokens estimates what it costs to open a file from the start.
func readTokens(root, rel string) (int, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return 0, err
	}
	defer r.Close()
	f, err := r.Open(filepath.FromSlash(rel))
	if err != nil {
		return 0, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 4<<20))
	if err != nil {
		return 0, err
	}
	if len(b) == 0 {
		return 0, errors.New("empty file")
	}
	if lines := bytes.SplitAfterN(b, []byte("\n"), readLines+1); len(lines) > readLines {
		b = b[:len(b)-len(lines[readLines])]
	}
	return retrieval.EstimateTokens(string(b)), nil
}

func median[T int | float64](v []T) T {
	if len(v) == 0 {
		return 0
	}
	s := slices.Clone(v)
	slices.Sort(s)
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}
