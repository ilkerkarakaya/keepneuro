package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/memory"
	"github.com/ilkerkarakaya/keepneuro/internal/retrieval"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	mcpMaxBudgetTokens = 600
	mcpMinBudgetTokens = 40
	mcpMaxQueryRunes   = 160
)

// RecallToolInput defines the schema for the single kn_recall MCP tool.
type RecallToolInput struct {
	Query        string `json:"query" jsonschema:"Search query to recall verified project knowledge and memory"`
	BudgetTokens int    `json:"budget_tokens,omitempty" jsonschema:"Optional token budget cap (hard-capped at 600)"`
	MaxHits      int    `json:"max_hits,omitempty" jsonschema:"Optional maximum number of hits to return (default 3, max 8)"`
}

// RecallToolOutput is the structured response returned by kn_recall.
type RecallToolOutput struct {
	Query          string               `json:"query"`
	Abstained      bool                 `json:"abstained"`
	Reason         string               `json:"reason,omitempty"`
	BudgetTokens   int                  `json:"budget_tokens"`
	UsedTokens     int                  `json:"used_tokens"`
	Hits           []schema.RecallHitV2 `json:"hits"`
	UnmatchedTerms []string             `json:"unmatched_terms,omitempty"`
}

// RememberToolInput defines the schema for the opt-in kn_remember MCP tool (--allow-write).
type RememberToolInput struct {
	Kind     string   `json:"kind" jsonschema:"Record kind: decision, solved, or rule"`
	Title    string   `json:"title" jsonschema:"Short descriptive record title"`
	Body     string   `json:"body" jsonschema:"Markdown content describing the decision, root cause, or rule"`
	Scope    string   `json:"scope,omitempty" jsonschema:"Optional scope or service path"`
	Tags     []string `json:"tags,omitempty" jsonschema:"Optional topic tags"`
	Evidence []string `json:"evidence,omitempty" jsonschema:"Optional project-relative evidence file paths"`
}

// RememberToolOutput is returned by kn_remember after writing and indexing the record.
type RememberToolOutput struct {
	Path    string `json:"path"`
	Indexed bool   `json:"indexed"`
}

// NewMCPServer builds a single-tool MCP server exposing ONLY kn_recall for projectRoot (zero extra schema tax).
func NewMCPServer(projectRoot string) (*mcp.Server, error) {
	return NewMCPServerWithOpts(projectRoot, false)
}

