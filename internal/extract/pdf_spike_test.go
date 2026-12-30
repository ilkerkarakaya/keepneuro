package extract_test

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

// pdfBuilder constructs spec-valid synthetic PDF 1.4 documents with accurate xref offsets.
type pdfBuilder struct {
	objects []string
}

func (b *pdfBuilder) addObject(body string) int {
	b.objects = append(b.objects, body)
	return len(b.objects)
}

func (b *pdfBuilder) build(rootObj int, extraTrailer string) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n%\xE2\xE3\xCF\xD3\n")

	offsets := make([]int, len(b.objects)+1)
	for i, body := range b.objects {
		offsets[i+1] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}

	xrefPos := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", len(b.objects)+1)
	buf.WriteString("0000000000 65535 f \n")
	for i := 1; i <= len(b.objects); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root %d 0 R %s>>\nstartxref\n%d\n%%%%EOF\n",
		len(b.objects)+1, rootObj, extraTrailer, xrefPos)
	return buf.Bytes()
}

func flateCompress(raw []byte) []byte {
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	_, _ = zw.Write(raw)
	_ = zw.Close()
	return buf.Bytes()
}

func streamObject(dictEntries string, streamBytes []byte) string {
	var buf bytes.Buffer
	if dictEntries != "" {
		fmt.Fprintf(&buf, "<< %s /Length %d >>\nstream\n", dictEntries, len(streamBytes))
	} else {
		fmt.Fprintf(&buf, "<< /Length %d >>\nstream\n", len(streamBytes))
	}
	buf.Write(streamBytes)
	buf.WriteString("\nendstream")
	return buf.String()
}

func buildMultiPageASCIIPDF() []byte {
	var b pdfBuilder
	fontObj := b.addObject(`<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>`)
	c1 := b.addObject(streamObject(`/Filter /FlateDecode`, flateCompress([]byte("BT /F1 12 Tf 72 720 Td (Hello KeepNeuro Page One) Tj ET"))))
	c2 := b.addObject(streamObject(``, []byte("BT /F1 12 Tf 72 720 Td [(Second ) -15 (Page ) 10 (Content)] TJ ET")))
	// Reserve pagesObj = 6, catalogObj = 7.
	p1 := b.addObject(fmt.Sprintf(`<< /Type /Page /Parent 6 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>`, fontObj, c1))
	p2 := b.addObject(fmt.Sprintf(`<< /Type /Page /Parent 6 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>`, fontObj, c2))
	pagesObj := b.addObject(fmt.Sprintf(`<< /Type /Pages /Kids [%d 0 R %d 0 R] /Count 2 >>`, p1, p2))
	rootObj := b.addObject(fmt.Sprintf(`<< /Type /Catalog /Pages %d 0 R >>`, pagesObj))
	return b.build(rootObj, "")
}

