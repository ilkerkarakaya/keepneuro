package schema

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"gopkg.in/yaml.v3"
)

const (
	// DefaultBrainDir is the canonical in-repo KeepNeuro memory directory for new initializations.
	DefaultBrainDir = ".brain"
	// LegacyBrainDir is the pre-v2.5.1 in-repo directory name kept read/write compatible
	// for existing verified KeepNeuro installations.
	LegacyBrainDir = "brain"
	// BrainIgnoreFile is the optional repo-specific KeepNeuro ignore file inside the brain directory.
	BrainIgnoreFile = ".brain-ignore"
	// BrainLocalDir is the per-project git-ignored local runtime workspace inside the brain directory.
	BrainLocalDir = ".local"
	// BrainObsidianDir is the optional Obsidian vault configuration directory inside the brain directory.
	BrainObsidianDir = ".obsidian"

	maxProbeConfigBytes = 64 << 10
)

// ErrAmbiguousBrainDir is returned fail-closed when both .brain/ and brain/ are KeepNeuro-managed.
var ErrAmbiguousBrainDir = errors.New("both .brain/ and brain/ are KeepNeuro-managed directories; remove or migrate one explicitly")

// normalizeBrainDirName returns DefaultBrainDir unless brainDir explicitly names LegacyBrainDir.
func normalizeBrainDirName(brainDir string) string {
	switch strings.Trim(filepath.ToSlash(strings.TrimSpace(brainDir)), "/") {
	case LegacyBrainDir:
		return LegacyBrainDir
	default:
		return DefaultBrainDir
	}
}

// BrainConfigRel returns "<brainDir>/config.yaml".
func BrainConfigRel(brainDir string) string {
	return normalizeBrainDirName(brainDir) + "/config.yaml"
}

// BrainIgnoreRel returns "<brainDir>/.brain-ignore".
func BrainIgnoreRel(brainDir string) string {
	return normalizeBrainDirName(brainDir) + "/" + BrainIgnoreFile
}

// BrainMemoryRel returns "<brainDir>/memory".
func BrainMemoryRel(brainDir string) string {
	return normalizeBrainDirName(brainDir) + "/memory"
}

// BrainWikiRel returns "<brainDir>/wiki".
func BrainWikiRel(brainDir string) string {
	return normalizeBrainDirName(brainDir) + "/wiki"
}

// BrainRulesRel returns "<brainDir>/memory/rules.md".
func BrainRulesRel(brainDir string) string {
	return normalizeBrainDirName(brainDir) + "/memory/rules.md"
}

// BrainDecisionsRel returns "<brainDir>/memory/decisions".
func BrainDecisionsRel(brainDir string) string {
	return normalizeBrainDirName(brainDir) + "/memory/decisions"
}

// BrainSolvedRel returns "<brainDir>/memory/solved".
func BrainSolvedRel(brainDir string) string {
	return normalizeBrainDirName(brainDir) + "/memory/solved"
}

// BrainCacheRel returns "<brainDir>/.cache".
func BrainCacheRel(brainDir string) string {
	return normalizeBrainDirName(brainDir) + "/.cache"
}

// BrainLocalRel returns "<brainDir>/.local".
func BrainLocalRel(brainDir string) string {
	return normalizeBrainDirName(brainDir) + "/" + BrainLocalDir
}

// BrainObsidianRel returns "<brainDir>/.obsidian".
func BrainObsidianRel(brainDir string) string {
	return normalizeBrainDirName(brainDir) + "/" + BrainObsidianDir
}

// BrainObsidianMapRel returns "<brainDir>/_kn_map.md" (KeepNeuro-managed Obsidian vault map).
func BrainObsidianMapRel(brainDir string) string {
	return normalizeBrainDirName(brainDir) + "/_kn_map.md"
}

func cleanSlashLower(p string) string {
	s := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(p)), "./")
	s = strings.TrimSuffix(s, "/")
	return strings.ToLower(s)
}

// IsBrainDirName reports whether seg is ".brain" or "brain" (case-insensitive).
func IsBrainDirName(seg string) bool {
	low := strings.ToLower(strings.TrimSpace(seg))
	return low == DefaultBrainDir || low == LegacyBrainDir
}

// IsBrainPathFor reports whether rel equals brainDir or resides inside brainDir/.
func IsBrainPathFor(rel, brainDir string) bool {
	bd := strings.ToLower(normalizeBrainDirName(brainDir))
	low := cleanSlashLower(rel)
	return low == bd || strings.HasPrefix(low, bd+"/")
}

// IsAnyBrainPath reports whether rel resides inside .brain/ or legacy brain/.
func IsAnyBrainPath(rel string) bool {
	return IsBrainPathFor(rel, DefaultBrainDir) || IsBrainPathFor(rel, LegacyBrainDir)
}

// IsAnyBrainMemoryPath reports whether rel resides inside .brain/memory/ or brain/memory/.
func IsAnyBrainMemoryPath(rel string) bool {
	low := cleanSlashLower(rel)
	return strings.HasPrefix(low, DefaultBrainDir+"/memory/") || strings.HasPrefix(low, LegacyBrainDir+"/memory/")
}

