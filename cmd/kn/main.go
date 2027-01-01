package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/adapter"
	"github.com/ilkerkarakaya/keepneuro/internal/consistency"
	"github.com/ilkerkarakaya/keepneuro/internal/extract"
	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/memory"
	"github.com/ilkerkarakaya/keepneuro/internal/release"
	"github.com/ilkerkarakaya/keepneuro/internal/retrieval"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/telemetry"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

// version can also be overridden at build time via -ldflags "-X main.version=...".
var version = ""

func appVersion() string {
	if strings.TrimSpace(version) != "" {
		return strings.TrimSpace(version)
	}
	return schema.AppVersion
}

func main() {
	args := os.Args[1:]
	code := run(args, os.Stdin, os.Stdout, os.Stderr)
	if code == 0 && offersUpdate(args) {
		interactive := isTerminal(os.Stdin) && isTerminal(os.Stderr)
		if checksRelease(args[0]) {
			adapter.CheckRelease(2 * time.Second)
		}
		// A program that reads JSON finds the release in "kn status --json".
		version, ask := "", false
		if !slices.ContainsFunc(args, func(a string) bool { return strings.TrimLeft(a, "-") == "json" }) {
			version, ask = adapter.KnownRelease()
		}
		if version != "" && (ask || interactive) {
			code = offerRelease(context.Background(), version, ask && interactive, os.Stdin, os.Stderr)
		} else if n := adapter.CheckSetup(""); n > 0 {
			offerUpdate(context.Background(), n, interactive, os.Stdin, os.Stderr)
		}
	}
	os.Exit(code)
}

// checksRelease names the commands that may ask GitHub for the newest version.
// The others are used while working and only repeat the last answer.
func checksRelease(command string) bool {
	return slices.Contains([]string{"install", "init", "status", "doctor"}, command)
}

// offerRelease tells about a newer release. A person at a terminal is asked
// once a day, assistants get a line that tells them to ask.
func offerRelease(ctx context.Context, version string, ask bool, stdin io.Reader, out io.Writer) int {
	fmt.Fprintf(out, "\nkn %s is available, this computer has %s.\n", version, appVersion())
	if c := packageManager(); c != "" {
		fmt.Fprintf(out, "Run '%s' to install it. Assistants: ask the user first.\n", c)
		return 0
	}
	if !ask {
		fmt.Fprintf(out, "Run 'kn update' to install it. Assistants: ask the user first, then run '%s'.\n", adapter.UpgradeCommand())
		return 0
	}
	if !confirm(stdin, out, "Install it now? Notes, settings and usage data are kept.") {
		fmt.Fprintln(out, "Nothing changed. Run 'kn update' when you are ready.")
		return 0
	}
	return installRelease(ctx, version, "", out, out)
}

// installRelease replaces this program. The installer then runs "update" of
// the new program for the assistants and projects.
func installRelease(ctx context.Context, version, dir string, stdout, stderr io.Writer) int {
	exe, err := release.Program()
	if err == nil {
		err = release.Install(ctx, version, exe, dir, stdout)
	}
	if err != nil {
		fmt.Fprintf(stderr, "update: kn %s was not installed: %v\n", version, err)
		fmt.Fprintln(stderr, "You can also run the installer yourself: https://github.com/ilkerkarakaya/keepneuro#1-install")
		return 1
	}
	return 0
}

// packageManager returns the upgrade command of Homebrew or Scoop, if one of
// them installed this program. Only they may replace it.
func packageManager() string {
	exe, err := release.Program()
	if err != nil {
		return ""
	}
	return release.PackageManagerCommand(exe)
}

func confirm(stdin io.Reader, out io.Writer, question string) bool {
	fmt.Fprint(out, question+" [Y/n] ")
	line, err := bufio.NewReader(stdin).ReadString('\n')
	ans := strings.ToLower(strings.TrimSpace(line))
	return err == nil && (ans == "" || ans == "y" || ans == "yes")
}