func buildTurkishToUnicodePDF() []byte {
	// Map 2-byte codes 0001..000C to Turkish letters: ğ ü ş ö ç ı İ Ğ Ü Ş Ö Ç
	// Plus bfrange 0020..007E for ASCII.
	cmap := strings.Join([]string{
		"/CIDInit /ProcSet findresource begin",
		"12 dict begin",
		"begincmap",
		"/CIDSystemInfo << /Registry (Adobe) /Ordering (UCS) /Supplement 0 >> def",
		"/CMapName /Adobe-Identity-UCS def",
		"/CMapType 2 def",
		"1 begincodespacerange",
		"<0000> <FFFF>",
		"endcodespacerange",
		"12 beginbfchar",
		"<0001> <011F>", // ğ
		"<0002> <00FC>", // ü
		"<0003> <015F>", // ş
		"<0004> <00F6>", // ö
		"<0005> <00E7>", // ç
		"<0006> <0131>", // ı
		"<0007> <0130>", // İ
		"<0008> <011E>", // Ğ
		"<0009> <00DC>", // Ü
		"<000A> <015E>", // Ş
		"<000B> <00D6>", // Ö
		"<000C> <00C7>", // Ç
		"endbfchar",
		"1 beginbfrange",
		"<0020> <007E> <0020>",
		"endbfrange",
		"endcmap",
		"CMapName currentdict /CMap defineresource pop",
		"end",
		"end",
	}, "\n")

	var b pdfBuilder
	toUnicodeObj := b.addObject(streamObject(`/Filter /FlateDecode`, flateCompress([]byte(cmap))))
	fontObj := b.addObject(fmt.Sprintf(`<< /Type /Font /Subtype /Type0 /BaseFont /CustomTR /Encoding /Identity-H /ToUnicode %d 0 R >>`, toUnicodeObj))
	// "TR " = 0054 0052 0020, followed by 0001..000C = ğüşöçıİĞÜŞÖÇ
	content := "BT /F1 12 Tf 72 720 Td <005400520020000100020003000400050006000700080009000A000B000C> Tj ET"
	contentObj := b.addObject(streamObject(`/Filter /FlateDecode`, flateCompress([]byte(content))))
	pageObj := b.addObject(fmt.Sprintf(`<< /Type /Page /Parent 5 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>`, fontObj, contentObj))
	pagesObj := b.addObject(fmt.Sprintf(`<< /Type /Pages /Kids [%d 0 R] /Count 1 >>`, pageObj))
	rootObj := b.addObject(fmt.Sprintf(`<< /Type /Catalog /Pages %d 0 R >>`, pagesObj))
	return b.build(rootObj, "")
}

func buildNestedFormXObjectPDF() []byte {
	var b pdfBuilder
	fontObj := b.addObject(`<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>`)
	fm2Obj := b.addObject(streamObject(
		fmt.Sprintf(`/Type /XObject /Subtype /Form /BBox [0 0 100 50] /Resources << /Font << /F1 %d 0 R >> >>`, fontObj),
		[]byte("BT /F1 10 Tf (Deep Nested Form Two) Tj ET"),
	))
	fm1Obj := b.addObject(streamObject(
		fmt.Sprintf(`/Type /XObject /Subtype /Form /BBox [0 0 200 100] /Resources << /Font << /F1 %d 0 R >> /XObject << /Fm2 %d 0 R >> >> /Filter /FlateDecode`, fontObj, fm2Obj),
		flateCompress([]byte("BT /F1 10 Tf (Inside Form XObject One) Tj ET q /Fm2 Do Q")),
	))
	contentObj := b.addObject(streamObject(``, []byte("BT /F1 12 Tf (Outer Page Text) Tj ET q /Fm1 Do Q")))
	pageObj := b.addObject(fmt.Sprintf(
		`<< /Type /Page /Parent 6 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 %d 0 R >> /XObject << /Fm1 %d 0 R >> >> /Contents %d 0 R >>`,
		fontObj, fm1Obj, contentObj,
	))
	pagesObj := b.addObject(fmt.Sprintf(`<< /Type /Pages /Kids [%d 0 R] /Count 1 >>`, pageObj))
	rootObj := b.addObject(fmt.Sprintf(`<< /Type /Catalog /Pages %d 0 R >>`, pagesObj))
	return b.build(rootObj, "")
}

func buildUnmappedCIDGlyphLossPDF() []byte {
	// Type0 Identity-H font with NO /ToUnicode CMap -> glyph codes cannot be reliably mapped.
	var b pdfBuilder
	fontObj := b.addObject(`<< /Type /Font /Subtype /Type0 /BaseFont /SubsetNoCMap /Encoding /Identity-H >>`)
	contentObj := b.addObject(streamObject(``, []byte("BT /F1 12 Tf <0014002B003F0091> Tj ET")))
	pageObj := b.addObject(fmt.Sprintf(`<< /Type /Page /Parent 4 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>`, fontObj, contentObj))
	pagesObj := b.addObject(fmt.Sprintf(`<< /Type /Pages /Kids [%d 0 R] /Count 1 >>`, pageObj))
	rootObj := b.addObject(fmt.Sprintf(`<< /Type /Catalog /Pages %d 0 R >>`, pagesObj))
	return b.build(rootObj, "")
}

