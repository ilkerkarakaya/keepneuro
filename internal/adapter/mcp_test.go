package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/memory"
	"github.com/ilkerkarakaya/keepneuro/internal/retrieval"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func extractMCPToolJSON(t *testing.T, res *mcp.CallToolResult) []byte {
	t.Helper()
	if res == nil || len(res.Content) == 0 {
		t.Fatalf("empty MCP CallToolResult content: %+v", res)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected TextContent, got %T", res.Content[0])
	}
	return []byte(tc.Text)
}

func TestMCPSingleToolAndTotalSerializedTokenCap(t *testing.T) {
	root, stateDir, _ := setupTestProject(t, true)
	// Add several verbose decision records so a naive response would exceed 600 serialized tokens.
	for i := 1; i <= 6; i++ {
		if _, err := memory.WriteRecord(root, schema.MemoryRecordV2{
			Kind:       "decision",
			ID:         fmt.Sprintf("dec-rotation-extra-%d", i),
			Title:      fmt.Sprintf("Refresh token rotation appendix %d", i),
			Confidence: "HIGH",
			Tags:       []string{"rotation", "token", "ValidateSessionToken"},
		}, strings.Repeat("ValidateSessionToken refresh token rotation replay protection audit log requirement. ", 12)); err != nil {
			t.Fatal(err)
		}
	}
	st, err := index.Open(stateDir, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Sync(context.Background(), root, false); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	_ = st.Close()

	srv, err := NewMCPServer(root)
	if err != nil {
		t.Fatalf("NewMCPServer: %v", err)
	}
	tSrv, tCli := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Run(ctx, tSrv) }()

	cli := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	cs, err := cli.Connect(ctx, tCli, nil)
	if err != nil {
		t.Fatalf("client Connect: %v", err)
	}
	defer cs.Close()

	// tools/list must expose EXACTLY 1 tool: kn_recall.
	listed, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(listed.Tools) != 1 || listed.Tools[0].Name != "kn_recall" {
		t.Fatalf("expected exactly 1 tool [kn_recall], got %+v", listed.Tools)
	}

	// Request huge budget_tokens=5000 & max_hits=50 -> total serialized JSON MUST stay <= 600 tokens.
	callRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "kn_recall",
		Arguments: map[string]any{
			"query":         "refresh token rotation ValidateSessionToken unknowntermxyz",
			"budget_tokens": 5000,
			"max_hits":      50,
		},
	})
	if err != nil || callRes.IsError {
		t.Fatalf("CallTool failed: err=%v res=%+v", err, callRes)
	}
	wireBytes, err := json.Marshal(callRes)
	if err != nil {
		t.Fatalf("marshal full CallToolResult: %v", err)
	}
	if totalToks := retrieval.EstimateTokens(string(wireBytes)); totalToks > 600 {
		t.Fatalf("total serialized MCP wire JSON exceeded 600 tokens: got %d (%d bytes)", totalToks, len(wireBytes))
	}
	rawBytes := extractMCPToolJSON(t, callRes)
	var payload RecallToolOutput
	if err := json.Unmarshal(rawBytes, &payload); err != nil {
		t.Fatalf("unmarshal RecallToolOutput: %v", err)
	}
	if payload.BudgetTokens > 600 || payload.UsedTokens > 600 || len(payload.Hits) == 0 || len(payload.Hits) > 8 || !payload.Hits[0].Verified {
		t.Fatalf("unexpected RecallToolOutput: budget=%d used=%d hits=%d", payload.BudgetTokens, payload.UsedTokens, len(payload.Hits))
	}
}

func TestMCPMinimumBudgetIncludesServerMetadata(t *testing.T) {
	out := enforceMCPResponseCap(RecallToolOutput{BudgetTokens: mcpAnnotatedMinBudget, Abstained: true}, mcpAnnotatedMinBudget, true)
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	result := &mcp.CallToolResult{
		Meta:    mcp.Meta{mcp.MetaKeyServerInfo: &mcp.Implementation{Name: "keepneuro", Version: schema.AppVersion}},
		Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
	}
	wire, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	n := retrieval.EstimateTokens(string(wire) + `,"resultType":"complete"`)
	if n > out.BudgetTokens || n != out.UsedTokens {
		t.Fatalf("minimum response uses %d tokens, reported %d, budget %d", n, out.UsedTokens, out.BudgetTokens)
	}
}

