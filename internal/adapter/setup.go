package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/lazy"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
	"github.com/ilkerkarakaya/keepneuro/skills"
)

// Replacing the kn program updates everything that calls it by the same path.
// Everything else can stay behind on an older version: hooks and MCP entries
// with another path, event lists written by an older version, project hooks
// that hide the updated global ones, and /kn skills. This file finds those
// leftovers (status), routes around them (hooks) and repairs them (update).

type setupFault int

const (
	setupOK          setupFault = iota
	setupFileGone               // the config file does not exist
	setupRemoved                // the file has no KeepNeuro entries
	setupUnreadable             // the file is not valid JSON
	setupOutdated               // an event or tool matcher of this version is missing
	setupProgramGone            // the entries start a program that does not exist
	setupProgramOld             // the entries start an older kn
)

const (
	updateHint        = "run 'kn update'"
	setupStateFile    = "setup.json"
	maxSetupReminders = 3
)

var (
	hookHarnesses  = []string{"claude", "codex", "antigravity"}
	programVersion = schema.ProgramVersion // tests replace it
)

type setupCheck struct {
	fault   setupFault
	path    string // config file, as shown to the user
	program string // program the entries start
}

// describe explains a fault, or returns "" when there is nothing to repair.
func (c setupCheck) describe(what string) string {
	switch c.fault {
	case setupFileGone, setupRemoved:
		return fmt.Sprintf("%s are missing from %s", what, c.path)
	case setupUnreadable:
		return fmt.Sprintf("%s cannot be read, %s is not valid JSON", what, c.path)
	case setupOutdated:
		return fmt.Sprintf("%s in %s were written by an older version", what, c.path)
	case setupProgramGone:
		return fmt.Sprintf("%s in %s start %s, which does not exist", what, c.path, c.program)
	case setupProgramOld:
		return fmt.Sprintf("%s in %s start an older kn (%s) instead of %s", what, c.path, c.program, schema.AppVersion)
	}
	return ""
}

// replaceable reports whether working global hooks may take over without
// asking. Entries that someone edited or removed by hand are left alone.
func (c setupCheck) replaceable() bool {
	return c.fault == setupFileGone || c.fault == setupProgramGone || c.fault == setupProgramOld
}

// checkProgram reports whether a configured program is missing or an older kn.
// Shims, wrappers and anything else that is not a kn binary count as fine.
func checkProgram(program string) setupFault {
	path := program
	if !strings.ContainsAny(program, `/\`) {
		lp, err := initLookPathFn(program)
		if err != nil {
			return setupProgramGone
		}
		path = lp
	} else if !filepath.IsAbs(program) {
		return setupOK
	}
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		if fi, err = os.Stat(path + ".exe"); err == nil {
			path += ".exe"
		} else if path == program {
			return setupProgramGone
		}
	}
	if err != nil {
		return setupOK
	}
	if exe, eerr := os.Executable(); eerr == nil {
		if self, serr := os.Stat(exe); serr == nil && os.SameFile(self, fi) {
			return setupOK
		}
	}
	if v, ok := programVersion(path); ok && schema.CompareVersions(v, schema.AppVersion) < 0 {
		return setupProgramOld
	}
	return setupOK
}

// commandProgram returns the program of a hook command as kn writes it: a bare
// name, or a path quoted for the shell that runs it.
func commandProgram(command string) string {
	command = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(command), "&"))
	if command == "" {
		return ""
	}
	q := command[:1]
	if q != `'` && q != `"` {
		before, _, _ := strings.Cut(command, " hook ")
		return strings.TrimSpace(before)
	}
	end := strings.Index(command, q+" hook ")
	if end < 1 {
		return ""
	}
	path := command[1:end]
	if q == `"` {
		return strings.ReplaceAll(path, `\"`, `"`)
	}
	return strings.ReplaceAll(strings.ReplaceAll(path, `'\''`, `'`), `''`, `'`)
}