// NewMCPServerWithOpts builds the MCP server; when allowWrite is true, also exposes kn_remember.
func NewMCPServerWithOpts(projectRoot string, allowWrite bool) (*mcp.Server, error) {
	canonRoot, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		return nil, err
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "keepneuro", Version: schema.AppVersion}, nil)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "kn_recall",
		Description: "Recall verified, evidence-backed project decisions, solved bugs, and code/doc citations within a 600-token cap.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in RecallToolInput) (*mcp.CallToolResult, any, error) {
		cfg, err := schema.LoadConfig(canonRoot)
		if err != nil || cfg.Off {
			return nil, nil, sanitizeMCPError(firstErr(err, errors.New("keepneuro is disabled (cfg.off)")))
		}
		ps, err := workspace.ResolveProjectState(canonRoot, cfg.StateDir, cfg.StateMode, workspace.ResolveStateOpts{Create: false})
		if err != nil {
			return nil, nil, sanitizeMCPError(err)
		}
		stateDir := ps.StateDir
		if !workspace.IsTrusted(stateDir, canonRoot) {
			return nil, nil, errors.New("project is not trusted; run kn init first")
		}
		query := strings.TrimSpace(in.Query)
		if query == "" {
			return nil, nil, errors.New("query must not be empty")
		}
		budget := in.BudgetTokens
		if budget <= 0 || budget > mcpMaxBudgetTokens {
			budget = mcpMaxBudgetTokens
		} else if budget < mcpMinBudgetTokens {
			budget = mcpMinBudgetTokens
		}
		maxHits := in.MaxHits
		if maxHits <= 0 {
			maxHits = 3
		} else if maxHits > 8 {
			maxHits = 8
		}
		idx, err := index.OpenReadOnly(stateDir, canonRoot)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, workspace.ErrUntrustedState) {
			// Bounded auto-bootstrap for trusted git worktrees on first MCP recall:
			// uses shared bootstrapWorktreeIfNeeded in project mode, or bounded external sync.
			syncCtx, syncCancel := context.WithTimeout(ctx, 3*time.Second)
			var bootErr error
			if ps.Mode == workspace.StateModeProject {
				bootErr = bootstrapWorktreeIfNeeded(syncCtx, canonRoot, ps)
			} else if errors.Is(err, os.ErrNotExist) {
				if st, oerr := index.Open(stateDir, canonRoot); oerr == nil {
					_, bootErr = st.Sync(syncCtx, canonRoot, false)
					_ = st.Close()
				} else {
					bootErr = oerr
				}
			} else {
				bootErr = err
			}
			syncCancel()
			if bootErr == nil {
				idx, err = index.OpenReadOnly(stateDir, canonRoot)
			} else if errors.Is(err, os.ErrNotExist) {
				triggerBgSync(canonRoot)
				return nil, nil, sanitizeMCPError(fmt.Errorf("index_bootstrapping: initial worktree sync timed out or failed (%w); retry shortly", bootErr))
			} else {
				return nil, nil, sanitizeMCPError(bootErr)
			}
		}
		if err != nil {
			return nil, nil, sanitizeMCPError(err)
		}
		defer idx.Close()
		res, err := retrieval.Search(ctx, idx, retrieval.SearchOpts{
			Query: query, BudgetTokens: budget, MaxHits: maxHits,
			StrictFloor: cfg.StrictFloor, VerifyFreshness: true, IncludeDiagnostics: true,
		})
		if err != nil {
			return nil, nil, sanitizeMCPError(err)
		}
		if res.Hits == nil {
			res.Hits = []schema.RecallHitV2{}
		}
		queryHasSecret := security.ContainsSecret(query)
		safeQuery := truncateRunes(res.Query, mcpMaxQueryRunes)
		if queryHasSecret {
			safeQuery = "[REDACTED]"
		} else if cleanQ, blkQ, _ := security.SanitizeText(safeQuery); blkQ {
			safeQuery = "[REDACTED]"
		} else {
			safeQuery = cleanQ
		}
		var safeUnmatched []string
		if !queryHasSecret {
			for _, term := range res.UnmatchedTerms {
				if cleanT, blkT, _ := security.SanitizeText(term); !blkT && cleanT != "" {
					safeUnmatched = append(safeUnmatched, cleanT)
				}
			}
		}
		out := RecallToolOutput{
			Query: safeQuery, Abstained: res.Abstained, Reason: res.Reason,
			BudgetTokens: budget, UsedTokens: res.UsedTokens,
			Hits: res.Hits, UnmatchedTerms: safeUnmatched,
		}
		out = enforceMCPResponseCap(out, budget)
		raw, mErr := json.Marshal(out)
		if mErr != nil {
			return nil, nil, sanitizeMCPError(mErr)
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
		}, nil, nil
	})
	if allowWrite {
		mcp.AddTool(srv, &mcp.Tool{
			Name:        "kn_remember",
			Description: "Write a validated decision, solved-bug, or rule record into .brain/memory/ and immediately index it.",
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in RememberToolInput) (*mcp.CallToolResult, any, error) {
			cfg, err := schema.LoadConfig(canonRoot)
			if err != nil || cfg.Off {
				return nil, nil, sanitizeMCPError(firstErr(err, errors.New("keepneuro is disabled (cfg.off)")))
			}
			ps, err := workspace.ResolveProjectState(canonRoot, cfg.StateDir, cfg.StateMode, workspace.ResolveStateOpts{Create: false})
			if err != nil {
				return nil, nil, sanitizeMCPError(err)
			}
			stateDir := ps.StateDir
			if !workspace.IsTrusted(stateDir, canonRoot) {
				return nil, nil, errors.New("project is not trusted; run kn init first")
			}
			evs, err := memory.ValidateEvidencePaths(canonRoot, in.Evidence)
			if err != nil {
				return nil, nil, sanitizeMCPError(err)
			}
			rel, err := memory.WriteRecord(canonRoot, schema.MemoryRecordV2{
				Kind: in.Kind, Title: in.Title, Scope: in.Scope, Tags: in.Tags, Evidence: evs, Autonomy: "manual", CreatedBy: "mcp",
			}, in.Body)
			if err != nil {
				return nil, nil, sanitizeMCPError(err)
			}
			indexed := false
			if st, sErr := index.Open(stateDir, canonRoot); sErr == nil {
				if stats, synErr := st.SyncPaths(ctx, canonRoot, []string{rel}); synErr == nil && (stats.Indexed > 0 || (stats.Scanned > 0 && stats.Errors == 0)) {
					indexed = true
				}
				_ = st.Close()
			}
			raw, mErr := json.Marshal(RememberToolOutput{Path: rel, Indexed: indexed})
			if mErr != nil {
				return nil, nil, sanitizeMCPError(mErr)
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
			}, nil, nil
		})
	}
	return srv, nil
}