func TestMCPUntrustedProjectFailsClosed(t *testing.T) {
	root, _, _ := setupTestProject(t, false)

	srv, err := NewMCPServer(root)
	if err != nil {
		t.Fatalf("NewMCPServer: %v", err)
	}
	tSrv, tCli := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Run(ctx, tSrv) }()

	cli := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	cs, err := cli.Connect(ctx, tCli, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer cs.Close()

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "kn_recall",
		Arguments: map[string]any{"query": "refresh token rotation"},
	})
	if err != nil {
		t.Fatalf("CallTool protocol err: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected IsError=true on untrusted project, got %+v", res)
	}
	b, _ := json.Marshal(res.Content)
	if !strings.Contains(strings.ToLower(string(b)), "trust") {
		t.Fatalf("expected trust error message, got %s", string(b))
	}
}

func TestMCPTinyBudgetAndHugeQueryTerminateFast(t *testing.T) {
	root, _, _ := setupTestProject(t, true)

	srv, err := NewMCPServer(root)
	if err != nil {
		t.Fatalf("NewMCPServer: %v", err)
	}
	tSrv, tCli := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Run(ctx, tSrv) }()

	cli := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	cs, err := cli.Connect(ctx, tCli, nil)
	if err != nil {
		t.Fatalf("client Connect: %v", err)
	}
	defer cs.Close()

	hugeQuery := "ValidateSessionToken refresh token rotation " + strings.Repeat("architecture context padding ", 80)
	if len(hugeQuery) < 2000 {
		t.Fatalf("test query expected >= 2000 chars, got %d", len(hugeQuery))
	}

	cases := []struct {
		name string
		args map[string]any
	}{
		{
			name: "budget_tokens_1",
			args: map[string]any{
				"query":         "refresh token rotation ValidateSessionToken",
				"budget_tokens": 1,
				"max_hits":      5,
			},
		},
		{
			name: "huge_2000_char_query",
			args: map[string]any{
				"query":         hugeQuery,
				"budget_tokens": 600,
				"max_hits":      5,
			},
		},
		{
			name: "budget_tokens_1_and_huge_query",
			args: map[string]any{
				"query":         hugeQuery,
				"budget_tokens": 1,
				"max_hits":      5,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			callCtx, callCancel := context.WithTimeout(ctx, 500*time.Millisecond)
			defer callCancel()
			start := time.Now()
			callRes, err := cs.CallTool(callCtx, &mcp.CallToolParams{
				Name:      "kn_recall",
				Arguments: tc.args,
			})
			elapsed := time.Since(start)
			if err != nil || callRes.IsError {
				t.Fatalf("CallTool failed (%v): err=%v res=%+v", elapsed, err, callRes)
			}
			if elapsed >= 500*time.Millisecond {
				t.Fatalf("CallTool took %v, want < 500ms", elapsed)
			}
			wireBytes, err := json.Marshal(callRes)
			if err != nil {
				t.Fatalf("marshal full CallToolResult: %v", err)
			}
			if totalToks := retrieval.EstimateTokens(string(wireBytes)); totalToks > 600 {
				t.Fatalf("total serialized wire JSON exceeded 600 tokens: got %d", totalToks)
			}
			rawBytes := extractMCPToolJSON(t, callRes)
			var payload RecallToolOutput
			if err := json.Unmarshal(rawBytes, &payload); err != nil {
				t.Fatalf("unmarshal payload: %v", err)
			}
			if len([]rune(payload.Query)) > mcpMaxQueryRunes {
				t.Fatalf("echoed query exceeded %d runes: got %d", mcpMaxQueryRunes, len([]rune(payload.Query)))
			}
			if payload.UsedTokens > 600 {
				t.Fatalf("payload.UsedTokens=%d exceeded 600", payload.UsedTokens)
			}
		})
	}

	// Direct cap test with impossibly small capTokens=1 must still exit cleanly.
	out := enforceMCPResponseCap(RecallToolOutput{
		Query:        hugeQuery,
		Reason:       "some verbose abstention reason",
		BudgetTokens: 1,
		Hits:         []schema.RecallHitV2{{RecordID: "dec-1", Snippet: strings.Repeat("x", 200)}},
	}, 1, false)
	if len(out.Hits) != 0 || !out.Abstained || len([]rune(out.Query)) > 32 {
		t.Fatalf("expected minimal empty-hits response for capTokens=1, got %+v", out)
	}
}

