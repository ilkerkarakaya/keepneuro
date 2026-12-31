package extract_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
)

// onePagePDF builds a page that uses font F1 with the given font dictionary.
// objs are added first, so a font can refer to them from "1 0 R" on.
func onePagePDF(font, content string, objs ...string) []byte {
	var b pdfBuilder
	for _, o := range objs {
		b.addObject(o)
	}
	fontObj := b.addObject(font)
	contentObj := b.addObject(streamObject(``, []byte(content)))
	pages := len(b.objects) + 2
	page := b.addObject(fmt.Sprintf(`<< /Type /Page /Parent %d 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>`, pages, fontObj, contentObj))
	b.addObject(fmt.Sprintf(`<< /Type /Pages /Kids [%d 0 R] /Count 1 >>`, page))
	return b.build(b.addObject(fmt.Sprintf(`<< /Type /Catalog /Pages %d 0 R >>`, pages)), "")
}

func toUnicode(codespace string, pairs ...string) string {
	return streamObject(``, []byte("1 begincodespacerange\n"+codespace+"\nendcodespacerange\n1 beginbfchar\n"+strings.Join(pairs, "\n")+"\nendbfchar\n"))
}

func monospaced() string { // every glyph is half the font size wide
	return `/FirstChar 32 /LastChar 126 /Widths [` + strings.Repeat("500 ", 95) + `]`
}

func pageText(t *testing.T, data []byte) extract.PageText {
	t.Helper()
	pages, err := extract.ExtractPDFBytes(data)
	if err != nil || len(pages) != 1 {
		t.Fatalf("pages=%+v err=%v", pages, err)
	}
	return pages[0]
}

func TestPDFTextKeepsNumbersWhole(t *testing.T) {
	font := `<< /Type /Font /Subtype /TrueType /BaseFont /Mono /Encoding /WinAnsiEncoding ` + monospaced() + ` >>`
	for name, tc := range map[string]struct{ content, want string }{
		"split number":    {"BT /F1 10 Tf 1 0 0 1 50 700 Tm (58.) Tj 1 0 0 1 65 700 Tm (3) Tj ET", "58.3"},
		"split in blocks": {"BT /F1 10 Tf 50 700 Td (58.) Tj ET BT /F1 10 Tf 65 700 Td (3) Tj ET", "58.3"},
		"table columns":   {"BT /F1 10 Tf 50 700 Td (145) Tj 40 0 Td (135) Tj ET", "145 135"},
		"rows":            {"BT /F1 10 Tf 50 700 Td (VIN) Tj 0 -12 Td (VOUT) Tj ET", "VIN\nVOUT"},
		"subscript":       {"BT /F1 10 Tf 1 0 0 1 50 700 Tm (V) Tj 7 0 0 7 55 698 Tm /F1 1 Tf (IN) Tj 1 0 0 1 70 700 Tm /F1 10 Tf (= 5) Tj ET", "VIN = 5"},
		"exponent":        {"BT /F1 10 Tf 1 0 0 1 50 700 Tm (10) Tj /F1 7 Tf 4 Ts (3) Tj ET", "10\n3"},
		"kerning":         {"BT /F1 10 Tf 50 700 Td [(Vo) 20 (lt) -300 (max)] TJ ET", "Volt max"},
		"mirrored size":   {"BT /F1 -10 Tf -1 0 0 -1 50 700 Tm (145) Tj -1 0 0 -1 90 700 Tm (135) Tj ET", "145 135"},
	} {
		if got := pageText(t, onePagePDF(font, tc.content)); got.Text != tc.want || got.Status != extract.StatusOK {
			t.Errorf("%s: %q (%s), want %q", name, got.Text, got.Status, tc.want)
		}
	}
	// Without glyph widths only the drawing operators show where text breaks.
	plain := pageText(t, onePagePDF(`<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>`, "BT /F1 10 Tf 50 700 Td (A) Tj 0 -12 Td (B) Tj ET"))
	if plain.Text != "A\nB" {
		t.Errorf("no widths: %q", plain.Text)
	}
}

