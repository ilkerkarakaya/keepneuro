package consistency

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func TestReadLinesFromDetectsOversizedOverlay(t *testing.T) {
	// Supported 5 MiB Markdown file must pass readLinesFrom (aligned with 16 MiB extract.MaxTextFileBytes).
	fiveMiB := bytes.Repeat([]byte("a"), 5*1024*1024)
	if _, err := readLinesFrom(bytes.NewReader(fiveMiB)); err != nil {
		t.Fatalf("expected 5 MiB file to pass readLinesFrom, got: %v", err)
	}
	// >16 MiB must fail closed with ErrFileTooLarge.
	oversized := bytes.Repeat([]byte("a"), extract.MaxTextFileBytes+16)
	if _, err := readLinesFrom(bytes.NewReader(oversized)); !errors.Is(err, workspace.ErrFileTooLarge) {
		t.Fatalf("expected ErrFileTooLarge on >16MiB overlay blob, got: %v", err)
	}
}

func TestCheckSkipsStaleIndexedNumericClaim(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	write := func(rel, body string) {
		t.Helper()
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Use shared nested entity ("broker.timeout_ms") so both files produce matching entity+attribute claims.
	write("config/a.yaml", "broker:\n  timeout_ms: 1000\n")
	write("config/b.yaml", "broker:\n  timeout_ms: 5000\n")

	st, err := index.Open(stateDir, root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Sync(context.Background(), root, true); err != nil {
		t.Fatal(err)
	}

	// Step 1: Verify the real "numeric_unit" contradiction IS emitted while files conflict on disk.
	repConflict, err := Check(context.Background(), st, CheckOpts{})
	if err != nil {
		t.Fatalf("Check conflict failed: %v", err)
	}
	foundConflict := false
	for _, f := range repConflict.Findings {
		if f.Rule == "numeric_unit" {
			foundConflict = true
		}
	}
	if !foundConflict {
		t.Fatalf("expected numeric_unit contradiction before disk fix, got findings=%+v", repConflict.Findings)
	}

	// Step 2: Resolve conflict on disk WITHOUT syncing -> normal Check must NOT emit stale contradiction!
	write("config/b.yaml", "broker:\n  timeout_ms: 1000\n")
	repClean, err := Check(context.Background(), st, CheckOpts{})
	if err != nil {
		t.Fatalf("Check clean failed: %v", err)
	}
	for _, f := range repClean.Findings {
		if f.Rule == "numeric_unit" {
			t.Fatalf("expected stale indexed numeric claim to be skipped after disk fix, got %+v", f)
		}
	}
}

func TestCheckLiveRefreshesStaleSymbolAndEnvAfterUnsyncedEdit(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	write := func(rel, body string) {
		t.Helper()
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("pkg/svc/worker.go", "package svc\nimport \"os\"\nfunc RunWorker() string { return os.Getenv(\"WORKER_PORT\") }\n")
	write("pkg/svc/noenv.go", "package svc\nfunc Helper() string { return \"ok\" }\n")
	write(".env.example", "WORKER_PORT=8080\n")
	write(".brain/wiki/svc.md", "# Service\n\nEntry point is `svc.RunWorker`.\n")

	st, err := index.Open(stateDir, root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Sync(context.Background(), root, true); err != nil {
		t.Fatal(err)
	}

	// 1. Delete RunWorker from worker.go on disk WITHOUT sync -> Check must detect stale symbol_ref!
	// 2. Add a brand-new os.Getenv("UNDECLARED_LIVE_KEY") into previously env-free noenv.go WITHOUT sync -> Check must detect config_env!
	write("pkg/svc/worker.go", "package svc\nimport \"os\"\nfunc RenamedWorker() string { return os.Getenv(\"WORKER_PORT\") }\n")
	write("pkg/svc/noenv.go", "package svc\nimport \"os\"\nfunc Helper() string { return os.Getenv(\"UNDECLARED_LIVE_KEY\") }\n")
	rep, err := Check(context.Background(), st, CheckOpts{})
	if err != nil {
		t.Fatalf("Check after unsynced edits: %v", err)
	}
	sawMissingSym, sawMissingEnv := false, false
	for _, f := range rep.Findings {
		if f.Rule == "symbol_ref" && f.Key == "svc.RunWorker" {
			sawMissingSym = true
		}
		if f.Rule == "config_env" && f.Key == "UNDECLARED_LIVE_KEY" {
			sawMissingEnv = true
		}
	}
	if !sawMissingSym {
		t.Fatalf("expected symbol_ref finding for deleted svc.RunWorker without sync, got findings=%+v", rep.Findings)
	}
	if !sawMissingEnv {
		t.Fatalf("expected config_env finding for newly added UNDECLARED_LIVE_KEY in previously env-free file without sync, got findings=%+v", rep.Findings)
	}
}

func TestSingleIngestRequiresSHAAndExcerptAndExactDOCXParagraphRange(t *testing.T) {
	root := testutil.TempDir(t)
	docPath := filepath.Join(root, "docs", "policy.docx")
	if err := os.MkdirAll(filepath.Dir(docPath), 0o755); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	xmlBody := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>
  <w:p><w:r><w:t>AlphaFirstParagraph</w:t></w:r></w:p>
  <w:p><w:r><w:t>BetaSecondParagraph</w:t></w:r></w:p>
  <w:p><w:r><w:t>GammaThirdParagraph</w:t></w:r></w:p>
</w:body></w:document>`
	if _, err := w.Write([]byte(xmlBody)); err != nil {
		t.Fatal(err)
	}
	hw, err := zw.Create("word/header1.xml")
	if err != nil {
		t.Fatal(err)
	}
	headerXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:hdr xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:p><w:r><w:t>DeltaHeaderParagraph</w:t></w:r></w:p>
</w:hdr>`
	if _, err := hw.Write([]byte(headerXML)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	docxBytes := buf.Bytes()
	if err := os.WriteFile(docPath, docxBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(docxBytes)
	docxSHA := hex.EncodeToString(sum[:])

	// 1. Single-item ingest missing SHA256 must fail closed.
	noSHA, _ := json.Marshal(IngestApplyPayload{
		SchemaVersion: schema.SchemaVersion,
		TargetRelPath: ".brain/wiki/no-sha.md",
		Title:         "No SHA",
		Kind:          "reference",
		Body:          "Missing SHA.",
		Evidence:      []schema.EvidenceV2{{Path: "docs/policy.docx", LineStart: 1, LineEnd: 1, Excerpt: "AlphaFirstParagraph"}},
	})
	if _, err := ApplyIngestResult(root, noSHA); err == nil {
		t.Fatal("expected single-item ApplyIngestResult to reject missing sha256")
	}

	// 2. Single-item ingest missing Excerpt must fail closed.
	noExcerpt, _ := json.Marshal(IngestApplyPayload{
		SchemaVersion: schema.SchemaVersion,
		TargetRelPath: ".brain/wiki/no-excerpt.md",
		Title:         "No Excerpt",
		Kind:          "reference",
		Body:          "Missing Excerpt.",
		Evidence:      []schema.EvidenceV2{{Path: "docs/policy.docx", LineStart: 1, LineEnd: 1, SHA256: docxSHA}},
	})
	if _, err := ApplyIngestResult(root, noExcerpt); err == nil {
		t.Fatal("expected single-item ApplyIngestResult to reject missing excerpt")
	}

	// 3. DOCX citing L1-L1 with text only in paragraph 3 (even though all 3 paragraphs fit in 1 passage!) must fail closed.
	wrongPara, _ := json.Marshal(IngestApplyPayload{
		SchemaVersion: schema.SchemaVersion,
		TargetRelPath: ".brain/wiki/wrong-para.md",
		Title:         "Wrong Paragraph",
		Kind:          "reference",
		Body:          "Wrong paragraph.",
		Evidence:      []schema.EvidenceV2{{Path: "docs/policy.docx", LineStart: 1, LineEnd: 1, SHA256: docxSHA, Excerpt: "GammaThirdParagraph"}},
	})
	if _, err := ApplyIngestResult(root, wrongPara); err == nil {
		t.Fatal("expected DOCX ingest citing L1-L1 to reject excerpt from paragraph 3")
	}

	// 4. DOCX citing exact L3-L3 with matching text succeeds.
	exactPara, _ := json.Marshal(IngestApplyPayload{
		SchemaVersion: schema.SchemaVersion,
		TargetRelPath: ".brain/wiki/exact-para.md",
		Title:         "Exact Paragraph",
		Kind:          "reference",
		Body:          "Exact paragraph verified.",
		Evidence:      []schema.EvidenceV2{{Path: "docs/policy.docx", LineStart: 3, LineEnd: 3, SHA256: docxSHA, Excerpt: "GammaThirdParagraph"}},
	})
	if _, err := ApplyIngestResult(root, exactPara); err != nil {
		t.Fatalf("expected exact DOCX paragraph range L3-L3 to succeed, got: %v", err)
	}

	// 5. DOCX header paragraph (sequential index 4) verifies cleanly end-to-end.
	headerPara, _ := json.Marshal(IngestApplyPayload{
		SchemaVersion: schema.SchemaVersion,
		TargetRelPath: ".brain/wiki/header-para.md",
		Title:         "Header Paragraph",
		Kind:          "reference",
		Body:          "Header paragraph verified.",
		Evidence:      []schema.EvidenceV2{{Path: "docs/policy.docx", LineStart: 4, LineEnd: 4, SHA256: docxSHA, Excerpt: "DeltaHeaderParagraph"}},
	})
	if _, err := ApplyIngestResult(root, headerPara); err != nil {
		t.Fatalf("expected DOCX header paragraph L4-L4 to succeed, got: %v", err)
	}
}

func TestPrepareDeepRedactsMarkdownTablePasswordColumn(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	write := func(rel, body string) {
		t.Helper()
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("docs/spec-a.md", "# Service A\n\n| Service | Password | Timeout |\n| --- | --- | --- |\n| AuthDB | DeepTablePassAlpha99 | 15 s |\n")
	write("docs/spec-b.md", "# Service B\n\n| Service | Password | Timeout |\n| --- | --- | --- |\n| AuthDB | DeepTablePassBeta88 | 30 s |\n")

	st, err := index.Open(stateDir, root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Sync(context.Background(), root, true); err != nil {
		t.Fatal(err)
	}
	pkg, err := PrepareDeepPackage(context.Background(), st, 4, 1200)
	if err != nil {
		t.Fatalf("PrepareDeepPackage: %v", err)
	}
	raw, err := json.Marshal(pkg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "DeepTablePassAlpha99") || strings.Contains(string(raw), "DeepTablePassBeta88") {
		t.Fatalf("PrepareDeepPackage leaked Markdown table Password column secret: %s", string(raw))
	}
	if len(pkg.Pairs) == 0 {
		t.Fatalf("expected conflicting Timeout pair from Markdown tables, got empty package: %+v", pkg)
	}
}

func TestCheckAnchorDriftRedactsTablePasswordAndSecret(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	write := func(rel, body string) {
		t.Helper()
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("docs/creds.md", "# Table\n\n| Service | Password | Timeout |\n| --- | --- | --- |\n| AuthDB | AnchorDriftSecret99 | 15 s |\n")
	write("docs/cert.txt", "header\n-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgPEMInnerSecret77\n-----END PRIVATE KEY-----\n")
	write("docs/standalone_pem_body.txt", "header\np9Q3rS6tU9vW2xY5zA8bC1dE4fG7hI0jK3lM6nO9pQ2rS5tU8vW1xY4zA7bC0dE==\n")
	write("src/auth_decl.go", "package src\nconst password string = `\nRTAK 8391 ZPEX LOMN GÜVH\n`\n")
	write("src/auth_camel.go", "package src\nconst dbPassword = `\n\nRTAK 8391 ZPEX LOMN GÜVH\n`\n")
	write("config/auth_block.yaml", "password: |-\n  prefix\n  RTAK 8391 ZPEX LOMN GÜVH\n")
	write("config/yaml_comment.yaml", "password:\n# rotated\n  Y4k8N2vM7pW1\n")
	write("config/unclosed.env.example", "DB_PASSWORD=\"first\n643921\n")
	write("config/unclosed_sq.env.example", "DB_PASSWORD='s\n752914\n")
	write("config/dotted_yaml.yaml", "password: !!str Xk9m.P2qz\ntimeout: 45s\n")
	write("docs/plain.txt", "line1\nother text\n")
	write("docs/compact_table.md", "# Compact\n\n|Service|Timeout|\n|---|---|\n|AuthDB|15s|\n")
	longDoc := ".brain/wiki/very/deeply/nested/enterprise/documentation/hierarchy/for/testing/long/changed/path/filtering/over/onehundredtwenty/bytes/ref.md"
	write(longDoc, "---\nid: wiki-long-path\n---\n# Long Path\n\nDrifted [verified:docs/plain.txt:L2-L2=MissingLongPathToken].\n")
	write(".brain/wiki/ghp_99887766554433221100aabbccddeeff0011.md", "---\nid: wiki-secret-path\n---\n# Secret Path\n\nMissing [verified:docs/absent.md:L1-L1=ExpectedVal].\nMissing PEM [verified:docs/absent.md:L1-L1=q7Z9wB4eR2tY6uI8oP1aS3dF5gH0jK2lX4cV6bN8mQ1wE3rT5yU7iO9pA2sD4f==].\nPast EOF PEM [verified:docs/plain.txt:L99-L99=m8N2bV5cX7zL1kJ4hG6fD9sA3pO0iU8yT5rE2wQ7qW4eR6tY9uI1oP3aS5dF7gH=].\nStandalone target PEM [verified:docs/standalone_pem_body.txt:L2-L2=ExpectedStandaloneNonMatch].\n")
	write(".brain/memory/decisions/secret-scope.md", "---\nschema_version: 2\nid: dec-secret-scope\nkind: decision\nstatus: active\nscope: ghp_554433221100aabbccddeeff001122334455\nsuperseded_by: missing-id\n---\n# Secret Scope Lifecycle\nBody.\n")
	write(".brain/wiki/ref.md", "---\nid: wiki-ref\nnote: |\n  ---\nfix_ref:\n  - missing/symbol.go\n---\n# Ref\n\nValid compact table anchor [verified:docs/compact_table.md:L5-L5=|AuthDB|15s|].\nExpects `OldExpectedToken` [verified:docs/creds.md:L5-L5=OldExpectedToken].\nMultiline Go secret [verified:src/auth_decl.go:L3=OldValue].\nCamelCase Go secret [verified:src/auth_camel.go:L4=OldValue].\nYAML block secret [verified:config/auth_block.yaml:L3=OldValue].\nYAML comment secret [verified:config/yaml_comment.yaml:L3=OldValue].\nUnclosed env secret [verified:config/unclosed.env.example:L2=OldValue].\nUnclosed single-quote env secret [verified:config/unclosed_sq.env.example:L2=OldValue].\nDotted YAML secret [verified:config/dotted_yaml.yaml:L1=OldValue].\nPEM inner [verified:docs/cert.txt:L3-L3=ExpectedNonMatch].\nCopied PEM inner [verified:docs/plain.txt:L2-L2=MIIEvQIBADANBgCopiedPEMSecret88].\nCopied PEM body line2 [verified:docs/plain.txt:L2-L2=k9X2vL8pQ4mN7wR1yT6uI0oP3aS5dF8gH2jK4lZ6xC9vB1nM3qW5eR7tY9uI0oP2].\nMissing [verified:docs/ghp_1234567890abcdef1234567890abcdef1234.md:L1-L1=ghp_1234567890abcdef1234567890abcdef1234].\n\n| Service | Password |\n| --- | --- |\n| Svc | SourceTableSecret66 [verified:docs/creds.md:L5-L5=SourceTableSecret66] |\n")

	st, err := index.Open(stateDir, root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Sync(context.Background(), root, true); err != nil {
		t.Fatal(err)
	}
	rep, err := Check(context.Background(), st, CheckOpts{})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	raw, _ := json.Marshal(rep)
	for _, leak := range []string{
		"AnchorDriftSecret99",
		"MIIEvQIBADANBgPEMInnerSecret77",
		"MIIEvQIBADANBgCopiedPEMSecret88",
		"p9Q3rS6tU9vW2xY5zA8bC1dE4fG7hI0jK3lM6nO9pQ2rS5tU8vW1xY4zA7bC0dE",
		"k9X2vL8pQ4mN7wR1yT6uI0oP3aS5dF8gH2jK4lZ6xC9vB1nM3qW5eR7tY9uI0oP2",
		"q7Z9wB4eR2tY6uI8oP1aS3dF5gH0jK2lX4cV6bN8mQ1wE3rT5yU7iO9pA2sD4f",
		"m8N2bV5cX7zL1kJ4hG6fD9sA3pO0iU8yT5rE2wQ7qW4eR6tY9uI1oP3aS5dF7gH",
		"ghp_1234567890abcdef1234567890abcdef1234",
		"ghp_99887766554433221100aabbccddeeff0011",
		"ghp_554433221100aabbccddeeff001122334455",
		"SourceTableSecret66",
		"ZPEX",
		"RTAK",
		"Y4k8N2vM7pW1",
		"643921",
		"752914",
		"Xk9m.P2qz",
	} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("kn check leaked secret %q into JSON report: %s", leak, string(raw))
		}
	}
	sawLifecycleRedacted, sawMissingPEMDrift, sawEOFPEMDrift := false, false, false
	for _, f := range rep.Findings {
		if f.Rule == "lifecycle" && f.Key == "dec-secret-scope" {
			if f.Scope != "[REDACTED]" {
				t.Fatalf("expected lifecycle finding Scope to be redacted, got %+v", f)
			}
			sawLifecycleRedacted = true
		}
		if f.Rule == "anchor_drift" && f.EvidenceB.Value == "missing file" && strings.Contains(f.EvidenceA.Value, "[REDACTED]") {
			sawMissingPEMDrift = true
		}
		if f.Rule == "anchor_drift" && strings.HasPrefix(f.EvidenceB.Value, "EOF at L") && strings.Contains(f.EvidenceA.Value, "[REDACTED]") {
			sawEOFPEMDrift = true
		}
	}
	if !sawLifecycleRedacted || !sawMissingPEMDrift || !sawEOFPEMDrift {
		t.Fatalf("expected redacted lifecycle + missing-file PEM + past-EOF PEM findings, got lifecycle=%v missingPEM=%v eofPEM=%v findings=%+v", sawLifecycleRedacted, sawMissingPEMDrift, sawEOFPEMDrift, rep.Findings)
	}
	// Verify --changed / --strict keeps anchor_drift on >120-byte paths and secret-named paths (no premature path truncation/redaction drop).
	repChanged, err := Check(context.Background(), st, CheckOpts{Strict: true, ChangedPaths: []string{longDoc, ".brain/wiki/ghp_99887766554433221100aabbccddeeff0011.md"}})
	if err != nil {
		t.Fatalf("Check --changed: %v", err)
	}
	if !repChanged.StrictExitNonZero || len(repChanged.Findings) < 2 {
		t.Fatalf("expected --changed --strict to preserve anchor_drift on long/secret paths, got %+v", repChanged)
	}
	rawChanged, _ := json.Marshal(repChanged)
	if strings.Contains(string(rawChanged), "ghp_99887766554433221100aabbccddeeff0011") || strings.Contains(string(rawChanged), "ghp_554433221100aabbccddeeff001122334455") {
		t.Fatalf("--changed JSON report leaked secret path/scope: %s", string(rawChanged))
	}

	// Verify StagedOverlay does NOT collapse distinct Git paths differing by leading space
	// (" docs/a.txt" vs "docs/a.txt") OR literal POSIX backslash ("docs\a.txt" vs "docs/a.txt").
	ov := &StagedOverlay{
		Blobs: map[string][]byte{
			"docs/a.txt":            []byte("OtherToken\n"),
			" docs/a.txt":           []byte("TokenFromLeadingSpace\n"),
			`docs\a.txt`:            []byte("TokenFromBackslash\n"),
			".brain/wiki/staged.md": []byte("# Staged\n\nAnchorA [verified:docs/a.txt:L1-L1=TokenFromLeadingSpace].\nAnchorB [verified:docs/a.txt:L1-L1=TokenFromBackslash].\n"),
		},
		TrackedStage0: map[string]bool{
			"docs/a.txt":            true,
			" docs/a.txt":           true,
			`docs\a.txt`:            true,
			".brain/wiki/staged.md": true,
		},
	}
	if err := st.SyncBlobs(context.Background(), ov.Blobs, nil, nil); err != nil {
		t.Fatalf("SyncBlobs staged: %v", err)
	}
	repStaged, err := Check(context.Background(), st, CheckOpts{
		Strict:        true,
		ChangedPaths:  []string{".brain/wiki/staged.md", "docs/a.txt", " docs/a.txt", `docs\a.txt`},
		StagedOverlay: ov,
	})
	if err != nil {
		t.Fatalf("Check staged leading-space/backslash paths: %v", err)
	}
	if !repStaged.StrictExitNonZero || len(repStaged.Findings) < 2 {
		t.Fatalf("expected 2 anchor_drifts when docs/a.txt must not collide with leading-space or backslash paths, got %+v", repStaged)
	}
	// Verify PrepareDeepPackage never leaks standalone, 1-digit 64-char, or anchor-embedded PEM bodies
	// (including anchors whose target filename itself contains '=' before the expected value delimiter).
	oneDigitPEM := "aBcdEfGhIjKlMnOpQrStUvWxYzAbCdEfGhIjKlMnOpQrStUvWxYzAbCdEfGhIj1+"
	eqPathPEM := "zY9xW8vU7tS6rQ5pO4nM3lK2jI1hG0fE9dC8bA7zY6xW5vU4tS3rQ2pO1nM0lK=="
	write("docs/pem_single_digit.txt", "header\n"+oneDigitPEM+"\n")
	write("docs/a=b.txt", "line1\nplain\n")
	write(".brain/wiki/pem_deep_ref.md", "# Deep PEM Ref\n\nRef [verified:docs/pem_single_digit.txt:L2-L2=MismatchVal].\nEqRef **[verified:docs/a=b.txt:L2-L2="+eqPathPEM+"]**.\n")
	if _, err := st.Sync(context.Background(), root, true); err != nil {
		t.Fatal(err)
	}
	deepPkg, err := PrepareDeepPackage(context.Background(), st, 8, 2500)
	if err != nil {
		t.Fatalf("PrepareDeepPackage: %v", err)
	}
	rawDeep, _ := json.Marshal(deepPkg)
	for _, leak := range []string{
		"p9Q3rS6tU9vW2xY5zA8bC1dE4fG7hI0jK3lM6nO9pQ2rS5tU8vW1xY4zA7bC0dE",
		"k9X2vL8pQ4mN7wR1yT6uI0oP3aS5dF8gH2jK4lZ6xC9vB1nM3qW5eR7tY9uI0oP2",
		"MIIEvQIBADANBgCopiedPEMSecret88",
		oneDigitPEM,
		"zY9xW8vU7tS6rQ5pO4nM3lK2jI1hG0fE9dC8bA7zY6xW5vU4tS3rQ2pO1nM0lK",
	} {
		if strings.Contains(string(rawDeep), leak) {
			t.Fatalf("PrepareDeepPackage leaked PEM body %q: %s", leak, string(rawDeep))
		}
	}
	// Verify single-file AND batch ingest block secret-bearing filenames BEFORE ignore/stat errors
	// so the raw secret filename NEVER leaks into stderr or error messages.
	secretFile := "docs/ghp_1234567890abcdef1234567890abcdef1234.md"
	write(".gitignore", "docs/ghp_*.md\n")
	write(secretFile, "# Secret Named File\nHarmless body.\n")
	_, ierr := PrepareIngestPackage(root, secretFile, 1200)
	if ierr == nil {
		t.Fatalf("expected single-file PrepareIngestPackage to block secret-bearing filename %q", secretFile)
	}
	if strings.Contains(ierr.Error(), "ghp_1234567890abcdef1234567890abcdef1234") {
		t.Fatalf("PrepareIngestPackage error message leaked raw secret filename: %v", ierr)
	}
	missingSecret := "docs/missing_ghp_1234567890abcdef1234567890abcdef1234.md"
	_, berr := PrepareIngestSources(root, []string{missingSecret}, IngestPrepareOpts{MaxTokens: 1200, MaxFiles: 5})
	if berr == nil {
		t.Fatalf("expected batch PrepareIngestSources to block missing secret-bearing target %q", missingSecret)
	}
	if !strings.Contains(berr.Error(), "secret/injection filter") {
		t.Fatalf("expected missing underscore-prefixed secret target to be caught directly by secret/injection filter, got: %v", berr)
	}
	if strings.Contains(berr.Error(), "ghp_1234567890abcdef1234567890abcdef1234") {
		t.Fatalf("PrepareIngestSources error message leaked raw secret filename: %v", berr)
	}
	sawDrift, sawFixRef := false, false
	for _, f := range rep.Findings {
		if f.Rule == "anchor_drift" && strings.Contains(f.Key, "compact_table.md") {
			t.Fatalf("valid compact Markdown table anchor produced false-positive drift: %+v", f)
		}
		if f.Rule == "anchor_drift" {
			sawDrift = true
		}
		if f.Rule == "symbol_ref" && strings.Contains(f.Key, "missing/symbol.go") {
			sawFixRef = true
		}
	}
	if !sawDrift || !sawFixRef {
		t.Fatalf("expected both anchor_drift and indented-frontmatter fix_ref symbol_ref, got %+v", rep.Findings)
	}
	// Tur-38-D: ApplyIngestResult must reject grounding a secret line from a YAML `|-` block scalar.
	yamlRaw, err := os.ReadFile(filepath.Join(root, "config", "auth_block.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	yamlSHA := sha256HexBytes(yamlRaw)
	badYAMLIngest, _ := json.Marshal(IngestApplyPayload{
		SchemaVersion: schema.SchemaVersion,
		TargetRelPath: ".brain/wiki/yaml-secret-ground.md",
		Title:         "Bad YAML Ground",
		Kind:          "reference",
		Body:          "Summary without secret.",
		Evidence:      []schema.EvidenceV2{{Path: "config/auth_block.yaml", LineStart: 3, LineEnd: 3, SHA256: yamlSHA, Excerpt: "ZPEX"}},
	})
	if _, err := ApplyIngestResult(root, badYAMLIngest); err == nil {
		t.Fatal("Tur-38-D: expected ApplyIngestResult to reject grounding secret from YAML `|-` block scalar")
	}
}