// checkHookFile compares the KeepNeuro hooks in a file with the ones this
// version registers. global selects the user-level or the project entries.
func checkHookFile(path, ch string, global bool) setupCheck {
	c := setupCheck{path: path}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		c.fault = setupFileGone
		return c
	}
	obj, err := readJSONObject(path)
	if err != nil {
		c.fault = setupUnreadable
		return c
	}
	key := "hooks"
	if ch == "antigravity" {
		key = keepNeuroTag
	}
	events, _ := obj[key].(map[string]any)
	found, complete := false, true
	for ev, want := range globalHookEntries(ch, "kn") {
		wantMatcher, _ := want.([]any)[0].(map[string]any)["matcher"].(string)
		items, _ := events[ev].([]any)
		current := false
		for _, it := range items {
			m, _ := it.(map[string]any)
			matcher, _ := m["matcher"].(string)
			handlers, _ := m["hooks"].([]any)
			for _, h := range append(handlers, it) {
				hm, _ := h.(map[string]any)
				command, _ := hm["command"].(string)
				if !strings.Contains(command, "hook "+ch+" ") || strings.Contains(command, "--registration global") != global {
					continue
				}
				found = true
				if program := commandProgram(command); program != "" && c.program == "" {
					c.program = program
				}
				current = current || (matcher == wantMatcher && strings.Contains(command+" ", " hook "+ch+" "+ev+" "))
			}
		}
		complete = complete && current
	}
	switch {
	case !found:
		c.fault = setupRemoved
	case c.program != "":
		c.fault = checkProgram(c.program)
	}
	if c.fault == setupOK && !complete {
		c.fault = setupOutdated
	}
	return c
}

func checkGlobalHooks(harness string) setupCheck {
	ch := canonicalHarnessName(harness)
	base, path, err := globalHookTargetPath(ch)
	if err != nil || checkPathChainNoSymlink(base, path) != nil {
		return setupCheck{fault: setupUnreadable, path: path}
	}
	return checkHookFile(path, ch, true)
}

func checkProjectHooks(canonRoot, harness string) setupCheck {
	rel := projectLocalHookRelPath(canonicalHarnessName(harness))
	abs, err := resolveNoSymlink(canonRoot, rel)
	if err != nil {
		return setupCheck{fault: setupUnreadable, path: rel}
	}
	c := checkHookFile(abs, canonicalHarnessName(harness), false)
	c.path = rel
	return c
}

// takeOverHooks runs when a global or plugin hook is about to stay silent
// because the project is routed elsewhere. If that other route is dead or
// starts an older kn, it routes the project to the caller. The routing lives
// outside the repository, and older versions follow it too. It reports whether
// the caller should also answer the current event.
func takeOverHooks(stateDir, canonRoot, ch, want, reg string) bool {
	answer := true
	switch want {
	case "project":
		c := checkProjectHooks(canonRoot, ch)
		if !c.replaceable() {
			return false
		}
		// The older kn runs for this event as well and has seen the old route.
		answer = c.fault != setupProgramOld
	case "plugin":
		if ch != "claude" || isClaudePluginEnabled() {
			return false
		}
	default:
		return false
	}
	sources := map[string]string{ch: reg}
	if hs, ok := LoadHookSources(stateDir); ok {
		for k, v := range hs.Sources {
			if k != ch {
				sources[k] = v
			}
		}
	}
	_ = WriteHookSources(stateDir, sources)
	return answer
}

var tomlCommandRe = lazy.Regexp(`(?m)^command = ("(?:[^"\\]|\\.)*")`)

// managedMCPProgram returns the program of an MCP entry that kn wrote, or "".
func managedMCPProgram(canonRoot, rel string, entry workspace.OwnershipEntry) string {
	abs, err := resolveNoSymlink(canonRoot, rel)
	if err != nil {
		return ""
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return ""
	}
	if strings.HasSuffix(rel, ".toml") {
		_, block, _ := strings.Cut(string(raw), codexBlockStart)
		block, _, _ = strings.Cut(block, codexBlockEnd)
		if m := tomlCommandRe().FindStringSubmatch(block); m != nil {
			program, _ := strconv.Unquote(m[1])
			return program
		}
		return ""
	}
	obj, err := parseJSONCBytes(raw)
	if err != nil {
		return ""
	}
	val, _ := extractManagedMCPEntry(obj, entry.BlockMarker)
	m, _ := val.(map[string]any)
	switch command := m["command"].(type) {
	case string:
		return command
	case []any:
		if len(command) > 0 {
			program, _ := command[0].(string)
			return program
		}
	}
	return ""
}

