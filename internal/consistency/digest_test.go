package consistency

import (
	"fmt"
	"strings"
	"testing"
)

func quoted(lines []DigestLine) string {
	var b strings.Builder
	for _, l := range lines {
		fmt.Fprintf(&b, "%s | %s | %s\n", l.Place, l.Section, l.Text)
	}
	return b.String()
}

// The digest of a data sheet holds the limits under their titles, and neither
// page headers nor tables of contents nor the rows of other parts.
func TestDigestOfADataSheet(t *testing.T) {
	page := func(n int, text string) IngestChunk {
		return IngestChunk{Page: n, Text: fmt.Sprintf("JTF85xx Rev 3 %d/93\n%s", n, text)}
	}
	filler := strings.Repeat("The package is described in a separate document about handling and storage.\n", 40)
	src := IngestSource{SourcePath: "docs/JTF8540.pdf", SourceSHA: "a", Chunks: []IngestChunk{
		page(1, "5.2 Absolute maximum ratings ........ 40\n5.3 Operating conditions ........ 41\n"+filler),
		page(2, "5.2 Absolute maximum ratings\nTable 18. Voltage characteristics\nSymbol Ratings Min Max Unit\nVDD External supply voltage - 0.3 4.0\nV\nVBAT External supply voltage on VBAT pin - 0.3 4.0\nVREF"),
		page(3, "Table 19. Order codes\nJTF8530 56.70 69.30 1.0 5.0 51.0\nJTF8540 JTF8540C\n56.70\n62.70 1.0 5.0 52.0\nJTF8550 60.00 73.30 1.0 5.0 54.0"),
		page(4, "6 Characteristics\nFIG 5\n100\n200\nRise time 12 ns"), page(5, filler),
		page(6, "Rated flow 12 m"), page(7, "Rated flow 14 m"), page(8, "Rated flow 16 m"), page(9, "Rated flow 18 m"),
	}}
	d := NewDigest([]IngestSource{src})
	doc := quoted(d.Document(src.SourcePath, 2500))
	part, _ := d.Subject(Subject{Name: "JTF8540", Terms: []string{"JTF8540"}}, 2500)
	about := quoted(part)
	for _, want := range []string{"| Table 18. Voltage characteristics | VDD External supply voltage - 0.3 4.0\n", "| Table 18. Voltage characteristics | V\n", "VBAT External", "| 6 Characteristics | Rise time 12 ns", "Rated flow 14 m"} {
		if !strings.Contains(doc, want) || !strings.Contains(about, want) {
			t.Errorf("no %q in the document:\n%s\nor in the part:\n%s", want, doc, about)
		}
	}
	if !strings.Contains(about, "| JTF8540 JTF8540C\n") || !strings.Contains(about, "| 62.70 1.0 5.0 52.0\n") {
		t.Errorf("the row of the part is not complete:\n%s", about)
	}
	if strings.Contains(about, "JTF8530") || strings.Contains(about, "JTF8550") {
		t.Errorf("rows of other parts:\n%s", about)
	}
	for _, no := range []string{"Rev 3", "....", "| 100\n", "| VREF\n", "separate document"} {
		if strings.Contains(doc+about, no) {
			t.Errorf("%q was selected:\n%s\n%s", no, doc, about)
		}
	}
}