// offersUpdate limits the offer to the commands people and assistants run by
// hand. Hooks, the MCP server and background syncs never ask.
func offersUpdate(args []string) bool {
	if len(args) == 0 || slices.ContainsFunc(args, func(a string) bool {
		return slices.Contains([]string{"bg", "uninstall"}, strings.TrimLeft(a, "-")) || a == "--help" || a == "-h"
	}) {
		return false
	}
	return slices.Contains([]string{"init", "install", "recall", "remember", "check", "sync", "status", "doctor", "ignore", "ingest", "map", "benchmark"}, args[0])
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// offerUpdate asks a person at a terminal. Assistants get a line that tells
// them to ask.
func offerUpdate(ctx context.Context, problems int, interactive bool, stdin io.Reader, out io.Writer) {
	fmt.Fprintf(out, "\nkn is now %s, but %d assistant or project setting(s) on this machine still use an older version.\n", appVersion(), problems)
	if !interactive {
		fmt.Fprintln(out, "Run 'kn update' to update them. Assistants: ask the user first. Notes, settings and usage data are kept.")
		return
	}
	if !confirm(stdin, out, "Update them now? Notes, settings and usage data are kept.") {
		fmt.Fprintln(out, "Nothing changed. Run 'kn update' when you are ready.")
		return
	}
	updateSettings(ctx, "", false, out, out)
}

func printUsage(w io.Writer) {
	fmt.Fprintf(w, `KeepNeuro %s — local verified project recall, memory, and consistency checker

Usage:
  kn <command> [flags]

Core commands:
  init        Initialize .brain/ scaffold, auto-detected harness hooks, and index
  install     Register global hooks and /kn assistant skills (Claude, Codex, Antigravity, Cursor, ...)
  update      Install the newest kn and move hooks, skills and all projects to it
  recall      Search verified project evidence and memory with line citations
  remember    Save a decision, solved-bug, or rule (supports --supersedes)
  check       Run deterministic 5-rule consistency checks (zero LLM calls)
  status      Inspect health, trust, usage stats, --receipts, --tax, or --undo-last
  benchmark   Test KeepNeuro on this project (--live compares with your assistant alone)

Maintenance & advanced:
  sync        Incrementally or fully sync the project index and queued events
  ignore      Exclude folders/patterns (or --archives) in .brain/.brain-ignore and re-sync
  supersede   Mark an older memory record as superseded by a newer record ID
  ingest      Distill the documents into a map without a model. --deep previews wiki pages by your assistant
  map         Show what refers to a name (explain) or how two things connect (path)
  obsidian    Configure or refresh .brain/.obsidian/ graph colors & .brain/_kn_map.md vault hub
  doctor      Alias for 'status' health diagnostics
  deinit      Preview or cleanly remove KeepNeuro-owned configs and local state
  version     Print the KeepNeuro CLI version

Internal (invoked by AI harnesses / MCP clients):
  hook        Execute a fail-open harness hook
  mcp         Run the local stdio MCP server (kn_recall; opt-in --allow-write)

Run 'kn <command> --help' for command flags.
`, appVersion())
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}
	ctx, sub, rest := context.Background(), args[0], args[1:]
	switch sub {
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "kn %s\n", appVersion())
		return 0
	case "install":
		fs := newFS(sub, stderr)
		platforms := fs.String("platform", "", "comma-separated platforms: claude,codex,antigravity,cursor,vscode,gemini,opencode,windsurf,agents,all (default: auto-detect)")
		project := fs.Bool("project", false, "install /kn skill inside the current project (--root) instead of user profile")
		root := fs.String("root", ".", "project root directory (used with --project)")
		hooksOnly := fs.Bool("hooks-only", false, "only install/uninstall user-level global hooks")
		skillsOnly := fs.Bool("skills-only", false, "only install/uninstall /kn skill files")
		binary := fs.String("binary", "", "explicit kn binary path for global hooks")
		dryRun := fs.Bool("dry-run", false, "preview planned changes without writing files")
		uninstall := fs.Bool("uninstall", false, "remove KeepNeuro-managed /kn skills (and global hooks unless --skills-only/--project)")
		force := fs.Bool("force", false, "replace a pre-existing unmanaged SKILL.md after saving a backup")
		showStatus := fs.Bool("status", false, "show installed kn version, binary path, and connected global hooks/skills (read-only)")
		asJSON := fs.Bool("json", false, "emit machine-readable JSON")
		if !parseArgs(fs, rest, "project", "hooks-only", "skills-only", "dry-run", "uninstall", "force", "status", "json") {
			return 2
		}
		if len(fs.Args()) > 0 {
			fmt.Fprintln(stderr, "usage: kn install [--status] [--platform LIST] [--project] [--root DIR] [--hooks-only|--skills-only] [--binary PATH] [--dry-run] [--uninstall] [--force] [--json]")
			return 2
		}
		if *showStatus {
			if *uninstall || *dryRun || *force || *hooksOnly || *skillsOnly || strings.TrimSpace(*binary) != "" {
				fmt.Fprintln(stderr, "install: --status cannot be combined with write flags (--uninstall, --dry-run, --force, --hooks-only, --skills-only, --binary)")
				return 2
			}
			stRep, err := adapter.InstallStatus(adapter.InstallOpts{
				Platforms: splitCSV(*platforms),
				Project:   *project,
				Root:      *root,
			})
			if err != nil {
				return fail(stderr, sub, err)
			}
			if *asJSON {
				return emitJSON(stdout, stderr, stRep)
			}
			pathNote := "not on PATH"
			if stRep.OnPath != "" {
				pathNote = "on PATH"
			}
			if stRep.Binary != "" {
				fmt.Fprintf(stdout, "kn %s (%s) | bin=%s\n", appVersion(), pathNote, stRep.Binary)
			} else {
				fmt.Fprintf(stdout, "kn %s (%s)\n", appVersion(), pathNote)
			}
			for _, p := range stRep.Platforms {
				fmt.Fprintf(stdout, "  %-12s hooks=%-6s skill=%-10s", p.Platform, p.HookMode, p.SkillStatus)
				if p.SkillStatus != "missing" && p.SkillPath != "" {
					fmt.Fprintf(stdout, " (%s)", p.SkillPath)
				}
				if p.HookStatus == "outdated" {
					fmt.Fprintf(stdout, " | hooks outdated, run: kn update")
				}
				fmt.Fprintln(stdout)
			}
			for _, p := range stRep.Problems {
				fmt.Fprintf(stdout, "problem: %s\n", p)
			}
			return 0
		}
		rep, err := adapter.Install(adapter.InstallOpts{
			Platforms:  splitCSV(*platforms),
			Project:    *project,
			Root:       *root,
			HooksOnly:  *hooksOnly,
			SkillsOnly: *skillsOnly,
			BinaryPath: *binary,
			DryRun:     *dryRun,
			Uninstall:  *uninstall,
			Force:      *force,
		})
		if err != nil {
			return fail(stderr, sub, err)
		}
		if *asJSON {
			return emitJSON(stdout, stderr, rep)
		}
		if rep.DryRun {
			fmt.Fprintf(stdout, "dry-run (%s) platforms=%s\n", rep.Scope, strings.Join(rep.Platforms, ","))
			for _, p := range rep.Planned {
				fmt.Fprintf(stdout, "  plan: %s\n", p)
			}
			for _, u := range rep.SkillsUnchanged {
				fmt.Fprintf(stdout, "  unchanged: %s\n", u)
			}
			for _, w := range rep.Warnings {
				fmt.Fprintf(stdout, "warning: %s\n", w)
			}
			return 0
		}
		if rep.Uninstall {
			fmt.Fprintf(stdout, "uninstalled (%s) removed=%d restored=%d\n", rep.Scope, len(rep.Removed), len(rep.Restored))
			for _, r := range rep.Removed {
				fmt.Fprintf(stdout, "  removed: %s\n", r)
			}
			for _, r := range rep.Restored {
				fmt.Fprintf(stdout, "  restored: %s\n", r)
			}
			for _, w := range rep.Warnings {
				fmt.Fprintf(stdout, "warning: %s\n", w)
			}
			return 0
		}
		fmt.Fprintf(stdout, "installed (%s) platforms=%s hooks=%d skills=%d\n",
			rep.Scope, strings.Join(rep.Platforms, ","), len(rep.HooksInstalled), len(rep.SkillsInstalled)+len(rep.SkillsUnchanged))
		for _, p := range rep.HookFilesModified {
			fmt.Fprintf(stdout, "  hook updated: %s\n", p)
		}
		for _, p := range rep.SkillsInstalled {
			fmt.Fprintf(stdout, "  skill installed: %s\n", p)
		}
		for _, p := range rep.SkillsUnchanged {
			fmt.Fprintf(stdout, "  skill unchanged: %s\n", p)
		}
		for _, w := range rep.Warnings {
			fmt.Fprintf(stdout, "warning: %s\n", w)
		}
		if slices.Contains(rep.HooksInstalled, "codex") {
			if len(rep.SkillsInstalled)+len(rep.SkillsUnchanged) > 0 {
				fmt.Fprintln(stdout, "codex: approve global hooks once via /hooks, then invoke $kn or /skills")
			} else {
				fmt.Fprintln(stdout, "codex: approve global hooks once via /hooks")
			}
		}
		if rep.Scope == "project" && len(rep.SkillsInstalled) > 0 {
			fmt.Fprintf(stdout, "tip: commit %s if you want teammates to share /kn\n", strings.Join(rep.SkillsInstalled, ", "))
		} else if len(rep.SkillsInstalled)+len(rep.SkillsUnchanged) > 0 {
			fmt.Fprintln(stdout, "next: run 'kn init' inside any repository, then use /kn (or $kn in Codex)")
		} else {
			fmt.Fprintln(stdout, "next: run 'kn init' inside any repository")
		}
		return 0
	case "update":
		fs := newFS(sub, stderr)
		root := fs.String("root", ".", "also update this project if it is not registered yet")
		yes := fs.Bool("yes", false, "install a newer release without asking")
		asJSON := fs.Bool("json", false, "emit machine-readable JSON (updates settings only)")
		if !parseArgs(fs, rest, "yes", "json") {
			return 2
		}
		if fs.NArg() > 0 || (*yes && *asJSON) {
			fmt.Fprintln(stderr, "usage: kn update [--yes] [--root DIR] | kn update --json [--root DIR]")
			return 2
		}
		if *asJSON {
			return updateSettings(ctx, *root, true, stdout, stderr)
		}
		return runUpdate(ctx, *root, *yes, stdin, stdout, stderr)
	case "init":
		fs := newFS(sub, stderr)
		root := fs.String("root", ".", "project root directory")
		harnesses := fs.String("harness", "", "comma-separated harnesses: claude,codex,antigravity,all,none (default: auto-detect)")
		ides := fs.String("ide", "", "opt-in comma-separated IDE MCP configs: cursor,vscode,gemini,opencode,windsurf,all")
		binary := fs.String("binary", "", "explicit kn binary path (default: portable 'kn' when on PATH)")
		bridge := fs.Bool("agents-bridge", false, "add concise marked KeepNeuro pointer block to AGENTS.md")
		local := fs.Bool("local", false, "keep KeepNeuro files out of git status via .git/info/exclude")
		bootstrap := fs.Bool("bootstrap", false, "opt-in: seed up to 5 high-signal revert/hotfix/breaking-change records from git history")
		withMCP := fs.Bool("with-mcp", false, "opt-in: also register stdio MCP server configs on hook-capable harnesses")
		globalHooks := fs.Bool("global-hooks", false, "opt-in: install user-level global hooks so repos keep only .brain/")
		projectHooks := fs.Bool("project-hooks", false, "opt-in: force project-local hook configs even if global hooks or plugin are active")
		asJSON := fs.Bool("json", false, "emit machine-readable JSON")
		if !parseArgs(fs, rest, "agents-bridge", "local", "bootstrap", "with-mcp", "global-hooks", "project-hooks", "json") {
			return 2
		}
		rep, err := adapter.Init(ctx, *root, adapter.InitOpts{
			Harnesses:    splitCSV(*harnesses),
			IDEs:         splitCSV(*ides),
			BinaryPath:   *binary,
			AgentsBridge: *bridge,
			Local:        *local,
			BootstrapGit: *bootstrap,
			WithMCP:      *withMCP,
			GlobalHooks:  *globalHooks,
			ProjectHooks: *projectHooks,
		})
		if err != nil {
			return fail(stderr, sub, err)
		}
		if *asJSON {
			return emitJSON(stdout, stderr, rep)
		}
		fmt.Fprintf(stdout, "initialized %s (indexed=%d harnesses=%s)\n", rep.ProjectRoot, rep.IndexFiles, strings.Join(rep.Harnesses, ","))
		if rep.ActiveSession != "" {
			fmt.Fprintf(stdout, "active session detected: %s\n", rep.ActiveSession)
		}
		if len(rep.GlobalHookFiles) > 0 {
			fmt.Fprintf(stdout, "global hooks updated: %s\n", strings.Join(rep.GlobalHookFiles, ", "))
		}
		if len(rep.IDEs) > 0 {
			fmt.Fprintf(stdout, "ides configured: %s\n", strings.Join(rep.IDEs, ","))
		}
		if len(rep.BootstrappedRecords) > 0 {
			fmt.Fprintf(stdout, "bootstrapped: %d records (%s)\n", len(rep.BootstrappedRecords), strings.Join(rep.BootstrappedRecords, ", "))
		}
		if len(rep.SuggestedIgnores) > 0 {
			fmt.Fprintf(stdout, "hint: archive/backup dirs detected (%s) — run 'kn ignore --archives' to exclude them and re-sync cleanly\n",
				strings.Join(rep.SuggestedIgnores, ", "))
		}
		for _, w := range rep.Warnings {
			fmt.Fprintf(stdout, "warning: %s\n", w)
		}
		if rep.CodexStatus != "" {
			fmt.Fprintf(stdout, "codex status: %s (approve hooks via /hooks)\n", rep.CodexStatus)
		}
		if rep.AntigravityMCPMsg != "" {
			fmt.Fprintln(stdout, rep.AntigravityMCPMsg)
		}
		if rep.WindsurfMCPMsg != "" {
			fmt.Fprintln(stdout, rep.WindsurfMCPMsg)
		}
		return 0
	case "obsidian":
		fs := newFS(sub, stderr)
		root := fs.String("root", ".", "project root directory")
		force := fs.Bool("force", false, "overwrite existing .obsidian/ settings and edited map files")
		dryRun := fs.Bool("dry-run", false, "preview planned Obsidian vault files without writing")
		asJSON := fs.Bool("json", false, "emit machine-readable JSON")
		if !parseArgs(fs, rest, "force", "dry-run", "json") {
			return 2
		}
		if len(fs.Args()) > 0 {
			fmt.Fprintln(stderr, "usage: kn obsidian [--root DIR] [--force] [--dry-run] [--json]")
			return 2
		}
		if canonRoot, stateDir, _, err := resolveEnv(*root); err == nil && !*dryRun {
			if st, err := index.Open(stateDir, canonRoot); err == nil {
				_, _ = st.Sync(ctx, canonRoot, false) // the cards come from the index
				_ = st.Close()
			}
		}
		rep, err := adapter.SetupObsidian(*root, adapter.ObsidianOpts{Force: *force, DryRun: *dryRun, Map: true})
		if err != nil {
			return fail(stderr, sub, err)
		}
		if *asJSON {
			return emitJSON(stdout, stderr, rep)
		}
		if *dryRun {
			fmt.Fprintf(stdout, "obsidian dry-run: vault=%s (wiki=%d decisions=%d solved=%d clusters=%d)\n",
				rep.VaultPath, rep.WikiPages, rep.DecisionCount, rep.SolvedCount, rep.SharedClusters)
		} else {
			fmt.Fprintf(stdout, "obsidian vault ready: %s (wiki=%d decisions=%d solved=%d clusters=%d)\n",
				rep.VaultPath, rep.WikiPages, rep.DecisionCount, rep.SolvedCount, rep.SharedClusters)
		}
		fmt.Fprintf(stdout, "map cards: %d documents, %d shared names, %d code folders (%d written, %d removed)\n",
			rep.DocumentCards, rep.NameCards, rep.CodeCards, rep.CardsWritten, rep.CardsRemoved)
		for _, p := range rep.Written {
			fmt.Fprintf(stdout, "  written: %s\n", p)
		}
		for _, p := range rep.Preserved {
			fmt.Fprintf(stdout, "  preserved: %s\n", p)
		}
		for _, w := range rep.Warnings {
			fmt.Fprintf(stdout, "warning: %s\n", w)
		}
		fmt.Fprintf(stdout, "open in Obsidian: Open folder as vault -> %s (press Ctrl+G / Cmd+G for Graph View)\n", rep.VaultPath)
		return 0
	case "ignore":
		fs := newFS(sub, stderr)
		root := fs.String("root", ".", "project root directory")
		archives := fs.Bool("archives", false, "exclude all detected archive/backup folders automatically")
		asJSON := fs.Bool("json", false, "emit machine-readable JSON")
		if !parseArgs(fs, rest, "archives", "json") {
			return 2
		}
		if !*archives && len(fs.Args()) == 0 {
			fmt.Fprintln(stderr, "usage: kn ignore [--archives] [--root DIR] [--json] [paths...]")
			return 2
		}
		rep, err := adapter.AddBrainIgnorePaths(*root, adapter.IgnorePathsOpts{
			Paths:    fs.Args(),
			Archives: *archives,
		})
		if err != nil {
			return fail(stderr, sub, err)
		}
		if len(rep.Added) > 0 {
			srep, serr := adapter.SyncWorkspaceWithOpts(ctx, *root, adapter.SyncOpts{Full: true})
			if serr != nil {
				return fail(stderr, sub, fmt.Errorf("updated %s but re-sync failed: %w", rep.IgnoreFile, serr))
			}
			rep.Indexed = srep.IndexStats.Indexed + srep.IndexStats.Skipped
			adapter.RefreshObsidianQuiet(rep.ProjectRoot)
		}
		if *asJSON {
			return emitJSON(stdout, stderr, rep)
		}
		if len(rep.Added) == 0 {
			fmt.Fprintf(stdout, "no new ignore rules added (%s)\n", rep.IgnoreFile)
			return 0
		}
		fmt.Fprintf(stdout, "ignored %s in %s (re-indexed=%d)\n", strings.Join(rep.Added, ", "), rep.IgnoreFile, rep.Indexed)
		return 0
	case "sync":
		fs := newFS(sub, stderr)
		root := fs.String("root", ".", "project root directory")
		full := fs.Bool("full", false, "force full re-index of all supported files")
		bg := fs.Bool("bg", false, "background mode (fail silently on exit)")
		paths := fs.String("paths", "", "comma-separated project-relative paths to sync incrementally")
		asJSON := fs.Bool("json", false, "emit machine-readable JSON")
		if !parseArgs(fs, rest, "full", "bg", "json") {
			return 2
		}
		rep, err := adapter.SyncWorkspaceWithOpts(ctx, *root, adapter.SyncOpts{
			Full: *full, Incremental: *bg, Paths: splitPathCSV(*paths),
		})
		if *bg {
			adapter.CheckSetup(*root)
			adapter.CheckRelease(10 * time.Second)
			if exe, err := release.Program(); err == nil {
				release.RemoveLeftovers(exe)
			}
			return 0
		}
		if err != nil {
			return fail(stderr, sub, err)
		}
		adapter.RefreshObsidianQuiet(*root)
		if *asJSON {
			return emitJSON(stdout, stderr, rep)
		}
		if rep.IndexStats.Errors > 0 {
			fmt.Fprintf(stdout, "synced indexed=%d skipped=%d removed=%d errors=%d events=%d auto_written=%d\n",
				rep.IndexStats.Indexed, rep.IndexStats.Skipped, rep.IndexStats.Removed, rep.IndexStats.Errors, rep.EventsProcessed, len(rep.MemoryWritten))
		} else {
			fmt.Fprintf(stdout, "synced indexed=%d skipped=%d removed=%d events=%d auto_written=%d\n",
				rep.IndexStats.Indexed, rep.IndexStats.Skipped, rep.IndexStats.Removed, rep.EventsProcessed, len(rep.MemoryWritten))
		}
		return 0
	case "recall":
		fs := newFS(sub, stderr)
		root := fs.String("root", ".", "project root directory")
		strict := fs.Bool("strict", false, "strict abstention mode (same precision bar as hooks)")
		includeSuperseded := fs.Bool("include-superseded", false, "include superseded and deprecated historical records")
		budget := fs.Int("budget", 0, "token budget cap (default: config token_budget_turn / recall_budget_open)")
		asJSON := fs.Bool("json", false, "emit machine-readable JSON")
		if !parseArgs(fs, rest, "strict", "include-superseded", "json") {
			return 2
		}
		query := strings.TrimSpace(strings.Join(fs.Args(), " "))
		if query == "" {
			fmt.Fprintln(stderr, "usage: kn recall <query> [--root DIR] [--strict] [--include-superseded] [--budget N] [--json]")
			return 2
		}
		idx, cfg, err := openRO(*root)
		if err != nil {
			return fail(stderr, sub, err)
		}
		defer idx.Close()
		adapter.RebuildIfOutdated(idx, idx.CanonicalRoot())
		effBudget := *budget
		if effBudget == 0 {
			if *strict {
				effBudget = cfg.TokenBudgetTurn
			} else {
				effBudget = cfg.RecallBudgetOpen
			}
		}
		res, err := retrieval.Search(ctx, idx, retrieval.SearchOpts{
			Query: query, Strict: *strict, IncludeSuperseded: *includeSuperseded, IncludeEnvelope: !*asJSON,
			BudgetTokens: effBudget, StrictFloor: cfg.StrictFloor,
			VerifyFreshness: true, IncludeDiagnostics: true,
		})
		if err != nil {
			return fail(stderr, sub, err)
		}
		if *asJSON {
			return emitJSON(stdout, stderr, res)
		}
		if env := retrieval.FormatStrictEnvelope(res); env != "" {
			fmt.Fprintln(stdout, env)
		}
		return 0
	case "benchmark":
		return runBenchmark(ctx, rest, stdin, stdout, stderr)
	case "remember":
		fs := newFS(sub, stderr)
		root := fs.String("root", ".", "project root directory")
		kind := fs.String("kind", "decision", "record kind: decision, solved, or rule")
		title := fs.String("title", "", "short record title (or pass text as positional argument)")
		body := fs.String("body", "", "markdown record body")
		scope := fs.String("scope", "", "optional scope or package path")
		tags := fs.String("tags", "", "optional comma-separated topic tags")
		evidence := fs.String("evidence", "", "optional comma-separated project-relative evidence paths")
		supersedes := fs.String("supersedes", "", "optional existing record ID to mark as superseded")
		asJSON := fs.Bool("json", false, "emit machine-readable JSON")
		if !parseArgs(fs, rest, "json") {
			return 2
		}
		posText := strings.TrimSpace(strings.Join(fs.Args(), " "))
		recTitle := strings.TrimSpace(*title)
		recBody := *body
		if recTitle == "" && posText != "" {
			recTitle = truncateCLIString(strings.Join(strings.Fields(posText), " "), 72)
			if strings.TrimSpace(recBody) == "" {
				recBody = posText
			}
		} else if strings.TrimSpace(recBody) == "" && posText != "" {
			recBody = posText
		}
		if recTitle == "" {
			fmt.Fprintln(stderr, "usage: kn remember <text> [--kind decision|solved|rule] [--title T] [--body B] [--scope S] [--evidence P] [--supersedes ID] [--root DIR]")
			return 2
		}
		canonRoot, stateDir, _, err := resolveEnvRO(*root)
		if err != nil {
			return fail(stderr, sub, err)
		}
		ownership, err := workspace.CheckBrainOwnership(canonRoot)
		if err != nil {
			return fail(stderr, sub, err)
		}
		if (ownership != workspace.OwnershipKeepNeuroV2 && ownership != workspace.OwnershipKeepNeuroV1) || !workspace.IsTrusted(stateDir, canonRoot) {
			return fail(stderr, sub, errors.New("project not initialized or untrusted (run 'kn init' first)"))
		}
		oldID := strings.TrimSpace(*supersedes)
		if oldID != "" {
			if verr := memory.ValidateSupersedeTarget(canonRoot, oldID); verr != nil {
				return fail(stderr, sub, verr)
			}
		}
		evs, err := memory.ValidateEvidencePaths(canonRoot, splitPathCSV(*evidence))
		if err != nil {
			return fail(stderr, sub, err)
		}
		isRule := strings.EqualFold(strings.TrimSpace(*kind), "rule")
		rel, newID, contentSHA, created, err := memory.WriteRecordWithDigest(canonRoot, schema.MemoryRecordV2{
			Kind: *kind, Title: recTitle, Scope: *scope, Tags: splitCSV(*tags), Evidence: evs, Autonomy: "manual",
		}, recBody)
		if err != nil {
			return fail(stderr, sub, err)
		}
		if oldID != "" {
			if err := memory.SupersedeExact(canonRoot, oldID, newID); err != nil {
				if created {
					var rbErr error
					if isRule {
						_, rbErr = memory.RemoveRuleByID(canonRoot, newID, contentSHA)
					} else {
						rbErr = memory.RemoveRecordSafe(canonRoot, rel, contentSHA)
					}
					if rbErr != nil {
						err = errors.Join(err, fmt.Errorf("rollback failed: %w", rbErr))
					}
				}
				return fail(stderr, sub, err)
			}
			if st, sErr := index.Open(stateDir, canonRoot); sErr == nil {
				_, _ = st.Sync(ctx, canonRoot, false)
				_ = st.Close()
			}
		} else {
			syncPathBestEffort(ctx, canonRoot, stateDir, rel)
		}
		adapter.RefreshObsidianQuiet(canonRoot)
		if *asJSON {
			out := map[string]string{"path": rel, "id": newID}
			if oldID != "" {
				out["superseded_id"] = oldID
			}
			return emitJSON(stdout, stderr, out)
		}
		if oldID != "" {
			fmt.Fprintf(stdout, "%s (id=%s supersedes=%s)\n", rel, newID, oldID)
		} else {
			fmt.Fprintln(stdout, rel)
		}
		return 0
	case "supersede":
		fs := newFS(sub, stderr)
		root := fs.String("root", ".", "project root directory")
		asJSON := fs.Bool("json", false, "emit machine-readable JSON")
		if !parseArgs(fs, rest, "json") {
			return 2
		}
		if len(fs.Args()) < 2 {
			fmt.Fprintln(stderr, "usage: kn supersede <old-id> <new-id> [--root DIR] [--json]")
			return 2
		}
		canonRoot, stateDir, _, err := resolveEnv(*root)
		if err != nil {
			return fail(stderr, sub, err)
		}
		oldID, newID := strings.TrimSpace(fs.Arg(0)), strings.TrimSpace(fs.Arg(1))
		if err := memory.SupersedeExact(canonRoot, oldID, newID); err != nil {
			return fail(stderr, sub, err)
		}
		if st, sErr := index.Open(stateDir, canonRoot); sErr == nil {
			_, _ = st.Sync(ctx, canonRoot, false)
			_ = st.Close()
		}
		adapter.RefreshObsidianQuiet(canonRoot)
		if *asJSON {
			return emitJSON(stdout, stderr, map[string]string{"superseded_id": oldID, "superseded_by": newID})
		}
		fmt.Fprintf(stdout, "superseded %s -> %s\n", oldID, newID)
		return 0
	case "check":
		return runCheck(ctx, rest, stdout, stderr)
	case "status":
		return runStatus(ctx, rest, stdout, stderr, true)
	case "doctor":
		return runStatus(ctx, rest, stdout, stderr, false)
	case "ingest":
		return runIngest(ctx, rest, stdout, stderr)
	case "map":
		return runMap(ctx, rest, stdout, stderr)
	case "hook":
		return runHookSafely(ctx, rest, stdin, stdout)
	case "mcp":
		fs := newFS(sub, stderr)
		root := fs.String("root", ".", "project root directory")
		allowWrite := fs.Bool("allow-write", false, "also expose opt-in kn_remember MCP write tool")
		if !parseArgs(fs, rest, "allow-write") {
			return 2
		}
		if err := adapter.ServeMCPWithOpts(ctx, *root, *allowWrite, nil); err != nil {
			return fail(stderr, sub, err)
		}
		return 0
	case "deinit":
		fs := newFS(sub, stderr)
		root := fs.String("root", ".", "project root directory")
		globalHooks := fs.Bool("global-hooks", false, "remove KeepNeuro-owned user-level global hooks instead of project state")
		apply := fs.Bool("apply", false, "apply removal/restoration (default: dry-run preview)")
		asJSON := fs.Bool("json", false, "emit machine-readable JSON")
		if !parseArgs(fs, rest, "global-hooks", "apply", "json") {
			return 2
		}
		if *globalHooks {
			if hasExplicitFlag(rest, "root") {
				fmt.Fprintln(stderr, "deinit: --global-hooks cannot be combined with --root")
				return 2
			}
			rep, err := adapter.DeinitGlobalHooks(*apply)
			if err != nil {
				return fail(stderr, sub, err)
			}
			if *asJSON {
				return emitJSON(stdout, stderr, rep)
			}
			fmt.Fprintf(stdout, "deinit global-hooks applied=%v planned=%d removed=%d restored=%d\n", rep.Applied, len(rep.Planned), len(rep.Removed), len(rep.Restored))
			if !rep.Applied {
				for _, p := range rep.Planned {
					fmt.Fprintf(stdout, "  plan: %s\n", p)
				}
			} else {
				for _, p := range rep.Restored {
					fmt.Fprintf(stdout, "  restored: %s\n", p)
				}
				for _, p := range rep.Removed {
					fmt.Fprintf(stdout, "  removed: %s\n", p)
				}
				for _, w := range rep.Warnings {
					fmt.Fprintf(stdout, "  warning: %s\n", w)
				}
			}
			return 0
		}
		rep, err := adapter.Deinit(*root, *apply)
		if err != nil {
			return fail(stderr, sub, err)
		}
		if *asJSON {
			return emitJSON(stdout, stderr, rep)
		}
		fmt.Fprintf(stdout, "deinit applied=%v planned=%d removed=%d restored=%d\n", rep.Applied, len(rep.Planned), len(rep.Removed), len(rep.Restored))
		if !rep.Applied {
			for _, p := range rep.Planned {
				fmt.Fprintf(stdout, "  plan: %s\n", p)
			}
		} else {
			for _, p := range rep.Restored {
				fmt.Fprintf(stdout, "  restored: %s\n", p)
			}
			for _, p := range rep.Removed {
				fmt.Fprintf(stdout, "  removed: %s\n", p)
			}
		}
		for _, w := range rep.Warnings {
			fmt.Fprintf(stdout, "  warning: %s\n", w)
		}
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command: %s (run 'kn --help' for usage)\n", sub)
		return 2
	}
}