func TestMCPAllowWriteOptInExposesRememberAndAutoSyncs(t *testing.T) {
	root, _, _ := setupTestProject(t, true)

	srv, err := NewMCPServerWithOpts(root, true)
	if err != nil {
		t.Fatalf("NewMCPServerWithOpts: %v", err)
	}
	tSrv, tCli := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Run(ctx, tSrv) }()

	cli := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	cs, err := cli.Connect(ctx, tCli, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer cs.Close()

	tools, err := cs.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools.Tools) != 2 {
		t.Fatalf("expected 2 tools with AllowWrite, got %d", len(tools.Tools))
	}

	writeRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "kn_remember",
		Arguments: map[string]any{
			"kind":     "decision",
			"title":    "Use idempotency tokens for BillingWebhook",
			"body":     "BillingWebhook retries require deterministic idempotency keys to avoid double charges.",
			"tags":     []string{"billing", "webhooks"},
			"evidence": []string{"internal/auth/token.go"},
		},
	})
	if err != nil || writeRes.IsError {
		t.Fatalf("kn_remember failed: err=%v res=%+v", err, writeRes)
	}
	writtenRaw := extractMCPToolJSON(t, writeRes)
	var remOut RememberToolOutput
	if err := json.Unmarshal(writtenRaw, &remOut); err != nil || remOut.Path == "" {
		t.Fatalf("unexpected kn_remember output: %s", string(writtenRaw))
	}
	savedMD, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(remOut.Path)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(savedMD), "webhooks") || !strings.Contains(string(savedMD), "internal/auth/token.go") {
		t.Fatalf("expected tags and evidence persisted by kn_remember, got:\n%s", string(savedMD))
	}

	// Verify immediate recall finds the auto-synced record.
	recRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "kn_recall",
		Arguments: map[string]any{"query": "BillingWebhook idempotency tokens", "budget_tokens": 300},
	})
	if err != nil || recRes.IsError {
		t.Fatalf("kn_recall failed: err=%v res=%+v", err, recRes)
	}
	raw := extractMCPToolJSON(t, recRes)
	if !strings.Contains(string(raw), "BillingWebhook") {
		t.Fatalf("expected auto-synced BillingWebhook record in kn_recall, got %s", string(raw))
	}
}

