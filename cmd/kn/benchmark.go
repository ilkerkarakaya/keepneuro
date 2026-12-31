package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/benchmark"
	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/telemetry"
)

func runBenchmark(ctx context.Context, rest []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := newFS("benchmark", stderr)
	root := fs.String("root", ".", "project root directory")
	live := fs.Bool("live", false, "also ask your own assistant, with and without KeepNeuro (uses your quota)")
	name := fs.String("assistant", "", "assistant for --live: claude, codex or antigravity (default: claude, then codex)")
	count := fs.Int("questions", 3, "questions for --live, 1 to 10")
	native := fs.Bool("native", false, "with --live, also compare with the assistant's built-in memory")
	yes := fs.Bool("yes", false, "start --live without asking")
	asJSON := fs.Bool("json", false, "emit machine-readable JSON")
	if !parseArgs(fs, rest, "live", "native", "yes", "json") {
		return 2
	}
	if fs.NArg() > 0 || *count < 1 || *count > 10 || (!*live && (*name != "" || *native || *yes)) {
		fmt.Fprintln(stderr, "usage: kn benchmark [--live [--assistant NAME] [--questions 1-10] [--native] [--yes]] [--json] [--root DIR]")
		return 2
	}
	canonRoot, stateDir, cfg, err := resolveEnvRO(*root)
	if err != nil {
		return fail(stderr, "benchmark", err)
	}
	idx, err := index.OpenReadOnly(stateDir, canonRoot)
	if err != nil {
		return fail(stderr, "benchmark", err)
	}
	defer idx.Close()
	qs, err := benchmark.Questions(ctx, idx, 20)
	if err != nil {
		return fail(stderr, "benchmark", err)
	}
	search, err := benchmark.Search(ctx, idx, canonRoot, cfg, qs)
	if err != nil {
		return fail(stderr, "benchmark", err)
	}
	if err := idx.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM files WHERE path NOT LIKE '.brain/%'`).Scan(&search.Files); err != nil {
		return fail(stderr, "benchmark", err)
	}
	report := struct {
		Search    benchmark.SearchReport `json:"search"`
		Assistant string                 `json:"assistant,omitempty"`
		Live      []benchmark.Session    `json:"live,omitempty"`
	}{Search: search}
	info := stdout
	if *asJSON {
		info = stderr
	}
	benchmark.WriteSearch(info, search)
	if !*live {
		if *asJSON {
			return emitJSON(stdout, stderr, report)
		}
		fmt.Fprintln(stdout, "\nCompare with your assistant alone: kn benchmark --live")
		return 0
	}

	ask := benchmark.ForLive(qs, *count)
	if len(ask) == 0 {
		return fail(stderr, "benchmark", fmt.Errorf("this project has no unique symbol or section title to ask about"))
	}
	a, err := benchmark.FindAssistant(*name)
	if err != nil {
		return fail(stderr, "benchmark", err)
	}
	setups := []string{benchmark.WithKeepNeuro, benchmark.NoMemory}
	if *native {
		setups = append(setups, benchmark.BuiltInMemory)
	}
	n := len(ask) * len(setups)
	fmt.Fprintf(info, "\nThe live test starts %d sessions of %s one after the other. They use your quota,\nin our tests about 10,000 to 100,000 tokens each, most of them cached.\n", n, a.Name)
	fmt.Fprintln(info, "Like any question, they send parts of this project to the provider of the assistant.")
	if a.Strict {
		fmt.Fprintln(info, "The assistant can read files but cannot change them.")
	} else {
		fmt.Fprintf(info, "Note: %s has no enforced read-only mode. It runs in plan mode, which asks it not to change files.\n", a.Name)
	}
	for i, q := range ask {
		fmt.Fprintf(info, "  %d. %s\n", i+1, q.Text)
	}
	if !*yes {
		fmt.Fprint(info, "Start? [y/N] ")
		line, _ := bufio.NewReader(stdin).ReadString('\n')
		if ans := strings.ToLower(strings.TrimSpace(line)); ans != "y" && ans != "yes" {
			fmt.Fprintln(info, "Not started.")
			return 0
		}
	}
	lctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	delivered := func() int {
		u, err := telemetry.Open(stateDir)
		if err != nil {
			return 0
		}
		defer u.Close()
		sum, _ := u.Summary(ctx)
		return sum.TurnsInjected
	}
	report.Assistant = a.Name
	report.Live = benchmark.Live(lctx, a, canonRoot, ask, setups, delivered, func(done, all int, s benchmark.Session) {
		state := fmt.Sprintf("%.0f s", s.Seconds)
		if s.Error != "" {
			state = s.Error
		}
		fmt.Fprintf(info, "  %d/%d question %d, %s: %s\n", done, all, s.Question, s.Setup, state)
	})
	benchmark.WriteLive(info, a, report.Live, setups)
	if *asJSON {
		return emitJSON(stdout, stderr, report)
	}
	return 0
}