// runUpdate installs a newer release if the user wants it. Without one it
// moves the assistants and projects to this version.
func runUpdate(ctx context.Context, root string, yes bool, stdin io.Reader, stdout, stderr io.Writer) int {
	if off := release.Off(); off != "" {
		fmt.Fprintf(stdout, "Did not look for a newer version: %s.\n", off)
		return updateSettings(ctx, root, false, stdout, stderr)
	}
	version, err := adapter.FindRelease(15 * time.Second)
	switch {
	case err != nil:
		fmt.Fprintf(stderr, "update: could not look for a newer version: %v\n", err)
	case version == "":
		fmt.Fprintf(stdout, "kn %s is the newest version.\n", appVersion())
	default:
		fmt.Fprintf(stdout, "kn %s is available, this computer has %s.\n", version, appVersion())
		in, inOK := stdin.(*os.File)
		out, outOK := stdout.(*os.File)
		interactive := inOK && outOK && isTerminal(in) && isTerminal(out)
		if packageManager() == "" && (yes || interactive && confirm(stdin, stdout, "Install it now? Notes, settings and usage data are kept.")) {
			return installRelease(ctx, version, root, stdout, stderr)
		}
		fmt.Fprintf(stdout, "To install it, run '%s'. Assistants: ask the user first.\n", adapter.UpgradeCommand())
	}
	return updateSettings(ctx, root, false, stdout, stderr)
}

func updateSettings(ctx context.Context, root string, asJSON bool, stdout, stderr io.Writer) int {
	rep, err := adapter.Update(ctx, root)
	if err != nil {
		return fail(stderr, "update", err)
	}
	if asJSON {
		return emitJSON(stdout, stderr, rep)
	}
	switch {
	case len(rep.Remaining) > 0:
		fmt.Fprintf(stdout, "kn %s: %d setting(s) updated, %d need your attention\n", appVersion(), rep.Settings, len(rep.Remaining))
	case len(rep.Updated) > 0:
		fmt.Fprintf(stdout, "kn %s: %d setting(s) updated, all assistants and projects use this version\n", appVersion(), rep.Settings)
	default:
		fmt.Fprintf(stdout, "kn %s: all assistants and projects already use this version\n", appVersion())
	}
	for _, u := range rep.Updated {
		fmt.Fprintf(stdout, "  updated: %s\n", u)
	}
	for _, r := range rep.Remaining {
		fmt.Fprintf(stdout, "  attention: %s\n", r)
	}
	if rep.CodexApproval {
		fmt.Fprintln(stdout, "codex: approve the updated hooks once via /hooks")
	}
	return 0
}