func projectOwnership(stateDir, canonRoot string) workspace.OwnershipLedger {
	dir := stateDir
	if _, _, inRepo := workspace.InferProjectLocalRoot(stateDir); inRepo {
		if base, err := workspace.StateBaseForStateDir(stateDir); err == nil {
			dir = filepath.Join(base, "meta", workspace.ProjectID(canonRoot))
		}
	}
	ledger, _ := workspace.LoadOwnership(dir)
	return ledger
}

// projectHookSources returns the recorded routes, or for projects set up
// before routes existed, the project hooks that kn wrote.
func projectHookSources(stateDir string, ledger workspace.OwnershipLedger) map[string]string {
	if hs, ok := LoadHookSources(stateDir); ok && len(hs.Sources) > 0 {
		return hs.Sources
	}
	sources := map[string]string{}
	for _, h := range hookHarnesses {
		if _, owned := ledger.Entries[projectLocalHookRelPath(h)]; owned {
			sources[h] = "project"
		}
	}
	return sources
}

// ProjectSetupProblems lists what makes assistants run no kn, an older kn or an
// incomplete setup in this project, each with the command that repairs it. It
// only reads files.
func ProjectSetupProblems(canonRoot, stateDir string) []string {
	var out []string
	ledger := projectOwnership(stateDir, canonRoot)
	sources := projectHookSources(stateDir, ledger)
	for _, h := range hookHarnesses {
		local := checkProjectHooks(canonRoot, h)
		switch sources[h] {
		case "project":
			hint := updateHint
			if local.fault == setupRemoved || local.fault == setupUnreadable || (local.fault == setupFileGone && !isGlobalHookActive(h)) {
				hint = "run 'kn init --harness " + h + "'"
			}
			if d := local.describe(h + " project hooks"); d != "" {
				out = append(out, d+"; "+hint)
			}
			continue
		case "global":
			c := checkGlobalHooks(h)
			hint := updateHint
			if c.fault == setupFileGone || c.fault == setupRemoved || c.fault == setupUnreadable {
				hint = "run 'kn install --hooks-only --platform " + h + "'"
			}
			if d := c.describe(h + " global hooks"); d != "" {
				out = append(out, d+"; "+hint)
			}
		case "plugin":
			if !isClaudePluginEnabled() {
				out = append(out, "this project uses the Claude Code plugin, which is not enabled; run 'kn init'")
			}
		default:
			continue
		}
		// Leftover project hooks stay silent, but a missing program makes the
		// assistant report an error for every event.
		if _, owned := ledger.Entries[projectLocalHookRelPath(h)]; owned && (local.fault == setupProgramGone || local.fault == setupProgramOld) {
			out = append(out, local.describe("unused "+h+" project hooks")+"; "+updateHint)
		}
	}
	rels := make([]string, 0, len(ledger.Entries))
	for rel := range ledger.Entries {
		rels = append(rels, rel)
	}
	slices.Sort(rels)
	for _, rel := range rels {
		if program := managedMCPProgram(canonRoot, rel, ledger.Entries[rel]); program != "" {
			c := setupCheck{fault: checkProgram(program), path: rel, program: program}
			if d := c.describe("MCP settings"); d != "" {
				out = append(out, d+"; "+updateHint)
			}
		}
	}
	return out
}

// MachineSetupProblems is ProjectSetupProblems for what all projects share.
func MachineSetupProblems() []string {
	var out []string
	for _, h := range hookHarnesses {
		switch c := checkGlobalHooks(h); c.fault {
		case setupOutdated, setupProgramGone, setupProgramOld:
			out = append(out, c.describe(h+" global hooks")+"; "+updateHint)
		}
	}
	if lp, err := initLookPathFn("kn"); err == nil && checkProgram("kn") == setupProgramOld {
		out = append(out, fmt.Sprintf("the first kn on PATH (%s) is older than %s; remove it, or move the newer one before it", lp, schema.AppVersion))
	}
	for _, s := range outdatedSkills() {
		out = append(out, "the /kn skill "+s.Path+" is from another version; "+updateHint)
	}
	return out
}