func TestMCPRecallExcludesSupersededAndEnforcesFullWireCap(t *testing.T) {
	root, stateDir, _ := setupTestProject(t, true)
	if _, err := memory.WriteRecord(root, schema.MemoryRecordV2{
		Kind:         "decision",
		ID:           "dec-old-cache-v1",
		Title:        "CacheTTLPolicy legacy 5s TTL",
		Status:       "superseded",
		SupersededBy: "dec-new-cache-v2",
		Tags:         []string{"CacheTTLPolicy"},
	}, "Legacy CacheTTLPolicy used 5s TTL (OBSOLETE)."); err != nil {
		t.Fatal(err)
	}
	if _, err := memory.WriteRecord(root, schema.MemoryRecordV2{
		Kind:   "decision",
		ID:     "dec-dep-cache",
		Title:  "CacheTTLPolicy deprecated note",
		Status: "deprecated",
		Tags:   []string{"CacheTTLPolicy"},
	}, "Deprecated CacheTTLPolicy 10s TTL (OBSOLETE)."); err != nil {
		t.Fatal(err)
	}
	if _, err := memory.WriteRecord(root, schema.MemoryRecordV2{
		Kind:   "decision",
		ID:     "dec-new-cache-v2",
		Title:  "CacheTTLPolicy current 60s TTL",
		Status: "active",
		Tags:   []string{"CacheTTLPolicy"},
	}, "Active CacheTTLPolicy mandates 60s TTL with jitter."); err != nil {
		t.Fatal(err)
	}
	st, err := index.Open(stateDir, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Sync(context.Background(), root, false); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	_ = st.Close()

	srv, err := NewMCPServer(root)
	if err != nil {
		t.Fatal(err)
	}
	tSrv, tCli := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Run(ctx, tSrv) }()

	cli := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	cs, err := cli.Connect(ctx, tCli, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	// Verify zero extra OutputSchema tax in tools/list.
	listed, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Tools) != 1 || listed.Tools[0].OutputSchema != nil {
		t.Fatalf("expected 1 tool with nil OutputSchema (zero schema tax), got %+v", listed.Tools)
	}

	callRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "kn_recall",
		Arguments: map[string]any{"query": "CacheTTLPolicy TTL", "budget_tokens": 600, "max_hits": 8},
	})
	if err != nil || callRes.IsError {
		t.Fatalf("CallTool failed: err=%v res=%+v", err, callRes)
	}
	wireBytes, err := json.Marshal(callRes)
	if err != nil {
		t.Fatal(err)
	}
	if wireToks := retrieval.EstimateTokens(string(wireBytes)); wireToks > 600 {
		t.Fatalf("ENTIRE wire CallToolResult exceeded 600 tokens: got %d (%d bytes)", wireToks, len(wireBytes))
	}
	wireText := string(wireBytes)
	if strings.Contains(wireText, "dec-old-cache-v1") || strings.Contains(wireText, "dec-dep-cache") {
		t.Fatalf("kn_recall leaked superseded/deprecated records: %s", wireText)
	}
	if !strings.Contains(wireText, "dec-new-cache-v2") {
		t.Fatalf("kn_recall missed active dec-new-cache-v2: %s", wireText)
	}
}

func TestMCPToolErrorsAndQueryNeverLeakSecrets(t *testing.T) {
	root, _, _ := setupTestProject(t, true)
	srv, err := NewMCPServerWithOpts(root, true)
	if err != nil {
		t.Fatal(err)
	}
	tSrv, tCli := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Run(ctx, tSrv) }()

	cli := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	cs, err := cli.Connect(ctx, tCli, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	secretTok := "ghp_1234567890abcdef1234567890abcdef1234"
	// 1. kn_remember with secret-bearing evidence filename or invalid kind must never echo secret in MCP error.
	remRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "kn_remember",
		Arguments: map[string]any{
			"kind":     "decision",
			"title":    "Valid title",
			"body":     "Valid body content.",
			"evidence": []string{"docs/" + secretTok + ".md"},
		},
	})
	if err == nil && (remRes == nil || !remRes.IsError) {
		t.Fatalf("expected kn_remember to reject secret evidence filename, got res=%+v", remRes)
	}
	if wire, _ := json.Marshal(remRes); strings.Contains(string(wire), secretTok) || (err != nil && strings.Contains(err.Error(), secretTok)) {
		t.Fatalf("kn_remember MCP error leaked secret token: err=%v wire=%s", err, string(wire))
	}

	// 2. kn_recall with secret-bearing query (both token and generic assignment) must never
	// echo the raw secret OR its decontextualized value fragment back in Query or UnmatchedTerms.
	recRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "kn_recall",
		Arguments: map[string]any{"query": "why did " + secretTok + " fail?", "budget_tokens": 300},
	})
	if err != nil || recRes.IsError {
		t.Fatalf("kn_recall unexpected error: err=%v res=%+v", err, recRes)
	}
	if wire, _ := json.Marshal(recRes); strings.Contains(string(wire), secretTok) {
		t.Fatalf("kn_recall MCP output echoed raw secret from query: %s", string(wire))
	}
	recRes2, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "kn_recall",
		Arguments: map[string]any{"query": "why did DB_PASSWORD=hUnt3r!9z fail?", "budget_tokens": 300},
	})
	if err != nil || recRes2.IsError {
		t.Fatalf("kn_recall generic secret query error: err=%v res=%+v", err, recRes2)
	}
	if wire, _ := json.Marshal(recRes2); strings.Contains(strings.ToLower(string(wire)), "hunt3r") {
		t.Fatalf("kn_recall MCP output leaked decontextualized secret fragment into Query/UnmatchedTerms: %s", string(wire))
	}
}