func runStatus(ctx context.Context, rest []string, stdout, stderr io.Writer, includeRecords bool) int {
	name := "doctor"
	if includeRecords {
		name = "status"
	}
	fs := newFS(name, stderr)
	root := fs.String("root", ".", "project root directory")
	undoLast := fs.Bool("undo-last", false, "revert the most recent auto-written memory record")
	doSync := fs.Bool("sync", false, "run incremental sync before reporting status")
	showTax := fs.Bool("tax", false, "analyze always-loaded instruction-file token tax and overlap with .brain/memory/")
	showReceipts := fs.Bool("receipts", false, "show measured content-free delivery receipts and abstention counters")
	doPrune := fs.Bool("prune", false, "preview orphan out-of-repo state directories (add --apply to remove)")
	applyPrune := fs.Bool("apply", false, "apply --prune orphan removal (only valid with --prune)")
	asJSON := fs.Bool("json", false, "emit machine-readable JSON")
	if !parseArgs(fs, rest, "undo-last", "sync", "tax", "receipts", "prune", "apply", "json") {
		return 2
	}
	if *applyPrune && !*doPrune {
		return fail(stderr, name, errors.New("--apply requires --prune"))
	}
	if *doPrune {
		if *undoLast || *doSync || *showTax || *showReceipts {
			return fail(stderr, name+" --prune", errors.New("--prune cannot be combined with --undo-last, --sync, --tax, or --receipts"))
		}
		prep, perr := telemetry.PruneOrphanStates("", *applyPrune)
		if perr != nil {
			return fail(stderr, name+" --prune", perr)
		}
		if *asJSON {
			return emitJSON(stdout, stderr, prep)
		}
		fmt.Fprintf(stdout, "prune state_base=%s apply=%v scanned=%d active=%d orphans=%d removed=%d skipped=%d reclaim_bytes=%d reclaimed_bytes=%d\n",
			prep.StateBase, prep.Apply, prep.Scanned, prep.ActiveProjects, len(prep.Candidates), prep.RemovedCount, len(prep.Skipped), prep.ReclaimBytes, prep.ReclaimedBytes)
		for _, c := range prep.Candidates {
			action := "would_remove"
			if c.Removed {
				action = "removed"
			}
			if c.ProjectRoot != "" {
				fmt.Fprintf(stdout, "  %s: %s (%s, %d B) root=%s\n", action, c.ProjectID, c.Reason, c.Bytes, c.ProjectRoot)
			} else {
				fmt.Fprintf(stdout, "  %s: %s (%s, %d B)\n", action, c.ProjectID, c.Reason, c.Bytes)
			}
		}
		if !*applyPrune && len(prep.Candidates) > 0 {
			fmt.Fprintln(stdout, "hint: pass --prune --apply to delete the listed orphan state directories")
		}
		return 0
	}
	var (
		canonRoot, stateDir string
		err                 error
	)
	if *undoLast || *doSync {
		canonRoot, stateDir, _, err = resolveEnv(*root)
	} else if !*showTax {
		// Allow kn doctor / kn status (read-only) to proceed even if brain/config.yaml is malformed
		// so telemetry.RunDoctor can report the exact config parse error in its Issues list.
		canonRoot, stateDir, err = resolveEnvRODiagnostic(*root)
	} else {
		canonRoot, stateDir, _, err = resolveEnvRO(*root)
	}
	if err != nil {
		return fail(stderr, name, err)
	}
	if *showTax {
		taxRep, terr := telemetry.AnalyzeInstructionTax(canonRoot)
		if terr != nil {
			return fail(stderr, name+" --tax", terr)
		}
		if *asJSON {
			return emitJSON(stdout, stderr, taxRep)
		}
		fmt.Fprintf(stdout, "instruction_files=%d max_harness_tokens_per_turn=%d max_harness_overlap_tokens=%d est_20turn_overlap=%d\n",
			len(taxRep.Files), taxRep.TotalTokensPerTurn, taxRep.DuplicateTokensPerTurn, taxRep.EstimatedSavings20Turn)
		for _, f := range taxRep.Files {
			fmt.Fprintf(stdout, "  [%s] %s: %d tok (%d bytes)\n", f.Harness, f.Path, f.Tokens, f.Bytes)
			for _, s := range f.Sections {
				if s.DuplicatesMemoryID != "" {
					fmt.Fprintf(stdout, "    [overlap:%s] L%d-L%d %q (~%d/%d tok, score=%.2f)\n",
						s.DuplicatesMemoryID, s.LineStart, s.LineEnd, s.Heading, s.OverlapTokens, s.Tokens, s.OverlapScore)
				}
			}
		}
		return 0
	}
	if *undoLast {
		rel, affected, err := memory.UndoLastAutoWithPaths(canonRoot, stateDir)
		if len(affected) > 0 {
			syncPathsBestEffort(ctx, canonRoot, stateDir, affected)
		}
		if err != nil {
			return fail(stderr, name+" --undo-last", err)
		}
		if *asJSON {
			return emitJSON(stdout, stderr, map[string]any{"undone": rel, "affected": affected})
		}
		fmt.Fprintf(stdout, "undone %s\n", rel)
		return 0
	}
	if *doSync {
		if _, err := adapter.SyncWorkspaceWithOpts(ctx, canonRoot, adapter.SyncOpts{Incremental: true}); err != nil {
			return fail(stderr, name+" --sync", err)
		}
	}
	rep, err := telemetry.RunDoctor(ctx, canonRoot, stateDir)
	if err != nil {
		return fail(stderr, name, err)
	}
	if rep.Trusted {
		if problems := adapter.ProjectSetupProblems(canonRoot, stateDir); len(problems) > 0 {
			rep.Issues, rep.Healthy = append(rep.Issues, problems...), false
		}
	}
	rep.NewerRelease, rep.UpdateCheck = adapter.CheckRelease(2*time.Second), "on"
	if off := release.Off(); off != "" {
		rep.UpdateCheck = "off, " + off
	}
	sanitizeStatusField := func(s string) string {
		if s == "" {
			return ""
		}
		clean, blocked, _ := security.SanitizeText(s)
		if blocked {
			return "[REDACTED]"
		}
		return clean
	}
	rep.LatestAutoMemory = sanitizeStatusField(rep.LatestAutoMemory)
	for i := range rep.Issues {
		rep.Issues[i] = sanitizeStatusField(rep.Issues[i])
	}
	for i := range rep.SimilarityWarnings {
		rep.SimilarityWarnings[i] = sanitizeStatusField(rep.SimilarityWarnings[i])
	}
	if *showReceipts {
		avgTokPerTurn := 0.0
		if rep.Usage.TurnsInjected > 0 {
			avgTokPerTurn = math.Round(float64(rep.Usage.TotalTokens)/float64(rep.Usage.TurnsInjected)*10) / 10
		}
		abstainReasonTotal := 0
		for _, c := range rep.Usage.AbstainReasons {
			abstainReasonTotal += c
		}
		indexAbstainEvents := max(rep.Usage.TurnsAbstained, abstainReasonTotal)
		abstainRate := 0.0
		if denom := rep.Usage.TurnsInjected + indexAbstainEvents; denom > 0 {
			abstainRate = math.Round(float64(indexAbstainEvents)/float64(denom)*1000) / 10
		}
		rcpt := struct {
			ProjectRoot            string                     `json:"project_root"`
			Sessions               int                        `json:"sessions"`
			TurnsInjected          int                        `json:"turns_injected"`
			TurnsAbstained         int                        `json:"turns_abstained"`
			IndexAbstainEvents     int                        `json:"index_abstain_events"`
			IndexAbstainRatePct    float64                    `json:"index_abstain_rate_pct"`
			TotalTokens            int                        `json:"total_tokens"`
			AvgTokensPerInjected   float64                    `json:"avg_tokens_per_injected_turn"`
			UniqueDelivered        int                        `json:"unique_delivered"`
			AppliedCount           int                        `json:"applied_count"`
			AbstainReasons         map[string]int             `json:"abstain_reasons,omitempty"`
			RecentDeliveries       []telemetry.DeliveryRecord `json:"recent_deliveries,omitempty"`
			FastPathZeroSQLiteNote string                     `json:"fast_path_note"`
		}{
			ProjectRoot:            rep.ProjectRoot,
			Sessions:               rep.Usage.Sessions,
			TurnsInjected:          rep.Usage.TurnsInjected,
			TurnsAbstained:         rep.Usage.TurnsAbstained,
			IndexAbstainEvents:     indexAbstainEvents,
			IndexAbstainRatePct:    abstainRate,
			TotalTokens:            rep.Usage.TotalTokens,
			AvgTokensPerInjected:   avgTokPerTurn,
			UniqueDelivered:        rep.Usage.UniqueDelivered,
			AppliedCount:           rep.Usage.AppliedCount,
			AbstainReasons:         rep.Usage.AbstainReasons,
			RecentDeliveries:       rep.RecentDeliveries,
			FastPathZeroSQLiteNote: "index_abstain_events counts index-evaluated abstentions only; zero-SQLite fast-path chitchat skips are not persisted.",
		}
		if *asJSON {
			return emitJSON(stdout, stderr, rcpt)
		}
		fmt.Fprintf(stdout, "receipts: sessions=%d injected_turns=%d index_abstain_events=%d (%.1f%%) tokens=%d avg_tok_per_injected_turn=%.1f unique_delivered=%d applied=%d\n",
			rcpt.Sessions, rcpt.TurnsInjected, rcpt.IndexAbstainEvents, rcpt.IndexAbstainRatePct, rcpt.TotalTokens, rcpt.AvgTokensPerInjected, rcpt.UniqueDelivered, rcpt.AppliedCount)
		if len(rcpt.AbstainReasons) > 0 {
			keys := make([]string, 0, len(rcpt.AbstainReasons))
			for k := range rcpt.AbstainReasons {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%s=%d", k, rcpt.AbstainReasons[k]))
			}
			fmt.Fprintf(stdout, "  abstain_reasons: %s\n", strings.Join(parts, ", "))
		}
		for _, d := range rcpt.RecentDeliveries {
			loc := d.Path
			if d.Path != "" && d.LineStart > 0 {
				loc = fmt.Sprintf("%s:L%d-L%d", d.Path, d.LineStart, d.LineEnd)
			}
			fmt.Fprintf(stdout, "  %s | %s | %s | %d tok\n", d.CreatedAt, d.RecordID, loc, d.Tokens)
		}
		return 0
	}
	if !includeRecords {
		if *asJSON {
			return emitJSON(stdout, stderr, rep)
		}
		printStatusVersionBanner(stdout, rep)
		printEvidenceHealth(stdout, rep)
		fmt.Fprintf(stdout, "healthy=%v trusted=%v files=%d passages=%d symbols=%d auto_memories=%d\n",
			rep.Healthy, rep.Trusted, rep.IndexStats.Files, rep.IndexStats.Passages, rep.IndexStats.Symbols, rep.AutoMemoryCount)
		fmt.Fprintf(stdout, "usage: sessions=%d injected=%d abstained=%d tokens=%d\n",
			rep.Usage.Sessions, rep.Usage.TurnsInjected, rep.Usage.TurnsAbstained, rep.Usage.TotalTokens)
		for _, iss := range rep.Issues {
			fmt.Fprintf(stdout, "issue: %s\n", iss)
		}
		for _, w := range rep.SimilarityWarnings {
			fmt.Fprintf(stdout, "warning: %s\n", w)
		}
		return 0
	}
	type recordSummary struct {
		ID       string `json:"id"`
		Kind     string `json:"kind"`
		Status   string `json:"status"`
		Autonomy string `json:"autonomy"`
		Path     string `json:"path"`
		Title    string `json:"title"`
	}
	recs, readErr := memory.LoadRecords(canonRoot)
	if readErr != nil {
		rep.Healthy = false
		rep.Issues = append(rep.Issues, "memory listing incomplete")
	}
	var summaries []recordSummary
	activeCount := 0
	for _, r := range recs {
		st := strings.ToLower(strings.TrimSpace(r.Record.Status))
		if st == "" || st == "active" {
			activeCount++
		}
		summaries = append(summaries, recordSummary{
			ID:       sanitizeStatusField(r.Record.ID),
			Kind:     sanitizeStatusField(r.Record.Kind),
			Status:   sanitizeStatusField(r.Record.Status),
			Autonomy: sanitizeStatusField(r.Record.Autonomy),
			Path:     sanitizeStatusField(r.RelPath),
			Title:    sanitizeStatusField(r.Record.Title),
		})
	}
	if *asJSON {
		return emitJSON(stdout, stderr, struct {
			telemetry.DoctorReport
			ActiveRecords int             `json:"active_records"`
			Records       []recordSummary `json:"records,omitempty"`
		}{DoctorReport: rep, ActiveRecords: activeCount, Records: summaries})
	}
	printStatusVersionBanner(stdout, rep)
	printEvidenceHealth(stdout, rep)
	fmt.Fprintf(stdout, "healthy=%v trusted=%v files=%d passages=%d symbols=%d records=%d (active=%d auto=%d)\n",
		rep.Healthy, rep.Trusted, rep.IndexStats.Files, rep.IndexStats.Passages, rep.IndexStats.Symbols, len(summaries), activeCount, rep.AutoMemoryCount)
	fmt.Fprintf(stdout, "usage: sessions=%d injected=%d abstained=%d tokens=%d\n",
		rep.Usage.Sessions, rep.Usage.TurnsInjected, rep.Usage.TurnsAbstained, rep.Usage.TotalTokens)
	if len(summaries) > 0 {
		shown := 0
		for _, s := range summaries {
			if strings.ToLower(strings.TrimSpace(s.Status)) == "superseded" {
				continue
			}
			fmt.Fprintf(stdout, "  [%s] %s (%s) — %s\n", s.Kind, s.ID, s.Path, s.Title)
			shown++
			if shown >= 10 {
				if activeCount > shown {
					fmt.Fprintf(stdout, "  ... and %d more active records (use --json to list all)\n", activeCount-shown)
				}
				break
			}
		}
	}
	for _, iss := range rep.Issues {
		fmt.Fprintf(stdout, "issue: %s\n", iss)
	}
	for _, w := range rep.SimilarityWarnings {
		fmt.Fprintf(stdout, "warning: %s\n", w)
	}
	return 0
}