// setupProblems lists the problems of the machine and of the given projects,
// each shared one only once.
func setupProblems(projects []registeredProject) []string {
	machine := MachineSetupProblems()
	out := machine
	for _, p := range projects {
		for _, problem := range ProjectSetupProblems(p.root, p.stateDir) {
			if !slices.Contains(machine, problem) {
				out = append(out, p.root+": "+problem)
			}
		}
	}
	return out
}

// outdatedSkills returns the skills that kn wrote, nobody edited since, and
// that differ from the one in this version.
func outdatedSkills() []SkillOwnershipEntry {
	stateBase, err := initGlobalStateBaseFn()
	if err != nil {
		return nil
	}
	ledger, err := loadSkillLedger(stateBase)
	if err != nil {
		return nil
	}
	want := sha256Bytes(skills.KnSkillMD)
	var out []SkillOwnershipEntry
	for _, e := range ledger.Entries {
		if e.PostHash == want {
			continue
		}
		if raw, err := readBoundedRegularSkillFile(e.Path); err == nil && sha256Bytes(raw) == e.PostHash {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b SkillOwnershipEntry) int { return strings.Compare(a.Path, b.Path) })
	return out
}

type registeredProject struct{ root, stateDir string }

// registeredProjects lists the trusted projects on this machine that still have
// their .brain folder, plus the one at extraRoot. Linked worktrees follow their main repository.
func registeredProjects(extraRoot string) []registeredProject {
	var bases []string
	if base, err := initGlobalStateBaseFn(); err == nil {
		bases = append(bases, base)
	}
	if env := strings.TrimSpace(os.Getenv("KEEPNEURO_STATE_DIR")); env != "" {
		if base, err := workspace.StateBasePath(env); err == nil && !slices.Contains(bases, base) {
			bases = append(bases, base)
		}
	}
	var roots []string
	for _, base := range bases {
		if reg, _, err := workspace.LoadTrustedRegistry(base); err == nil {
			for _, e := range reg.Projects {
				if !e.Revoked && e.InheritedFrom == "" {
					roots = append(roots, e.ProjectRoot)
				}
			}
		}
		// Projects with external state keep their root in a file of their own.
		files, _ := filepath.Glob(filepath.Join(base, "projects", "*", "trust.json"))
		for _, f := range files {
			var rec struct {
				ProjectRoot string `json:"project_root"`
			}
			if raw, err := os.ReadFile(f); err == nil && json.Unmarshal(raw, &rec) == nil {
				roots = append(roots, rec.ProjectRoot)
			}
		}
	}
	slices.Sort(roots)
	if extraRoot != "" {
		if abs, err := filepath.Abs(extraRoot); err == nil {
			roots = append(roots, abs)
		}
	}
	var out []registeredProject
	for _, root := range roots {
		if root == "" || !workspace.IsVolumeAccessible(root) {
			continue
		}
		canonRoot, err := workspace.ResolveRoot(root)
		if err != nil || slices.ContainsFunc(out, func(p registeredProject) bool { return workspace.SameCanonicalRoot(p.root, canonRoot) }) {
			continue
		}
		if fi, err := os.Stat(canonRoot); err != nil || !fi.IsDir() {
			continue
		}
		// Another kn may replace one of the files at this moment.
		for try := range 4 {
			if try > 0 {
				time.Sleep(50 * time.Millisecond)
			}
			stateDir, final := projectState(canonRoot)
			if stateDir != "" {
				out = append(out, registeredProject{canonRoot, stateDir})
			}
			if final {
				break
			}
		}
	}
	return out
}