// IsAnyBrainWikiPath reports whether rel resides inside .brain/wiki/ or brain/wiki/.
func IsAnyBrainWikiPath(rel string) bool {
	low := cleanSlashLower(rel)
	return strings.HasPrefix(low, DefaultBrainDir+"/wiki/") || strings.HasPrefix(low, LegacyBrainDir+"/wiki/")
}

// IsAnyBrainRulesPath reports whether rel is .brain/memory/rules.md or brain/memory/rules.md.
func IsAnyBrainRulesPath(rel string) bool {
	low := cleanSlashLower(rel)
	return low == DefaultBrainDir+"/memory/rules.md" || low == LegacyBrainDir+"/memory/rules.md"
}

// IsAnyBrainSolvedPath reports whether rel resides inside .brain/memory/solved/ or brain/memory/solved/.
func IsAnyBrainSolvedPath(rel string) bool {
	low := cleanSlashLower(rel)
	return strings.HasPrefix(low, DefaultBrainDir+"/memory/solved/") || strings.HasPrefix(low, LegacyBrainDir+"/memory/solved/")
}

// IsAnyBrainCachePath reports whether rel is .brain/.cache(/...) or brain/.cache(/...).
func IsAnyBrainCachePath(rel string) bool {
	low := cleanSlashLower(rel)
	return low == DefaultBrainDir+"/.cache" || strings.HasPrefix(low, DefaultBrainDir+"/.cache/") ||
		low == LegacyBrainDir+"/.cache" || strings.HasPrefix(low, LegacyBrainDir+"/.cache/")
}

// IsAnyBrainLocalPath reports whether rel is .brain/.local(/...) or brain/.local(/...).
func IsAnyBrainLocalPath(rel string) bool {
	low := cleanSlashLower(rel)
	return low == DefaultBrainDir+"/"+BrainLocalDir || strings.HasPrefix(low, DefaultBrainDir+"/"+BrainLocalDir+"/") ||
		low == LegacyBrainDir+"/"+BrainLocalDir || strings.HasPrefix(low, LegacyBrainDir+"/"+BrainLocalDir+"/")
}

// IsAnyBrainObsidianPath reports whether rel is .brain/.obsidian(/...) or brain/.obsidian(/...).
func IsAnyBrainObsidianPath(rel string) bool {
	low := cleanSlashLower(rel)
	return low == DefaultBrainDir+"/"+BrainObsidianDir || strings.HasPrefix(low, DefaultBrainDir+"/"+BrainObsidianDir+"/") ||
		low == LegacyBrainDir+"/"+BrainObsidianDir || strings.HasPrefix(low, LegacyBrainDir+"/"+BrainObsidianDir+"/")
}

// IsAnyBrainObsidianMapPath reports whether rel is .brain/_kn_map.md or brain/_kn_map.md.
func IsAnyBrainObsidianMapPath(rel string) bool {
	low := cleanSlashLower(rel)
	return low == DefaultBrainDir+"/_kn_map.md" || low == LegacyBrainDir+"/_kn_map.md"
}

// IsAnyBrainConfigPath reports whether rel is .brain/config.yaml or brain/config.yaml.
func IsAnyBrainConfigPath(rel string) bool {
	low := cleanSlashLower(rel)
	return low == DefaultBrainDir+"/config.yaml" || low == LegacyBrainDir+"/config.yaml"
}

// IsAnyBrainIgnorePath reports whether rel is .brain/.brain-ignore or brain/.brain-ignore.
func IsAnyBrainIgnorePath(rel string) bool {
	low := cleanSlashLower(rel)
	return low == DefaultBrainDir+"/"+BrainIgnoreFile || low == LegacyBrainDir+"/"+BrainIgnoreFile
}

// IsKeepNeuroConfigMap verifies that a parsed top-level YAML config map belongs to KeepNeuro v2.
// Bare `schema_version: 2` is accepted only when no unrelated foreign keys are present; otherwise at
// least one KeepNeuro-specific setting (or `keepneuro_version: 2`) must also appear.
func IsKeepNeuroConfigMap(top map[string]any) bool {
	if len(top) == 0 {
		return false
	}
	hasKeepNeuroVer := isSchemaV2Val(top["keepneuro_version"])
	hasSchemaVer := isSchemaV2Val(top["schema_version"])
	if !hasKeepNeuroVer && !hasSchemaVer {
		return false
	}
	if hasKeepNeuroVer {
		return true
	}
	hasSpecificKey := false
	hasUnknownKey := false
	for k := range top {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "schema_version" {
			continue
		}
		if knownConfigKeys[lk] {
			hasSpecificKey = true
		} else {
			hasUnknownKey = true
		}
	}
	return hasSpecificKey || !hasUnknownKey
}