func printStatusVersionBanner(stdout io.Writer, rep telemetry.DoctorReport) {
	var meta []string
	if strings.TrimSpace(rep.StateMode) != "" {
		meta = append(meta, "mode="+rep.StateMode)
	}
	if len(rep.HookSources) > 0 {
		keys := make([]string, 0, len(rep.HookSources))
		for k := range rep.HookSources {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		pairs := make([]string, 0, len(keys))
		for _, k := range keys {
			pairs = append(pairs, k+":"+rep.HookSources[k])
		}
		meta = append(meta, "hooks="+strings.Join(pairs, ","))
	}
	ver := appVersion()
	if len(meta) > 0 && strings.TrimSpace(rep.Binary) != "" {
		fmt.Fprintf(stdout, "kn %s (%s) | bin=%s\n", ver, strings.Join(meta, " "), rep.Binary)
	} else if len(meta) > 0 {
		fmt.Fprintf(stdout, "kn %s (%s)\n", ver, strings.Join(meta, " "))
	} else if strings.TrimSpace(rep.Binary) != "" {
		fmt.Fprintf(stdout, "kn %s | bin=%s\n", ver, rep.Binary)
	} else {
		fmt.Fprintf(stdout, "kn %s\n", ver)
	}
	fmt.Fprintf(stdout, "update check: %s\n", rep.UpdateCheck)
}

func truncateCLIString(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return strings.TrimSpace(string(r[:maxRunes]))
}

func printEvidenceHealth(w io.Writer, rep telemetry.DoctorReport) {
	if rep.Usage.QueueUnconfirmed > 0 {
		fmt.Fprintf(w, "queue_unconfirmed=%d (cumulative)\n", rep.Usage.QueueUnconfirmed)
	}
	if rep.StaleRecords > 0 || rep.UnreadableRecords > 0 || rep.EvidenceIncomplete {
		fmt.Fprintf(w, "stale_records=%d unreadable_records=%d evidence_incomplete=%v\n", rep.StaleRecords, rep.UnreadableRecords, rep.EvidenceIncomplete)
	}
}

func runCheck(ctx context.Context, rest []string, stdout, stderr io.Writer) int {
	fs := newFS("check", stderr)
	root := fs.String("root", ".", "project root directory")
	strict := fs.Bool("strict", false, "exit non-zero when error-severity findings are detected")
	changed := fs.String("changed", "", "comma-separated project-relative paths to filter findings")
	staged := fs.Bool("staged", false, "check currently git-staged files (refreshes stale changed entries first)")
	deep := fs.Bool("deep", false, "prepare or apply optional external deep consistency review")
	prepare := fs.Bool("prepare", false, "prepare bounded JSON package for --deep")
	applyFile := fs.String("apply", "", "apply verified --deep JSON output file")
	asJSON := fs.Bool("json", false, "emit machine-readable JSON")
	if !parseArgs(fs, rest, "strict", "staged", "deep", "prepare", "json") {
		return 2
	}
	if (*prepare || *applyFile != "") && !*deep {
		fmt.Fprintln(stderr, "check: --prepare and --apply require --deep")
		return 2
	}
	if *deep && !*prepare && *applyFile == "" {
		fmt.Fprintln(stderr, "check: --deep requires --prepare or --apply <file>")
		return 2
	}
	if *prepare && *applyFile != "" {
		fmt.Fprintln(stderr, "check: --prepare and --apply are mutually exclusive")
		return 2
	}
	if *deep && *prepare && *strict {
		fmt.Fprintln(stderr, "check: --strict cannot be combined with --deep --prepare")
		return 2
	}
	if *deep && *applyFile != "" {
		if *staged || strings.TrimSpace(*changed) != "" || *strict {
			fmt.Fprintln(stderr, "check: --deep --apply cannot be combined with --staged, --changed, or --strict")
			return 2
		}
		canonRoot, err := workspace.ResolveRoot(*root)
		if err != nil {
			return fail(stderr, "check", err)
		}
		raw, err := readBoundedRegularFile(*applyFile, 8*1024*1024)
		if err != nil {
			return fail(stderr, "check", err)
		}
		findings, err := consistency.ApplyDeepResult(canonRoot, raw)
		if err != nil {
			return fail(stderr, "check", err)
		}
		return emitJSON(stdout, stderr, findings)
	}
	changedPaths := splitPathCSV(*changed)
	var stagedIndexSnap map[string]gitIndexEntry
	var stagedHeadSnap map[string]gitIndexEntry
	var stagedEntries []gitStagedEntry
	var stagedOverlay *consistency.StagedOverlay
	if *staged {
		canonRoot, rerr := workspace.ResolveRoot(*root)
		if rerr != nil {
			return fail(stderr, "check --staged", rerr)
		}
		idxSnap, headSnap, entries, gerr := loadStagedDiffFromSingleSnapshot(ctx, canonRoot)
		if gerr != nil {
			return fail(stderr, "check --staged", gerr)
		}
		stagedIndexSnap = idxSnap
		stagedHeadSnap = headSnap
		stagedEntries = entries
		for _, se := range stagedEntries {
			changedPaths = append(changedPaths, se.Path)
		}
		if strings.TrimSpace(*changed) == "" && len(stagedEntries) == 0 {
			if *deep && *prepare {
				return emitJSON(stdout, stderr, consistency.DeepPackage{SchemaVersion: schema.SchemaVersion})
			}
			emptyRep := consistency.CheckReport{SchemaVersion: schema.SchemaVersion}
			if *asJSON {
				return emitJSON(stdout, stderr, emptyRep)
			}
			fmt.Fprintln(stdout, "checked=0 findings=0 (no staged files)")
			return 0
		}
	}
	var idx *index.Store
	var cleanupTmp func()
	if *staged && len(stagedEntries) > 0 {
		canonRoot, stateDir, _, rerr := resolveEnv(*root)
		if rerr != nil {
			return fail(stderr, "check --staged", rerr)
		}
		tmpIdx, ov, cleanFn, serr := openStagedCheckStore(ctx, canonRoot, stateDir, stagedIndexSnap, stagedHeadSnap, stagedEntries, changedPaths)
		if serr != nil {
			return fail(stderr, "check --staged", serr)
		}
		idx = tmpIdx
		stagedOverlay = ov
		cleanupTmp = cleanFn
	} else {
		if len(changedPaths) > 0 {
			// Refresh changed files incrementally (<15ms) so `kn check --changed`
			// never emits stale false positives or misses freshly edited contradictions.
			canonRoot, stateDir, _, rerr := resolveEnv(*root)
			if rerr != nil {
				return fail(stderr, "check", rerr)
			}
			st, oerr := index.Open(stateDir, canonRoot)
			if oerr != nil {
				return fail(stderr, "check", oerr)
			}
			_, syncErr := st.SyncPaths(ctx, canonRoot, changedPaths)
			_ = st.Close()
			if syncErr != nil {
				return fail(stderr, "check", syncErr)
			}
		}
		var err error
		idx, _, err = openRO(*root)
		if err != nil {
			return fail(stderr, "check", err)
		}
	}
	defer func() {
		_ = idx.Close()
		if cleanupTmp != nil {
			cleanupTmp()
		}
	}()
	if *deep && *prepare {
		if *staged && len(stagedEntries) == 0 {
			return emitJSON(stdout, stderr, consistency.DeepPackage{SchemaVersion: schema.SchemaVersion})
		}
		pkg, err := consistency.PrepareDeepPackageWithOverlay(ctx, idx, 3, 1500, stagedOverlay)
		if err != nil {
			return fail(stderr, "check", err)
		}
		return emitJSON(stdout, stderr, pkg)
	}
	rep, err := consistency.Check(ctx, idx, consistency.CheckOpts{
		ChangedPaths:  changedPaths,
		Strict:        *strict,
		StagedOverlay: stagedOverlay,
	})
	if err != nil {
		return fail(stderr, "check", err)
	}
	if *asJSON {
		if code := emitJSON(stdout, stderr, rep); code != 0 {
			return code
		}
	} else {
		fmt.Fprintf(stdout, "checked=%d findings=%d\n", rep.CheckedFiles, len(rep.Findings))
		resolvedRoot, _ := workspace.ResolveRoot(*root)
		brainRel := schema.ActiveBrainDirOrDefault(resolvedRoot)
		ordered, tips := summarizeAndOrderCheckFindings(rep.Findings, brainRel)
		for _, tip := range tips {
			fmt.Fprintf(stdout, "tip: %s\n", tip)
		}
		for _, f := range ordered {
			loc := formatEvidenceRef(f.EvidenceA)
			if b := formatEvidenceRef(f.EvidenceB); b != "" {
				if loc != "" {
					loc += " vs " + b
				} else {
					loc = b
				}
			}
			if loc != "" {
				fmt.Fprintf(stdout, "  [%s] %s (%s): %s\n", strings.ToUpper(f.Severity), f.Rule, loc, f.Message)
			} else {
				fmt.Fprintf(stdout, "  [%s] %s: %s\n", strings.ToUpper(f.Severity), f.Rule, f.Message)
			}
		}
	}
	if rep.StrictExitNonZero {
		return 1
	}
	return 0
}

type gitStagedEntry struct {
	SrcMode string
	SrcOID  string
	DstMode string
	DstOID  string
	Status  string
	Path    string
}

type gitIndexEntry struct {
	Mode     string
	OID      string
	Unmerged bool
}

// ceIntentToAddFlag is Git's permanent in-index cache_entry flag bit (CE_INTENT_TO_ADD = 1<<29)
// emitted in hex by `git ls-files --stage --debug -z` for both live and deleted `git add -N` entries.
const ceIntentToAddFlag = 0x20000000

func loadGitIndexSnapshot(ctx context.Context, canonRoot string) (map[string]gitIndexEntry, error) {
	gctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := workspace.OfflineGitCommand(gctx, canonRoot, "ls-files", "--stage", "--debug", "-z").Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files --stage --debug failed: %w", err)
	}
	snap := map[string]gitIndexEntry{}
	rest := out
	for len(rest) > 0 {
		nulIdx := bytes.IndexByte(rest, 0)
		if nulIdx < 0 {
			break
		}
		rec := string(rest[:nulIdx])
		rest = rest[nulIdx+1:]
		// Consume all indented debug lines ("  ctime: ...", ..., "  size: N\tflags: <hex>\n")
		// belonging to this exact index entry and inspect CE_INTENT_TO_ADD.
		var ceFlags uint64
		for bytes.HasPrefix(rest, []byte("  ")) {
			nl := bytes.IndexByte(rest, '\n')
			var dbgLine string
			if nl < 0 {
				dbgLine = string(rest)
				rest = nil
			} else {
				dbgLine = string(rest[:nl])
				rest = rest[nl+1:]
			}
			if _, after, ok := strings.Cut(dbgLine, "flags:"); ok {
				if parsed, perr := strconv.ParseUint(strings.TrimSpace(after), 16, 64); perr == nil {
					ceFlags = parsed
				}
			}
		}
		if ceFlags&ceIntentToAddFlag != 0 {
			continue
		}
		meta, pathPart, ok := strings.Cut(rec, "\t")
		if !ok || pathPart == "" {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			continue
		}
		mode, oid, stage := fields[0], fields[1], fields[2]
		cur := snap[pathPart]
		if stage == "0" {
			cur.Mode = mode
			cur.OID = oid
		} else {
			cur.Unmerged = true
		}
		snap[pathPart] = cur
	}
	return snap, nil
}

func isHexOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func loadGitHeadTreeSnapshot(ctx context.Context, canonRoot string) (map[string]gitIndexEntry, error) {
	// Resolve immediate symbolic HEAD FIRST (--no-recurse) so neither `refs/tags/HEAD` nor a
	// multi-hop symref chain (`HEAD -> refs/tags/alias -> refs/heads/missing`) can shadow or
	// spoof an unborn branch, and resolve every live HEAD to an unambiguous hex commit OID.
	sctx, scancel := context.WithTimeout(ctx, 2*time.Second)
	scmd := workspace.OfflineGitCommand(sctx, canonRoot, "symbolic-ref", "--no-recurse", "-q", "HEAD")
	var symStdout, symStderr bytes.Buffer
	scmd.Stdout = &symStdout
	scmd.Stderr = &symStderr
	serr := scmd.Run()
	sctxErr := sctx.Err()
	scancel()
	if sctxErr != nil {
		return nil, fmt.Errorf("inspect git HEAD symbolic ref: %w", sctxErr)
	}
	headOID := ""
	if serr == nil {
		symRef := strings.TrimSpace(symStdout.String())
		if !strings.HasPrefix(symRef, "refs/heads/") {
			return nil, fmt.Errorf("unexpected git HEAD symbolic ref %q (expected refs/heads/...)", symRef)
		}
		rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
		rcmd := workspace.OfflineGitCommand(rctx, canonRoot, "show-ref", "--verify", "-q", symRef)
		var rStderr bytes.Buffer
		rcmd.Stderr = &rStderr
		rerr := rcmd.Run()
		rctxErr := rctx.Err()
		rcancel()
		if rctxErr != nil {
			return nil, fmt.Errorf("verify git branch ref %q: %w", symRef, rctxErr)
		}
		if rerr != nil {
			// Genuine unborn branch: `show-ref --verify -q refs/heads/...` exits 1 with empty stderr,
			// no timeout, and symRef itself must NOT be a chained symbolic ref.
			var refExit *exec.ExitError
			if errors.As(rerr, &refExit) && refExit.ExitCode() == 1 && rStderr.Len() == 0 {
				cctx, ccancel := context.WithTimeout(ctx, 2*time.Second)
				ccmd := workspace.OfflineGitCommand(cctx, canonRoot, "symbolic-ref", "--no-recurse", "-q", symRef)
				var cStderr bytes.Buffer
				ccmd.Stderr = &cStderr
				cerr := ccmd.Run()
				cctxErr := cctx.Err()
				ccancel()
				var cExit *exec.ExitError
				if cctxErr == nil && errors.As(cerr, &cExit) && cExit.ExitCode() == 1 && cStderr.Len() == 0 {
					return map[string]gitIndexEntry{}, nil
				}
			}
			return nil, fmt.Errorf("verify git branch ref %q: %w", symRef, rerr)
		}
		octx, ocancel := context.WithTimeout(ctx, 2*time.Second)
		ocmd := workspace.OfflineGitCommand(octx, canonRoot, "show-ref", "--verify", symRef)
		var oStdout, oStderr bytes.Buffer
		ocmd.Stdout = &oStdout
		ocmd.Stderr = &oStderr
		oerr := ocmd.Run()
		octxErr := octx.Err()
		ocancel()
		if octxErr != nil || oerr != nil || oStderr.Len() != 0 {
			return nil, fmt.Errorf("resolve git branch OID %q: %w", symRef, errors.Join(octxErr, oerr))
		}
		fields := strings.Fields(oStdout.String())
		if len(fields) != 2 || fields[1] != symRef || !isHexOID(fields[0]) {
			return nil, fmt.Errorf("unexpected show-ref output for %q", symRef)
		}
		headOID = fields[0]
	} else {
		// Detached HEAD: `symbolic-ref --no-recurse -q HEAD` exits 1 with empty stderr (never unborn).
		// Resolve exact detached OID via `show-ref --head --verify HEAD` so `refs/tags/HEAD` can never cause ambiguity.
		var symExit *exec.ExitError
		if !errors.As(serr, &symExit) || symExit.ExitCode() != 1 || symStderr.Len() != 0 {
			return nil, fmt.Errorf("inspect git HEAD symbolic ref: %w", serr)
		}
		dctx, dcancel := context.WithTimeout(ctx, 2*time.Second)
		dcmd := workspace.OfflineGitCommand(dctx, canonRoot, "show-ref", "--head", "--verify", "HEAD")
		var dStdout, dStderr bytes.Buffer
		dcmd.Stdout = &dStdout
		dcmd.Stderr = &dStderr
		derr := dcmd.Run()
		dctxErr := dctx.Err()
		dcancel()
		if dctxErr != nil {
			return nil, fmt.Errorf("resolve detached HEAD: %w", dctxErr)
		}
		if derr != nil || dStderr.Len() != 0 {
			return nil, fmt.Errorf("resolve detached HEAD: %w", derr)
		}
		fields := strings.Fields(dStdout.String())
		if len(fields) != 2 || fields[1] != "HEAD" || !isHexOID(fields[0]) {
			return nil, fmt.Errorf("unexpected detached HEAD ref output")
		}
		headOID = fields[0]
	}
	gctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	lcmd := workspace.OfflineGitCommand(gctx, canonRoot, "-c", "core.warnAmbiguousRefs=false", "ls-tree", "-r", "-z", headOID+"^{commit}")
	var lStdout, lStderr bytes.Buffer
	lcmd.Stdout = &lStdout
	lcmd.Stderr = &lStderr
	err := lcmd.Run()
	lctxErr := gctx.Err()
	cancel()
	if lctxErr != nil {
		return nil, fmt.Errorf("git ls-tree %s timed out: %w", headOID, lctxErr)
	}
	if err != nil {
		return nil, fmt.Errorf("git ls-tree %s failed: %w (%s)", headOID, err, strings.TrimSpace(lStderr.String()))
	}
	snap := map[string]gitIndexEntry{}
	for _, rec := range strings.Split(lStdout.String(), "\x00") {
		if rec == "" {
			continue
		}
		meta, pathPart, ok := strings.Cut(rec, "\t")
		if !ok || pathPart == "" {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			continue
		}
		snap[pathPart] = gitIndexEntry{Mode: fields[0], OID: fields[2]}
	}
	return snap, nil
}

