package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
	"gopkg.in/yaml.v3"
)

const (
	maxDoctorMemoryBytes  = 64 << 10
	similarityWarnJaccard = 0.65
	ruleMarkerPrefix      = "<!-- kn-rule:start "
	ruleMarkerSuffix      = " -->"
)

// DoctorReport holds strictly read-only health and telemetry diagnostics for a project.
type DoctorReport struct {
	Version            string            `json:"version,omitempty"`
	Binary             string            `json:"binary,omitempty"`
	ProjectRoot        string            `json:"project_root"`
	ProjectID          string            `json:"project_id"`
	StateMode          string            `json:"state_mode,omitempty"`
	StateDir           string            `json:"state_dir"`
	Trusted            bool             `json:"trusted"`
	BrainOwnership     string           `json:"brain_ownership"`
	IndexPresent       bool             `json:"index_present"`
	IndexStats         index.StoreStats `json:"index_stats"`
	Usage              UsageSummary     `json:"usage"`
	RecentDeliveries   []DeliveryRecord `json:"recent_deliveries,omitempty"`
	AutoMemoryCount    int               `json:"auto_memory_count"`
	LatestAutoMemory   string            `json:"latest_auto_memory,omitempty"`
	HookSources        map[string]string `json:"hook_sources,omitempty"`
	SimilarityWarnings []string          `json:"similarity_warnings,omitempty"`
	Healthy            bool              `json:"healthy"`
	Issues             []string          `json:"issues,omitempty"`
}

// RunDoctor executes read-only diagnostics against projectRoot and stateDir without mutating files.
func RunDoctor(ctx context.Context, projectRoot, stateDir string) (DoctorReport, error) {
	canonRoot, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		return DoctorReport{}, err
	}
	if strings.TrimSpace(stateDir) == "" || strings.ContainsRune(stateDir, 0) {
		return DoctorReport{}, errors.New("stateDir must be a non-empty valid path")
	}
	cleanState := filepath.Clean(stateDir)
	stateMode := string(workspace.StateModeExternal)
	if workspace.IsProjectLocalStateDir(cleanState, canonRoot) {
		stateMode = string(workspace.StateModeProject)
	}
	exePath := ""
	if exe, eerr := os.Executable(); eerr == nil && strings.TrimSpace(exe) != "" {
		exePath = filepath.Clean(exe)
	}
	rep := DoctorReport{Version: schema.AppVersion, Binary: exePath, ProjectRoot: canonRoot, ProjectID: workspace.ProjectID(canonRoot), StateMode: stateMode, StateDir: cleanState, Trusted: workspace.IsTrusted(cleanState, canonRoot)}
	if !rep.Trusted {
		rep.Issues = append(rep.Issues, "project is not trusted")
	}
	if own, err := workspace.CheckBrainOwnership(canonRoot); err != nil {
		rep.BrainOwnership, rep.Issues = "error", append(rep.Issues, fmt.Sprintf("brain ownership error: %v", err))
	} else if rep.BrainOwnership = string(own); own == workspace.OwnershipForeign {
		rep.Issues = append(rep.Issues, ".brain directory is foreign (not managed by KeepNeuro)")
	}
	if idx, err := index.OpenReadOnly(cleanState, canonRoot); errors.Is(err, os.ErrNotExist) {
		rep.Issues = append(rep.Issues, "index database not found")
	} else if err != nil {
		rep.Issues = append(rep.Issues, sanitizeDoctorText(fmt.Sprintf("index error: %v", err)))
	} else {
		rep.IndexPresent = true
		if st, sErr := idx.Stats(ctx); sErr != nil {
			rep.Issues = append(rep.Issues, sanitizeDoctorText(fmt.Sprintf("index stats error: %v", sErr)))
		} else {
			rep.IndexStats = st
		}
		_ = idx.Close()
	}
	var activeMatcher *workspace.IgnoreMatcher
	if rh, oerr := os.OpenRoot(canonRoot); oerr == nil {
		defer rh.Close()
		if m, merr := workspace.NewIgnoreMatcherForRoot(rh, canonRoot, nil); merr == nil {
			activeMatcher = m
		}
	}
	if us, err := openReadOnly(cleanState); err == nil {
		if sum, sErr := us.Summary(ctx); sErr != nil {
			rep.Issues = append(rep.Issues, sanitizeDoctorText(fmt.Sprintf("usage telemetry error: %v", sErr)))
		} else {
			rep.Usage = sum
		}
		if rec, rErr := us.RecentDeliveries(ctx, 20); rErr == nil && len(rec) > 0 {
			rep.RecentDeliveries = filterRecentDeliveries(canonRoot, activeMatcher, rec)
		}
		_ = us.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		rep.Issues = append(rep.Issues, sanitizeDoctorText(fmt.Sprintf("usage telemetry error: %v", err)))
	}
	rep.AutoMemoryCount, rep.LatestAutoMemory, rep.SimilarityWarnings = scanMemoriesReadOnly(canonRoot)
	if entries, rerr := os.ReadDir(cleanState); rerr == nil {
		for _, e := range entries {
			if strings.Contains(e.Name(), ".corrupt-") {
				rep.Issues = append(rep.Issues, sanitizeDoctorText(fmt.Sprintf("quarantined corrupt database detected: %s (run kn sync to refresh)", e.Name())))
			}
		}
	}
	activeCfgRel := schema.BrainConfigRel(schema.ActiveBrainDirOrDefault(canonRoot))
	if _, cerr := schema.LoadConfig(canonRoot); cerr != nil {
		rep.Issues = append(rep.Issues, sanitizeDoctorText(fmt.Sprintf("%s error: %v", activeCfgRel, cerr)))
	}
	if unk := schema.FindUnknownConfigKeys(canonRoot); len(unk) > 0 {
		sort.Strings(unk)
		rep.SimilarityWarnings = append(rep.SimilarityWarnings, fmt.Sprintf("unknown key(s) in %s: %s", activeCfgRel, strings.Join(unk, ", ")))
	}
	if hs := loadHookSourcesReadOnly(cleanState, canonRoot); len(hs) > 0 {
		rep.HookSources = hs
	}
	rep.Healthy = len(rep.Issues) == 0
	return rep, nil
}

