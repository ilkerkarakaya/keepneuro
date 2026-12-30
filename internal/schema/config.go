package schema

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"gopkg.in/yaml.v3"
)

const (
	maxConfigBytes     = 64 << 10 // 64 KiB cap for .brain/config.yaml
	defaultStrictFloor = 0.25
)

var configLstatFn = os.Lstat

// Config holds KeepNeuro 2.0 runtime settings loaded from brain/config.yaml
// and overridden exclusively by the 5 allowed KEEPNEURO_* environment variables.
// StateDir is intentionally excluded from YAML (trust boundary: env-only).
type Config struct {
	SchemaVersion      int      `yaml:"schema_version,omitempty" json:"schema_version,omitempty"`
	Off                bool     `yaml:"off" json:"off"`
	StateDir           string   `yaml:"-" json:"state_dir,omitempty"`
	StateMode          string   `yaml:"state_mode,omitempty" json:"state_mode,omitempty"`
	TokenBudgetTurn    int      `yaml:"token_budget_turn" json:"token_budget_turn"`
	TokenBudgetSession int      `yaml:"token_budget_session" json:"token_budget_session"`
	RecallBudgetOpen   int      `yaml:"recall_budget_open" json:"recall_budget_open"`
	Autonomy           string   `yaml:"autonomy" json:"autonomy"`
	MaxAutoPerSession  int      `yaml:"max_auto_per_session" json:"max_auto_per_session"`
	StrictFloor        float64  `yaml:"strict_floor" json:"strict_floor"`
	Debug              bool     `yaml:"debug" json:"debug"`
	Exclude            []string `yaml:"exclude,omitempty" json:"exclude,omitempty"`
	Harnesses          []string `yaml:"harnesses,omitempty" json:"harnesses,omitempty"`
}

var knownConfigKeys = map[string]bool{
	"schema_version": true, "off": true, "state_mode": true, "token_budget_turn": true,
	"token_budget_session": true, "recall_budget_open": true, "autonomy": true,
	"max_auto_per_session": true, "strict_floor": true, "debug": true,
	"exclude": true, "harnesses": true,
}

// FindUnknownConfigKeys reports unrecognized top-level YAML keys in .brain/config.yaml
// (or legacy brain/config.yaml) for diagnostic warnings (kn doctor) without failing hooks.
func FindUnknownConfigKeys(projectRoot string) []string {
	if strings.TrimSpace(projectRoot) == "" {
		return nil
	}
	data, found, _, err := readConfigYAML(projectRoot)
	if err != nil || !found || len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil
	}
	var unknown []string
	for k := range raw {
		if !knownConfigKeys[strings.ToLower(strings.TrimSpace(k))] {
			unknown = append(unknown, k)
		}
	}
	return unknown
}

// DefaultConfig returns safe default settings for KeepNeuro 2.1.
func DefaultConfig() Config {
	return Config{
		Off:                false,
		StateDir:           "",
		TokenBudgetTurn:    320,
		TokenBudgetSession: 900,
		RecallBudgetOpen:   600,
		Autonomy:           "auto",
		MaxAutoPerSession:  3,
		StrictFloor:        defaultStrictFloor,
		Debug:              false,
	}
}

// LoadConfig loads <projectRoot>/brain/config.yaml (if present) and applies
// only the 5 permitted process environment overrides.
func LoadConfig(projectRoot string) (Config, error) {
	return LoadConfigWithLookup(projectRoot, os.Getenv)
}

// LoadConfigWithLookup is the deterministic variant of LoadConfig accepting a custom env lookup.
func LoadConfigWithLookup(projectRoot string, getenv func(string) string) (Config, error) {
	cfg := DefaultConfig()

	if strings.TrimSpace(projectRoot) != "" {
		data, found, cfgRel, err := readConfigYAML(projectRoot)
		if err != nil {
			return Config{}, err
		}
		if found && len(strings.TrimSpace(string(data))) > 0 {
			if err := yaml.Unmarshal(data, &cfg); err != nil {
				return Config{}, fmt.Errorf("parse %s: %w", cfgRel, err)
			}
			if sm := strings.ToLower(strings.TrimSpace(cfg.StateMode)); sm != "" && sm != "project" && sm != "external" {
				return Config{}, fmt.Errorf("parse %s: invalid state_mode %q (allowed: project, external)", cfgRel, cfg.StateMode)
			}
		}
	}

	cfg = normalizeConfig(cfg)

	if getenv != nil {
		applyAllowedEnv(&cfg, getenv)
	}

	return normalizeConfig(cfg), nil
}

