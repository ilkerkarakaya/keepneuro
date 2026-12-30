package schema

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Off {
		t.Fatalf("expected Off=false, got true")
	}
	if cfg.StateDir != "" {
		t.Fatalf("expected empty StateDir, got %q", cfg.StateDir)
	}
	if cfg.TokenBudgetTurn != 320 {
		t.Fatalf("expected TokenBudgetTurn=320, got %d", cfg.TokenBudgetTurn)
	}
	if cfg.TokenBudgetSession != 900 {
		t.Fatalf("expected TokenBudgetSession=900, got %d", cfg.TokenBudgetSession)
	}
	if cfg.RecallBudgetOpen != 600 {
		t.Fatalf("expected RecallBudgetOpen=600, got %d", cfg.RecallBudgetOpen)
	}
	if cfg.Autonomy != "auto" {
		t.Fatalf("expected Autonomy=auto, got %q", cfg.Autonomy)
	}
	if cfg.MaxAutoPerSession != 3 {
		t.Fatalf("expected MaxAutoPerSession=3, got %d", cfg.MaxAutoPerSession)
	}
	if cfg.StrictFloor != 0.25 {
		t.Fatalf("expected StrictFloor=0.25, got %v", cfg.StrictFloor)
	}
	if cfg.Debug {
		t.Fatalf("expected Debug=false, got true")
	}
}

func TestLoadConfig_MissingFileReturnsDefaults(t *testing.T) {
	dir := testutil.TempDir(t)
	cfg, err := LoadConfigWithLookup(dir, func(string) string { return "" })
	if err != nil {
		t.Fatalf("expected nil error for missing config.yaml, got %v", err)
	}
	if !reflect.DeepEqual(cfg, DefaultConfig()) {
		t.Fatalf("expected defaults %+v, got %+v", DefaultConfig(), cfg)
	}
}

