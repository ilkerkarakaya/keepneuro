package adapter

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
	"github.com/ilkerkarakaya/keepneuro/skills"
)

func TestEmbeddedKnSkillFrontmatterAndMarker(t *testing.T) {
	raw := strings.ReplaceAll(string(skills.KnSkillMD), "\r\n", "\n")
	if !strings.HasPrefix(raw, "---\n") {
		t.Fatalf("SKILL.md must begin with YAML frontmatter")
	}
	endFM := strings.Index(raw[4:], "\n---\n")
	if endFM < 0 {
		t.Fatalf("SKILL.md frontmatter must be properly closed")
	}
	fm := raw[4 : 4+endFM]
	body := raw[4+endFM+5:]
	for _, want := range []string{"name: kn", "disable-model-invocation: true", "description:"} {
		if !strings.Contains(fm, want) {
			t.Fatalf("SKILL.md frontmatter missing %q:\n%s", want, fm)
		}
	}
	if strings.Contains(fm, skills.KnSkillMarker) {
		t.Fatalf("ownership marker must be below YAML frontmatter, not inside it")
	}
	if !strings.Contains(body, skills.KnSkillMarker) {
		t.Fatalf("SKILL.md body missing ownership marker %q", skills.KnSkillMarker)
	}
}

func TestInstallGlobalSkillsDedupeForceBackupAndUninstall(t *testing.T) {
	fakeHome, stateBase := setupHermeticGlobalEnv(t)
	fakeBin := filepath.Join(fakeHome, "bin", "kn-test")
	_ = os.MkdirAll(filepath.Dir(fakeBin), 0o755)
	_ = os.WriteFile(fakeBin, []byte("bin"), 0o755)

	// Pre-create a legacy ~/.claude/commands/kn.md to verify non-destructive shadow warning.
	legacyCmd := filepath.Join(fakeHome, ".claude", "commands", "kn.md")
	writeTestFile(t, legacyCmd, "# Legacy user kn command\n")

	// 1. Dry-run must create ZERO files or directories in stateBase or fakeHome skills dirs.
	dryRep, err := Install(InstallOpts{
		Platforms:  []string{"claude", "codex", "agents", "antigravity"},
		BinaryPath: fakeBin,
		DryRun:     true,
	})
	if err != nil {
		t.Fatalf("Install dry-run failed: %v", err)
	}
	if !dryRep.DryRun || len(dryRep.Planned) == 0 {
		t.Fatalf("expected dry-run planned actions, got %+v", dryRep)
	}
	if _, serr := os.Stat(filepath.Join(stateBase, skillsOwnershipFile)); !os.IsNotExist(serr) {
		t.Fatalf("dry-run must not create skills-ownership.json")
	}
	if _, serr := os.Stat(filepath.Join(fakeHome, ".claude", "skills", "kn", "SKILL.md")); !os.IsNotExist(serr) {
		t.Fatalf("dry-run must not write SKILL.md")
	}
	foundShadowWarn := false
	for _, w := range dryRep.Warnings {
		if strings.Contains(w, "may shadow") {
			foundShadowWarn = true
		}
	}
	if !foundShadowWarn {
		t.Fatalf("expected legacy commands/kn.md shadow warning, got %+v", dryRep.Warnings)
	}

	// 2. Real install: codex + agents share ~/.agents/skills/kn/SKILL.md and must deduplicate.
	rep, err := Install(InstallOpts{
		Platforms:  []string{"claude", "codex", "agents", "antigravity"},
		BinaryPath: fakeBin,
	})
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	if len(rep.SkillsInstalled) != 3 {
		t.Fatalf("expected 3 deduplicated skill paths (claude, shared agents/codex, antigravity), got %d: %+v", len(rep.SkillsInstalled), rep.SkillsInstalled)
	}
	if len(rep.HooksInstalled) != 3 {
		t.Fatalf("expected 3 global hooks installed (claude, codex, antigravity), got %+v", rep.HooksInstalled)
	}
	// Legacy command file must be untouched.
	gotLegacy, _ := os.ReadFile(legacyCmd)
	if string(gotLegacy) != "# Legacy user kn command\n" {
		t.Fatalf("legacy commands/kn.md was unexpectedly modified: %q", string(gotLegacy))
	}

	// 3. Re-running Install must be idempotent (all unchanged).
	rep2, err := Install(InstallOpts{
		Platforms:  []string{"claude", "codex", "agents", "antigravity"},
		BinaryPath: fakeBin,
	})
	if err != nil {
		t.Fatalf("Install idempotent re-run failed: %v", err)
	}
	if len(rep2.SkillsInstalled) != 0 || len(rep2.SkillsUnchanged) != 3 {
		t.Fatalf("expected 0 installed and 3 unchanged on re-run, got installed=%+v unchanged=%+v", rep2.SkillsInstalled, rep2.SkillsUnchanged)
	}

	// 4. User-edited skill must be preserved during uninstall while untouched skills are removed.
	agySkill := filepath.Join(fakeHome, ".gemini", "config", "skills", "kn", "SKILL.md")
	writeTestFile(t, agySkill, "# User customized kn skill\n")

	unRep, err := Uninstall(InstallOpts{})
	if err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	if !slices.Contains(unRep.Removed, filepath.Join(fakeHome, ".claude", "skills", "kn", "SKILL.md")) {
		t.Fatalf("expected claude skill removed, got removed=%+v", unRep.Removed)
	}
	if _, serr := os.Stat(agySkill); serr != nil {
		t.Fatalf("user-edited antigravity skill must be preserved, stat err=%v", serr)
	}
	hasConflict := false
	for _, w := range unRep.Warnings {
		if strings.Contains(w, "preserved user-edited KeepNeuro skill") {
			hasConflict = true
		}
	}
	if !hasConflict {
		t.Fatalf("expected conflict warning for user-edited skill, got warnings=%+v", unRep.Warnings)
	}

	// 5. Force-replace a foreign cursor skill with backup, then verify uninstall restores exact original bytes.
	cursorSkill := filepath.Join(fakeHome, ".cursor", "skills", "kn", "SKILL.md")
	origForeign := []byte("# Custom foreign cursor skill\n")
	writeTestFile(t, cursorSkill, string(origForeign))

	noForceRep, err := Install(InstallOpts{Platforms: []string{"cursor"}, SkillsOnly: true})
	if err != nil {
		t.Fatalf("Install without --force failed: %v", err)
	}
	if len(noForceRep.SkillsInstalled) != 0 || len(noForceRep.Warnings) == 0 {
		t.Fatalf("expected foreign skill preserved without --force, got %+v", noForceRep)
	}
	if cur, _ := os.ReadFile(cursorSkill); !bytes.Equal(cur, origForeign) {
		t.Fatalf("foreign skill modified without --force")
	}

	forceRep, err := Install(InstallOpts{Platforms: []string{"cursor"}, SkillsOnly: true, Force: true})
	if err != nil {
		t.Fatalf("Install --force failed: %v", err)
	}
	if len(forceRep.SkillsInstalled) != 1 {
		t.Fatalf("expected cursor skill replaced with --force, got %+v", forceRep)
	}
	if cur, _ := os.ReadFile(cursorSkill); !bytes.Equal(cur, skills.KnSkillMD) {
		t.Fatalf("expected cursor skill to contain canonical SKILL.md after --force")
	}

	restoreRep, err := Uninstall(InstallOpts{Platforms: []string{"cursor"}, SkillsOnly: true})
	if err != nil {
		t.Fatalf("Uninstall cursor skill failed: %v", err)
	}
	if !slices.Contains(restoreRep.Restored, cursorSkill) {
		t.Fatalf("expected cursor skill restored from backup, got %+v", restoreRep)
	}
	if cur, _ := os.ReadFile(cursorSkill); !bytes.Equal(cur, origForeign) {
		t.Fatalf("expected exact original foreign skill bytes restored, got %q", string(cur))
	}
}