func TestPDFFontEncodings(t *testing.T) {
	for name, tc := range map[string]struct {
		font, content string
		objs          []string
		want          string
	}{
		"symbol font":    {font: `<< /Type /Font /Subtype /Type1 /BaseFont /Symbol >>`, content: `(10 W \261 5 m)`, want: "10 Ω ± 5 µ"},
		"differences":    {font: `<< /Type /Font /Subtype /Type1 /BaseFont /X /Encoding << /Differences [1 /mu /Omega 65 /degree] >> >>`, content: `(5\001F 3\002 A)`, want: "5µF 3Ω °"},
		"unnamed glyph":  {font: `<< /Type /Font /Subtype /Type1 /BaseFont /X /Encoding << /Differences [46 /g17] >> >>`, content: `(1.2)`, want: "1\uFFFD2"},
		"mac roman":      {font: `<< /Type /Font /Subtype /TrueType /BaseFont /X /Encoding /MacRomanEncoding >>`, content: `(85 \241C)`, want: "85 °C"},
		"gbk":            {font: `<< /Type /Font /Subtype /Type0 /BaseFont /SimSun /Encoding /GBK-EUC-H >>`, content: `<3235A1E620C4E3>`, want: "25℃ \uFFFD"},
		"wingdings":      {font: `<< /Type /Font /Subtype /TrueType /BaseFont /ABCDEF+Wingdings >>`, content: `(n)`, want: "\uFFFD"},
		"adobe codes":    {font: `<< /Type /Font /Subtype /TrueType /BaseFont /X /Encoding /WinAnsiEncoding /ToUnicode 1 0 R >>`, content: `(AB C)`, objs: []string{toUnicode("<0000> <FFFF>", "<41> <0041>", "<42> <0042>")}, want: "AB C"},
		"private symbol": {font: `<< /Type /Font /Subtype /Type0 /BaseFont /Symbol /Encoding /Identity-H /ToUnicode 1 0 R >>`, content: `<00010002>`, objs: []string{toUnicode("<0000> <FFFF>", "<0001> <F057>", "<0002> <F06D>")}, want: "Ωµ"},
		"private other":  {font: `<< /Type /Font /Subtype /Type0 /BaseFont /Icons /Encoding /Identity-H /ToUnicode 1 0 R >>`, content: `<0001>`, objs: []string{toUnicode("<0000> <FFFF>", "<0001> <F057>")}, want: "\uFFFD"},
	} {
		got := pageText(t, onePagePDF(tc.font, "BT /F1 10 Tf 50 700 Td "+tc.content+" Tj ET", tc.objs...))
		if got.Text != tc.want {
			t.Errorf("%s: %q, want %q", name, got.Text, tc.want)
		}
		if lost := extract.HasLostGlyph(tc.want); lost != (got.Status == extract.StatusGlyphLoss) || lost != (got.Lost > 0) {
			t.Errorf("%s: status=%s lost=%d", name, got.Status, got.Lost)
		}
	}
}

func TestPDFUnreadableGlyphsInDocuments(t *testing.T) {
	font := `<< /Type /Font /Subtype /Type1 /BaseFont /X /Encoding << /Differences [46 /g17] >> >>`
	fe, err := extract.ExtractBytes("a.pdf", onePagePDF(font, "BT /F1 10 Tf 50 700 Td (The supply voltage is 1.2 V) Tj ET"))
	if err != nil || len(fe.Passages) != 1 || !strings.Contains(fe.Passages[0].Text, "1\uFFFD2 V") {
		t.Fatalf("a mostly readable page must stay searchable with a mark: %+v %v", fe.Passages, err)
	}
	fe, _ = extract.ExtractBytes("a.pdf", onePagePDF(font, "BT /F1 10 Tf 50 700 Td (.a.) Tj ET"))
	if len(fe.Passages) != 0 || fe.Pages[0].Text != "" || fe.Pages[0].Status != extract.StatusGlyphLoss {
		t.Fatalf("a mostly unreadable page must not be indexed: %+v", fe)
	}
	// An unreadable character must not hide a key from the secret filter.
	fe, _ = extract.ExtractBytes("a.pdf", onePagePDF(font, "BT /F1 10 Tf 50 700 Td (Public line of the manual about cables) Tj 0 -12 Td (key AKIAIOSF.ODNN7EXAMPL1 end) Tj ET"))
	if all := fmt.Sprint(fe.Passages, fe.Pages); strings.Contains(all, "ODNN7") || !strings.Contains(all, "Public line") {
		t.Fatalf("partly unreadable key leaked: %s", all)
	}
}