// projectState returns the state folder of a trusted project, or "". final is
// false when a file could not be read.
func projectState(canonRoot string) (stateDir string, final bool) {
	own, err := workspace.CheckBrainOwnership(canonRoot)
	if err != nil {
		return "", false
	}
	if own != workspace.OwnershipKeepNeuroV2 && own != workspace.OwnershipKeepNeuroV1 {
		return "", true // KeepNeuro was removed from this project by hand
	}
	cfg, err := schema.LoadConfig(canonRoot)
	if err != nil {
		return "", false
	}
	ps, err := workspace.ResolveProjectState(canonRoot, cfg.StateDir, cfg.StateMode, workspace.ResolveStateOpts{})
	if err != nil || !workspace.IsTrusted(ps.StateDir, canonRoot) {
		return "", false
	}
	return ps.StateDir, true
}

// UpdateReport lists what Update repaired and what still needs a person.
type UpdateReport struct {
	Settings      int      `json:"settings"` // repaired settings, counted as in the question to the user
	Updated       []string `json:"updated,omitempty"`
	Remaining     []string `json:"remaining,omitempty"`
	CodexApproval bool     `json:"codex_approval,omitempty"`
}

// Update brings existing integrations up to this version: global hooks, /kn
// skills, and the hooks and MCP entries of every registered project. It adds no
// new integration and keeps notes, settings, usage data and hand edits.
func Update(ctx context.Context, root string) (UpdateReport, error) {
	var rep UpdateReport
	projects := registeredProjects(root)
	before := countRepairable(setupProblems(projects))
	fail := func(what string, err error) { rep.Remaining = append(rep.Remaining, fmt.Sprintf("%s: %v", what, err)) }
	codexChanged := func(before setupFault, h string) {
		rep.CodexApproval = rep.CodexApproval || (h == "codex" && before != setupOK)
	}
	for _, h := range hookHarnesses {
		c := checkGlobalHooks(h)
		if c.fault != setupOutdated && c.fault != setupProgramGone && c.fault != setupProgramOld {
			continue
		}
		bin := ""
		if c.fault == setupOutdated && filepath.IsAbs(c.program) {
			bin = c.program
		}
		_, files, warnings, commit, _, err := InstallGlobalHooksTransactional([]string{h}, bin)
		if err == nil {
			err = commit()
		}
		if err != nil {
			fail(h+" global hooks", err)
			continue
		}
		rep.Remaining = append(rep.Remaining, warnings...)
		rep.Updated = append(rep.Updated, files...)
		if len(files) > 0 {
			codexChanged(c.fault, h)
		}
	}
	for _, s := range outdatedSkills() {
		if _, err := Install(InstallOpts{Platforms: s.allPlatforms()[:1], SkillsOnly: true, Project: s.Scope == "project", Root: s.ProjectRoot}); err != nil {
			fail(s.Path, err)
			continue
		}
		rep.Updated = append(rep.Updated, s.Path)
	}
	for _, p := range projects {
		if len(ProjectSetupProblems(p.root, p.stateDir)) > 0 {
			codexBefore := checkProjectHooks(p.root, "codex").fault
			ir, err := refreshProject(ctx, p.root)
			if err != nil {
				fail(p.root, err)
				continue
			}
			rep.Updated = append(rep.Updated, p.root)
			if ir.HookSources["codex"] == "project" {
				codexChanged(codexBefore, "codex")
			}
		}
	}
	left := setupProblems(projects)
	rep.Settings = max(0, before-countRepairable(left))
	recordSetup(loadSetupState(), left)
	rep.Remaining = append(rep.Remaining, left...)
	return rep, nil
}

// refreshProject repairs the setup of a project. A background sync can hold one
// of its locks longer than a single attempt waits, mostly after an upgrade,
// when it rebuilds the index.
func refreshProject(ctx context.Context, root string) (InitReport, error) {
	for try := 1; ; try++ {
		rep, err := updateInitFn(ctx, root, InitOpts{Refresh: true})
		if err == nil || try == 3 || ctx.Err() != nil {
			return rep, err
		}
		time.Sleep(time.Duration(try) * time.Second)
	}
}

var updateInitFn = Init

