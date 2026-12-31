package extract

import (
	"math"
	"unicode"
	"unicode/utf8"
)

// pdfMatrix is a PDF transformation [a b c d e f].
type pdfMatrix [6]float64

var identityMatrix = pdfMatrix{1, 0, 0, 1, 0, 0}

// mul returns the transformation that applies m first and then n.
func (m pdfMatrix) mul(n pdfMatrix) pdfMatrix {
	return pdfMatrix{
		m[0]*n[0] + m[1]*n[2], m[0]*n[1] + m[1]*n[3],
		m[2]*n[0] + m[3]*n[2], m[2]*n[1] + m[3]*n[3],
		m[4]*n[0] + m[5]*n[2] + n[4], m[4]*n[1] + m[5]*n[3] + n[5],
	}
}

func matrixFrom(ops []any) (pdfMatrix, bool) {
	var m pdfMatrix
	if len(ops) < 6 {
		return m, false
	}
	for i, v := range ops[len(ops)-6:] {
		f, ok := asFloat(v)
		if !ok {
			return m, false
		}
		m[i] = f
	}
	return m, true
}

// graphicsState is the part of the PDF graphics state that places text.
type graphicsState struct {
	ctm                        pdfMatrix
	font                       *pdfFont
	size, charSpace, wordSpace float64
	scale, leading, rise       float64
}

// fontWidths gives glyph advances in thousandths of the font size.
type fontWidths struct {
	byCode   map[uint32]float64
	fallback float64
	unit     float64 // glyph space to text space
}

func (w *fontWidths) advance(code uint32) (float64, bool) {
	if w == nil {
		return 0, false
	}
	v, ok := w.byCode[code]
	if !ok {
		v = w.fallback
	}
	return v * w.unit, ok || w.fallback > 0
}

// loadWidths reads /Widths of a simple font or /W of a composite font. It
// returns nil when the PDF does not state them, for example for Helvetica.
func (pe *pageExtractor) loadWidths(font pdfDict) (*fontWidths, error) {
	resolveArray := func(v any) ([]any, error) {
		v, err := pe.doc.resolve(v)
		arr, _ := v.([]any)
		return arr, err
	}
	number := func(v any) (float64, bool, error) {
		v, err := pe.doc.resolve(v)
		f, ok := asFloat(v)
		return f, ok, err
	}
	w := &fontWidths{byCode: map[uint32]float64{}, unit: 0.001}
	if asName(font["Subtype"]) != "Type0" {
		arr, err := resolveArray(font["Widths"])
		if err != nil || len(arr) == 0 || len(arr) > 256 {
			return nil, err
		}
		first, _, err := number(font["FirstChar"])
		if err != nil {
			return nil, err
		}
		for i, v := range arr {
			f, ok, err := number(v)
			if err != nil {
				return nil, err
			}
			if ok && f > 0 {
				w.byCode[uint32(int(first)+i)] = f
			}
		}
		if asName(font["Subtype"]) == "Type3" {
			fm, err := resolveArray(font["FontMatrix"])
			if err != nil {
				return nil, err
			}
			m, ok := matrixFrom(fm)
			if !ok || m[0] <= 0 {
				return nil, nil
			}
			w.unit = m[0]
		}
		return w, nil
	}
	desc, err := resolveArray(font["DescendantFonts"])
	if err != nil || len(desc) == 0 {
		return nil, err
	}
	cid, err := pe.doc.resolveDict(desc[0])
	if err != nil || cid == nil {
		return nil, err
	}
	w.fallback = 1000
	if f, ok, err := number(cid["DW"]); err != nil {
		return nil, err
	} else if ok {
		w.fallback = f
	}
	arr, err := resolveArray(cid["W"])
	if err != nil {
		return nil, err
	}
	for i := 0; i+1 < len(arr) && len(w.byCode) < maxCMapEntries; {
		first, ok, err := number(arr[i])
		if err != nil {
			return nil, err
		}
		if !ok || first < 0 {
			break
		}
		next, err := pe.doc.resolve(arr[i+1])
		if err != nil {
			return nil, err
		}
		if list, isList := next.([]any); isList {
			for j, v := range list {
				if f, ok, err := number(v); err != nil {
					return nil, err
				} else if ok && len(w.byCode) < maxCMapEntries {
					w.byCode[uint32(first)+uint32(j)] = f
				}
			}
			i += 2
			continue
		}
		last, ok := asFloat(next)
		if !ok || i+2 >= len(arr) {
			break
		}
		f, ok, err := number(arr[i+2])
		if err != nil {
			return nil, err
		}
		if ok && last <= 0xFFFF {
			for c := first; c <= last && len(w.byCode) < maxCMapEntries; c++ {
				w.byCode[uint32(c)] = f
			}
		}
		i += 3
	}
	return w, nil
}