func TestInstallSkipsClaudeGlobalHooksWhenPluginActiveAndNeverPassesEmptyList(t *testing.T) {
	fakeHome, _ := setupHermeticGlobalEnv(t)
	fakeBin := filepath.Join(fakeHome, "bin", "kn-test")
	writeTestFile(t, fakeBin, "bin")

	// Enable KeepNeuro Claude Code plugin in ~/.claude/settings.json.
	claudeSettings := filepath.Join(fakeHome, ".claude", "settings.json")
	writeTestFile(t, claudeSettings, "{\n  \"enabledPlugins\": {\n    \"keepneuro@keepneuro-marketplace\": true\n  }\n}\n")

	// Also make codex look installed on PATH to ensure empty hookHarnesses doesn't trigger autodetection!
	origLP := initLookPathFn
	initLookPathFn = func(file string) (string, error) {
		if file == "codex" || file == "kn" {
			return fakeBin, nil
		}
		return "", os.ErrNotExist
	}
	t.Cleanup(func() { initLookPathFn = origLP })

	rep, err := Install(InstallOpts{Platforms: []string{"claude"}, BinaryPath: fakeBin})
	if err != nil {
		t.Fatalf("Install claude with active plugin failed: %v", err)
	}
	if len(rep.HooksInstalled) != 0 {
		t.Fatalf("expected 0 global hooks installed when claude plugin is active (must NOT auto-detect codex), got %+v", rep.HooksInstalled)
	}
	if _, serr := os.Stat(filepath.Join(fakeHome, ".codex", "hooks.json")); !os.IsNotExist(serr) {
		t.Fatalf("codex hooks must NOT be created when only --platform claude was requested")
	}
	if len(rep.SkillsInstalled) != 1 {
		t.Fatalf("expected claude SKILL.md installed, got %+v", rep.SkillsInstalled)
	}
}