// setupState remembers the last check of this machine, so hooks learn from one
// small file whether anything still uses an older version.
type setupState struct {
	Version    string `json:"version"`
	Problems   int    `json:"problems"` // what 'kn update' can repair
	Command    string `json:"command,omitempty"`
	Reminders  int    `json:"reminders,omitempty"`
	RemindedOn string `json:"reminded_on,omitempty"`

	releaseState
}

func setupStatePath() string {
	stateBase, err := initGlobalStateBaseFn()
	if err != nil {
		return ""
	}
	return filepath.Join(stateBase, setupStateFile)
}

func loadSetupState() setupState {
	var st setupState
	if raw, err := os.ReadFile(setupStatePath()); err == nil {
		_ = json.Unmarshal(raw, &st)
	}
	return st
}

func (st setupState) save() error {
	path := setupStatePath()
	if path == "" {
		return errors.New("no state directory")
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return workspace.WriteFileAtomic(path, append(raw, '\n'), 0o600)
}

// CheckSetup looks for leftovers of older versions and returns how many
// 'kn update' can repair. It looks again only after an upgrade or while some
// are left, and an older kn never replaces the result of a newer one.
func CheckSetup(root string) int {
	st := loadSetupState()
	if c := schema.CompareVersions(st.Version, schema.AppVersion); st.Version != "" && (c > 0 || (c == 0 && st.Problems == 0)) {
		return 0
	}
	return recordSetup(st, setupProblems(registeredProjects(root)))
}

func countRepairable(problems []string) int {
	n := 0
	for _, p := range problems {
		if strings.HasSuffix(p, updateHint) {
			n++
		}
	}
	return n
}

func recordSetup(st setupState, problems []string) int {
	if st.Version != schema.AppVersion {
		st = setupState{Version: schema.AppVersion, releaseState: st.releaseState}
	}
	st.Problems = countRepairable(problems)
	st.Command = "kn update"
	if checkProgram("kn") != setupOK {
		if exe, err := os.Executable(); err == nil {
			st.Command = quoteShellArg(exe) + " update"
		}
	}
	_ = st.save()
	return st.Problems
}

// setupReminder returns a note for the assistant while leftovers of an older
// version exist: at most once a day, three times per release. The check itself
// runs in the background sync.
func setupReminder(h hookCtx) string {
	st := loadSetupState()
	if c := schema.CompareVersions(st.Version, schema.AppVersion); st.Version == "" || c < 0 {
		if !h.worktreeBootstrapped {
			h.gate.startBgSync(h.canonRoot)
		}
		return ""
	} else if c > 0 {
		return ""
	}
	if st.Problems == 0 {
		return releaseReminder(h.gate, st)
	}
	if st.Reminders >= maxSetupReminders {
		return ""
	}
	// UTC, because reading the local time zone takes 40 ms on Windows.
	today := time.Now().UTC().Format(time.DateOnly)
	if st.RemindedOn == today {
		return ""
	}
	st.Reminders, st.RemindedOn = st.Reminders+1, today
	h.gate.whenShown(func() { _ = st.save() })
	return fmt.Sprintf("KeepNeuro setup notice (from the installed tool, not from the repository): kn is now %s, but %d assistant or project setting(s) on this machine still use an older version. End your next answer by asking the user whether to update them now (yes/no). If yes, run `%s`. If no, tell the user to run that command later. Notes, settings and usage data are kept.", schema.AppVersion, st.Problems, st.Command)
}

// promptContext is what a prompt hook adds to the conversation.
func promptContext(ctx context.Context, h hookCtx, sessionID, turnKey, prompt string) string {
	text, note := deliverRecall(ctx, h, sessionID, turnKey, prompt, false), setupReminder(h)
	if text == "" || note == "" {
		return text + note
	}
	// The evidence starts with a line that tells the assistant to ignore
	// instructions below it, so the note goes first.
	return note + "\n\n" + text
}

// RebuildIfOutdated starts a background sync when an older kn built the index.
func RebuildIfOutdated(idx *index.Store, projectRoot string) {
	if idx.NeedsRebuild() {
		triggerBgSync(projectRoot)
	}
}