func readConfigYAML(projectRoot string) ([]byte, bool, string, error) {
	// Only a dual layout needs marker discovery. In a normal single layout
	// this avoids opening and parsing the same YAML just to identify its owner.
	// A symlink or an inconclusive stat still goes through the full checks.
	if _, err := os.Lstat(filepath.Join(projectRoot, LegacyBrainDir)); !errors.Is(err, os.ErrNotExist) {
		if _, err := os.Lstat(filepath.Join(projectRoot, DefaultBrainDir)); !errors.Is(err, os.ErrNotExist) {
			dotV2, dotV1, _ := HasKeepNeuroMarker(projectRoot, DefaultBrainDir)
			legV2, legV1, _ := HasKeepNeuroMarker(projectRoot, LegacyBrainDir)
			if (dotV2 || dotV1) && (legV2 || legV1) {
				return nil, false, BrainConfigRel(DefaultBrainDir), ErrAmbiguousBrainDir
			}
		}
	}

	for _, dirName := range []string{DefaultBrainDir, LegacyBrainDir} {
		data, found, err := readConfigYAMLFromDir(projectRoot, dirName)
		if err != nil {
			return nil, false, BrainConfigRel(dirName), err
		}
		if found {
			return data, true, BrainConfigRel(dirName), nil
		}
	}
	return nil, false, BrainConfigRel(DefaultBrainDir), nil
}

