package consistency

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func buildTestDOCXBytes(t *testing.T, paragraphs ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	var body strings.Builder
	body.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>`)
	for _, p := range paragraphs {
		body.WriteString(`<w:p><w:r><w:t>`)
		body.WriteString(p)
		body.WriteString(`</w:t></w:r></w:p>`)
	}
	body.WriteString(`</w:body></w:document>`)
	if _, err := w.Write([]byte(body.String())); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestPrepareIngestSourcesDirectoryIgnorePaginationAndBudget(t *testing.T) {
	root := testutil.TempDir(t)
	docsDir := filepath.Join(root, "docs")
	brainWiki := filepath.Join(root, ".brain", "wiki")
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(brainWiki, 0o755); err != nil {
		t.Fatal(err)
	}

	// Supported files: Markdown, Go, DOCX.
	if err := os.WriteFile(filepath.Join(docsDir, "01-arch.md"), []byte("# Architecture\nService port is 8080 with strict TLS 1.3.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	docxBytes := buildTestDOCXBytes(t, "Storage Policy", "All snapshots use canonical LF SHA-256 digests.")
	if err := os.WriteFile(filepath.Join(docsDir, "02-spec.docx"), docxBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(docsDir, "03-limits.md"), []byte("# Limits\nMaximum batch items is 128 per apply call.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Live .env secret file must be excluded AND its filename must never leak into output JSON.
	if err := os.WriteFile(filepath.Join(docsDir, ".env.prod"), []byte("API_SECRET=super-secret-value-12345\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// .brain/wiki existing note must never be self-ingested on repo directory walk.
	if err := os.WriteFile(filepath.Join(brainWiki, "existing.md"), []byte("# Old Wiki\nDo not self-ingest.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Page 1: max-files=2 should return 01-arch.md and 02-spec.docx, with truncated=true and next_offset=2.
	p1, err := PrepareIngestSources(root, []string{"."}, IngestPrepareOpts{MaxTokens: 4000, MaxFiles: 2, Offset: 0})
	if err != nil {
		t.Fatalf("PrepareIngestSources page 1 failed: %v", err)
	}
	if len(p1.Sources) != 2 || !p1.Truncated || p1.NextOffset != 2 {
		t.Fatalf("unexpected page 1: sources=%d truncated=%v next_offset=%d", len(p1.Sources), p1.Truncated, p1.NextOffset)
	}
	if p1.Sources[0].SourcePath != "docs/01-arch.md" || p1.Sources[1].SourcePath != "docs/02-spec.docx" {
		t.Fatalf("unexpected lexical order: %s, %s", p1.Sources[0].SourcePath, p1.Sources[1].SourcePath)
	}
	if p1.EstimatedTokens > 4000 || p1.EstimatedTokens != prettySerializedTokens(p1) {
		t.Fatalf("token accounting mismatch: estimated=%d actual=%d", p1.EstimatedTokens, prettySerializedTokens(p1))
	}
	rawJSON, _ := json.MarshalIndent(p1, "", "  ")
	if strings.Contains(string(rawJSON), ".env.prod") || strings.Contains(string(rawJSON), "super-secret") || strings.Contains(string(rawJSON), ".brain/wiki/existing.md") {
		t.Fatalf("ignored/secret/brain paths leaked into ingest JSON:\n%s", string(rawJSON))
	}
	if p1.Skipped["ignored"] == 0 {
		t.Fatalf("expected skipped.ignored > 0, got %+v", p1.Skipped)
	}

	// Page 2: offset=2 returns final file 03-limits.md with truncated=false.
	p2, err := PrepareIngestSources(root, []string{"."}, IngestPrepareOpts{MaxTokens: 4000, MaxFiles: 2, Offset: p1.NextOffset})
	if err != nil {
		t.Fatalf("PrepareIngestSources page 2 failed: %v", err)
	}
	if len(p2.Sources) != 1 || p2.Truncated || p2.NextOffset != 0 || p2.Sources[0].SourcePath != "docs/03-limits.md" {
		t.Fatalf("unexpected page 2: %+v", p2)
	}
}

func TestApplyIngestBatchDOCXAndAllOrNothingRollback(t *testing.T) {
	root := testutil.TempDir(t)
	if err := os.MkdirAll(filepath.Join(root, ".brain", "wiki"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	mdBytes := []byte("# Retry Spec\nBackoff starts at 200ms.\n")
	docxBytes := buildTestDOCXBytes(t, "Storage Policy", "All snapshots use canonical LF SHA-256 digests.")
	_ = os.WriteFile(filepath.Join(root, "docs", "retry.md"), mdBytes, 0o644)
	_ = os.WriteFile(filepath.Join(root, "docs", "policy.docx"), docxBytes, 0o644)

	mdSum := sha256.Sum256(mdBytes)
	docxSum := sha256.Sum256(docxBytes)

	// 1. All-or-nothing rejection: item 1 valid, item 2 bad SHA -> ZERO files written!
	badBatch := IngestBatchApplyPayload{
		SchemaVersion: schema.SchemaVersion,
		Items: []IngestApplyPayload{
			{
				TargetRelPath: ".brain/wiki/retry.md",
				Title:         "Retry Summary",
				Kind:          "wiki",
				Body:          "Backoff starts at 200ms.",
				Evidence: []schema.EvidenceV2{{
					Path: "docs/retry.md", LineStart: 1, LineEnd: 2,
					SHA256: hex.EncodeToString(mdSum[:]), Excerpt: "200ms",
				}},
			},
			{
				TargetRelPath: ".brain/wiki/policy.md",
				Title:         "Policy Summary",
				Kind:          "wiki",
				Body:          "Canonical LF.",
				Evidence: []schema.EvidenceV2{{
					Path: "docs/policy.docx", LineStart: 1, LineEnd: 2,
					SHA256: "0000000000000000000000000000000000000000000000000000000000000000", Excerpt: "canonical LF",
				}},
			},
		},
	}
	badRaw, _ := json.Marshal(badBatch)
	if _, err := ApplyIngestBatch(root, badRaw); err == nil {
		t.Fatal("expected batch with invalid item 2 to fail")
	}
	if _, err := os.Stat(filepath.Join(root, ".brain", "wiki", "retry.md")); !os.IsNotExist(err) {
		t.Fatal("all-or-nothing violated: item 1 must not be written when item 2 fails validation")
	}

	// 2. Valid batch with Markdown + DOCX evidence succeeds cleanly.
	badBatch.Items[1].Evidence[0].SHA256 = hex.EncodeToString(docxSum[:])
	goodRaw, _ := json.Marshal(badBatch)
	targets, err := ApplyIngestBatch(root, goodRaw)
	if err != nil {
		t.Fatalf("expected valid MD+DOCX batch to succeed: %v", err)
	}
	if len(targets) != 2 {
		t.Fatalf("expected 2 targets written, got %v", targets)
	}
	for _, tgt := range targets {
		if _, err := os.Stat(tgt); err != nil {
			t.Fatalf("expected target %q on disk: %v", tgt, err)
		}
	}
}

func TestPrepareIngestSourcesUsesCanonicalLFSHA(t *testing.T) {
	root := testutil.TempDir(t)
	crlfText := "# Policy\r\nTimeout is 45s.\r\n"
	lfText := "# Policy\nTimeout is 45s.\n"
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "policy.md"), []byte(crlfText), 0o644); err != nil {
		t.Fatal(err)
	}
	wantLF := sha256.Sum256([]byte(lfText))

	singlePkg, err := PrepareIngestPackage(root, "docs/policy.md", 4000)
	if err != nil {
		t.Fatalf("PrepareIngestPackage: %v", err)
	}
	batchPkg, err := PrepareIngestSources(root, []string{"docs"}, IngestPrepareOpts{MaxTokens: 4000})
	if err != nil {
		t.Fatalf("PrepareIngestSources: %v", err)
	}
	if len(batchPkg.Sources) != 1 {
		t.Fatalf("expected 1 batch source, got %d", len(batchPkg.Sources))
	}
	wantHex := hex.EncodeToString(wantLF[:])
	if batchPkg.Sources[0].SourceSHA != wantHex || batchPkg.Sources[0].SourceSHA != singlePkg.SourceSHA {
		t.Fatalf("batch source_sha (%s) must match canonical-LF single source_sha (%s == %s)", batchPkg.Sources[0].SourceSHA, singlePkg.SourceSHA, wantHex)
	}
}
