package benchmark

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"strings"
	"time"
)

// Setups that a live test compares.
const (
	WithKeepNeuro = "KeepNeuro"
	NoMemory      = "No memory"
	BuiltInMemory = "Built-in memory"
)

// Assistant describes how to ask one command-line assistant without letting it
// change files.
type Assistant struct {
	Name, bin, memoryEnv string
	args                 func(prompt string) []string
	parse                func(out []byte) Session
	// Strict is false if the assistant has no enforced read-only mode.
	Strict bool
}

// Assistants in the order in which they are tried.
var Assistants = []Assistant{
	{Name: "claude", bin: "claude", memoryEnv: "CLAUDE_CODE_DISABLE_AUTO_MEMORY", parse: parseClaude, Strict: true,
		args: func(p string) []string {
			return []string{"-p", p, "--output-format", "stream-json", "--verbose", "--tools", "Read,Grep,Glob",
				"--strict-mcp-config", "--no-session-persistence"}
		}},
	{Name: "codex", bin: "codex", memoryEnv: "CODEX_DISABLE_MEMORY", parse: parseCodex, Strict: true,
		args: func(p string) []string {
			return []string{"exec", "--json", "--sandbox", "read-only", "--ephemeral", "--skip-git-repo-check",
				"-c", "mcp_servers={}", p}
		}},
	{Name: "antigravity", bin: "agy", memoryEnv: "ANTIGRAVITY_DISABLE_MEMORY", parse: parseAntigravity,
		args: func(p string) []string { return []string{"-p", p, "--output-format", "stream-json", "--mode", "plan"} }},
}

// FindAssistant returns the named assistant. Without a name it returns the first
// installed one with an enforced read-only mode.
func FindAssistant(name string) (Assistant, error) {
	for _, a := range Assistants {
		if name == a.Name {
			if _, err := exec.LookPath(a.bin); err != nil {
				return a, fmt.Errorf("%s is not installed or not on PATH", a.bin)
			}
			return a, nil
		}
		if _, err := exec.LookPath(a.bin); name == "" && a.Strict && err == nil {
			return a, nil
		}
	}
	if name == "" {
		return Assistant{}, errors.New("neither claude nor codex is installed or on PATH")
	}
	return Assistant{}, fmt.Errorf("unknown assistant %q (use claude, codex or antigravity)", name)
}

// Session is one answer of the assistant.
type Session struct {
	Setup       string  `json:"setup"`
	Question    int     `json:"question"`
	Tokens      int     `json:"tokens"`
	Seconds     float64 `json:"seconds"`
	ToolCalls   int     `json:"tool_calls"`
	RightSource bool    `json:"right_source"`
	Evidence    bool    `json:"evidence_delivered,omitempty"`
	Error       string  `json:"error,omitempty"`
	answer      string
}

// Live asks each question once per setup, one session after the other. The order
// of the setups rotates. delivered returns how many prompts of this project
// received evidence so far.
func Live(ctx context.Context, a Assistant, root string, qs []Question, setups []string, delivered func() int, progress func(done, all int, s Session)) []Session {
	var out []Session
	for i, q := range qs {
		for j := range setups {
			setup := setups[(i+j)%len(setups)]
			before := delivered()
			s := a.ask(ctx, root, q, setup)
			s.Question = i + 1
			s.Evidence = delivered() > before
			out = append(out, s)
			progress(len(out), len(qs)*len(setups), s)
			if ctx.Err() != nil {
				return out
			}
		}
	}
	return out
}

func (a Assistant) ask(ctx context.Context, root string, q Question, setup string) Session {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, a.bin, a.args(q.Text+" Answer in one to three sentences and cite path:line.")...)
	cmd.Dir = root
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = append(os.Environ(), "KEEPNEURO_AUTONOMY=off", "KEEPNEURO_OFF="+flag(setup != WithKeepNeuro), a.memoryEnv+"="+flag(setup != BuiltInMemory))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	start := time.Now()
	err := cmd.Run()
	s := a.parse(stdout.Bytes())
	s.Setup, s.Seconds = setup, time.Since(start).Seconds()
	switch {
	case ctx.Err() != nil:
		s.Error = "timed out or stopped"
	case err != nil:
		s.Error = fmt.Sprintf("%s: %v", a.bin, err)
	case s.Tokens == 0 || s.answer == "":
		s.Error = "no answer"
	}
	s.RightSource = s.Error == "" && namesFile(s.answer, q.Path)
	return s
}

func flag(on bool) string {
	if on {
		return "1"
	}
	return "0"
}

// namesFile reports whether an answer mentions the expected file.
func namesFile(answer, file string) bool {
	return strings.Contains(strings.ToLower(strings.ReplaceAll(answer, `\`, "/")), strings.ToLower(path.Base(file)))
}

func eachEvent(out []byte, fn func(raw []byte)) {
	for _, line := range bytes.Split(out, []byte("\n")) {
		if line = bytes.TrimSpace(line); len(line) > 0 && line[0] == '{' {
			fn(line)
		}
	}
}

func parseClaude(out []byte) (s Session) {
	eachEvent(out, func(raw []byte) {
		var ev struct {
			Type, Result string
			IsError      bool `json:"is_error"`
			Usage        struct {
				Input   int `json:"input_tokens"`
				Created int `json:"cache_creation_input_tokens"`
				Read    int `json:"cache_read_input_tokens"`
				Output  int `json:"output_tokens"`
			}
			Message struct {
				Content json.RawMessage
			}
		}
		if json.Unmarshal(raw, &ev) != nil {
			return
		}
		switch ev.Type {
		case "assistant":
			var parts []struct{ Type string }
			_ = json.Unmarshal(ev.Message.Content, &parts)
			for _, p := range parts {
				if p.Type == "tool_use" {
					s.ToolCalls++
				}
			}
		case "result":
			if !ev.IsError {
				s.answer = ev.Result
				s.Tokens = ev.Usage.Input + ev.Usage.Created + ev.Usage.Read + ev.Usage.Output
			}
		}
	})
	return s
}

func parseCodex(out []byte) (s Session) {
	eachEvent(out, func(raw []byte) {
		var ev struct {
			Type  string
			Item  struct{ Type, Text string }
			Usage struct {
				Input  int `json:"input_tokens"` // includes cached input
				Output int `json:"output_tokens"`
			}
		}
		if json.Unmarshal(raw, &ev) != nil {
			return
		}
		switch {
		case ev.Type == "turn.completed":
			s.Tokens += ev.Usage.Input + ev.Usage.Output
		case ev.Type == "item.completed" && ev.Item.Type == "agent_message":
			s.answer = ev.Item.Text
		case ev.Type == "item.completed" && ev.Item.Type == "command_execution":
			s.ToolCalls++
		}
	})
	return s
}

func parseAntigravity(out []byte) (s Session) {
	eachEvent(out, func(raw []byte) {
		var ev struct {
			Event string
			Step  struct {
				State string
				Type  string `json:"step_type"`
			} `json:"step_update"`
			Result struct {
				Response string
				Usage    struct {
					Input  int `json:"input_tokens"`
					Output int `json:"output_tokens"`
					Read   int `json:"cache_read_tokens"`
				}
			}
		}
		if json.Unmarshal(raw, &ev) != nil {
			return
		}
		switch {
		case ev.Event == "step_update" && ev.Step.Type == "tool" && ev.Step.State == "DONE":
			s.ToolCalls++
		case ev.Event == "result":
			s.answer = ev.Result.Response
			s.Tokens = ev.Result.Usage.Input + ev.Result.Usage.Output + ev.Result.Usage.Read
		}
	})
	return s
}
