// Package benchmark lets users measure KeepNeuro on their own project. The
// search test uses no model. The live test runs the user's own assistant.
package benchmark

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path"
	"sort"
	"strings"
	"unicode"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/lazy"
	"github.com/ilkerkarakaya/keepneuro/internal/retrieval"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
)

// Kinds of generated questions.
const (
	KindSymbol = "symbol"
	KindTitle  = "title"
	KindText   = "text"
)

// Question asks for something that only one file of the project contains.
type Question struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
	Path string `json:"expected_path"`
}

// Assistants can be batch files on Windows, where the shell reads characters
// such as & and % even inside quotes. Questions therefore contain only these.
var (
	safeRe  = lazy.Regexp(`^[\p{L}\p{N} _.,:/()-]+$`)
	identRe = lazy.Regexp(`^[A-Za-z_][A-Za-z0-9_]{5,59}$`)
	wordRe  = lazy.Regexp(`\p{L}{5,}`)
)

// Questions builds up to perKind questions of each kind. The same index gives
// the same questions. They are chosen before any search is run.
func Questions(ctx context.Context, idx *index.Store, perKind int) ([]Question, error) {
	var symbols, titles, texts []Question
	rows, err := idx.DB().QueryContext(ctx, `SELECT name, MIN(file_path) FROM symbols
		WHERE kind NOT IN ('import', 'env') GROUP BY name COLLATE NOCASE HAVING COUNT(*) = 1`)
	if err != nil {
		return nil, fmt.Errorf("list symbols: %w", err)
	}
	for rows.Next() {
		var name, file string
		if err := rows.Scan(&name, &file); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if identRe().MatchString(name) && !skipFile(file) {
			symbols = append(symbols, Question{KindSymbol, "Where is " + name + " defined and what is it for?", file})
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = idx.DB().QueryContext(ctx, `SELECT p.file_path, p.heading, p.body FROM passages p JOIN files f ON f.path = p.file_path
		WHERE p.derived = 0 AND f.kind = 'markdown'`)
	if err != nil {
		return nil, fmt.Errorf("list sections: %w", err)
	}
	defer rows.Close()
	titleFiles := map[string]map[string]bool{}
	for rows.Next() {
		var file, heading, body string
		if err := rows.Scan(&file, &heading, &body); err != nil {
			return nil, err
		}
		if skipFile(file) {
			continue
		}
		if i := strings.LastIndex(heading, " > "); i >= 0 {
			heading = heading[i+3:]
		}
		if t := cleanTitle(heading); t != "" {
			if titleFiles[t] == nil {
				titleFiles[t] = map[string]bool{}
			}
			titleFiles[t][file] = true
		}
		for _, line := range strings.Split(body, "\n") {
			if q := textQuestion(line); q != "" {
				texts = append(texts, Question{KindText, q, file})
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for t, files := range titleFiles {
		if len(files) == 1 {
			for file := range files {
				titles = append(titles, Question{KindTitle, "What does this project say about " + t + "?", file})
			}
		}
	}
	return append(append(pick(symbols, perKind), pick(titles, perKind)...), pick(texts, perKind)...), nil
}

// ForLive returns n questions, alternating between symbols and section titles.
// Word lists are left out, because nobody asks an assistant that way.
func ForLive(all []Question, n int) []Question {
	var byKind [2][]Question
	for _, q := range all {
		switch q.Kind {
		case KindSymbol:
			byKind[0] = append(byKind[0], q)
		case KindTitle:
			byKind[1] = append(byKind[1], q)
		}
	}
	var out []Question
	for i := 0; len(out) < n && i < len(all); i++ {
		for k := range byKind {
			if i < len(byKind[k]) && len(out) < n {
				out = append(out, byKind[k][i])
			}
		}
	}
	return out
}

func skipFile(file string) bool {
	low := strings.ToLower(path.Base(file))
	return schema.IsAnyBrainPath(file) || retrieval.IsTestPath(file) || strings.HasPrefix(low, "changelog") || strings.HasPrefix(low, "license")
}

func cleanTitle(heading string) string {
	t := strings.TrimSpace(strings.NewReplacer("*", "", "`", "", "#", "").Replace(heading))
	t = strings.TrimSpace(strings.TrimLeftFunc(t, func(r rune) bool { return !unicode.IsLetter(r) }))
	if len(t) < 10 || len(t) > 80 || !safeRe().MatchString(t) || len(strings.Fields(t)) < 2 {
		return ""
	}
	return strings.TrimRight(t, " .,:")
}

// textQuestion asks with some words of a sentence, in their original order.
func textQuestion(line string) string {
	if strings.ContainsAny(line, "|`<{") || strings.HasPrefix(strings.TrimSpace(line), "#") {
		return ""
	}
	seen := map[string]bool{}
	var words []string
	for _, w := range wordRe().FindAllString(line, -1) {
		if low := strings.ToLower(w); !seen[low] {
			seen[low] = true
			words = append(words, w)
		}
	}
	if len(words) < 7 {
		return ""
	}
	var used []string
	for i := 0; i < len(words) && len(used) < 5; i += max(1, len(words)/5) {
		used = append(used, words[i])
	}
	return "What do we know about " + strings.Join(used, " ") + "?"
}

// pick takes n questions in an order that depends only on their text.
func pick(qs []Question, n int) []Question {
	key := func(q Question) string { h := sha256.Sum256([]byte(q.Text + "\x00" + q.Path)); return string(h[:]) }
	sort.Slice(qs, func(i, j int) bool { return key(qs[i]) < key(qs[j]) })
	return qs[:min(n, len(qs))]
}