// loadStagedDiffFromSingleSnapshot captures ONE Git index snapshot (`ls-files --stage`) and
// diffs it in memory against HEAD (`ls-tree -r HEAD`) so changed path detection, modes, and blob
// OIDs are guaranteed to originate from the exact same atomic index snapshot.
func loadStagedDiffFromSingleSnapshot(ctx context.Context, canonRoot string) (map[string]gitIndexEntry, map[string]gitIndexEntry, []gitStagedEntry, error) {
	indexSnap, err := loadGitIndexSnapshot(ctx, canonRoot)
	if err != nil {
		return nil, nil, nil, err
	}
	headSnap, err := loadGitHeadTreeSnapshot(ctx, canonRoot)
	if err != nil {
		return nil, nil, nil, err
	}
	var entries []gitStagedEntry
	for p, idxEnt := range indexSnap {
		if idxEnt.Unmerged {
			return nil, nil, nil, fmt.Errorf("staged path %q has unresolved merge conflict", p)
		}
		hEnt, inHead := headSnap[p]
		if idxEnt.Mode == "160000" {
			// Replacing a tracked regular/symlink file with a gitlink acts as a deletion from the commit tree.
			if inHead && hEnt.Mode != "160000" {
				entries = append(entries, gitStagedEntry{
					SrcMode: hEnt.Mode, SrcOID: hEnt.OID, DstMode: idxEnt.Mode, DstOID: idxEnt.OID, Status: "D", Path: p,
				})
			}
			continue
		}
		if !inHead || hEnt.Mode == "160000" {
			entries = append(entries, gitStagedEntry{
				SrcMode: "000000", DstMode: idxEnt.Mode, DstOID: idxEnt.OID, Status: "A", Path: p,
			})
		} else if hEnt.Mode != idxEnt.Mode || hEnt.OID != idxEnt.OID {
			entries = append(entries, gitStagedEntry{
				SrcMode: hEnt.Mode, SrcOID: hEnt.OID, DstMode: idxEnt.Mode, DstOID: idxEnt.OID, Status: "M", Path: p,
			})
		}
	}
	for p, hEnt := range headSnap {
		if hEnt.Mode == "160000" {
			continue
		}
		if _, inIdx := indexSnap[p]; !inIdx {
			entries = append(entries, gitStagedEntry{
				SrcMode: hEnt.Mode, SrcOID: hEnt.OID, DstMode: "000000", Status: "D", Path: p,
			})
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return indexSnap, headSnap, entries, nil
}

type gitBlobBatchReq struct {
	rel string
	oid string
}

// streamGitBlobsBatch checks object sizes via `git cat-file --batch-check` FIRST (zero body
// allocation for oversized unmodified files) and then streams only in-budget blobs through ONE
// `git cat-file --batch` subprocess, invoking onBlob per file so unchanged blobs can be hashed
// and discarded immediately without holding the entire repository in RAM.
func streamGitBlobsBatch(ctx context.Context, canonRoot string, reqs []gitBlobBatchReq, failOnOversized map[string]bool, onSkip func(rel string), onBlob func(rel string, data []byte) error) error {
	if len(reqs) == 0 {
		return nil
	}
	var chkIn strings.Builder
	for _, r := range reqs {
		chkIn.WriteString(r.oid)
		chkIn.WriteByte('\n')
	}
	chkCtx, chkCancel := context.WithTimeout(ctx, 5*time.Second)
	chkCmd := workspace.OfflineGitCommand(chkCtx, canonRoot, "cat-file", "--batch-check")
	chkCmd.Stdin = strings.NewReader(chkIn.String())
	chkOut, chkErr := chkCmd.Output()
	chkCancel()
	if chkErr != nil {
		return fmt.Errorf("git cat-file --batch-check failed: %w", chkErr)
	}
	chkLines := strings.Split(strings.TrimRight(string(chkOut), "\r\n"), "\n")
	if len(chkLines) != len(reqs) {
		return fmt.Errorf("git cat-file --batch-check returned %d lines for %d requests", len(chkLines), len(reqs))
	}
	var fetchReqs []gitBlobBatchReq
	for i, req := range reqs {
		fields := strings.Fields(chkLines[i])
		if len(fields) < 3 || fields[1] != "blob" {
			return fmt.Errorf("unexpected git object header for %q (%s): %q", req.rel, req.oid, strings.TrimSpace(chkLines[i]))
		}
		sz, perr := strconv.ParseInt(fields[2], 10, 64)
		if perr != nil || sz < 0 {
			return fmt.Errorf("invalid staged blob size for %q (%s): %q", req.rel, req.oid, strings.TrimSpace(chkLines[i]))
		}
		if sz > extract.MaxDecompressedBytes {
			if failOnOversized != nil && failOnOversized[req.rel] {
				return fmt.Errorf("staged file %q exceeds %d-byte limit", req.rel, extract.MaxDecompressedBytes)
			}
			// Skip oversized unmodified tracked files (e.g. >64 MiB committed PDFs) just like index.Sync
			// so unrelated staged changes are never blocked and huge blobs are never streamed.
			if onSkip != nil {
				onSkip(req.rel)
			}
			continue
		}
		fetchReqs = append(fetchReqs, req)
	}
	if len(fetchReqs) == 0 {
		return nil
	}

	var stdinBuf strings.Builder
	for _, r := range fetchReqs {
		stdinBuf.WriteString(r.oid)
		stdinBuf.WriteByte('\n')
	}
	gctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := workspace.OfflineGitCommand(gctx, canonRoot, "cat-file", "--batch")
	cmd.Stdin = strings.NewReader(stdinBuf.String())
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("cat-file --batch pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start git cat-file --batch: %w", err)
	}
	br := bufio.NewReader(stdout)
	for _, req := range fetchReqs {
		hdr, herr := br.ReadString('\n')
		if herr != nil {
			cancel()
			_ = cmd.Wait()
			return fmt.Errorf("read staged blob header for %q (%s): %w", req.rel, req.oid, herr)
		}
		fields := strings.Fields(hdr)
		if len(fields) < 3 || fields[1] != "blob" {
			cancel()
			_ = cmd.Wait()
			return fmt.Errorf("unexpected git object header for %q (%s): %q", req.rel, req.oid, strings.TrimSpace(hdr))
		}
		sz, perr := strconv.ParseInt(fields[2], 10, 64)
		if perr != nil || sz < 0 || sz > extract.MaxDecompressedBytes {
			cancel()
			_ = cmd.Wait()
			return fmt.Errorf("invalid or oversized staged blob for %q (%s): %q", req.rel, req.oid, strings.TrimSpace(hdr))
		}
		buf := make([]byte, int(sz))
		if _, rerr := io.ReadFull(br, buf); rerr != nil {
			cancel()
			_ = cmd.Wait()
			return fmt.Errorf("read staged blob body for %q (%s): %w", req.rel, req.oid, rerr)
		}
		if delim, derr := br.ReadByte(); derr != nil || delim != '\n' {
			cancel()
			_ = cmd.Wait()
			return fmt.Errorf("corrupt cat-file --batch framing for %q (%s)", req.rel, req.oid)
		}
		if cbErr := onBlob(req.rel, buf); cbErr != nil {
			cancel()
			_ = cmd.Wait()
			return cbErr
		}
	}
	if werr := cmd.Wait(); werr != nil {
		return fmt.Errorf("git cat-file --batch failed: %w", werr)
	}
	return nil
}

func readGitBlobsBatch(ctx context.Context, canonRoot string, reqs []gitBlobBatchReq) (map[string][]byte, error) {
	out := make(map[string][]byte, len(reqs))
	allFail := make(map[string]bool, len(reqs))
	for _, r := range reqs {
		allFail[r.rel] = true
	}
	err := streamGitBlobsBatch(ctx, canonRoot, reqs, allFail, nil, func(rel string, data []byte) error {
		out[rel] = data
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func readGitBlobByOID(ctx context.Context, canonRoot, rel, oid string) ([]byte, bool, error) {
	szCtx, szCancel := context.WithTimeout(ctx, 2*time.Second)
	szOut, szErr := workspace.OfflineGitCommand(szCtx, canonRoot, "cat-file", "-s", oid).Output()
	szCancel()
	if szErr != nil {
		return nil, false, fmt.Errorf("stat staged blob %q (%s): %w", rel, oid, szErr)
	}
	sz, perr := strconv.ParseInt(strings.TrimSpace(string(szOut)), 10, 64)
	if perr != nil {
		return nil, false, fmt.Errorf("parse staged blob size for %q (%s): %w", rel, oid, perr)
	}
	if sz > extract.MaxDecompressedBytes {
		return nil, true, nil
	}
	gctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	out, err := workspace.OfflineGitCommand(gctx, canonRoot, "cat-file", "-p", oid).Output()
	cancel()
	if err != nil {
		return nil, false, fmt.Errorf("read staged blob %q (%s): %w", rel, oid, err)
	}
	return out, false, nil
}

// removeTempDir deletes a temporary directory. Windows can refuse for a moment
// after the last file in it was closed and would leave an empty directory behind.
func removeTempDir(dir string) {
	for _, wait := range []time.Duration{0, 10, 25, 50, 100, 200} {
		time.Sleep(wait * time.Millisecond)
		if os.RemoveAll(dir) == nil {
			return
		}
	}
}

// openStagedCheckStore clones index.sqlite3 into a temporary directory via SQLite VACUUM INTO
// and reconciles every tracked supported non-ignored path in indexSnap directly against its
// exact stage-0 blob SHA-256 (eliminating any working-tree, .gitattributes, smudge-filter,
// working-tree-encoding, assume-unchanged, or mtime drift) so `kn check --staged` verifies pure stage-0 commit truth.
func openStagedCheckStore(ctx context.Context, canonRoot, stateDir string, indexSnap, headSnap map[string]gitIndexEntry, entries []gitStagedEntry, extraChanged []string) (*index.Store, *consistency.StagedOverlay, func(), error) {
	if len(extraChanged) > 0 {
		st, err := index.Open(stateDir, canonRoot)
		if err != nil {
			return nil, nil, nil, err
		}
		_, syncErr := st.SyncPaths(ctx, canonRoot, extraChanged)
		_ = st.Close()
		if syncErr != nil {
			return nil, nil, nil, syncErr
		}
	}
	caseInsensitive := workspace.IsPathCaseInsensitive(canonRoot)
	var lowerIndexSnap map[string]gitIndexEntry
	if caseInsensitive {
		lowerIndexSnap = make(map[string]gitIndexEntry, len(indexSnap))
		for k, v := range indexSnap {
			lowerIndexSnap[strings.ToLower(k)] = v
		}
	}
	lookupIndex := func(rel string) (gitIndexEntry, bool) {
		if e, ok := indexSnap[rel]; ok {
			return e, true
		}
		if lowerIndexSnap != nil {
			if e, ok := lowerIndexSnap[strings.ToLower(rel)]; ok {
				return e, true
			}
		}
		return gitIndexEntry{}, false
	}
	isStageControl := func(p string) bool {
		if p == ".gitignore" || strings.HasSuffix(p, "/.gitignore") ||
			p == ".brain/config.yaml" || p == ".brain/.brain-ignore" ||
			p == "brain/config.yaml" || p == "brain/.brain-ignore" {
			return true
		}
		if caseInsensitive {
			lp := strings.ToLower(p)
			return lp == ".gitignore" || strings.HasSuffix(lp, "/.gitignore") ||
				lp == ".brain/config.yaml" || lp == ".brain/.brain-ignore" ||
				lp == "brain/config.yaml" || lp == "brain/.brain-ignore"
		}
		return false
	}
	var controlReqs []gitBlobBatchReq
	for p, idxEnt := range indexSnap {
		if !isStageControl(p) {
			continue
		}
		if idxEnt.Mode == "120000" {
			return nil, nil, nil, fmt.Errorf("staged ignore control %q must not be a symlink", p)
		}
		if idxEnt.Mode != "100644" && idxEnt.Mode != "100755" {
			continue
		}
		controlReqs = append(controlReqs, gitBlobBatchReq{rel: p, oid: idxEnt.OID})
	}
	sort.Slice(controlReqs, func(i, j int) bool { return controlReqs[i].rel < controlReqs[j].rel })
	stagedControls, cerr := readGitBlobsBatch(ctx, canonRoot, controlReqs)
	if cerr != nil {
		return nil, nil, nil, fmt.Errorf("read staged ignore controls: %w", cerr)
	}
	matcher, err := workspace.NewIgnoreMatcherFromStaged(canonRoot, stagedControls)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("load stage-0 ignore matcher for --staged: %w", err)
	}

	srcIdx, err := index.Open(stateDir, canonRoot)
	if err != nil {
		return nil, nil, nil, err
	}
	tmpDir, err := os.MkdirTemp("", "kn-staged-check-*")
	if err != nil {
		_ = srcIdx.Close()
		return nil, nil, nil, err
	}
	cleanup := func() { removeTempDir(tmpDir) }
	tmpDBPath := filepath.Join(tmpDir, "index.sqlite3")
	escaped := strings.ReplaceAll(filepath.ToSlash(tmpDBPath), "'", "''")
	_, vacErr := srcIdx.DB().ExecContext(ctx, fmt.Sprintf("VACUUM INTO '%s'", escaped))
	_ = srcIdx.Close()
	if vacErr != nil {
		cleanup()
		return nil, nil, nil, fmt.Errorf("snapshot index for --staged: %w", vacErr)
	}

	overlayBlobs := map[string][]byte{}
	dbDeleteSet := map[string]bool{}
	overlayDeleteSet := map[string]bool{}
	deletedRecordIDs := map[string]bool{}
	stagedPathSet := map[string]bool{}
	var dbDeletes []string
	markDBDel := func(rel string) {
		if !dbDeleteSet[rel] {
			dbDeleteSet[rel] = true
			dbDeletes = append(dbDeletes, rel)
		}
	}
	isMemoryDoc := func(rel string) bool {
		low := strings.ToLower(rel)
		return (strings.HasPrefix(low, ".brain/memory/") || strings.HasPrefix(low, "brain/memory/")) && strings.HasSuffix(low, ".md")
	}
	recordRemovedIDs := func(rel, oldOID, newOID string) error {
		if oldOID == "" || !isMemoryDoc(rel) {
			return nil
		}
		oldIDs, err := extractRecordIDsFromOID(ctx, canonRoot, rel, oldOID)
		if err != nil {
			return err
		}
		if len(oldIDs) == 0 {
			return nil
		}
		newSet := map[string]bool{}
		if newOID != "" {
			newIDs, nerr := extractRecordIDsFromOID(ctx, canonRoot, rel, newOID)
			if nerr != nil {
				return nerr
			}
			for _, id := range newIDs {
				newSet[strings.TrimSpace(id)] = true
			}
		}
		for _, id := range oldIDs {
			cid := strings.TrimSpace(id)
			if cid != "" && !newSet[cid] {
				deletedRecordIDs[cid] = true
			}
		}
		return nil
	}
	for _, se := range entries {
		rel := se.Path
		idxEnt, inIdx := indexSnap[rel]
		if inIdx && idxEnt.Unmerged {
			cleanup()
			return nil, nil, nil, fmt.Errorf("staged path %q has unresolved merge conflict", rel)
		}
		srcRegular := se.SrcMode == "100644" || se.SrcMode == "100755"
		if se.Status == "D" || !inIdx || (idxEnt.Mode != "100644" && idxEnt.Mode != "100755") {
			markDBDel(rel)
			overlayDeleteSet[rel] = true
			if srcRegular {
				if rerr := recordRemovedIDs(rel, se.SrcOID, ""); rerr != nil {
					cleanup()
					return nil, nil, nil, rerr
				}
			}
			continue
		}
		if !index.IsSupportedFile(rel) || matcher.Match(rel, false) {
			markDBDel(rel)
			if srcRegular {
				if rerr := recordRemovedIDs(rel, se.SrcOID, ""); rerr != nil {
					cleanup()
					return nil, nil, nil, rerr
				}
			}
			continue
		}
		if srcRegular {
			if rerr := recordRemovedIDs(rel, se.SrcOID, idxEnt.OID); rerr != nil {
				cleanup()
				return nil, nil, nil, rerr
			}
		}
		stagedPathSet[rel] = true
	}

	tmpStore, err := index.Open(tmpDir, canonRoot)
	if err != nil {
		cleanup()
		return nil, nil, nil, err
	}
	dbSHA := map[string]string{}
	if rows, qerr := tmpStore.DB().QueryContext(ctx, `SELECT path, sha256 FROM files`); qerr == nil {
		for rows.Next() {
			var p, s string
			if rows.Scan(&p, &s) == nil {
				dbSHA[p] = strings.ToLower(strings.TrimSpace(s))
			}
		}
		_ = rows.Close()
	}
	activeBrainDir := schema.ActiveBrainDirOrDefault(canonRoot)
	isLocalBrainPath := func(rel string) bool {
		clean := strings.TrimPrefix(rel, "./")
		prefix := activeBrainDir + "/"
		if caseInsensitive {
			return strings.HasPrefix(strings.ToLower(clean), strings.ToLower(prefix))
		}
		return strings.HasPrefix(clean, prefix)
	}
	untrackedLocalBrain := map[string]bool{}
	for p := range dbSHA {
		if dbDeleteSet[p] {
			continue
		}
		idxEnt, exactInIdx := indexSnap[p]
		if !exactInIdx {
			if lowerIndexSnap != nil {
				if _, ciInIdx := lowerIndexSnap[strings.ToLower(p)]; ciInIdx {
					// Purge alternate-case SQLite rows so only exact stage-0 casing survives in tmpStore.
					markDBDel(p)
					continue
				}
			}
			if !isLocalBrainPath(p) {
				markDBDel(p)
			} else {
				untrackedLocalBrain[p] = true
			}
			continue
		}
		if (idxEnt.Mode != "100644" && idxEnt.Mode != "100755") || !index.IsSupportedFile(p) || matcher.Match(p, false) {
			markDBDel(p)
		}
	}

	// Capture removed record IDs for tracked brain/memory/*.md that became NEWLY excluded by a
	// staged ignore control change (ignoring files already excluded in HEAD so pre-existing
	// ignored records never fail unrelated staged edits, even when SQLite starts empty).
	ignoreControlStaged := false
	for _, se := range entries {
		if isStageControl(se.Path) {
			ignoreControlStaged = true
			break
		}
	}
	if ignoreControlStaged {
		isBrainAffectingControl := func(p string) bool {
			lp := p
			if caseInsensitive {
				lp = strings.ToLower(p)
			}
			return lp == ".gitignore" ||
				lp == ".brain/.gitignore" || lp == ".brain/.brain-ignore" || lp == ".brain/config.yaml" ||
				(strings.HasPrefix(lp, ".brain/memory/") && strings.HasSuffix(lp, "/.gitignore")) ||
				lp == "brain/.gitignore" || lp == "brain/.brain-ignore" || lp == "brain/config.yaml" ||
				(strings.HasPrefix(lp, "brain/memory/") && strings.HasSuffix(lp, "/.gitignore"))
		}
		var headCtrlReqs []gitBlobBatchReq
		headHasSymlinkCtrl := false
		for p, hEnt := range headSnap {
			if !isBrainAffectingControl(p) {
				continue
			}
			if hEnt.Mode == "120000" {
				headHasSymlinkCtrl = true
				continue
			}
			if hEnt.Mode == "100644" || hEnt.Mode == "100755" {
				headCtrlReqs = append(headCtrlReqs, gitBlobBatchReq{rel: p, oid: hEnt.OID})
			}
		}
		sort.Slice(headCtrlReqs, func(i, j int) bool { return headCtrlReqs[i].rel < headCtrlReqs[j].rel })
		headControls, berr := readGitBlobsBatch(ctx, canonRoot, headCtrlReqs)
		if berr != nil {
			_ = tmpStore.Close()
			cleanup()
			return nil, nil, nil, fmt.Errorf("read HEAD ignore controls: %w", berr)
		}
		headMatcher, headParseErr := workspace.NewIgnoreMatcherFromStaged(canonRoot, headControls)
		// Only record newly-ignored IDs when HEAD's brain-affecting ignore rules parsed cleanly
		// and did NOT already ignore p; malformed/symlinked HEAD ignore rules already failed closed in HEAD.
		if !headHasSymlinkCtrl && headParseErr == nil {
			for p, idxEnt := range indexSnap {
				if isMemoryDoc(p) && (idxEnt.Mode == "100644" || idxEnt.Mode == "100755") && matcher.Match(p, false) {
					if headMatcher == nil || !headMatcher.Match(p, false) {
						if rerr := recordRemovedIDs(p, idxEnt.OID, ""); rerr != nil {
							_ = tmpStore.Close()
							cleanup()
							return nil, nil, nil, rerr
						}
					}
				}
			}
		}
	}

	// Stream tracked regular supported non-ignored stage-0 blobs one at a time via
	// `cat-file --batch-check` + `cat-file --batch`, hashing on the fly and flushing
	// changed blobs in bounded chunks so peak RAM stays capped even on an empty SQLite index
	// or a large initial commit while skipping oversized unmodified tracked files (>64 MiB).
	trackedStage0 := map[string]bool{}
	var batchReqs []gitBlobBatchReq
	for p, idxEnt := range indexSnap {
		if dbDeleteSet[p] {
			continue
		}
		if idxEnt.Mode != "100644" && idxEnt.Mode != "100755" {
			continue
		}
		if matcher.Match(p, false) {
			continue
		}
		trackedStage0[p] = true
		if !index.IsSupportedFile(p) {
			continue
		}
		batchReqs = append(batchReqs, gitBlobBatchReq{rel: p, oid: idxEnt.OID})
	}
	sort.Slice(batchReqs, func(i, j int) bool { return batchReqs[i].rel < batchReqs[j].rel })

	const maxSyncBatchBytes = 8 * 1024 * 1024
	const maxSyncBatchFiles = 64
	const maxOverlayCacheBytes = 4 * 1024 * 1024
	const maxOverlayCacheEntries = 512
	syncBlobs := map[string][]byte{}
	syncBytes := 0
	overlayBytes := 0
	flushSyncBlobs := func(deletes []string) error {
		if len(syncBlobs) == 0 && len(deletes) == 0 {
			return nil
		}
		if err := tmpStore.SyncBlobs(ctx, syncBlobs, deletes, matcher); err != nil {
			return err
		}
		clear(syncBlobs)
		syncBytes = 0
		return nil
	}
	if berr := streamGitBlobsBatch(ctx, canonRoot, batchReqs, stagedPathSet, markDBDel, func(rel string, data []byte) error {
		sum := sha256.Sum256(data)
		changed := dbSHA[rel] != hex.EncodeToString(sum[:])
		if stagedPathSet[rel] && len(overlayBlobs) < maxOverlayCacheEntries && overlayBytes+len(data) <= maxOverlayCacheBytes {
			overlayBlobs[rel] = data
			overlayBytes += len(data)
		}
		if changed {
			syncBlobs[rel] = data
			syncBytes += len(data)
			if syncBytes >= maxSyncBatchBytes || len(syncBlobs) >= maxSyncBatchFiles {
				return flushSyncBlobs(nil)
			}
		}
		return nil
	}); berr != nil {
		_ = tmpStore.Close()
		cleanup()
		return nil, nil, nil, berr
	}
	if err := flushSyncBlobs(dbDeletes); err != nil {
		_ = tmpStore.Close()
		cleanup()
		return nil, nil, nil, err
	}
	// Cached Git stage-0 reader backed by our single indexSnap (OID-bound) so anchor_drift never
	// falls back to unstaged working-tree edits on tracked files, conflicts, oversized blobs, or errors.
	type cachedStageBlob struct {
		data    []byte
		inIndex bool
		err     error
	}
	const maxStageCacheBytes = 4 * 1024 * 1024
	const maxStageCacheEntries = 1024
	stageCache := map[string]cachedStageBlob{}
	stageCacheBytes := 0
	storeStageCache := func(rel string, entry cachedStageBlob) {
		if len(stageCache) < maxStageCacheEntries && stageCacheBytes+len(entry.data) <= maxStageCacheBytes {
			stageCache[rel] = entry
			stageCacheBytes += len(entry.data)
		}
	}
	fallbackReader := func(rel string) ([]byte, bool, error) {
		if c, ok := stageCache[rel]; ok {
			return c.data, c.inIndex, c.err
		}
		if ierr := matcher.EnsurePath(rel); ierr != nil || matcher.Match(rel, false) {
			storeStageCache(rel, cachedStageBlob{err: workspace.ErrIgnoredPath})
			return nil, false, workspace.ErrIgnoredPath
		}
		idxEnt, inIdx := lookupIndex(rel)
		if !inIdx {
			// Any path absent from Git stage-0 (including untracked brain/ and intent-to-add
			// placeholders) is authoritatively absent from the commit and cannot satisfy a target reference.
			storeStageCache(rel, cachedStageBlob{inIndex: true, err: os.ErrNotExist})
			return nil, true, os.ErrNotExist
		}
		if idxEnt.Unmerged {
			uerr := fmt.Errorf("staged path %q has unresolved merge conflict", rel)
			storeStageCache(rel, cachedStageBlob{err: uerr})
			return nil, false, uerr
		}
		if idxEnt.Mode == "120000" {
			storeStageCache(rel, cachedStageBlob{err: workspace.ErrSymlinkPath})
			return nil, false, workspace.ErrSymlinkPath
		}
		if idxEnt.Mode != "100644" && idxEnt.Mode != "100755" {
			storeStageCache(rel, cachedStageBlob{err: os.ErrNotExist})
			return nil, false, os.ErrNotExist
		}
		out, oversized, rerr := readGitBlobByOID(ctx, canonRoot, rel, idxEnt.OID)
		if rerr != nil {
			storeStageCache(rel, cachedStageBlob{err: rerr})
			return nil, false, rerr
		}
		if oversized {
			oerr := fmt.Errorf("staged blob %q exceeds %d-byte limit", rel, extract.MaxDecompressedBytes)
			storeStageCache(rel, cachedStageBlob{err: oerr})
			return nil, false, oerr
		}
		storeStageCache(rel, cachedStageBlob{data: out, inIndex: true})
		return out, true, nil
	}
	ov := &consistency.StagedOverlay{
		Blobs:               overlayBlobs,
		Deletes:             overlayDeleteSet,
		DeletedRecordIDs:    deletedRecordIDs,
		UntrackedLocalBrain: untrackedLocalBrain,
		TrackedStage0:       trackedStage0,
		IgnoreMatcher:       matcher,
		FallbackReader:      fallbackReader,
	}
	return tmpStore, ov, cleanup, nil
}

func extractRecordIDsFromOID(ctx context.Context, canonRoot, rel, oid string) ([]string, error) {
	out, oversized, err := readGitBlobByOID(ctx, canonRoot, rel, oid)
	if err != nil {
		return nil, err
	}
	if oversized {
		return nil, fmt.Errorf("staged memory blob %q (%s) exceeds %d-byte limit", rel, oid, extract.MaxDecompressedBytes)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return consistency.ExtractRecordIDs(out), nil
}

func formatEvidenceRef(ref consistency.EvidenceRef) string {
	if ref.Path == "" {
		return ""
	}
	if ref.LineStart > 0 {
		return fmt.Sprintf("%s:%d", ref.Path, ref.LineStart)
	}
	return ref.Path
}

func topLevelFolderOf(p string) string {
	norm := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(p)), "./")
	if idx := strings.IndexByte(norm, '/'); idx > 0 {
		return norm[:idx]
	}
	return ""
}

func isRootInstructionDoc(p string) bool {
	norm := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(p)), "./")
	if strings.ContainsRune(norm, '/') {
		return false
	}
	switch strings.ToLower(norm) {
	case "agents.md", "claude.md", "gemini.md", "readme.md", ".cursorrules":
		return true
	default:
		return false
	}
}

