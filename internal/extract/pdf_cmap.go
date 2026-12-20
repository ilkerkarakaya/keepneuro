package extract

import (
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

type (
	pdfFont struct {
		cmap        *toUnicodeCMap
		unmappedCID bool
		encoding    string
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
		dict, err := pe.doc.resolveDict(ref)
		if err != nil || dict == nil {
			if err != nil {
				return nil, err
			}
			continue
		}
		f := &pdfFont{encoding: "WinAnsiEncoding"}
		if ev, ok := dict["Encoding"]; ok {
			if ev, err = pe.doc.resolve(ev); err != nil {
				return nil, err
			}
			if en := asName(ev); en != "" {
				f.encoding = en
			} else if base := asName(asDict(ev)["BaseEncoding"]); base != "" {
				f.encoding = base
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
		if f.cmap == nil && asName(dict["Subtype"]) == "Type0" && (f.encoding == "Identity-H" || f.encoding == "Identity-V") {
			f.unmappedCID = true
		}
		out[name] = f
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

func (pe *pageExtractor) emitString(raw []byte, f *pdfFont) error {
	if len(raw) == 0 {
		return nil
	}
	if f != nil && f.cmap != nil {
		for i := 0; i < len(raw); {
			key, step := cmapKey{}, 0
			for _, r := range f.cmap.ranges {
				if i+r.byteLen <= len(raw) {
					if code := bytesToU32(raw[i : i+r.byteLen]); code >= r.lo && code <= r.hi {
						key, step = cmapKey{r.byteLen, code}, r.byteLen
						break
					}
				}
			}
			if step == 0 {
				step = min(f.cmap.fallbackLen, len(raw)-i)
				key = cmapKey{step, bytesToU32(raw[i : i+step])}
			}
			i += step
			pe.totalGlyphs++
			if s, ok := f.cmap.mapping[key]; ok && s != "" && !strings.ContainsRune(s, utf8.RuneError) && !strings.ContainsRune(s, 0) {
				pe.out.WriteString(s)
			} else {
				pe.unmappedGlyphs++
			}
		}
	} else if f != nil && f.unmappedCID {
		n := max(1, len(raw)/2)
		pe.totalGlyphs += n
		pe.unmappedGlyphs += n
	} else {
		for _, b := range raw {
			pe.totalGlyphs++
			if r := decodeWinAnsiByte(b); r != 0 {
				pe.out.WriteRune(r)
			}
		}
	}
	if pe.doc.totalTextBytes+pe.out.Len() > maxExtractedBytes {
		return fail(StatusLimitExceeded, "extracted text buffer limit")
	}
	return nil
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