func TestLoadConfig_YAMLAndClamping(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr bool
		check   func(t *testing.T, cfg Config)
	}{
		{
			name: "valid custom yaml ignores state_dir trust boundary",
			yaml: `
off: false
state_dir: /evil/repo-controlled-state
token_budget_turn: 250
token_budget_session: 900
recall_budget_open: 800
autonomy: manual
max_auto_per_session: 5
strict_floor: 0.6
debug: true
harnesses:
  - claude
  - codex
`,
			check: func(t *testing.T, cfg Config) {
				if cfg.StateDir != "" {
					t.Fatalf("expected YAML state_dir ignored (empty), got %q", cfg.StateDir)
				}
				if cfg.TokenBudgetTurn != 250 ||
					cfg.TokenBudgetSession != 900 || cfg.RecallBudgetOpen != 800 ||
					cfg.Autonomy != "manual" || cfg.MaxAutoPerSession != 5 ||
					cfg.StrictFloor != 0.6 || !cfg.Debug ||
					!reflect.DeepEqual(cfg.Harnesses, []string{"claude", "codex"}) {
					t.Fatalf("unexpected parsed config: %+v", cfg)
				}
			},
		},
		{
			name: "clamps out-of-range low and high values",
			yaml: `
token_budget_turn: 10
token_budget_session: 99999
recall_budget_open: 5
autonomy: INVALID_MODE
max_auto_per_session: 99
strict_floor: 2.5
`,
			check: func(t *testing.T, cfg Config) {
				if cfg.TokenBudgetTurn != 60 {
					t.Fatalf("expected turn clamped to 60, got %d", cfg.TokenBudgetTurn)
				}
				if cfg.TokenBudgetSession != 2000 {
					t.Fatalf("expected session clamped to 2000, got %d", cfg.TokenBudgetSession)
				}
				if cfg.RecallBudgetOpen != 120 {
					t.Fatalf("expected recall clamped to 120, got %d", cfg.RecallBudgetOpen)
				}
				if cfg.Autonomy != "manual" {
					t.Fatalf("expected invalid autonomy to fail closed to manual, got %q", cfg.Autonomy)
				}
				if cfg.MaxAutoPerSession != 10 {
					t.Fatalf("expected max_auto clamped to 10, got %d", cfg.MaxAutoPerSession)
				}
				if cfg.StrictFloor != 1.0 {
					t.Fatalf("expected strict_floor clamped to 1.0, got %v", cfg.StrictFloor)
				}
			},
		},
		{
			name: "enforces turn <= session invariant and preserves zero max_auto",
			yaml: `
max_auto_per_session: 0
strict_floor: 0.01
token_budget_turn: 5000
token_budget_session: 10
recall_budget_open: 5000
`,
			check: func(t *testing.T, cfg Config) {
				if cfg.MaxAutoPerSession != 0 {
					t.Fatalf("expected max_auto=0 preserved, got %d", cfg.MaxAutoPerSession)
				}
				if cfg.StrictFloor != 0.05 {
					t.Fatalf("expected strict_floor clamped to 0.05, got %v", cfg.StrictFloor)
				}
				if cfg.TokenBudgetSession != 120 {
					t.Fatalf("expected session clamped to 120, got %d", cfg.TokenBudgetSession)
				}
				if cfg.TokenBudgetTurn != 120 {
					t.Fatalf("expected turn clamped to session (120), got %d", cfg.TokenBudgetTurn)
				}
				if cfg.RecallBudgetOpen != 2000 {
					t.Fatalf("expected recall clamped to 2000, got %d", cfg.RecallBudgetOpen)
				}
			},
		},
		{
			name: "NaN strict_floor falls back to default 0.25",
			yaml: "strict_floor: .nan\n",
			check: func(t *testing.T, cfg Config) {
				if cfg.StrictFloor != 0.25 {
					t.Fatalf("expected NaN strict_floor fallback to 0.25, got %v", cfg.StrictFloor)
				}
			},
		},
		{
			name: "Inf strict_floor falls back to default 0.25",
			yaml: "strict_floor: .inf\n",
			check: func(t *testing.T, cfg Config) {
				if cfg.StrictFloor != 0.25 {
					t.Fatalf("expected +Inf strict_floor fallback to 0.25, got %v", cfg.StrictFloor)
				}
			},
		},
		{
			name: "negative Inf strict_floor falls back to default 0.25",
			yaml: "strict_floor: -.inf\n",
			check: func(t *testing.T, cfg Config) {
				if cfg.StrictFloor != 0.25 {
					t.Fatalf("expected -Inf strict_floor fallback to 0.25, got %v", cfg.StrictFloor)
				}
			},
		},
		{
			name:    "malformed yaml returns error",
			yaml:    "token_budget_turn: [unclosed\n",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := testutil.TempDir(t)
			brainDir := filepath.Join(root, "brain")
			if err := os.MkdirAll(brainDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(brainDir, "config.yaml"), []byte(tc.yaml), 0o644); err != nil {
				t.Fatal(err)
			}

			cfg, err := LoadConfigWithLookup(root, func(string) string { return "" })
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (cfg=%+v)", cfg)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			tc.check(t, cfg)
		})
	}
}

type fakeFileInfo struct {
	name string
	size int64
	mode fs.FileMode
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return f.size }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return nil }