func escapeCheckIgnoreDir(dir string) string {
	trimmed := strings.TrimSuffix(strings.TrimPrefix(dir, "/"), "/")
	var b strings.Builder
	b.Grow(len(trimmed) + 4)
	b.WriteByte('/')
	for _, r := range trimmed {
		switch r {
		case '\\', '[', ']', '*', '?':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('/')
	return b.String()
}

// summarizeAndOrderCheckFindings detects archive/noise folder skew in human `kn check` output
// and stably brings active root-instruction and non-dominant findings to the top without altering
// JSON output or strict exit status.
func summarizeAndOrderCheckFindings(findings []consistency.Finding, brainRel string) ([]consistency.Finding, []string) {
	if len(findings) == 0 {
		return nil, nil
	}
	ordered := append([]consistency.Finding(nil), findings...)
	folderCounts := map[string]int{}
	for _, f := range findings {
		aDir := topLevelFolderOf(f.EvidenceA.Path)
		bDir := topLevelFolderOf(f.EvidenceB.Path)
		if aDir != "" {
			folderCounts[aDir]++
		}
		if bDir != "" && bDir != aDir {
			folderCounts[bDir]++
		}
	}
	type dirCount struct {
		dir   string
		count int
	}
	var dominant []dirCount
	dominantSet := map[string]bool{}
	if len(findings) >= 10 {
		for dir, cnt := range folderCounts {
			if cnt*10 >= len(findings)*4 {
				dominant = append(dominant, dirCount{dir: dir, count: cnt})
				dominantSet[dir] = true
			}
		}
		sort.Slice(dominant, func(i, j int) bool {
			if dominant[i].count != dominant[j].count {
				return dominant[i].count > dominant[j].count
			}
			return dominant[i].dir < dominant[j].dir
		})
	}
	var tips []string
	for i, d := range dominant {
		if i >= 3 {
			break
		}
		tips = append(tips, fmt.Sprintf("%d/%d findings involve '%s/' — if this is an archive or generated folder, run 'kn ignore %s' (or add '%s' to %s/.brain-ignore)",
			d.count, len(findings), d.dir, d.dir, escapeCheckIgnoreDir(d.dir), brainRel))
	}
	if len(dominantSet) > 0 {
		findingRank := func(f consistency.Finding) int {
			aDir := topLevelFolderOf(f.EvidenceA.Path)
			bDir := topLevelFolderOf(f.EvidenceB.Path)
			inDom := dominantSet[aDir] || dominantSet[bDir]
			hasRootDoc := isRootInstructionDoc(f.EvidenceA.Path) || isRootInstructionDoc(f.EvidenceB.Path)
			switch {
			case !inDom && hasRootDoc:
				return 0
			case !inDom:
				return 1
			case hasRootDoc:
				return 2
			default:
				return 3
			}
		}
		sort.SliceStable(ordered, func(i, j int) bool {
			return findingRank(ordered[i]) < findingRank(ordered[j])
		})
	}
	return ordered, tips
}

func syncPathBestEffort(ctx context.Context, canonRoot, stateDir, relPath string) {
	if strings.TrimSpace(relPath) == "" {
		return
	}
	syncPathsBestEffort(ctx, canonRoot, stateDir, []string{relPath})
}

func syncPathsBestEffort(ctx context.Context, canonRoot, stateDir string, relPaths []string) {
	_ = syncPathsStrict(ctx, canonRoot, stateDir, relPaths, nil)
}

func syncPathsStrict(ctx context.Context, canonRoot, stateDir string, relPaths []string, expectedSHA map[string]string) error {
	if len(relPaths) == 0 {
		return nil
	}
	st, err := index.Open(stateDir, canonRoot)
	if err != nil {
		return err
	}
	var (
		stats   index.SyncStats
		syncErr error
	)
	if len(expectedSHA) > 0 {
		stats, syncErr = st.SyncPathsStrict(ctx, canonRoot, relPaths)
	} else {
		stats, syncErr = st.SyncPaths(ctx, canonRoot, relPaths)
	}
	var verifyErr error
	if syncErr == nil {
		if stats.Errors > 0 {
			verifyErr = fmt.Errorf("incremental sync reported %d file error(s)", stats.Errors)
		} else if len(expectedSHA) > 0 {
			if bad, merr := st.VerifyIndexedPathHashes(ctx, expectedSHA); merr != nil {
				verifyErr = merr
			} else if len(bad) > 0 {
				verifyErr = fmt.Errorf("applied target(s) failed index verification: %s", strings.Join(bad, ", "))
			}
		}
	}
	closeErr := st.Close()
	return errors.Join(syncErr, verifyErr, closeErr)
}

func hasExplicitFlag(args []string, name string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-"+name || a == "--"+name || strings.HasPrefix(a, "-"+name+"=") || strings.HasPrefix(a, "--"+name+"=") {
			return true
		}
	}
	return false
}