func TestInstallProjectCodexSkillDoesNotActivateAntigravityAndDeinitCleansUp(t *testing.T) {
	fakeHome, _ := setupHermeticGlobalEnv(t)
	repo := filepath.Join(fakeHome, "repos", "demo")
	_ = os.MkdirAll(repo, 0o755)
	writeTestFile(t, filepath.Join(repo, "README.md"), "# Demo\nPort is 8080.\n")

	origLP := initLookPathFn
	initLookPathFn = func(file string) (string, error) {
		if file == "codex" || file == "kn" {
			return filepath.Join(fakeHome, "bin", file), nil
		}
		return "", os.ErrNotExist
	}
	t.Cleanup(func() { initLookPathFn = origLP })

	// 1. Install project-scoped Codex skill -> writes .agents/skills/kn/SKILL.md.
	irep, err := Install(InstallOpts{
		Platforms: []string{"codex"},
		Project:   true,
		Root:      repo,
	})
	if err != nil {
		t.Fatalf("Install --project codex failed: %v", err)
	}
	if !slices.Contains(irep.SkillsInstalled, ".agents/skills/kn/SKILL.md") {
		t.Fatalf("expected .agents/skills/kn/SKILL.md installed, got %+v", irep)
	}

	// 2. Running kn init with no flags must detect codex (via PATH), NOT falsely activate Antigravity!
	initRep, err := Init(context.Background(), repo, InitOpts{})
	if err != nil {
		t.Fatalf("Init after project skill install failed: %v", err)
	}
	if slices.Contains(initRep.Harnesses, "antigravity") {
		t.Fatalf("skills-only .agents/ directory must NOT falsely activate Antigravity hooks; got harnesses=%+v", initRep.Harnesses)
	}
	if !slices.Contains(initRep.Harnesses, "codex") {
		t.Fatalf("expected codex detected from PATH, got harnesses=%+v", initRep.Harnesses)
	}

	// 3. Managed skill directory must be excluded from indexing (ignored by default).
	matcher, merr := workspace.NewIgnoreMatcher(repo)
	if merr != nil {
		t.Fatalf("NewIgnoreMatcher: %v", merr)
	}
	for _, skillRel := range []string{
		".agents/skills/kn/SKILL.md",
		".claude/skills/kn/SKILL.md",
		".cursor/skills/kn/SKILL.md",
		".github/skills/kn/SKILL.md",
		".gemini/skills/kn/SKILL.md",
		".windsurf/skills/kn/SKILL.md",
	} {
		if !matcher.Match(skillRel, false) {
			t.Fatalf("expected managed skill path %q to be excluded by default ignore rules", skillRel)
		}
	}

	// 4. kn deinit --apply must cleanly remove the project-scoped skill and emptied .agents/ directory.
	drep, err := Deinit(repo, true)
	if err != nil {
		t.Fatalf("Deinit --apply failed: %v", err)
	}
	if !slices.Contains(drep.Removed, ".agents/skills/kn/SKILL.md") {
		t.Fatalf("expected Deinit --apply to remove project-scoped skill, got removed=%+v", drep.Removed)
	}
	if _, serr := os.Stat(filepath.Join(repo, ".agents")); !os.IsNotExist(serr) {
		t.Fatalf("expected emptied .agents/ directory to be removed after Deinit --apply")
	}
}