// textCursor remembers where the last glyph ended, in page coordinates.
type textCursor struct {
	known        bool // the end position is reliable
	x, y         float64
	dirX, dirY   float64
	em           float64
	baseX, baseY float64 // a point on the current line, ignoring subscripts
	baseEm       float64
	moved        bool // a positioning operator ran since the last glyph
}

const (
	wordGap      = 0.18 // of the font size, the narrowest gap that reads as a space
	backwardGap  = 0.3
	sameBaseline = 0.1
	subscriptGap = 0.7
)

// place decides what separates the previous glyph from text that starts at
// (x, y): nothing, a space or a new line. Many PDFs position each part of a
// number on its own, so "58." and "3" must join while "145" and "135" must not.
func (pe *pageExtractor) place(x, y, dirX, dirY, em float64, next string) {
	c := &pe.cur
	out := pe.out.String()
	if out == "" || next == "" {
		c.baseX, c.baseY, c.baseEm = x, y, em
		return
	}
	newBase := func() { c.baseX, c.baseY, c.baseEm = x, y, em }
	if !c.known || em <= 0 || dirX*c.dirX+dirY*c.dirY < 0.99 {
		if c.moved {
			pe.ensureNL()
		}
		newBase()
		return
	}
	along := (x-c.x)*dirX + (y-c.y)*dirY
	off := func(px, py float64) float64 { return math.Abs((x-px)*dirY - (y-py)*dirX) }
	big, small := max(em, c.em), min(em, c.em)
	last, _ := utf8.DecodeLastRuneInString(out)
	first, _ := utf8.DecodeRuneInString(next)
	if off(c.baseX, c.baseY) <= sameBaseline*max(em, c.baseEm) {
		switch {
		case along < -backwardGap*big:
			pe.ensureNL()
		case along > wordGap*small && !unicode.IsSpace(last) && !unicode.IsSpace(first):
			pe.out.WriteByte(' ')
		}
		newBase()
		return
	}
	// A subscript continues its symbol: V and IN are VIN. Digits stay apart,
	// because joining 10 and a raised 3 would read as 103.
	if off(c.baseX, c.baseY) < subscriptGap*big && along > -sameBaseline*big && along < wordGap*big &&
		unicode.IsLetter(last) && unicode.IsLetter(first) {
		return
	}
	pe.ensureNL()
	newBase()
}

// showText decodes one string, separates it from the text before it and moves
// the text position by the width of its glyphs.
func (pe *pageExtractor) showText(raw []byte) error {
	if len(raw) == 0 {
		return nil
	}
	st := &pe.st
	text, advance, spaces, count, known, err := pe.decodeString(raw, st.font)
	if err != nil {
		return err
	}
	m := pdfMatrix{1, 0, 0, 1, 0, st.rise}.mul(pe.tm).mul(st.ctm)
	xScale, yScale := math.Hypot(m[0], m[1]), math.Hypot(m[2], m[3])
	dirX, dirY := 1.0, 0.0
	if xScale > 0 {
		dirX, dirY = m[0]/xScale, m[1]/xScale
	}
	// A negative size with a mirrored matrix is still normal text.
	if st.size*st.scale < 0 {
		dirX, dirY = -dirX, -dirY
	}
	em := math.Abs(st.size) * yScale
	pe.place(m[4], m[5], dirX, dirY, em, text)
	pe.out.WriteString(text)
	width := (advance*st.size + float64(count)*st.charSpace + float64(spaces)*st.wordSpace) * st.scale
	pe.tm = pdfMatrix{1, 0, 0, 1, width, 0}.mul(pe.tm)
	c := &pe.cur
	c.known, c.moved, c.em, c.dirX, c.dirY = known && xScale > 0 && st.size != 0 && st.scale != 0, false, em, dirX, dirY
	c.x, c.y = m[4]+width*m[0], m[5]+width*m[1]
	return nil
}

// kern applies a number inside a TJ array.
func (pe *pageExtractor) kern(adj float64) {
	if pe.cur.known {
		pe.tm = pdfMatrix{1, 0, 0, 1, -adj / 1000 * pe.st.size * pe.st.scale, 0}.mul(pe.tm)
		return
	}
	if s := pe.out.String(); adj < -1000*wordGap && s != "" && s[len(s)-1] != ' ' && s[len(s)-1] != '\n' {
		pe.out.WriteByte(' ')
	}
}

func (pe *pageExtractor) nextLine(tx, ty float64) {
	pe.tlm = pdfMatrix{1, 0, 0, 1, tx, ty}.mul(pe.tlm)
	pe.tm = pe.tlm
}
