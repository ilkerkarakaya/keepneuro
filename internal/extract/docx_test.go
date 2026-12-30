package extract_test

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func buildSyntheticDOCX(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		fw, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := fw.Write(content); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func TestExtractDOCXHeadingsTurkishAndTable(t *testing.T) {
	docXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p>
      <w:pPr><w:pStyle w:val="Heading1"/></w:pPr>
      <w:r><w:t>Mimari Özet</w:t></w:r>
    </w:p>
    <w:p>
      <w:r><w:t>Türkçe karakterler: ğüşöçıİĞÜŞÖÇ ve sekme</w:t><w:tab/><w:t>desteği.</w:t></w:r>
    </w:p>
    <w:p>
      <w:pPr><w:pStyle w:val="Heading2"/></w:pPr>
      <w:r><w:t>Bütçe Limitleri</w:t></w:r>
    </w:p>
    <w:tbl>
      <w:tr>
        <w:tc><w:p><w:r><w:t>Bileşen</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>Bellek</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>Gecikme</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>Scope</w:t></w:r></w:p></w:tc>
      </w:tr>
      <w:tr>
        <w:tc><w:p><w:r><w:t>IndexEngine</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>512 MiB</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>250 ms</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>prod</w:t></w:r></w:p></w:tc>
      </w:tr>
    </w:tbl>
  </w:body>
</w:document>`

	raw := buildSyntheticDOCX(t, map[string][]byte{
		"word/document.xml": []byte(docXML),
	})

	fe, err := extract.ExtractBytes("specs/architecture.docx", raw)
	if err != nil {
		t.Fatalf("ExtractBytes(.docx) failed: %v", err)
	}
	if fe.Kind != "docx" || fe.Status != extract.StatusOK {
		t.Fatalf("got kind=%q status=%q, want docx/ok", fe.Kind, fe.Status)
	}

	var sawTurkish, sawNestedHeading, sawTablePassage bool
	for _, p := range fe.Passages {
		if strings.Contains(p.Text, "ğüşöçıİĞÜŞÖÇ") {
			sawTurkish = true
		}
		if p.HeadingPath == "Mimari Özet > Bütçe Limitleri" {
			sawNestedHeading = true
			if strings.Contains(p.Text, "IndexEngine") && strings.Contains(p.Text, "512 MiB") {
				sawTablePassage = true
			}
		}
		if p.LineStart <= 0 || p.LineEnd < p.LineStart {
			t.Errorf("invalid paragraph range in DOCX passage: %+v", p)
		}
	}
	if !sawTurkish {
		t.Errorf("Turkish characters missing from DOCX passages: %+v", fe.Passages)
	}
	if !sawNestedHeading || !sawTablePassage {
		t.Errorf("expected nested HeadingPath and table text in passages: %+v", fe.Passages)
	}

	wantClaims := []extract.RawClaim{
		{Entity: "IndexEngine", Attribute: "Bellek", Scope: "prod", ValueRaw: "512", UnitRaw: "MiB", SourceKind: "table"},
		{Entity: "IndexEngine", Attribute: "Gecikme", Scope: "prod", ValueRaw: "250", UnitRaw: "ms", SourceKind: "table"},
	}
	for _, w := range wantClaims {
		found := false
		for _, c := range fe.Claims {
			if c.Entity == w.Entity && c.Attribute == w.Attribute && c.Scope == w.Scope &&
				c.ValueRaw == w.ValueRaw && c.UnitRaw == w.UnitRaw && c.SourceKind == w.SourceKind && c.LineStart > 0 {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing DOCX table claim %+v in %+v", w, fe.Claims)
		}
	}
}

func TestExtractDOCXCorruptAndZipBomb(t *testing.T) {
	t.Run("corrupt_zip", func(t *testing.T) {
		fe, err := extract.ExtractBytes("broken.docx", []byte("not a zip archive at all"))
		if err == nil {
			t.Fatal("expected error for corrupt docx")
		}
		if fe.Status != extract.StatusUnsupported {
			t.Fatalf("got status=%q, want %q", fe.Status, extract.StatusUnsupported)
		}
	})

	t.Run("zip_bomb_over_64mib", func(t *testing.T) {
		// Highly compressible >64 MiB XML payload (~65 MiB of spaces inside a valid zip: compresses to ~65 KiB).
		var payload bytes.Buffer
		payload.WriteString(`<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>`)
		chunk := bytes.Repeat([]byte("A"), 1024*1024)
		for i := 0; i < 65; i++ {
			payload.Write(chunk)
		}
		payload.WriteString(`</w:t></w:r></w:p></w:body></w:document>`)

		raw := buildSyntheticDOCX(t, map[string][]byte{
			"word/document.xml": payload.Bytes(),
		})
		fe, err := extract.ExtractBytes("bomb.docx", raw)
		if err == nil {
			t.Fatal("expected error for >64 MiB zip bomb")
		}
		if fe.Status != extract.StatusLimitExceeded {
			t.Fatalf("got status=%q, want %q (err=%v)", fe.Status, extract.StatusLimitExceeded, err)
		}
	})
}

func TestExtractFileRouterEndToEnd(t *testing.T) {
	dir := testutil.TempDir(t)

	write := func(rel string, data []byte) string {
		t.Helper()
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return abs
	}

	mdPath := write("docs/readme.md", []byte("# Title\n\nHello markdown.\n"))
	goPath := write("pkg/util.go", []byte("package pkg\n\nconst Limit = 42\n\nfunc Ping() string { return \"ok\" }\n"))
	yamlPath := write("cfg/prod.yaml", []byte("api:\n  timeout: 15s\n"))
	docxPath := write("specs/doc.docx", buildSyntheticDOCX(t, map[string][]byte{
		"word/document.xml": []byte(`<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>DOCX Router Body</w:t></w:r></w:p></w:body></w:document>`),
	}))
	txtPath := write("notes/plain.txt", []byte("Line one.\nLine two.\n"))

	// Minimal valid 1-page PDF using helper from pdf_spike_test.go
	var b pdfBuilder
	fontObj := b.addObject("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
	stream := "BT /F1 12 Tf 72 720 Td (Hello Router PDF) Tj ET"
	contentObj := b.addObject(streamObject("", []byte(stream)))
	pageObj := b.addObject("<< /Type /Page /Parent 4 0 R /Resources << /Font << /F1 1 0 R >> >> /Contents 2 0 R >>")
	_ = fontObj
	_ = contentObj
	pagesObj := b.addObject("<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	_ = pageObj
	rootObj := b.addObject("<< /Type /Catalog /Pages 4 0 R >>")
	_ = pagesObj
	pdfPath := write("papers/sample.pdf", b.build(rootObj, ""))

	cases := []struct {
		abs, rel string
		wantKind string
	}{
		{mdPath, "docs/readme.md", "markdown"},
		{goPath, "pkg/util.go", "code"},
		{yamlPath, "cfg/prod.yaml", "structured"},
		{docxPath, "specs/doc.docx", "docx"},
		{pdfPath, "papers/sample.pdf", "pdf"},
		{txtPath, "notes/plain.txt", "text"},
	}
	for _, tc := range cases {
		fe, err := extract.ExtractFile(tc.abs, tc.rel)
		if err != nil {
			t.Errorf("ExtractFile(%s) error: %v", tc.rel, err)
			continue
		}
		if fe.Kind != tc.wantKind || fe.Status != extract.StatusOK {
			t.Errorf("ExtractFile(%s): got kind=%q status=%q, want %q/ok", tc.rel, fe.Kind, fe.Status, tc.wantKind)
		}
		if len(fe.Passages) == 0 {
			t.Errorf("ExtractFile(%s): expected non-empty passages", tc.rel)
		}
		if tc.wantKind == "pdf" {
			if len(fe.Pages) != 1 || fe.Passages[0].HeadingPath != "Page 1" || fe.Passages[0].Page != 1 {
				t.Errorf("PDF router output unexpected: pages=%+v passages=%+v", fe.Pages, fe.Passages)
			}
		}
	}

	// Unsupported extension
	binPath := write("bin/blob.exe", []byte("MZ"))
	fe, err := extract.ExtractFile(binPath, "bin/blob.exe")
	if err == nil || fe.Status != extract.StatusUnsupported {
		t.Errorf("expected unsupported error for .exe, got status=%q err=%v", fe.Status, err)
	}

	// Oversized text file (>16 MiB) rejected cleanly before OOM
	huge := make([]byte, extract.MaxTextFileBytes+1)
	fe, err = extract.ExtractBytes("huge.md", huge)
	if err == nil || fe.Status != extract.StatusLimitExceeded {
		t.Errorf("expected limit_exceeded for >16 MiB markdown, got status=%q err=%v", fe.Status, err)
	}

	// Directory rejected by ExtractFile as non-regular file
	dirAsMD := filepath.Join(dir, "subdir.md")
	if err := os.MkdirAll(dirAsMD, 0o755); err != nil {
		t.Fatal(err)
	}
	fe, err = extract.ExtractFile(dirAsMD, "subdir.md")
	if err == nil || fe.Status != extract.StatusUnsupported {
		t.Errorf("expected unsupported for directory path, got status=%q err=%v", fe.Status, err)
	}
}

func TestExtractDOCXAndPDFSecurityAndNestedTableRegressions(t *testing.T) {
	t.Run("docx_nested_table_and_secret_redaction", func(t *testing.T) {
		gh := "ghp_YYYYYYYYYYYYYYYYYYYYYYYYYYYYYYYY5678"
		docXML := `<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p><w:r><w:t>Token: ` + gh + `</w:t></w:r></w:p>
    <w:tbl>
      <w:tr>
        <w:tc><w:p><w:r><w:t>Service</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>Password</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>Timeout</w:t></w:r></w:p></w:tc>
      </w:tr>
      <w:tr>
        <w:tc><w:p><w:r><w:t>CoreAPI</w:t></w:r></w:p>
          <w:tbl><w:tr><w:tc><w:p><w:r><w:t>InnerNote</w:t></w:r></w:p></w:tc></w:tr></w:tbl>
        </w:tc>
        <w:tc><w:p><w:r><w:t>DocxSecretPass42</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>20 s</w:t></w:r></w:p></w:tc>
      </w:tr>
    </w:tbl>
  </w:body>
</w:document>`
		raw := buildSyntheticDOCX(t, map[string][]byte{"word/document.xml": []byte(docXML)})
		fe, err := extract.ExtractBytes("specs/nested.docx", raw)
		if err != nil {
			t.Fatalf("ExtractBytes(.docx): %v", err)
		}
		sawTimeout := false
		for _, c := range fe.Claims {
			if strings.Contains(c.ValueRaw, "DocxSecretPass42") {
				t.Errorf("DOCX table secret leaked in claim: %+v", c)
			}
			if strings.Contains(c.Entity, "CoreAPI") && strings.Contains(c.Entity, "InnerNote") && c.Attribute == "Timeout" && c.ValueRaw == "20" && c.UnitRaw == "s" {
				sawTimeout = true
			}
		}
		if !sawTimeout {
			t.Errorf("expected outer table claim with nested table text preserved, got %+v", fe.Claims)
		}
		for _, p := range fe.Passages {
			if strings.Contains(p.Text, gh) || strings.Contains(p.Text, "DocxSecretPass42") {
				t.Errorf("secret leaked in DOCX passage: %q", p.Text)
			}
		}
	})

	t.Run("docx_missing_document_xml", func(t *testing.T) {
		raw := buildSyntheticDOCX(t, map[string][]byte{"[Content_Types].xml": []byte(`<Types/>`)})
		fe, err := extract.ExtractBytes("empty.docx", raw)
		if err == nil || fe.Status != extract.StatusUnsupported {
			t.Fatalf("expected unsupported for missing word/document.xml, got status=%q err=%v", fe.Status, err)
		}
	})

	t.Run("pdf_passage_secret_redaction", func(t *testing.T) {
		gh := "ghp_XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX9999"
		var b pdfBuilder
		b.addObject("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
		stream := "BT /F1 12 Tf 72 720 Td (Safe intro) Tj 0 -20 Td (GITHUB_TOKEN=" + gh + ") Tj ET"
		b.addObject(streamObject("", []byte(stream)))
		b.addObject("<< /Type /Page /Parent 4 0 R /Resources << /Font << /F1 1 0 R >> >> /Contents 2 0 R >>")
		b.addObject("<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
		rootObj := b.addObject("<< /Type /Catalog /Pages 4 0 R >>")

		fe, err := extract.ExtractBytes("papers/sec.pdf", b.build(rootObj, ""))
		if err != nil {
			t.Fatalf("ExtractBytes(.pdf): %v", err)
		}
		for _, p := range fe.Passages {
			if strings.Contains(p.Text, gh) {
				t.Errorf("secret leaked into PDF passage: %q", p.Text)
			}
		}
	})
}