func TestInstallUninstallScopeIsolationAndBackupPreservation(t *testing.T) {
	fakeHome, stateBase := setupHermeticGlobalEnv(t)
	fakeBin := filepath.Join(fakeHome, "bin", "kn-test")
	writeTestFile(t, fakeBin, "bin")

	// Install claude + codex + agents globally.
	rep, err := Install(InstallOpts{
		Platforms:  []string{"claude", "codex", "agents"},
		BinaryPath: fakeBin,
	})
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	if len(rep.HooksInstalled) != 2 || len(rep.SkillsInstalled) != 2 {
		t.Fatalf("expected 2 hooks (claude,codex) and 2 deduplicated skills, got hooks=%+v skills=%+v", rep.HooksInstalled, rep.SkillsInstalled)
	}
	claudeSkill := filepath.Join(fakeHome, ".claude", "skills", "kn", "SKILL.md")
	sharedSkill := filepath.Join(fakeHome, ".agents", "skills", "kn", "SKILL.md")
	codexHooks := filepath.Join(fakeHome, ".codex", "hooks.json")
	claudeSettings := filepath.Join(fakeHome, ".claude", "settings.json")

	// 1. Uninstall ONLY codex (--platform codex --uninstall):
	//    - removes codex global hook
	//    - leaves claude global hook + claude skill untouched
	//    - detaches codex from shared ~/.agents/skills/kn/SKILL.md while keeping it for agents!
	uCodex, err := Uninstall(InstallOpts{Platforms: []string{"codex"}})
	if err != nil {
		t.Fatalf("Uninstall --platform codex failed: %v", err)
	}
	if _, serr := os.Stat(codexHooks); !os.IsNotExist(serr) {
		t.Fatalf("expected codex hooks removed, still exists: %s", codexHooks)
	}
	if _, serr := os.Stat(claudeSettings); serr != nil {
		t.Fatalf("claude global hooks must remain intact when uninstalling only codex")
	}
	if _, serr := os.Stat(claudeSkill); serr != nil {
		t.Fatalf("claude skill must remain intact when uninstalling only codex")
	}
	if _, serr := os.Stat(sharedSkill); serr != nil {
		t.Fatalf("shared agents/codex skill must remain intact because agents still owns it; rep=%+v", uCodex)
	}

	// 2. DeinitGlobalHooks(true) removes remaining global hooks ONLY and NEVER removes global skills!
	if _, err := DeinitGlobalHooks(true); err != nil {
		t.Fatalf("DeinitGlobalHooks(true): %v", err)
	}
	if _, serr := os.Stat(claudeSkill); serr != nil {
		t.Fatalf("DeinitGlobalHooks must NOT remove global skills")
	}
	if _, serr := os.Stat(sharedSkill); serr != nil {
		t.Fatalf("DeinitGlobalHooks must NOT remove shared global skill")
	}

	// 3. Uninstall --platform agents now removes the shared skill since agents was the last owner.
	uAgents, err := Uninstall(InstallOpts{Platforms: []string{"agents"}, SkillsOnly: true})
	if err != nil {
		t.Fatalf("Uninstall --platform agents failed: %v", err)
	}
	if !slices.Contains(uAgents.Removed, sharedSkill) {
		t.Fatalf("expected shared skill removed once last owning platform uninstalled, got %+v", uAgents)
	}

	// 4. Pre-existing unmanaged identical file committed by a teammate must NEVER be adopted or deleted on uninstall.
	repo := filepath.Join(fakeHome, "repos", "team-repo")
	_ = os.MkdirAll(repo, 0o755)
	teamSkill := filepath.Join(repo, ".agents", "skills", "kn", "SKILL.md")
	writeTestFile(t, teamSkill, string(skills.KnSkillMD))
	iTeam, err := Install(InstallOpts{Platforms: []string{"agents"}, Project: true, Root: repo})
	if err != nil {
		t.Fatalf("Install over pre-existing identical team skill: %v", err)
	}
	if len(iTeam.SkillsUnchanged) != 1 {
		t.Fatalf("expected unchanged=1, got %+v", iTeam)
	}
	if _, err := Uninstall(InstallOpts{Project: true, Root: repo}); err != nil {
		t.Fatalf("Uninstall team repo: %v", err)
	}
	if _, serr := os.Stat(teamSkill); serr != nil {
		t.Fatalf("pre-existing unmanaged identical skill must NOT be deleted on uninstall")
	}

	// 5. Force-replaced user file manually deleted on disk must preserve its backup on uninstall (never wipe skill-backups/).
	cursorSkill := filepath.Join(fakeHome, ".cursor", "skills", "kn", "SKILL.md")
	origUser := []byte("# Important custom cursor skill\n")
	origHash := sha256Bytes(origUser)
	writeTestFile(t, cursorSkill, string(origUser))
	if _, err := Install(InstallOpts{Platforms: []string{"cursor"}, SkillsOnly: true, Force: true}); err != nil {
		t.Fatalf("Install --force cursor: %v", err)
	}
	if err := os.Remove(cursorSkill); err != nil {
		t.Fatal(err)
	}
	uCursor, err := Uninstall(InstallOpts{Platforms: []string{"cursor"}, SkillsOnly: true})
	if err != nil {
		t.Fatalf("Uninstall deleted forced cursor skill: %v", err)
	}
	bakPath := filepath.Join(stateBase, skillBackupsDir, origHash+".bak")
	if gotBak, berr := os.ReadFile(bakPath); berr != nil || !bytes.Equal(gotBak, origUser) {
		t.Fatalf("expected user backup preserved at %s when forced target is missing; warnings=%+v err=%v", bakPath, uCursor.Warnings, berr)
	}
}

