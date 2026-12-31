package extract

import (
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

type (
	pdfFont struct {
		cmap *toUnicodeCMap
		// simple is nil for composite (Type0) fonts, whose codes are named
		// by encoding instead.
		simple   *byteEncoding
		encoding string
		widths   *fontWidths
		symbol   bool
	}
	csRange struct {
		byteLen int
		lo, hi  uint32
	}
	cmapKey struct {
		byteLen int
		code    uint32
	}
	toUnicodeCMap struct {
		ranges      []csRange
		mapping     map[cmapKey]string
		fallbackLen int
	}
)

func (pe *pageExtractor) loadFonts(res pdfDict) (map[string]*pdfFont, error) {
	out := map[string]*pdfFont{}
	fDict, err := pe.doc.resolveDict(res["Font"])
	if err != nil || fDict == nil {
		return out, err
	}
	for name, ref := range fDict {
		// Pages usually share fonts. Parsing each one once saves most of the work.
		id, shared := ref.(pdfRef)
		if f := pe.doc.fonts[int(id)]; shared && f != nil {
			out[name] = f
			continue
		}
		dict, err := pe.doc.resolveDict(ref)
		if err != nil || dict == nil {
			if err != nil {
				return nil, err
			}
			continue
		}
		f := &pdfFont{symbol: strings.HasPrefix(fontFamily(dict), "symbol")}
		var encDict pdfDict
		if ev, ok := dict["Encoding"]; ok {
			if ev, err = pe.doc.resolve(ev); err != nil {
				return nil, err
			}
			if f.encoding = asName(ev); f.encoding == "" {
				encDict = asDict(ev)
				f.encoding = asName(encDict["BaseEncoding"])
			}
		}
		if tuRef, ok := dict["ToUnicode"]; ok {
			tuVal, err := pe.doc.resolve(tuRef)
			if err != nil {
				return nil, err
			}
			if stm, ok := tuVal.(pdfStream); ok {
				b, err := pe.doc.decodeStream(stm)
				if err != nil {
					return nil, err
				}
				if f.cmap, err = pe.doc.parseToUnicodeCMap(b); err != nil {
					return nil, err
				}
			}
		}
		if asName(dict["Subtype"]) != "Type0" {
			if f.simple, err = pe.simpleFontEncoding(dict, f.encoding, encDict); err != nil {
				return nil, err
			}
		}
		if f.widths, err = pe.loadWidths(dict); err != nil {
			return nil, err
		}
		out[name] = f
		if shared {
			pe.doc.fonts[int(id)] = f
		}
	}
	return out, nil
}

func (d *pdfDoc) parseToUnicodeCMap(data []byte) (*toUnicodeCMap, error) {
	cm, p := &toUnicodeCMap{mapping: map[cmapKey]string{}, fallbackLen: 1}, pdfParser{data: data}
	nextTok := func() (string, []byte, bool) {
		for {
			p.skipWS()
			if p.pos >= len(data) {
				return "", nil, false
			}
			switch data[p.pos] {
			case '<':
				if p.pos+1 < len(data) && data[p.pos+1] == '<' {
					p.pos += 2
					continue
				}
				raw, err := p.parseHexString()
				if err != nil {
					p.pos = len(data)
					return "", nil, false
				}
				return "", raw, true
			case '>':
				p.pos++
			case '[', ']':
				w := string(data[p.pos])
				p.pos++
				return w, nil, true
			case '(':
				_, _ = p.parseLiteralString()
			default:
				if w := p.readWord(); w != "" {
					return w, nil, true
				}
				p.pos++
			}
		}
	}
	addMap := func(bl int, code uint32, dst []byte, off uint32) error {
		if len(cm.mapping) >= maxCMapEntries {
			return fail(StatusLimitExceeded, "CMap entry limit")
		}
		cm.fallbackLen = max(cm.fallbackLen, bl)
		cm.mapping[cmapKey{bl, code}] = decodeUTF16BEWithOffset(dst, off)
		return nil
	}
	for {
		w, _, ok := nextTok()
		if !ok {
			return cm, nil
		}
		switch w {
		case "begincodespacerange", "beginbfchar":
			endW := "end" + w[5:]
			for {
				w1, a, ok1 := nextTok()
				if !ok1 || w1 == endW {
					break
				}
				w2, b, ok2 := nextTok()
				if !ok2 || w2 == endW {
					break
				}
				if w == "begincodespacerange" {
					if len(a) >= 1 && len(a) <= 4 && len(a) == len(b) {
						cm.ranges = append(cm.ranges, csRange{len(a), bytesToU32(a), bytesToU32(b)})
					}
				} else if len(a) >= 1 && len(a) <= 4 && len(b) > 0 {
					if err := addMap(len(a), bytesToU32(a), b, 0); err != nil {
						return nil, err
					}
				}
			}
		case "beginbfrange":
			for {
				w1, lo, ok1 := nextTok()
				if !ok1 || w1 == "endbfrange" {
					break
				}
				w2, hi, ok2 := nextTok()
				if !ok2 || w2 == "endbfrange" {
					break
				}
				w3, dst, ok3 := nextTok()
				if !ok3 || w3 == "endbfrange" {
					break
				}
				bl := len(lo)
				if bl < 1 || bl > 4 || len(hi) != bl {
					continue
				}
				sCode, eCode := bytesToU32(lo), bytesToU32(hi)
				if w3 == "[" {
					closed := false
					for c := sCode; c <= eCode; c++ {
						wi, di, oki := nextTok()
						if !oki || wi == "]" {
							closed = true
							break
						}
						if len(di) > 0 {
							if err := addMap(bl, c, di, 0); err != nil {
								return nil, err
							}
						}
						if c == 0xFFFFFFFF {
							break
						}
					}
					for !closed {
						wi, _, oki := nextTok()
						if !oki || wi == "]" {
							break
						}
					}
				} else if len(dst) > 0 {
					for c := sCode; c <= eCode; c++ {
						if (c-sCode)&0xFF == 0 {
							if err := d.checkWatchdog(); err != nil {
								return nil, err
							}
						}
						if err := addMap(bl, c, dst, c-sCode); err != nil {
							return nil, err
						}
						if c == 0xFFFFFFFF {
							break
						}
					}
				}
			}
		}
	}
}

func bytesToU32(b []byte) (v uint32) {
	for _, c := range b {
		v = (v << 8) | uint32(c)
	}
	return v
}

func decodeUTF16BEWithOffset(raw []byte, offset uint32) string {
	if len(raw) == 0 {
		return ""
	}
	if len(raw) == 1 {
		if r := rune(uint32(raw[0]) + offset); utf8.ValidRune(r) {
			return string(r)
		}
		return string(utf8.RuneError)
	}
	if len(raw)%2 == 1 {
		raw = append([]byte{0}, raw...)
	}
	units := make([]uint16, len(raw)/2)
	for i := range units {
		units[i] = (uint16(raw[2*i]) << 8) | uint16(raw[2*i+1])
	}
	runes := utf16.Decode(units)
	if len(runes) == 0 {
		return ""
	}
	if offset > 0 {
		if last := runes[len(runes)-1] + rune(offset); utf8.ValidRune(last) {
			runes[len(runes)-1] = last
		} else {
			runes[len(runes)-1] = utf8.RuneError
		}
	}
	return string(runes)
}

// decodeString turns the codes of a shown string into text. An unreadable
// glyph leaves a visible mark. The advance is in units of the font size.
func (pe *pageExtractor) decodeString(raw []byte, f *pdfFont) (text string, advance float64, spaces, count int, known bool, err error) {
	initPDFEncodings()
	simple := &winAnsiTable
	var widths *fontWidths
	if f != nil {
		simple, widths = f.simple, f.widths
	}
	known = widths != nil
	var b strings.Builder
	emit := func(s string) {
		pe.glyphs++
		s = publicText(s, f != nil && f.symbol)
		if s != "" && !strings.ContainsRune(s, LostGlyph) && !strings.ContainsRune(s, 0) {
			b.WriteString(s)
			return
		}
		pe.lostGlyphs++
		b.WriteRune(LostGlyph)
	}
	for i := 0; i < len(raw); {
		var code uint32
		step := 1
		if f != nil && f.cmap != nil && simple != nil {
			// Simple fonts always use one byte per glyph, even when /ToUnicode
			// declares a two-byte range, as files from Adobe tools do.
			code = uint32(raw[i])
			s := f.cmap.mapping[cmapKey{1, code}]
			if s == "" {
				s = f.cmap.mapping[cmapKey{2, code}]
			}
			// /ToUnicode may leave out codes that the font's own encoding names.
			if s == "" && simple[raw[i]] != 0 {
				s = string(simple[raw[i]])
			}
			emit(s)
		} else if f != nil && f.cmap != nil {
			key := cmapKey{}
			step = 0
			for _, r := range f.cmap.ranges {
				if i+r.byteLen <= len(raw) {
					if c := bytesToU32(raw[i : i+r.byteLen]); c >= r.lo && c <= r.hi {
						key, step = cmapKey{r.byteLen, c}, r.byteLen
						break
					}
				}
			}
			if step == 0 {
				step = min(f.cmap.fallbackLen, len(raw)-i)
				key = cmapKey{step, bytesToU32(raw[i : i+step])}
			}
			code = key.code
			emit(f.cmap.mapping[key])
		} else {
			r := rune(0)
			switch {
			case simple != nil:
				r = simple[raw[i]]
			case strings.HasPrefix(f.encoding, "GBK"):
				r, step = decodeGBK(raw[i:])
				known = false // /W is indexed by CID, not by GBK code
			default:
				step = min(2, len(raw)-i)
				if step == 2 && (strings.Contains(f.encoding, "UCS2") || strings.Contains(f.encoding, "UTF16")) {
					r, _ = utf8.DecodeRuneInString(decodeUTF16BEWithOffset(raw[i:i+2], 0))
					known = false
				}
			}
			code = bytesToU32(raw[i : i+step])
			emit(string(r))
		}
		w, ok := widths.advance(code)
		known = known && ok
		advance += w
		count++
		if step == 1 && raw[i] == ' ' {
			spaces++
		}
		i += step
	}
	if pe.doc.totalTextBytes+pe.out.Len()+b.Len() > maxExtractedBytes {
		return "", 0, 0, 0, false, fail(StatusLimitExceeded, "extracted text buffer limit")
	}
	return b.String(), advance, spaces, count, known, nil
}

var winAnsi80To9F = [32]rune{
	0x20AC, 0, 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021,
	0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, 0, 0x017D, 0,
	0, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014,
	0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, 0, 0x017E, 0x0178,
}

func decodeWinAnsiByte(b byte) rune {
	switch {
	case b >= 0x20 && b <= 0x7E, b >= 0xA0:
		return rune(b)
	case b >= 0x80 && b <= 0x9F:
		return winAnsi80To9F[b-0x80]
	case b == '\t' || b == '\n' || b == '\r':
		return ' '
	}
	return 0
}