func loadHookSourcesReadOnly(stateDir, canonRoot string) map[string]string {
	if workspace.IsProjectLocalStateDir(stateDir, canonRoot) {
		if base, err := workspace.StateBaseForStateDir(stateDir); err == nil {
			if src, ok := workspace.LoadTrustedHookSources(base, canonRoot); ok && len(src) > 0 {
				return src
			}
		}
	}
	p := filepath.Join(stateDir, "hook-sources.json")
	lfi, err := os.Lstat(p)
	if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() || lfi.Size() > 16<<10 {
		return nil
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var parsed struct {
		SchemaVersion int               `json:"schema_version"`
		Sources       map[string]string `json:"sources"`
	}
	if json.Unmarshal(raw, &parsed) != nil || parsed.SchemaVersion != 2 || len(parsed.Sources) == 0 {
		return nil
	}
	return parsed.Sources
}

func sanitizeDoctorText(s string) string {
	if s == "" {
		return ""
	}
	clean, blocked, _ := security.SanitizeText(s)
	if blocked {
		return "[REDACTED]"
	}
	return clean
}

// extractDeliveryPathsFromID recovers candidate project-relative paths embedded in legacy or
// passage-scoped delivery record IDs (e.g. "private/report.md:L1-L5", "docs/report#2.md:L1-L5",
// "brain/memory/rules.md#rule-1") without truncating literal '#' characters inside filenames.
func extractDeliveryPathsFromID(recordID string) []string {
	id := strings.TrimSpace(recordID)
	if id == "" {
		return nil
	}
	id = strings.TrimPrefix(id, "guard:")
	if idx := strings.LastIndex(id, ":L"); idx > 0 {
		rest := id[idx+2:]
		if len(rest) > 0 && rest[0] >= '0' && rest[0] <= '9' {
			id = id[:idx]
		}
	}
	full := strings.TrimPrefix(filepath.ToSlash(id), "./")
	var cands []string
	if full != "" {
		cands = append(cands, full)
	}
	if hIdx := strings.LastIndexByte(full, '#'); hIdx > 0 {
		if base := strings.TrimPrefix(full[:hIdx], "./"); base != "" && base != full {
			cands = append(cands, base)
		}
	}
	return cands
}

// filterRecentDeliveries removes any historical delivery whose path (or embedded path-based
// legacy record_id) is now excluded by active ignore rules (fail-closed when ignore rules
// cannot be loaded) and sanitizes emitted fields.
func filterRecentDeliveries(canonRoot string, matcher *workspace.IgnoreMatcher, in []DeliveryRecord) []DeliveryRecord {
	if matcher == nil || len(in) == 0 {
		return nil
	}
	activeDir := schema.ActiveBrainDirOrDefault(canonRoot)
	memRel := schema.BrainMemoryRel(activeDir)
	decRel := schema.BrainDecisionsRel(activeDir)
	solRel := schema.BrainSolvedRel(activeDir)
	rulesRel := schema.BrainRulesRel(activeDir)
	memDirIgnored := matcher.EnsurePath(memRel+"/.probe") != nil || matcher.Match(memRel, true)
	decDirIgnored := memDirIgnored || matcher.EnsurePath(decRel+"/.probe") != nil || matcher.Match(decRel, true)
	solDirIgnored := memDirIgnored || matcher.EnsurePath(solRel+"/.probe") != nil || matcher.Match(solRel, true)
	rulesIgnored := memDirIgnored || matcher.EnsurePath(rulesRel) != nil || matcher.Match(rulesRel, false)
	out := make([]DeliveryRecord, 0, len(in))
	for _, d := range in {
		if d.Path != "" {
			p := strings.TrimPrefix(filepath.ToSlash(d.Path), "./")
			if matcher.EnsurePath(p) != nil || matcher.Match(p, false) {
				continue
			}
		}
		ignoredByID := false
		for _, idPath := range extractDeliveryPathsFromID(d.RecordID) {
			if matcher.EnsurePath(idPath) != nil || matcher.Match(idPath, false) {
				ignoredByID = true
				break
			}
		}
		if ignoredByID {
			continue
		}
		if d.Path == "" {
			lowID := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(d.RecordID), "guard:"))
			if (decDirIgnored && (strings.HasPrefix(lowID, "dec-") || strings.HasPrefix(lowID, "decision-"))) ||
				(solDirIgnored && (strings.HasPrefix(lowID, "sol-") || strings.HasPrefix(lowID, "solved-"))) ||
				(rulesIgnored && strings.HasPrefix(lowID, "rule-")) {
				continue
			}
		}
		d.RecordID = sanitizeDoctorText(d.RecordID)
		d.Path = sanitizeDoctorText(d.Path)
		out = append(out, d)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func scanMemoriesReadOnly(canonRoot string) (int, string, []string) {
	activeDir, berr := schema.ResolveBrainDir(canonRoot)
	if berr != nil {
		return 0, "", nil
	}
	memRel := schema.BrainMemoryRel(activeDir)
	for _, relDir := range []string{activeDir, filepath.Join(activeDir, "memory")} {
		fi, err := os.Lstat(filepath.Join(canonRoot, relDir))
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return 0, "", nil
		}
	}
	rh, err := os.OpenRoot(canonRoot)
	if err != nil {
		return 0, "", nil
	}
	defer rh.Close()
	matcher, err := workspace.NewIgnoreMatcherForRoot(rh, canonRoot, nil)
	if err != nil {
		return 0, "", nil
	}
	if matcher.EnsurePath(memRel+"/.probe") != nil || matcher.Match(memRel, true) {
		return 0, "", nil
	}
	memRoot := filepath.Join(canonRoot, activeDir, "memory")
	type activeRec struct {
		relPath string
		tokens  map[string]struct{}
	}
	var (
		autoCount  int
		latestAuto string
		latestTime time.Time
		actives    []activeRec
	)
	_ = filepath.WalkDir(memRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(canonRoot, p)
		if err != nil {
			return nil
		}
		slashRel := filepath.ToSlash(rel)
		if d.IsDir() {
			if slashRel != memRel && (matcher.EnsurePath(slashRel+"/.probe") != nil || matcher.Match(slashRel, true)) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.EqualFold(filepath.Ext(d.Name()), ".md") {
			return nil
		}
		if matcher.EnsurePath(slashRel) != nil || matcher.Match(slashRel, false) {
			return nil
		}
		safePath, err := security.SafeJoin(canonRoot, rel)
		if err != nil {
			return nil
		}
		recs, isMulti := parseMemoryRecords(safePath)
		if len(recs) == 0 {
			return nil
		}
		safeSlashRel := sanitizeDoctorText(slashRel)
		for _, rec := range recs {
			if strings.EqualFold(strings.TrimSpace(rec.Autonomy), "auto") {
				autoCount++
				if ts := memoryTimestamp(rec, d); ts.After(latestTime) || (ts.Equal(latestTime) && safeSlashRel > latestAuto) {
					latestTime, latestAuto = ts, safeSlashRel
				}
			}
			st := strings.ToLower(strings.TrimSpace(rec.Status))
			if st == "active" || (st == "" && (strings.TrimSpace(rec.Title) != "" || len(rec.Tags) > 0)) {
				if security.ContainsSecret(rec.Title) {
					continue
				}
				if toks := tokenizeMemory(rec.Title, rec.Tags); len(toks) > 0 {
					label := safeSlashRel
					if isMulti && strings.TrimSpace(rec.ID) != "" {
						label += "#" + sanitizeDoctorText(strings.TrimSpace(rec.ID))
					}
					actives = append(actives, activeRec{relPath: label, tokens: toks})
				}
			}
		}
		return nil
	})
	sort.Slice(actives, func(i, j int) bool { return actives[i].relPath < actives[j].relPath })
	var warnings []string
	for i := 0; i < len(actives); i++ {
		for j := i + 1; j < len(actives); j++ {
			if sim := jaccard(actives[i].tokens, actives[j].tokens); sim >= similarityWarnJaccard {
				warnings = append(warnings, fmt.Sprintf("near-duplicate active memories (jaccard=%.2f): %s <-> %s", sim, actives[i].relPath, actives[j].relPath))
			}
		}
	}
	return autoCount, latestAuto, warnings
}

