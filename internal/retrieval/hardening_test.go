package retrieval

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func TestEvidenceHashesCRLFMatchAndFreshCacheIsolation(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	srcRel := "src/policy.go"
	srcAbs := filepath.Join(root, filepath.FromSlash(srcRel))
	if err := os.MkdirAll(filepath.Dir(srcAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	lfBody := "package policy\nconst MaxQuorumRetries = 7\n"
	crlfBody := "package policy\r\nconst MaxQuorumRetries = 7\r\n"
	if err := os.WriteFile(srcAbs, []byte(crlfBody), 0o644); err != nil {
		t.Fatal(err)
	}
	lfSHA, _, _ := workspace.HashEvidenceBytes(srcRel, []byte(lfBody))

	memAbs := filepath.Join(root, "brain", "memory", "decisions", "dec-quorum-retries.md")
	if err := os.MkdirAll(filepath.Dir(memAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	memBody := fmt.Sprintf("---\nid: dec-quorum-retries\nkind: decision\nstatus: active\ntitle: Quorum Retry Policy\nevidence_paths:\n  - %s\nevidence_hashes:\n  %s: %s\n---\n# Quorum Retry Policy\n\nMaxQuorumRetries is capped at 7.\n", srcRel, srcRel, lfSHA)
	if err := os.WriteFile(memAbs, []byte(memBody), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := index.Open(stateDir, root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Sync(context.Background(), root, false); err != nil {
		t.Fatal(err)
	}

	// Canonical LF evidence hash must verify fresh against CRLF source file.
	res, err := Search(context.Background(), st, SearchOpts{
		Query: "Quorum Retry Policy MaxQuorumRetries", Strict: true, VerifyFreshness: true,
	})
	if err != nil || res.Abstained || len(res.Hits) == 0 {
		t.Fatalf("expected fresh hit on CRLF checkout with LF evidence_hashes, got res=%+v err=%v", res, err)
	}

	// Real content edit must invalidate evidence as stale_evidence.
	if err := os.WriteFile(srcAbs, []byte("package policy\r\nconst MaxQuorumRetries = 99\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	staleRes, err := Search(context.Background(), st, SearchOpts{
		Query: "dec-quorum-retries Quorum Retry Policy", Strict: true, VerifyFreshness: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range staleRes.Hits {
		if h.RecordID == "dec-quorum-retries" {
			t.Fatalf("modified source must fail evidence_hashes freshness check, got hit=%+v", h)
		}
	}
}

func TestLiveFallbackExcludesSupersededWhenIncludeSupersededFalse(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	adrRel := "docs/adr/0009-legacy-cache.md"
	adrAbs := filepath.Join(root, filepath.FromSlash(adrRel))
	if err := os.MkdirAll(filepath.Dir(adrAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(adrAbs, []byte("---\nstatus: accepted\ntitle: LegacyCachePolicy\n---\n# LegacyCachePolicy\n\nUse CobaltLegacyCache999 mode.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := index.Open(stateDir, root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Sync(context.Background(), root, false); err != nil {
		t.Fatal(err)
	}

	// Modify ADR mid-session to status: superseded WITHOUT running kn sync (forces live fallback).
	if err := os.WriteFile(adrAbs, []byte("---\nstatus: superseded\ntitle: LegacyCachePolicy\n---\n# LegacyCachePolicy\n\nUse CobaltLegacyCache999 mode.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Default open recall (Strict=false, IncludeSuperseded=false) must exclude superseded live fallback.
	resDefault, err := Search(context.Background(), st, SearchOpts{
		Query: "CobaltLegacyCache999", Strict: false, IncludeSuperseded: false, VerifyFreshness: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resDefault.Hits) != 0 {
		t.Fatalf("expected superseded live-fallback ADR excluded when IncludeSuperseded=false, got %+v", resDefault.Hits)
	}

	// With IncludeSuperseded=true, historical live fallback is allowed.
	resIncl, err := Search(context.Background(), st, SearchOpts{
		Query: "CobaltLegacyCache999", Strict: false, IncludeSuperseded: true, VerifyFreshness: true,
	})
	if err != nil || len(resIncl.Hits) == 0 {
		t.Fatalf("expected superseded live-fallback ADR visible with IncludeSuperseded=true, got res=%+v err=%v", resIncl, err)
	}
}