func readConfigYAMLFromDir(projectRoot, dirName string) ([]byte, bool, error) {
	rel := filepath.Join(dirName, "config.yaml")
	if _, err := security.SafeJoin(projectRoot, rel); err != nil {
		return nil, false, fmt.Errorf("resolve %s: %w", rel, err)
	}

	rawDir := filepath.Join(projectRoot, dirName)
	if dirLfi, derr := configLstatFn(rawDir); derr == nil {
		if dirLfi.Mode()&os.ModeSymlink != 0 {
			return nil, false, fmt.Errorf("%s directory for %s must not be a symlink", dirName, rel)
		}
		if !dirLfi.IsDir() {
			return nil, false, nil
		}
	} else if !errors.Is(derr, os.ErrNotExist) {
		return nil, false, fmt.Errorf("stat %s dir for %s: %w", dirName, rel, derr)
	} else {
		return nil, false, nil
	}

	rawPath := filepath.Join(projectRoot, rel)
	lfi, err := configLstatFn(rawPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("stat %s: %w", rel, err)
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return nil, false, fmt.Errorf("%s must not be a symlink", rel)
	}
	if !lfi.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s must be a regular file", rel)
	}
	if lfi.Size() > maxConfigBytes {
		return nil, false, fmt.Errorf("%s exceeds %d-byte limit", rel, maxConfigBytes)
	}

	// Open strictly via segment-by-segment os.Root directory-FD descent with Lstat -> OpenRoot -> Stat -> os.SameFile
	// on both the brain directory segment and config.yaml itself to prevent symlink-swap TOCTOU.
	rootHandle, err := os.OpenRoot(projectRoot)
	if err != nil {
		return nil, false, fmt.Errorf("open root for %s: %w", rel, err)
	}
	defer rootHandle.Close()

	brainLfi, err := rootHandle.Lstat(dirName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, fmt.Errorf("%s changed concurrently during open", rel)
		}
		return nil, false, fmt.Errorf("stat %s dir for %s: %w", dirName, rel, err)
	}
	if brainLfi.Mode()&os.ModeSymlink != 0 {
		return nil, false, fmt.Errorf("%s directory for %s must not be a symlink", dirName, rel)
	}
	if !brainLfi.IsDir() {
		return nil, false, fmt.Errorf("%s path for %s must be a directory", dirName, rel)
	}

	brainRoot, err := rootHandle.OpenRoot(dirName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, fmt.Errorf("%s changed concurrently during open", rel)
		}
		return nil, false, fmt.Errorf("open %s dir for %s: %w", dirName, rel, err)
	}
	defer brainRoot.Close()

	brainFi, err := brainRoot.Stat(".")
	if err != nil {
		return nil, false, fmt.Errorf("fstat %s dir for %s: %w", dirName, rel, err)
	}
	if !brainFi.IsDir() || !os.SameFile(brainLfi, brainFi) {
		return nil, false, fmt.Errorf("%s directory for %s changed concurrently during open", dirName, rel)
	}

	rlfi, err := brainRoot.Lstat("config.yaml")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, fmt.Errorf("%s changed concurrently during open", rel)
		}
		return nil, false, fmt.Errorf("stat %s: %w", rel, err)
	}
	if rlfi.Mode()&os.ModeSymlink != 0 {
		return nil, false, fmt.Errorf("%s must not be a symlink", rel)
	}
	if !rlfi.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s must be a regular file", rel)
	}
	if rlfi.Size() > maxConfigBytes {
		return nil, false, fmt.Errorf("%s exceeds %d-byte limit", rel, maxConfigBytes)
	}
	if lfi.Sys() != nil && !os.SameFile(lfi, rlfi) {
		return nil, false, fmt.Errorf("%s changed concurrently during open", rel)
	}

	f, err := brainRoot.Open("config.yaml")
	if err != nil {
		return nil, false, fmt.Errorf("open %s: %w", rel, err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("fstat %s: %w", rel, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s must be a regular file", rel)
	}
	if !os.SameFile(rlfi, fi) || (lfi.Sys() != nil && !os.SameFile(lfi, fi)) {
		return nil, false, fmt.Errorf("%s changed concurrently during open", rel)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", rel, err)
	}
	if len(data) > maxConfigBytes {
		return nil, false, fmt.Errorf("%s exceeds %d-byte limit", rel, maxConfigBytes)
	}
	return data, true, nil
}

func applyAllowedEnv(cfg *Config, getenv func(string) string) {
	if b, ok := parseEnvBool(getenv("KEEPNEURO_OFF")); ok {
		cfg.Off = b
	}
	if v := strings.TrimSpace(getenv("KEEPNEURO_STATE_DIR")); v != "" {
		cfg.StateDir = v
	}
	if v := strings.TrimSpace(getenv("KEEPNEURO_TOKEN_BUDGET")); v != "" {
		applyTokenBudgetEnv(cfg, v)
	}
	if v := strings.ToLower(strings.TrimSpace(getenv("KEEPNEURO_AUTONOMY"))); isValidAutonomy(v) {
		cfg.Autonomy = v
	}
	if b, ok := parseEnvBool(getenv("KEEPNEURO_DEBUG")); ok {
		cfg.Debug = b
	}
}

func applyTokenBudgetEnv(cfg *Config, raw string) {
	if turnStr, sessStr, ok := strings.Cut(raw, ":"); ok {
		turn, err1 := strconv.Atoi(strings.TrimSpace(turnStr))
		sess, err2 := strconv.Atoi(strings.TrimSpace(sessStr))
		if err1 == nil && err2 == nil && turn > 0 && sess > 0 {
			cfg.TokenBudgetTurn = turn
			cfg.TokenBudgetSession = sess
		}
		return
	}
	if turn, err := strconv.Atoi(raw); err == nil && turn > 0 {
		cfg.TokenBudgetTurn = turn
	}
}

func parseEnvBool(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes":
		return true, true
	case "0", "false", "no":
		return false, true
	default:
		return false, false
	}
}

func isValidAutonomy(v string) bool {
	return v == "auto" || v == "off" || v == "manual"
}

func normalizeConfig(c Config) Config {
	c.StateDir = strings.TrimSpace(c.StateDir)
	c.StateMode = strings.ToLower(strings.TrimSpace(c.StateMode))
	if c.StateMode != "project" && c.StateMode != "external" {
		c.StateMode = ""
	}
	c.TokenBudgetTurn = clampInt(c.TokenBudgetTurn, 60, 400)
	c.TokenBudgetSession = clampInt(c.TokenBudgetSession, 120, 2000)
	if c.TokenBudgetTurn > c.TokenBudgetSession {
		c.TokenBudgetTurn = c.TokenBudgetSession
	}
	c.RecallBudgetOpen = clampInt(c.RecallBudgetOpen, 120, 2000)
	c.MaxAutoPerSession = clampInt(c.MaxAutoPerSession, 0, 10)
	c.StrictFloor = clampStrictFloor(c.StrictFloor)
	c.Autonomy = strings.ToLower(strings.TrimSpace(c.Autonomy))
	if !isValidAutonomy(c.Autonomy) {
		c.Autonomy = "manual"
	}
	return c
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func clampStrictFloor(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return defaultStrictFloor
	}
	if v < 0.05 {
		return 0.05
	}
	if v > 1.0 {
		return 1.0
	}
	return v
}