func parseMemoryRecords(path string) ([]schema.MemoryRecordV2, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxDoctorMemoryBytes))
	if err != nil || len(data) == 0 {
		return nil, false
	}
	content := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(content, "\n")
	if len(lines) >= 3 && strings.TrimSpace(lines[0]) == "---" {
		for i := 1; i < len(lines); i++ {
			if t := strings.TrimSpace(lines[i]); t == "---" || t == "..." {
				var rec schema.MemoryRecordV2
				if yaml.Unmarshal([]byte(strings.Join(lines[1:i], "\n")), &rec) == nil {
					return []schema.MemoryRecordV2{rec}, false
				}
				break
			}
		}
	}
	var recs []schema.MemoryRecordV2
	for off := 0; ; {
		s := strings.Index(content[off:], ruleMarkerPrefix)
		if s < 0 {
			break
		}
		mStart := off + s + len(ruleMarkerPrefix)
		e := strings.Index(content[mStart:], ruleMarkerSuffix)
		if e < 0 {
			break
		}
		var rec schema.MemoryRecordV2
		if json.Unmarshal([]byte(content[mStart:mStart+e]), &rec) == nil {
			recs = append(recs, rec)
		}
		off = mStart + e + len(ruleMarkerSuffix)
	}
	return recs, len(recs) > 0
}

func memoryTimestamp(rec schema.MemoryRecordV2, d fs.DirEntry) time.Time {
	for _, raw := range []string{rec.UpdatedAt, rec.CreatedAt} {
		if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw)); err == nil {
			return t.UTC()
		}
	}
	if info, err := d.Info(); err == nil {
		return info.ModTime().UTC()
	}
	return time.Time{}
}

func tokenizeMemory(title string, tags []string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, s := range append([]string{title}, tags...) {
		for _, tok := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			if tok != "" {
				out[tok] = struct{}{}
			}
		}
	}
	return out
}

func jaccard(a, b map[string]struct{}) float64 {
	inter := 0
	for k := range a {
		if _, ok := b[k]; ok {
			inter++
		}
	}
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	return float64(inter) / float64(len(a)+len(b)-inter)
}