func TestLoadConfig_SecurityHardening(t *testing.T) {
	t.Run("rejects config.yaml exceeding 64 KiB", func(t *testing.T) {
		root := testutil.TempDir(t)
		brainDir := filepath.Join(root, "brain")
		if err := os.MkdirAll(brainDir, 0o755); err != nil {
			t.Fatal(err)
		}
		oversized := bytes.Repeat([]byte("#"), maxConfigBytes+1)
		if err := os.WriteFile(filepath.Join(brainDir, "config.yaml"), oversized, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfigWithLookup(root, func(string) string { return "" }); err == nil {
			t.Fatalf("expected error for oversized config.yaml")
		}
	})

	t.Run("rejects non-regular config.yaml (directory)", func(t *testing.T) {
		root := testutil.TempDir(t)
		if err := os.MkdirAll(filepath.Join(root, "brain", "config.yaml"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfigWithLookup(root, func(string) string { return "" }); err == nil {
			t.Fatalf("expected error when config.yaml is a directory")
		}
	})

	t.Run("rejects symlinked config.yaml", func(t *testing.T) {
		root := testutil.TempDir(t)
		brainDir := filepath.Join(root, "brain")
		if err := os.MkdirAll(brainDir, 0o755); err != nil {
			t.Fatal(err)
		}
		cfgFile := filepath.Join(brainDir, "config.yaml")
		if err := os.WriteFile(cfgFile, []byte("debug: true\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		origLstat := configLstatFn
		t.Cleanup(func() { configLstatFn = origLstat })
		configLstatFn = func(p string) (os.FileInfo, error) {
			if strings.EqualFold(p, cfgFile) {
				return fakeFileInfo{name: "config.yaml", size: 12, mode: os.ModeSymlink | 0o777}, nil
			}
			return origLstat(p)
		}

		if _, err := LoadConfigWithLookup(root, func(string) string { return "" }); err == nil {
			t.Fatalf("expected error when config.yaml is a symlink")
		}
	})
}

func TestLoadConfig_EnvOverridesAndUnknownIgnored(t *testing.T) {
	tests := []struct {
		name  string
		env   map[string]string
		check func(t *testing.T, cfg Config)
	}{
		{
			name: "all 5 allowed env overrides applied",
			env: map[string]string{
				"KEEPNEURO_OFF":          "yes",
				"KEEPNEURO_STATE_DIR":    "/custom/state",
				"KEEPNEURO_TOKEN_BUDGET": "320:1400",
				"KEEPNEURO_AUTONOMY":     "MANUAL",
				"KEEPNEURO_DEBUG":        "true",
			},
			check: func(t *testing.T, cfg Config) {
				if !cfg.Off {
					t.Fatalf("expected Off=true")
				}
				if cfg.StateDir != "/custom/state" {
					t.Fatalf("expected StateDir=/custom/state, got %q", cfg.StateDir)
				}
				if cfg.TokenBudgetTurn != 320 || cfg.TokenBudgetSession != 1400 {
					t.Fatalf("expected budgets 320/1400, got %d/%d", cfg.TokenBudgetTurn, cfg.TokenBudgetSession)
				}
				if cfg.Autonomy != "manual" {
					t.Fatalf("expected Autonomy=manual, got %q", cfg.Autonomy)
				}
				if !cfg.Debug {
					t.Fatalf("expected Debug=true")
				}
			},
		},
		{
			name: "single int token budget clamped and invalid autonomy ignored",
			env: map[string]string{
				"KEEPNEURO_OFF":          "1",
				"KEEPNEURO_TOKEN_BUDGET": "9999",
				"KEEPNEURO_AUTONOMY":     "yolo",
				"KEEPNEURO_DEBUG":        "1",
			},
			check: func(t *testing.T, cfg Config) {
				if !cfg.Off || !cfg.Debug {
					t.Fatalf("expected Off=true and Debug=true")
				}
				if cfg.TokenBudgetTurn != 400 {
					t.Fatalf("expected TokenBudgetTurn clamped to 400, got %d", cfg.TokenBudgetTurn)
				}
				if cfg.TokenBudgetSession != 900 {
					t.Fatalf("expected TokenBudgetSession unchanged at 900, got %d", cfg.TokenBudgetSession)
				}
				if cfg.Autonomy != "auto" {
					t.Fatalf("expected invalid autonomy ignored (stay auto), got %q", cfg.Autonomy)
				}
			},
		},
		{
			name: "non-positive KEEPNEURO_TOKEN_BUDGET values are ignored",
			env: map[string]string{
				"KEEPNEURO_TOKEN_BUDGET": "0",
			},
			check: func(t *testing.T, cfg Config) {
				if cfg.TokenBudgetTurn != 320 || cfg.TokenBudgetSession != 900 {
					t.Fatalf("expected 0 budget ignored (stay 320/900), got %d/%d", cfg.TokenBudgetTurn, cfg.TokenBudgetSession)
				}
			},
		},
		{
			name: "negative KEEPNEURO_TOKEN_BUDGET values are ignored",
			env: map[string]string{
				"KEEPNEURO_TOKEN_BUDGET": "-10",
			},
			check: func(t *testing.T, cfg Config) {
				if cfg.TokenBudgetTurn != 320 || cfg.TokenBudgetSession != 900 {
					t.Fatalf("expected -10 budget ignored (stay 320/900), got %d/%d", cfg.TokenBudgetTurn, cfg.TokenBudgetSession)
				}
			},
		},
		{
			name: "non-positive pair KEEPNEURO_TOKEN_BUDGET ignored",
			env: map[string]string{
				"KEEPNEURO_TOKEN_BUDGET": "250:-5",
			},
			check: func(t *testing.T, cfg Config) {
				if cfg.TokenBudgetTurn != 320 || cfg.TokenBudgetSession != 900 {
					t.Fatalf("expected 250:-5 budget ignored (stay 320/900), got %d/%d", cfg.TokenBudgetTurn, cfg.TokenBudgetSession)
				}
			},
		},
		{
			name: "env turn > session clamped to session",
			env: map[string]string{
				"KEEPNEURO_TOKEN_BUDGET": "350:180",
			},
			check: func(t *testing.T, cfg Config) {
				if cfg.TokenBudgetTurn != 180 || cfg.TokenBudgetSession != 180 {
					t.Fatalf("expected 180/180 after turn<=session invariant, got %d/%d", cfg.TokenBudgetTurn, cfg.TokenBudgetSession)
				}
			},
		},
		{
			name: "unknown KEEPNEURO_* env vars are completely ignored",
			env: map[string]string{
				"KEEPNEURO_STRICT_FLOOR":      "0.99",
				"KEEPNEURO_MAX_AUTO":          "10",
				"KEEPNEURO_RECALL_BUDGET":     "1999",
				"KEEPNEURO_AUTO_UPDATE":       "0",
				"KEEPNEURO_STOP_STRICT":       "1",
				"KEEPNEURO_HARNESSES":         "cursor,windsurf",
				"KEEPNEURO_TOKEN_BUDGET_TURN": "350",
			},
			check: func(t *testing.T, cfg Config) {
				if !reflect.DeepEqual(cfg, DefaultConfig()) {
					t.Fatalf("expected unknown env vars ignored; want %+v, got %+v", DefaultConfig(), cfg)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := testutil.TempDir(t)
			lookup := func(k string) string { return tc.env[k] }
			cfg, err := LoadConfigWithLookup(root, lookup)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			tc.check(t, cfg)
		})
	}
}

func TestLoadConfig_ProcessEnvIntegration(t *testing.T) {
	t.Setenv("KEEPNEURO_DEBUG", "true")
	t.Setenv("KEEPNEURO_AUTONOMY", "off")
	t.Setenv("KEEPNEURO_TOKEN_BUDGET", "180")
	t.Setenv("KEEPNEURO_UNKNOWN_OPTION", "should-be-ignored")

	cfg, err := LoadConfig(testutil.TempDir(t))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.Debug || cfg.Autonomy != "off" || cfg.TokenBudgetTurn != 180 {
		t.Fatalf("unexpected config from process env: %+v", cfg)
	}
}

func TestSchemaV2_JSONAndYAMLRoundtrip(t *testing.T) {
	if SchemaVersion != 2 {
		t.Fatalf("expected SchemaVersion=2, got %d", SchemaVersion)
	}

	ev := EventV2{
		SchemaVersion:  SchemaVersion,
		EventType:      "post_tool_use",
		Harness:        "claude",
		SessionID:      "sess-001",
		TurnID:         "turn-007",
		UserTurnSeq:    3,
		MessageRole:    "assistant",
		Prompt:         "transient raw prompt MUST NEVER be serialized",
		PromptHash:     "sha256:0123456789abcdef",
		ToolName:       "bash",
		Command:        "go test ./...",
		Cwd:            "/repo",
		ExitCode:       1,
		TestID:         "TestAuthRefresh",
		TestStatus:     "fail",
		ChangedPaths:   []string{"internal/auth/token.go"},
		ChangedRanges:  []LineRange{{Path: "internal/auth/token.go", Start: 12, End: 28}},
		Timestamp:      "2026-12-01T23:05:49Z",
		IdempotencyKey: "ev-abc123",
	}

	// Verify transient Prompt is omitted from both JSON and YAML, while PromptHash persists.
	evJSON, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("EventV2 json marshal: %v", err)
	}
	if strings.Contains(string(evJSON), "transient raw prompt") {
		t.Fatalf("raw Prompt leaked into JSON: %s", string(evJSON))
	}
	evYAML, err := yaml.Marshal(ev)
	if err != nil {
		t.Fatalf("EventV2 yaml marshal: %v", err)
	}
	if strings.Contains(string(evYAML), "transient raw prompt") {
		t.Fatalf("raw Prompt leaked into YAML: %s", string(evYAML))
	}

	wantEv := ev
	wantEv.Prompt = ""
	var evJ, evY EventV2
	if err := json.Unmarshal(evJSON, &evJ); err != nil {
		t.Fatalf("EventV2 json unmarshal: %v", err)
	}
	if !reflect.DeepEqual(wantEv, evJ) {
		t.Fatalf("EventV2 json mismatch:\nwant: %+v\ngot:  %+v", wantEv, evJ)
	}
	if err := yaml.Unmarshal(evYAML, &evY); err != nil {
		t.Fatalf("EventV2 yaml unmarshal: %v", err)
	}
	if !reflect.DeepEqual(wantEv, evY) {
		t.Fatalf("EventV2 yaml mismatch:\nwant: %+v\ngot:  %+v", wantEv, evY)
	}

	rec := MemoryRecordV2{
		SchemaVersion:   SchemaVersion,
		ID:              "rec-001",
		Kind:            "solved",
		Title:           "Token refresh race condition",
		Status:          "active",
		Confidence:      "HIGH",
		Autonomy:        "auto",
		CreatedBy:       "claude-code",
		Scope:           "internal/auth",
		RootCause:       "concurrent map write during key rotation",
		ErrorSignatures: []string{"fatal error: concurrent map writes"},
		FixRef:          []string{"internal/auth/token.go:12-28"},
		SupersededBy:    "",
		IdempotencyKey:  "rec-key-1",
		Tags:            []string{"auth", "concurrency"},
		Evidence: []EvidenceV2{
			{
				Path:      "internal/auth/token.go",
				LineStart: 12,
				LineEnd:   28,
				Page:      0,
				SHA256:    "deadbeef",
				Excerpt:   "mu.Lock() before rotating key",
			},
		},
		CreatedAt: "2026-12-01T23:00:00Z",
		UpdatedAt: "2026-12-01T23:05:00Z",
	}

	res := RecallResultV2{
		SchemaVersion: SchemaVersion,
		Query:         "auth refresh race",
		Strict:        true,
		Abstained:     false,
		Reason:        "",
		BudgetTokens:  200,
		UsedTokens:    85,
		Hits: []RecallHitV2{
			{
				RecordID:  "rec-001",
				RecordSHA: "deadbeef",
				Kind:      "solved",
				Title:     "Token refresh race condition",
				Path:      "brain/solved/token-refresh.md",
				Heading:   "Root Cause",
				LineStart: 10,
				LineEnd:   22,
				Page:      0,
				Snippet:   "Protect rotation with sync.RWMutex.",
				Score:     0.91,
				Tokens:    85,
				Verified:  true,
			},
		},
		UnmatchedTerms: []string{"oauth2"},
	}

	assertRoundtrip := func(name string, v any, dstJSON any, dstYAML any) {
		t.Helper()
		jb, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("%s json marshal: %v", name, err)
		}
		if err := json.Unmarshal(jb, dstJSON); err != nil {
			t.Fatalf("%s json unmarshal: %v", name, err)
		}
		if !reflect.DeepEqual(v, reflect.ValueOf(dstJSON).Elem().Interface()) {
			t.Fatalf("%s json roundtrip mismatch:\nwant: %+v\ngot:  %+v", name, v, reflect.ValueOf(dstJSON).Elem().Interface())
		}

		yb, err := yaml.Marshal(v)
		if err != nil {
			t.Fatalf("%s yaml marshal: %v", name, err)
		}
		if err := yaml.Unmarshal(yb, dstYAML); err != nil {
			t.Fatalf("%s yaml unmarshal: %v", name, err)
		}
		if !reflect.DeepEqual(v, reflect.ValueOf(dstYAML).Elem().Interface()) {
			t.Fatalf("%s yaml roundtrip mismatch:\nwant: %+v\ngot:  %+v", name, v, reflect.ValueOf(dstYAML).Elem().Interface())
		}
	}

	var recJ, recY MemoryRecordV2
	assertRoundtrip("MemoryRecordV2", rec, &recJ, &recY)

	var resJ, resY RecallResultV2
	assertRoundtrip("RecallResultV2", res, &resJ, &resY)
}
