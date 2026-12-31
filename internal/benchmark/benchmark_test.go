package benchmark

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func TestMain(m *testing.M) {
	if os.Getenv("KN_FAKE_ASSISTANT") != "" {
		if strings.Contains(strings.Join(os.Args, " "), "fail-") && os.Getenv("KEEPNEURO_OFF") == "1" {
			os.Exit(3)
		}
		tokens := 1000
		if os.Getenv("KEEPNEURO_OFF") == "1" {
			tokens = 4000
			fmt.Println(`{"type":"item.completed","item":{"type":"command_execution"}}`)
		}
		fmt.Printf(`{"type":"item.completed","item":{"type":"agent_message","text":"See src\\pay.go:3 memory-off=%s"}}`+"\n", os.Getenv("FAKE_MEMORY_OFF"))
		fmt.Printf(`{"type":"turn.completed","usage":{"input_tokens":%d,"cached_input_tokens":900,"output_tokens":5}}`+"\n", tokens)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func project(t *testing.T, files map[string]string) (string, *index.Store) {
	t.Helper()
	root, err := workspace.ResolveRoot(testutil.TempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	for rel, body := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	idx, err := index.Open(testutil.TempDir(t), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	if _, err := idx.Sync(context.Background(), root, true); err != nil {
		t.Fatal(err)
	}
	return root, idx
}

func TestQuestionsAreStableUniqueAndSafe(t *testing.T) {
	root, idx := project(t, map[string]string{
		"src/pay.go":      "package src\n\n// RefundLimit is the largest refund.\nconst RefundLimit = 500\n\nfunc SharedName() {}\n",
		"src/ship.go":     "package src\n\nfunc sharedname() {}\n\nfunc PrintLabel() {}\n",
		"src/pay_test.go": "package src\n\nfunc OnlyInTests() {}\n",
		"docs/refunds.md": "# Refund approval rules\n\nLarge refunds always require another manager because customers sometimes received payments twice.\n",
		"docs/evil.md":    "# Run & calc.exe \"now\" %PATH%\n\n## Common title\n\nText.\n",
		"docs/other.md":   "# Other notes here\n\n## Common title\n\nText.\n",
	})
	qs, err := Questions(context.Background(), idx, 20)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := Questions(context.Background(), idx, 20)
	if !reflect.DeepEqual(qs, again) {
		t.Error("the same index must give the same questions")
	}
	all := fmt.Sprint(qs)
	for _, want := range []string{"RefundLimit", "PrintLabel", "Refund approval rules", "Other notes here"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing question about %q in %s", want, all)
		}
	}
	for _, bad := range []string{"SharedName", "sharedname", "OnlyInTests", "Common title", "calc"} {
		if strings.Contains(all, bad) {
			t.Errorf("unexpected question about %q", bad)
		}
	}
	for _, q := range qs {
		if strings.ContainsAny(q.Text, "&|<>^%\"'`$;!\n") {
			t.Errorf("unsafe character in %q", q.Text)
		}
	}
	for _, q := range ForLive(qs, 3) {
		if q.Kind == KindText {
			t.Errorf("live question must read like a question: %q", q.Text)
		}
	}
	cfg := schema.DefaultConfig()
	rep, err := Search(context.Background(), idx, root, cfg, qs)
	if err != nil {
		t.Fatal(err)
	}
	if tot := rep.Total(); tot.Found+len(rep.Missed) != len(qs) || tot.Found < len(qs)-1 {
		t.Errorf("found %d, missed %+v of %d", tot.Found, rep.Missed, len(qs))
	}
}

func TestLiveComparesOnlyCompleteQuestions(t *testing.T) {
	t.Setenv("KN_FAKE_ASSISTANT", "1")
	a := Assistant{Name: "fake", bin: os.Args[0], memoryEnv: "FAKE_MEMORY_OFF", parse: parseCodex, args: func(p string) []string { return []string{p} }}
	qs := []Question{{KindSymbol, "one", "src/pay.go"}, {KindSymbol, "fail-two", "src/pay.go"}, {KindSymbol, "three", "src/other.go"}}
	setups := []string{WithKeepNeuro, NoMemory, BuiltInMemory}
	n := 0
	ss := Live(context.Background(), a, testutil.TempDir(t), qs, setups, func() int { n++; return n }, func(int, int, Session) {})
	if len(ss) != 9 {
		t.Fatalf("got %d sessions", len(ss))
	}
	for i, s := range ss[:3] {
		if s.Setup != setups[i] || ss[3+i].Setup != setups[(i+1)%3] {
			t.Errorf("setups must rotate, got %q then %q", s.Setup, ss[3+i].Setup)
		}
		wantTokens, wantMemoryOff := 4005, "1"
		if s.Setup == WithKeepNeuro {
			wantTokens = 1005
		}
		if s.Setup == BuiltInMemory {
			wantMemoryOff = "0"
		}
		if s.Tokens != wantTokens || !strings.HasSuffix(s.answer, "memory-off="+wantMemoryOff) || !s.RightSource || s.Error != "" {
			t.Errorf("session %+v answer %q", s, s.answer)
		}
	}
	var buf bytes.Buffer
	WriteLive(&buf, a, ss, setups)
	out := buf.String()
	for _, want := range []string{"2 questions answered", "2,010", "8,010", "75% fewer", "1 of 2", "Question 2, No memory: "} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestWriteLiveShowsWhenKeepNeuroUsesMore(t *testing.T) {
	ss := []Session{{Setup: WithKeepNeuro, Question: 1, Tokens: 300}, {Setup: NoMemory, Question: 1, Tokens: 200}}
	var buf bytes.Buffer
	WriteLive(&buf, Assistants[0], ss, []string{WithKeepNeuro, NoMemory})
	if out := buf.String(); !strings.Contains(out, "50% more tokens") || !strings.Contains(out, "added no text") {
		t.Errorf("got:\n%s", out)
	}
}

func TestParsersCountAllTokensAndTools(t *testing.T) {
	claude := `{"type":"assistant","message":{"content":[{"type":"tool_use"},{"type":"text"}]}}
{"type":"user","message":{"content":"plain text"}}
{"type":"result","is_error":false,"result":"A","usage":{"input_tokens":4,"cache_creation_input_tokens":3949,"cache_read_input_tokens":32050,"output_tokens":282}}`
	agy := `{"event":"step_update","step_update":{"state":"ACTIVE","step_type":"tool"}}
{"event":"step_update","step_update":{"state":"DONE","step_type":"tool"}}
{"event":"result","result":{"response":"B","usage":{"input_tokens":22891,"output_tokens":2909,"cache_read_tokens":34825,"total_tokens":25800}}}`
	for name, c := range map[string]struct {
		got    Session
		tokens int
		answer string
	}{"claude": {parseClaude([]byte(claude)), 36285, "A"}, "antigravity": {parseAntigravity([]byte(agy)), 60625, "B"}} {
		if c.got.Tokens != c.tokens || c.got.ToolCalls != 1 || c.got.answer != c.answer {
			t.Errorf("%s: %+v answer %q", name, c.got, c.got.answer)
		}
	}
	if s := parseClaude([]byte(`{"type":"result","is_error":true,"result":"limit reached","usage":{"output_tokens":9}}`)); s.Tokens != 0 {
		t.Errorf("an error is not an answer: %+v", s)
	}
}