func TestDeinitGlobalHooksReconcilesTrustedJSONInProjectModeWithZeroExternalProjects(t *testing.T) {
	fakeHome, stateBase := isolateMachineStateBase(t)
	repo := filepath.Join(fakeHome, "repos", "projmode")
	_ = os.MkdirAll(repo, 0o755)
	writeTestFile(t, filepath.Join(repo, "spec.md"), "# Spec\nTimeout is 30s.\n")
	fakeBin := filepath.Join(fakeHome, "bin", "kn-test")
	writeTestFile(t, fakeBin, "bin")

	// 1. Install global hooks standalone FIRST (so ledger.ProjectStateDirs is truly empty!).
	if _, _, _, err := InstallGlobalHooks([]string{"claude"}, fakeBin); err != nil {
		t.Fatalf("InstallGlobalHooks standalone: %v", err)
	}
	ledgerBefore, err := loadGlobalLedger(stateBase)
	if err != nil || len(ledgerBefore.ProjectStateDirs) != 0 {
		t.Fatalf("expected empty ProjectStateDirs before project init, got %+v err=%v", ledgerBefore.ProjectStateDirs, err)
	}

	// 2. Initialize project with plain `kn init` in default .brain/.local/ mode (auto-detects claude & routes to global hooks).
	origEnv := initGetenvFn
	initGetenvFn = func(string) string { return "" }
	t.Cleanup(func() { initGetenvFn = origEnv })
	origLP := initLookPathFn
	initLookPathFn = func(file string) (string, error) {
		if file == "claude" || file == "kn" {
			return fakeBin, nil
		}
		return "", os.ErrNotExist
	}
	t.Cleanup(func() { initLookPathFn = origLP })
	rep, err := Init(context.Background(), repo, InitOpts{
		BinaryPath: fakeBin,
	})
	if err != nil {
		t.Fatalf("Init project mode failed: %v", err)
	}
	if rep.StateMode != string(workspace.StateModeProject) {
		t.Fatalf("expected project mode, got %q", rep.StateMode)
	}
	if _, serr := os.Stat(filepath.Join(stateBase, "projects")); !os.IsNotExist(serr) {
		t.Fatalf("expected zero external projects/ dir in project mode")
	}
	srcBefore, okBefore := workspace.LoadTrustedHookSources(stateBase, rep.ProjectRoot)
	if !okBefore || srcBefore["claude"] != "global" {
		t.Fatalf("precondition failed: expected trusted.json claude=global before deinit, got ok=%v src=%+v", okBefore, srcBefore)
	}

	// 3. Reconcile must clear claude=global from trusted.json even with zero external projects/<id>/ dirs.
	if _, err := DeinitGlobalHooks(true); err != nil {
		t.Fatalf("DeinitGlobalHooks(true): %v", err)
	}
	srcAfter, okAfter := workspace.LoadTrustedHookSources(stateBase, rep.ProjectRoot)
	if okAfter && srcAfter["claude"] == "global" {
		t.Fatalf("expected trusted.json claude=global cleared after DeinitGlobalHooks(true), got %+v", srcAfter)
	}
}