func isSchemaV2Val(v any) bool {
	switch x := v.(type) {
	case int:
		return x == 2
	case int64:
		return x == 2
	case uint64:
		return x == 2
	case string:
		return strings.TrimSpace(x) == "2"
	default:
		return false
	}
}

// HasKeepNeuroMarker reports whether <projectRoot>/<dirName> contains verified KeepNeuro v2 or v1 markers.
func HasKeepNeuroMarker(projectRoot, dirName string) (isV2 bool, isV1 bool, err error) {
	dirName = normalizeBrainDirName(dirName)
	safeDir, serr := security.SafeJoin(projectRoot, dirName)
	if serr != nil {
		return false, false, serr
	}
	dfi, derr := os.Stat(safeDir)
	if errors.Is(derr, os.ErrNotExist) || errors.Is(derr, syscall.ENOTDIR) {
		return false, false, nil
	}
	if derr != nil {
		return false, false, derr
	}
	if !dfi.IsDir() {
		// Foreign regular file named ".brain" or "brain" — not a KeepNeuro directory.
		return false, false, nil
	}
	if _, ok, rerr := probeSafeRegularFile(projectRoot, filepath.Join(dirName, ".keepneuro-v2"), false); rerr != nil || ok {
		return ok, false, rerr
	}
	if data, ok, rerr := probeSafeRegularFile(projectRoot, filepath.Join(dirName, "config.yaml"), true); rerr != nil {
		return false, false, rerr
	} else if ok {
		var top map[string]any
		if yaml.Unmarshal(data, &top) == nil && IsKeepNeuroConfigMap(top) {
			return true, false, nil
		}
	}
	for _, rel := range []string{
		filepath.Join(dirName, "sources.index.json"),
		filepath.Join(dirName, "wiki", "log.md"),
		filepath.Join(dirName, ".cache", "dispatch-plan.json"),
	} {
		if _, ok, rerr := probeSafeRegularFile(projectRoot, rel, false); rerr != nil || ok {
			return false, ok, rerr
		}
	}
	if data, ok, rerr := probeSafeRegularFile(projectRoot, filepath.Join(dirName, "memory", "MEMORY.md"), true); rerr != nil {
		return false, false, rerr
	} else if ok && len(data) > 0 {
		content := strings.ToLower(string(data))
		if strings.Contains(content, "#") || strings.Contains(content, "[[") || strings.Contains(content, "keepneuro") {
			return false, true, nil
		}
	}
	return false, false, nil
}

// ResolveBrainDir resolves the active KeepNeuro directory name for projectRoot (".brain" or "brain").
// New projects default to ".brain"; existing verified KeepNeuro "brain/" projects stay compatible;
// if both ".brain/" and "brain/" are KeepNeuro-managed, ErrAmbiguousBrainDir is returned fail-closed.
func ResolveBrainDir(projectRoot string) (string, error) {
	if strings.TrimSpace(projectRoot) == "" {
		return DefaultBrainDir, nil
	}
	dotV2, dotV1, dotErr := HasKeepNeuroMarker(projectRoot, DefaultBrainDir)
	if dotErr != nil {
		return "", dotErr
	}
	dotManaged := dotV2 || dotV1

	legV2, legV1, legErr := HasKeepNeuroMarker(projectRoot, LegacyBrainDir)
	if legErr != nil && !dotManaged {
		return "", legErr
	}
	legManaged := legErr == nil && (legV2 || legV1)

	if dotManaged && legManaged {
		return "", ErrAmbiguousBrainDir
	}
	if dotManaged {
		return DefaultBrainDir, nil
	}
	if legManaged {
		return LegacyBrainDir, nil
	}
	return DefaultBrainDir, nil
}

// ActiveBrainDirOrDefault resolves the active KeepNeuro directory name, falling back to DefaultBrainDir on error.
func ActiveBrainDirOrDefault(projectRoot string) string {
	dir, err := ResolveBrainDir(projectRoot)
	if err != nil || dir == "" {
		return DefaultBrainDir
	}
	return dir
}

func probeSafeRegularFile(root, rel string, readBody bool) ([]byte, bool, error) {
	if parent := filepath.Dir(rel); parent != "." {
		safeParent, err := security.SafeJoin(root, parent)
		if err != nil {
			return nil, false, err
		}
		pfi, err := os.Stat(safeParent)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || (err == nil && !pfi.IsDir()) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
	}
	p, err := security.SafeJoin(root, rel)
	if err != nil {
		return nil, false, err
	}
	fi, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil || !fi.Mode().IsRegular() {
		return nil, false, err
	}
	if !readBody {
		return nil, true, nil
	}
	if fi.Size() > maxProbeConfigBytes {
		return nil, false, nil
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxProbeConfigBytes+1))
	if err != nil || len(data) > maxProbeConfigBytes {
		return nil, false, err
	}
	return data, true, nil
}

// BrainDirConfigError formats a consistent error naming the active brain directory.
func BrainDirConfigError(brainDir string, err error) error {
	return fmt.Errorf("%s: %w", BrainConfigRel(brainDir), err)
}