type sanitizingWriter struct {
	w io.Writer
}

func (s sanitizingWriter) Write(p []byte) (int, error) {
	if s.w == nil || s.w == io.Discard {
		return len(p), nil
	}
	text := string(p)
	clean, blocked, _ := security.SanitizeText(text)
	if blocked {
		if strings.HasSuffix(text, "\n") {
			clean = "[REDACTED]\n"
		} else {
			clean = "[REDACTED]"
		}
	}
	if _, err := io.WriteString(s.w, clean); err != nil {
		return 0, err
	}
	return len(p), nil
}

func newFS(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	if stderr == io.Discard {
		fs.SetOutput(io.Discard)
	} else {
		fs.SetOutput(sanitizingWriter{w: stderr})
	}
	return fs
}

func fail(stderr io.Writer, cmd string, err error) int {
	if err == nil {
		fmt.Fprintf(stderr, "%s: unknown error\n", cmd)
		return 1
	}
	msg := err.Error()
	if clean, blocked, _ := security.SanitizeText(msg); blocked {
		msg = "[REDACTED]"
	} else {
		msg = clean
	}
	fmt.Fprintf(stderr, "%s: %s\n", cmd, msg)
	return 1
}

func runHookSafely(ctx context.Context, rest []string, stdin io.Reader, stdout io.Writer) (code int) {
	ignoreHookSIGPIPE()
	defer func() {
		if recover() != nil {
			code = 0
		}
	}()
	fs := newFS("hook", io.Discard)
	root := fs.String("root", "", "")
	reg := fs.String("registration", "", "")
	if !parseArgs(fs, rest) || len(fs.Args()) < 2 {
		return 0
	}
	_ = adapter.HandleHookWithRegistration(ctx, fs.Arg(0), fs.Arg(1), *root, *reg, stdin, stdout)
	return 0
}

func resolveProjectEnv(root string, create bool) (workspace.ProjectState, schema.Config, error) {
	canonRoot, err := workspace.ResolveRoot(root)
	if err != nil {
		return workspace.ProjectState{}, schema.Config{}, err
	}
	cfg, err := schema.LoadConfig(canonRoot)
	if err != nil {
		return workspace.ProjectState{}, schema.Config{}, err
	}
	ps, err := workspace.ResolveProjectState(canonRoot, cfg.StateDir, cfg.StateMode, workspace.ResolveStateOpts{Create: create})
	return ps, cfg, err
}

func resolveEnv(root string) (string, string, schema.Config, error) {
	ps, cfg, err := resolveProjectEnv(root, false)
	if err != nil {
		return "", "", schema.Config{}, err
	}
	if ps.Mode == workspace.StateModeExternal {
		if mkErr := os.MkdirAll(ps.StateDir, 0o700); mkErr != nil {
			return "", "", schema.Config{}, fmt.Errorf("create state dir: %w", mkErr)
		}
	}
	return ps.ProjectRoot, ps.StateDir, cfg, nil
}

// resolveEnvRO resolves canonical root, config, and stateDir path WITHOUT creating
// an empty state directory on disk for untrusted or uninitialized directories.
func resolveEnvRO(root string) (string, string, schema.Config, error) {
	ps, cfg, err := resolveProjectEnv(root, false)
	if err != nil {
		return "", "", schema.Config{}, err
	}
	return ps.ProjectRoot, ps.StateDir, cfg, nil
}

// resolveEnvRODiagnostic resolves canonicalRoot and stateDir for diagnostic commands
// (kn doctor / kn status) even when brain/config.yaml has a syntax or safety error,
// falling back to env-only KEEPNEURO_STATE_DIR so RunDoctor can surface the config issue.
func resolveEnvRODiagnostic(root string) (string, string, error) {
	canonRoot, err := workspace.ResolveRoot(root)
	if err != nil {
		return "", "", err
	}
	cfg, cfgErr := schema.LoadConfig(canonRoot)
	stateOverride, stateMode := "", ""
	if cfgErr == nil {
		stateOverride = cfg.StateDir
		stateMode = cfg.StateMode
	} else {
		stateOverride = strings.TrimSpace(os.Getenv("KEEPNEURO_STATE_DIR"))
	}
	ps, err := workspace.ResolveProjectState(canonRoot, stateOverride, stateMode, workspace.ResolveStateOpts{Create: false})
	if err != nil {
		return "", "", err
	}
	return canonRoot, ps.StateDir, nil
}

func openRO(root string) (*index.Store, schema.Config, error) {
	canonRoot, stateDir, cfg, err := resolveEnvRO(root)
	if err != nil {
		return nil, cfg, err
	}
	idx, err := index.OpenReadOnly(stateDir, canonRoot)
	return idx, cfg, err
}

func readBoundedRegularFile(filePath string, maxBytes int64) ([]byte, error) {
	fi, err := os.Lstat(filePath)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%q must be a regular file", filePath)
	}
	if maxBytes > 0 && fi.Size() > maxBytes {
		return nil, fmt.Errorf("%q exceeds %d-byte limit", filePath, maxBytes)
	}
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ffi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !ffi.Mode().IsRegular() || !os.SameFile(fi, ffi) {
		return nil, fmt.Errorf("%q changed concurrently during open", filePath)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%q exceeds %d-byte limit", filePath, maxBytes)
	}
	return data, nil
}

func emitIngestSchema(stdout, stderr io.Writer) int {
	doc := map[string]any{
		"schema_version":       schema.SchemaVersion,
		"apply_schema_version": consistency.IngestApplyVersion,
		"description":          "Use apply v3. Legacy v2 accepted. Edited or unmarked targets require --replace <reviewed-path>.",
		"limits": map[string]any{
			"max_payload_bytes":          8 * 1024 * 1024,
			"max_batch_items":            128,
			"max_evidence_per_item":      32,
			"target_rel_path_prefix":     ".brain/wiki/",
			"target_extension":           ".md",
			"prepare_max_tokens":         16000,
			"prepare_max_files":          128,
			"prepare_max_input_paths":    128,
			"prepare_max_page_raw_bytes": 64 * 1024 * 1024,
			"prepare_max_walk_entries":   20000,
		},
		"evidence_rules": map[string]string{
			"text_or_code": "Provide 1-based inclusive line_start and line_end, sha256 from the package (at least 16 digits), and verbatim excerpt present in that line range.",
			"pdf":          "Provide 1-based page > 0 (do not combine with line_start/line_end), sha256, and verbatim excerpt from that page.",
			"docx":         "Provide 1-based paragraph range in line_start..line_end, sha256, and verbatim excerpt from that paragraph range.",
		},
		"batch_example": map[string]any{
			"schema_version": consistency.IngestApplyVersion,
			"items": []map[string]any{
				{
					"schema_version":  consistency.IngestApplyVersion,
					"target_rel_path": ".brain/wiki/architecture.md",
					"title":           "Broker TLS & Frame Limits",
					"kind":            "topic",
					"body":            "The broker enforces TLS 1.3 and a 4 MiB max frame limit.",
					"evidence": []map[string]any{
						{
							"path":       "config/broker.yaml",
							"line_start": 1,
							"line_end":   6,
							"sha256":     "<hash printed in the package, at least 16 digits>",
							"excerpt":    "max_frame_bytes: 4194304",
						},
					},
				},
			},
		},
		"single_example": map[string]any{
			"schema_version":  consistency.IngestApplyVersion,
			"target_rel_path": ".brain/wiki/spec-notes.md",
			"title":           "PDF Spec Summary",
			"kind":            "topic",
			"body":            "Page 2 defines the heartbeat timeout as 30s.",
			"evidence": []map[string]any{
				{
					"path":    "docs/spec.pdf",
					"page":    2,
					"sha256":  "<hash printed in the package, at least 16 digits>",
					"excerpt": "heartbeat timeout: 30s",
				},
			},
		},
	}
	return emitJSON(stdout, stderr, doc)
}

func emitJSON(stdout, stderr io.Writer, v any) int {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fail(stderr, "json", err)
	}
	_, _ = stdout.Write(append(b, '\n'))
	return 0
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// splitPathCSV splits comma-delimited file paths without trimming leading/trailing spaces
// so distinct Git paths such as " docs/a.txt" and "docs/a.txt" never collide.
func splitPathCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseArgs(fs *flag.FlagSet, args []string, boolNames ...string) bool {
	bools := make(map[string]bool, len(boolNames)+2)
	bools["h"] = true
	bools["help"] = true
	for _, b := range boolNames {
		bools[b] = true
	}
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			pos = append(pos, args[i:]...)
			break
		}
		if strings.HasPrefix(args[i], "-") && len(args[i]) > 1 {
			flags = append(flags, args[i])
			name := strings.TrimLeft(args[i], "-")
			if !strings.Contains(name, "=") && !bools[name] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			pos = append(pos, args[i])
		}
	}
	return fs.Parse(append(flags, pos...)) == nil
}