func buildPartialCMapGlyphLossPDF() []byte {
	// Partial /ToUnicode CMap where <0001> maps to 'A' but <0099> is unmapped and <0002> maps to U+FFFD.
	cmap := strings.Join([]string{
		"1 begincodespacerange",
		"<0000> <FFFF>",
		"endcodespacerange",
		"2 beginbfchar",
		"<0001> <0041>",
		"<0002> <FFFD>",
		"endbfchar",
	}, "\n")
	var b pdfBuilder
	tuObj := b.addObject(streamObject(``, []byte(cmap)))
	fontObj := b.addObject(fmt.Sprintf(`<< /Type /Font /Subtype /Type0 /BaseFont /PartialCMap /Encoding /Identity-H /ToUnicode %d 0 R >>`, tuObj))
	contentObj := b.addObject(streamObject(``, []byte("BT /F1 12 Tf <000100020099> Tj ET")))
	pageObj := b.addObject(fmt.Sprintf(`<< /Type /Page /Parent 5 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>`, fontObj, contentObj))
	pagesObj := b.addObject(fmt.Sprintf(`<< /Type /Pages /Kids [%d 0 R] /Count 1 >>`, pageObj))
	rootObj := b.addObject(fmt.Sprintf(`<< /Type /Catalog /Pages %d 0 R >>`, pagesObj))
	return b.build(rootObj, "")
}

func buildImageOnlyNoTextPDF() []byte {
	var b pdfBuilder
	imgObj := b.addObject(streamObject(`/Type /XObject /Subtype /Image /Width 1 /Height 1 /ColorSpace /DeviceGray /BitsPerComponent 8`, []byte{0xFF}))
	contentObj := b.addObject(streamObject(``, []byte("q 200 0 0 200 50 50 cm /Im1 Do Q")))
	pageObj := b.addObject(fmt.Sprintf(`<< /Type /Page /Parent 4 0 R /MediaBox [0 0 612 792] /Resources << /XObject << /Im1 %d 0 R >> >> /Contents %d 0 R >>`, imgObj, contentObj))
	pagesObj := b.addObject(fmt.Sprintf(`<< /Type /Pages /Kids [%d 0 R] /Count 1 >>`, pageObj))
	rootObj := b.addObject(fmt.Sprintf(`<< /Type /Catalog /Pages %d 0 R >>`, pagesObj))
	return b.build(rootObj, "")
}

func buildEncryptedPDF() []byte {
	var b pdfBuilder
	fontObj := b.addObject(`<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>`)
	contentObj := b.addObject(streamObject(``, []byte("BT /F1 12 Tf (Encrypted Secret) Tj ET")))
	pageObj := b.addObject(fmt.Sprintf(`<< /Type /Page /Parent 4 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>`, fontObj, contentObj))
	pagesObj := b.addObject(fmt.Sprintf(`<< /Type /Pages /Kids [%d 0 R] /Count 1 >>`, pageObj))
	rootObj := b.addObject(fmt.Sprintf(`<< /Type /Catalog /Pages %d 0 R >>`, pagesObj))
	encryptObj := b.addObject(`<< /Filter /Standard /V 2 /R 3 /Length 128 /P -4 /O <0123456789ABCDEF0123456789ABCDEF> /U <FEDCBA9876543210FEDCBA9876543210> >>`)
	return b.build(rootObj, fmt.Sprintf("/Encrypt %d 0 R ", encryptObj))
}