// enforceMCPResponseCap ensures the ENTIRE serialized MCP CallToolResult wire JSON fits within capTokens (<= 600)
// and always terminates monotonically even on tiny budgets or oversized queries.
func enforceMCPResponseCap(out RecallToolOutput, capTokens int) RecallToolOutput {
	if capTokens <= 0 || capTokens > mcpMaxBudgetTokens {
		capTokens = mcpMaxBudgetTokens
	}
	out.Query = truncateRunes(out.Query, mcpMaxQueryRunes)
	if out.Hits == nil {
		out.Hits = []schema.RecallHitV2{}
	}
	measureWire := func(o RecallToolOutput) int {
		inner, err := json.Marshal(o)
		if err != nil {
			return 0
		}
		wire, err := json.Marshal(&mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(inner)}},
		})
		if err != nil {
			return retrieval.EstimateTokens(string(inner))
		}
		return retrieval.EstimateTokens(string(wire))
	}
trimLoop:
	for toks := measureWire(out); toks > capTokens; toks = measureWire(out) {
		switch {
		case len(out.UnmatchedTerms) > 0:
			out.UnmatchedTerms = nil
		case len(out.Hits) > 1:
			out.Hits = out.Hits[:len(out.Hits)-1]
		case len(out.Hits) == 1 && len(out.Hits[0].Snippet) > 24:
			prevLen := len(out.Hits[0].Snippet)
			cut := max(prevLen-max(int(float64(toks-capTokens)*3.5), 16), 16)
			for cut > 0 && !utf8.RuneStart(out.Hits[0].Snippet[cut]) {
				cut--
			}
			next := strings.TrimSpace(out.Hits[0].Snippet[:cut]) + "..."
			if len(next) >= prevLen {
				out.Hits = []schema.RecallHitV2{}
			} else {
				out.Hits[0].Snippet = next
			}
		case len(out.Hits) == 1:
			out.Hits = []schema.RecallHitV2{}
		case len(out.Reason) > 0:
			out.Reason = ""
		case len([]rune(out.Query)) > 32:
			out.Query = truncateRunes(out.Query, 32)
		case len(out.Query) > 0:
			out.Query = ""
		default:
			break trimLoop
		}
	}
	if len(out.Hits) == 0 && !out.Abstained {
		out.Abstained = true
		if measureWire(out) > capTokens && len(out.Query) > 0 {
			out.Query = ""
		}
	}
	// Fixed-point UsedTokens assignment so adding the numeric field cannot push final wire JSON past capTokens,
	// even when hits=[] and only Reason/Query remain.
	for iter := 0; iter < 8; iter++ {
		toks := measureWire(out)
		if toks > capTokens {
			switch {
			case len(out.Hits) > 0:
				out.Hits = out.Hits[:len(out.Hits)-1]
				if len(out.Hits) == 0 {
					out.Abstained = true
				}
				out.UsedTokens = 0
				continue
			case len(out.Reason) > 0:
				out.Reason = ""
				out.UsedTokens = 0
				continue
			case len(out.Query) > 0:
				out.Query = ""
				out.UsedTokens = 0
				continue
			}
		}
		if out.UsedTokens == toks {
			break
		}
		out.UsedTokens = toks
	}
	return out
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return strings.TrimSpace(string(runes[:maxRunes-3])) + "..."
}

// ServeMCP runs the single-tool kn_recall MCP server over transport (defaults to stdio).
func ServeMCP(ctx context.Context, projectRoot string, transport mcp.Transport) error {
	return ServeMCPWithOpts(ctx, projectRoot, false, transport)
}

// ServeMCPWithOpts runs the MCP server over transport (defaults to stdio); when allowWrite is true, exposes kn_remember.
func ServeMCPWithOpts(ctx context.Context, projectRoot string, allowWrite bool, transport mcp.Transport) error {
	srv, err := NewMCPServerWithOpts(projectRoot, allowWrite)
	if err != nil {
		return err
	}
	if transport == nil {
		transport = &mcp.StdioTransport{}
	}
	return srv.Run(ctx, transport)
}

func firstErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

func sanitizeMCPError(err error) error {
	if err == nil {
		return nil
	}
	clean, blocked, _ := security.SanitizeText(err.Error())
	if blocked {
		return errors.New("[REDACTED]")
	}
	if clean == err.Error() {
		return err
	}
	return errors.New(clean)
}