func buildDecompressionBombPDF() []byte {
	// Compress 65 MiB of spaces into a tiny (~65 KiB) FlateDecode stream.
	var compressed bytes.Buffer
	zw, _ := zlib.NewWriterLevel(&compressed, zlib.BestSpeed)
	chunk := bytes.Repeat([]byte(" "), 1024*1024) // 1 MiB
	for i := 0; i < 65; i++ {
		_, _ = zw.Write(chunk)
	}
	_ = zw.Close()

	var b pdfBuilder
	fontObj := b.addObject(`<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>`)
	contentObj := b.addObject(streamObject(`/Filter /FlateDecode`, compressed.Bytes()))
	pageObj := b.addObject(fmt.Sprintf(`<< /Type /Page /Parent 4 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>`, fontObj, contentObj))
	pagesObj := b.addObject(fmt.Sprintf(`<< /Type /Pages /Kids [%d 0 R] /Count 1 >>`, pageObj))
	rootObj := b.addObject(fmt.Sprintf(`<< /Type /Catalog /Pages %d 0 R >>`, pagesObj))
	return b.build(rootObj, "")
}

func TestPDFExtractionMatrix(t *testing.T) {
	tmpDir := testutil.TempDir(t)

	writeFixture := func(name string, data []byte) string {
		t.Helper()
		p := filepath.Join(tmpDir, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatalf("write fixture %s: %v", name, err)
		}
		return p
	}

	t.Run("1_born_digital_ascii_multipage", func(t *testing.T) {
		p := writeFixture("multipage.pdf", buildMultiPageASCIIPDF())
		pages, err := extract.ExtractPDF(p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := extract.DocumentStatus(pages, err); got != extract.StatusOK {
			t.Fatalf("status = %q, want %q", got, extract.StatusOK)
		}
		if len(pages) != 2 {
			t.Fatalf("len(pages) = %d, want 2", len(pages))
		}
		if !strings.Contains(pages[0].Text, "Hello KeepNeuro Page One") {
			t.Fatalf("page 1 text = %q, want substring %q", pages[0].Text, "Hello KeepNeuro Page One")
		}
		if !strings.Contains(pages[1].Text, "Second Page Content") {
			t.Fatalf("page 2 text = %q, want substring %q", pages[1].Text, "Second Page Content")
		}
	})

	t.Run("2_turkish_tounicode_cmap", func(t *testing.T) {
		p := writeFixture("turkish.pdf", buildTurkishToUnicodePDF())
		pages, err := extract.ExtractPDF(p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := extract.DocumentStatus(pages, err); got != extract.StatusOK {
			t.Fatalf("status = %q, want %q", got, extract.StatusOK)
		}
		want := "ğüşöçıİĞÜŞÖÇ"
		if len(pages) != 1 || !strings.Contains(pages[0].Text, want) {
			t.Fatalf("extracted text = %+v, want substring %q", pages, want)
		}
	})

	t.Run("3_nested_form_xobject", func(t *testing.T) {
		p := writeFixture("nested_xobject.pdf", buildNestedFormXObjectPDF())
		pages, err := extract.ExtractPDF(p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := extract.DocumentStatus(pages, err); got != extract.StatusOK {
			t.Fatalf("status = %q, want %q", got, extract.StatusOK)
		}
		if len(pages) != 1 {
			t.Fatalf("len(pages) = %d, want 1", len(pages))
		}
		for _, want := range []string{"Outer Page Text", "Inside Form XObject One", "Deep Nested Form Two"} {
			if !strings.Contains(pages[0].Text, want) {
				t.Fatalf("page text = %q, missing %q", pages[0].Text, want)
			}
		}
	})

	t.Run("4_unmapped_cid_glyph_loss", func(t *testing.T) {
		t.Run("missing_tounicode_identity_h", func(t *testing.T) {
			p := writeFixture("glyph_loss_no_cmap.pdf", buildUnmappedCIDGlyphLossPDF())
			pages, err := extract.ExtractPDF(p)
			if got := extract.DocumentStatus(pages, err); got != extract.StatusGlyphLoss {
				t.Fatalf("status = %q (pages=%+v, err=%v), want %q", got, pages, err, extract.StatusGlyphLoss)
			}
		})
		t.Run("partial_tounicode_unmapped_and_fffd", func(t *testing.T) {
			pages, err := extract.ExtractPDFBytes(buildPartialCMapGlyphLossPDF())
			if got := extract.DocumentStatus(pages, err); got != extract.StatusGlyphLoss {
				t.Fatalf("status = %q (pages=%+v, err=%v), want %q", got, pages, err, extract.StatusGlyphLoss)
			}
		})
	})

	t.Run("5_empty_image_only_no_text", func(t *testing.T) {
		p := writeFixture("image_only.pdf", buildImageOnlyNoTextPDF())
		pages, err := extract.ExtractPDF(p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := extract.DocumentStatus(pages, err); got != extract.StatusNoText {
			t.Fatalf("status = %q, want %q", got, extract.StatusNoText)
		}
		if len(pages) != 1 || strings.TrimSpace(pages[0].Text) != "" {
			t.Fatalf("expected 1 empty page, got %+v", pages)
		}
	})

	t.Run("6_encrypted_pdf", func(t *testing.T) {
		p := writeFixture("encrypted.pdf", buildEncryptedPDF())
		pages, err := extract.ExtractPDF(p)
		if got := extract.DocumentStatus(pages, err); got != extract.StatusEncrypted {
			t.Fatalf("status = %q (pages=%+v, err=%v), want %q", got, pages, err, extract.StatusEncrypted)
		}
	})

	t.Run("7_malformed_truncated_pdf", func(t *testing.T) {
		cases := map[string][]byte{
			"garbage":   []byte("not a valid pdf file \x00\xff\xfe"),
			"truncated": buildMultiPageASCIIPDF()[:180],
		}
		for name, data := range cases {
			t.Run(name, func(t *testing.T) {
				p := writeFixture("malformed_"+name+".pdf", data)
				pages, err := extract.ExtractPDF(p)
				if got := extract.DocumentStatus(pages, err); got != extract.StatusUnsupported {
					t.Fatalf("status = %q (pages=%+v, err=%v), want %q", got, pages, err, extract.StatusUnsupported)
				}
			})
		}
	})

	t.Run("8_decompression_bomb_limit_exceeded", func(t *testing.T) {
		p := writeFixture("bomb.pdf", buildDecompressionBombPDF())
		pages, err := extract.ExtractPDF(p)
		if got := extract.DocumentStatus(pages, err); got != extract.StatusLimitExceeded {
			t.Fatalf("status = %q (pages=%+v, err=%v), want %q", got, pages, err, extract.StatusLimitExceeded)
		}
	})
}

func buildCyclicLengthPDF() []byte {
	// Object 2 is a stream whose /Length points back to itself (2 0 R).
	var b pdfBuilder
	fontObj := b.addObject(`<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>`)
	contentObj := b.addObject("<< /Length 2 0 R >>\nstream\nBT /F1 12 Tf (hi) Tj ET\nendstream")
	pageObj := b.addObject(fmt.Sprintf(`<< /Type /Page /Parent 4 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>`, fontObj, contentObj))
	pagesObj := b.addObject(fmt.Sprintf(`<< /Type /Pages /Kids [%d 0 R] /Count 1 >>`, pageObj))
	rootObj := b.addObject(fmt.Sprintf(`<< /Type /Catalog /Pages %d 0 R >>`, pagesObj))
	return b.build(rootObj, "")
}

func buildCyclicIndirectChainPDF() []byte {
	// /Root -> 1 0 R -> 2 0 R -> 1 0 R cycle.
	var b pdfBuilder
	_ = b.addObject(`2 0 R`)
	_ = b.addObject(`1 0 R`)
	return b.build(1, "")
}

func buildCraftedObjStmHugeNPDF() []byte {
	// PDF 1.5 XRef stream with ObjStm (obj 1) claiming /N 99999999 on a tiny stream.
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.5\n")
	obj1Off := buf.Len()
	obj1Body := []byte("2 0 << /Type /Catalog >>")
	fmt.Fprintf(&buf, "1 0 obj\n<< /Type /ObjStm /N 99999999 /First 4 /Length %d >>\nstream\n%s\nendstream\nendobj\n", len(obj1Body), obj1Body)

	xrefOff := buf.Len()
	// /W [1 2 1], entries for objs 0, 1, 2:
	// obj 0: free (0, 0, 0)
	// obj 1: uncompressed at obj1Off (1, obj1Off, 0)
	// obj 2: compressed in ObjStm 1 index 0 (2, 1, 0)
	xrefStream := []byte{
		0, 0, 0, 0,
		1, byte(obj1Off >> 8), byte(obj1Off & 0xFF), 0,
		2, 0, 1, 0,
	}
	fmt.Fprintf(&buf, "3 0 obj\n<< /Type /XRef /Size 4 /Root 2 0 R /W [1 2 1] /Length %d >>\nstream\n", len(xrefStream))
	buf.Write(xrefStream)
	buf.WriteString("\nendstream\nendobj\n")
	fmt.Fprintf(&buf, "startxref\n%d\n%%%%EOF\n", xrefOff)
	return buf.Bytes()
}

func buildEmptyPNGPredictorPDF() []byte {
	// FlateDecode stream decompressing to 0 bytes with PNG Predictor=12, Columns=5.
	var b pdfBuilder
	fontObj := b.addObject(`<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>`)
	contentObj := b.addObject(streamObject(`/Filter /FlateDecode /DecodeParms << /Predictor 12 /Columns 5 >>`, flateCompress(nil)))
	pageObj := b.addObject(fmt.Sprintf(`<< /Type /Page /Parent 4 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>`, fontObj, contentObj))
	pagesObj := b.addObject(fmt.Sprintf(`<< /Type /Pages /Kids [%d 0 R] /Count 1 >>`, pageObj))
	rootObj := b.addObject(fmt.Sprintf(`<< /Type /Catalog /Pages %d 0 R >>`, pagesObj))
	return b.build(rootObj, "")
}

func buildFormXObjectDAGBombPDF() []byte {
	// 11-level binary DAG: Fm0 -> 2x Fm1 -> ... -> 2^11 = 2048 invocations (> maxFormInvokes=1024)
	// while depth=11 stays strictly under MaxFormXObjectDepth=16.
	var b pdfBuilder
	fontObj := b.addObject(`<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>`)
	leafObj := b.addObject(streamObject(
		fmt.Sprintf(`/Type /XObject /Subtype /Form /BBox [0 0 10 10] /Resources << /Font << /F1 %d 0 R >> >>`, fontObj),
		[]byte("BT /F1 10 Tf (X) Tj ET"),
	))
	prevObj := leafObj
	for lvl := 10; lvl >= 0; lvl-- {
		nextName := fmt.Sprintf("Fm%d", lvl+1)
		prevObj = b.addObject(streamObject(
			fmt.Sprintf(`/Type /XObject /Subtype /Form /BBox [0 0 10 10] /Resources << /XObject << /%s %d 0 R >> >>`, nextName, prevObj),
			[]byte(fmt.Sprintf("/%s Do /%s Do", nextName, nextName)),
		))
	}
	contentObj := b.addObject(streamObject(``, []byte("/Fm0 Do")))
	pagesObjNum := prevObj + 3
	pageObj := b.addObject(fmt.Sprintf(
		`<< /Type /Page /Parent %d 0 R /MediaBox [0 0 612 792] /Resources << /XObject << /Fm0 %d 0 R >> >> /Contents %d 0 R >>`,
		pagesObjNum, prevObj, contentObj,
	))
	pagesObj := b.addObject(fmt.Sprintf(`<< /Type /Pages /Kids [%d 0 R] /Count 1 >>`, pageObj))
	rootObj := b.addObject(fmt.Sprintf(`<< /Type /Catalog /Pages %d 0 R >>`, pagesObj))
	return b.build(rootObj, "")
}

func buildMixedCodespaceAndSurrogateCMapPDF() []byte {
	// Mixed 1-byte (<00>..<7F>) and 2-byte (<8140>..<8145>) codespace ranges,
	// plus UTF-16BE surrogate pair bfrange (<D83DDE00> = U+1F600 -> U+1F601).
	cmap := strings.Join([]string{
		"2 begincodespacerange",
		"<00> <7F>",
		"<8140> <8145>",
		"endcodespacerange",
		"2 beginbfrange",
		"<41> <42> [<0041> <0042>]",
		"<8140> <8141> <D83DDE00>",
		"endbfrange",
	}, "\n")
	var b pdfBuilder
	tuObj := b.addObject(streamObject(``, []byte(cmap)))
	fontObj := b.addObject(fmt.Sprintf(`<< /Type /Font /Subtype /Type0 /BaseFont /MixedCS /Encoding /Identity-H /ToUnicode %d 0 R >>`, tuObj))
	// 41='A', 8140=U+1F600 (😀), 8141=U+1F601 (😁), 42='B'
	contentObj := b.addObject(streamObject(``, []byte("BT /F1 12 Tf <418140814142> Tj ET")))
	pageObj := b.addObject(fmt.Sprintf(`<< /Type /Page /Parent 5 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>`, fontObj, contentObj))
	pagesObj := b.addObject(fmt.Sprintf(`<< /Type /Pages /Kids [%d 0 R] /Count 1 >>`, pageObj))
	rootObj := b.addObject(fmt.Sprintf(`<< /Type /Catalog /Pages %d 0 R >>`, pagesObj))
	return b.build(rootObj, "")
}

func TestPDFSecurityAndRobustnessGuards(t *testing.T) {
	t.Run("cyclic_stream_length_ref", func(t *testing.T) {
		pages, err := extract.ExtractPDFBytes(buildCyclicLengthPDF())
		if got := extract.DocumentStatus(pages, err); got != extract.StatusUnsupported {
			t.Fatalf("status = %q (err=%v), want %q", got, err, extract.StatusUnsupported)
		}
	})

	t.Run("cyclic_indirect_chain", func(t *testing.T) {
		pages, err := extract.ExtractPDFBytes(buildCyclicIndirectChainPDF())
		if got := extract.DocumentStatus(pages, err); got != extract.StatusUnsupported {
			t.Fatalf("status = %q (err=%v), want %q", got, err, extract.StatusUnsupported)
		}
	})

	t.Run("crafted_objstm_huge_N", func(t *testing.T) {
		pages, err := extract.ExtractPDFBytes(buildCraftedObjStmHugeNPDF())
		if got := extract.DocumentStatus(pages, err); got != extract.StatusUnsupported {
			t.Fatalf("status = %q (err=%v), want %q", got, err, extract.StatusUnsupported)
		}
	})

	t.Run("empty_png_predictor", func(t *testing.T) {
		pages, err := extract.ExtractPDFBytes(buildEmptyPNGPredictorPDF())
		if got := extract.DocumentStatus(pages, err); got != extract.StatusUnsupported {
			t.Fatalf("status = %q (err=%v), want %q", got, err, extract.StatusUnsupported)
		}
	})

	t.Run("form_xobject_dag_bomb", func(t *testing.T) {
		pages, err := extract.ExtractPDFBytes(buildFormXObjectDAGBombPDF())
		if got := extract.DocumentStatus(pages, err); got != extract.StatusLimitExceeded {
			t.Fatalf("status = %q (err=%v), want %q", got, err, extract.StatusLimitExceeded)
		}
	})

	t.Run("mixed_codespace_and_surrogate_bfrange", func(t *testing.T) {
		pages, err := extract.ExtractPDFBytes(buildMixedCodespaceAndSurrogateCMapPDF())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := extract.DocumentStatus(pages, err); got != extract.StatusOK {
			t.Fatalf("status = %q, want %q", got, extract.StatusOK)
		}
		want := "A\U0001F600\U0001F601B"
		if len(pages) != 1 || pages[0].Text != want {
			t.Fatalf("got pages=%+v, want text %q", pages, want)
		}
	})
}
