package extract

import (
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// LostGlyph stands in PDF text wherever a glyph has no reliable character.
// Dropping the glyph silently could turn "1.2" into "12" or "-40" into "40".
// Decoded PDF text never contains U+FFFD for any other reason.
const LostGlyph = '\uFFFD'

// HasLostGlyph reports whether text has characters that could not be read.
func HasLostGlyph(s string) bool { return strings.ContainsRune(s, LostGlyph) }

// byteEncoding maps the single-byte codes of a simple PDF font. 0 is unreadable.
type byteEncoding [256]rune

var (
	pdfEncodingOnce sync.Once
	winAnsiTable    byteEncoding
	macRomanTable   byteEncoding
	symbolTable     byteEncoding
	glyphNames      map[string]rune
)

// Upper half of Mac OS Roman, codes 0x80 to 0xFF.
const macRomanUpper = "ÄÅÇÉÑÖÜáàâäãåçéèêëíìîïñóòôöõúùûü†°¢£§•¶ß®©™´¨≠ÆØ∞±≤≥¥µ∂∑∏π∫ªºΩæø¿¡¬√ƒ≈∆«»…\u00a0ÀÃÕŒœ–—“”‘’÷◊ÿŸ⁄€‹›ﬁﬂ‡·‚„‰ÂÊÁËÈÍÎÏÌÓÔ\uf8ffÒÚÛÙıˆ˜¯˘˙˚¸˝˛ˇ"

// Letters of the Adobe Symbol font, codes 0x41 to 0x5A and 0x61 to 0x7A.
const (
	symbolUpper = "ΑΒΧ∆ΕΦΓΗΙϑΚΛΜΝΟΠΘΡΣΤΥςΩΞΨΖ"
	symbolLower = "αβχδεφγηιϕκλµνοπθρστυϖωξψζ"
)

// Symbol codes that differ from ASCII. Codes that are absent stay unreadable.
var symbolOther = map[byte]rune{
	0x22: '∀', 0x24: '∃', 0x27: '∋', 0x2A: '∗', 0x2D: '−', 0x40: '≅', 0x5C: '∴', 0x5E: '⊥', 0x7E: '∼',
	0xA0: '€', 0xA2: '′', 0xA3: '≤', 0xA4: '⁄', 0xA5: '∞', 0xA6: 'ƒ', 0xAB: '↔', 0xAC: '←', 0xAD: '↑', 0xAE: '→', 0xAF: '↓',
	0xB0: '°', 0xB1: '±', 0xB2: '″', 0xB3: '≥', 0xB4: '×', 0xB5: '∝', 0xB6: '∂', 0xB7: '•', 0xB8: '÷', 0xB9: '≠',
	0xBA: '≡', 0xBB: '≈', 0xBC: '…', 0xC5: '⊕', 0xC6: '∅', 0xC7: '∩', 0xC8: '∪', 0xCE: '∈', 0xCF: '∉',
	0xD0: '∠', 0xD1: '∇', 0xD2: '®', 0xD3: '©', 0xD4: '™', 0xD5: '∏', 0xD6: '√', 0xD7: '⋅', 0xD8: '¬', 0xD9: '∧', 0xDA: '∨',
	0xDB: '⇔', 0xDC: '⇐', 0xDD: '⇑', 0xDE: '⇒', 0xDF: '⇓', 0xE2: '®', 0xE3: '©', 0xE4: '™', 0xE5: '∑', 0xF2: '∫',
}

// Adobe glyph names used by /Differences, as "name character" pairs. Names
// made of one letter and "uniXXXX" or "uXXXX" names are handled in code.
const glyphNamePairs = `exclam ! quotedbl " numbersign # dollar $ percent % ampersand & quotesingle ' parenleft ( parenright )
asterisk * plus + comma , hyphen - minus − period . slash / zero 0 one 1 two 2 three 3 four 4 five 5 six 6 seven 7 eight 8 nine 9
colon : semicolon ; less < equal = greater > question ? at @ bracketleft [ backslash \ bracketright ] asciicircum ^ underscore _ grave ` + "`" + `
braceleft { bar | braceright } asciitilde ~ exclamdown ¡ cent ¢ sterling £ currency ¤ yen ¥ brokenbar ¦ section § dieresis ¨
copyright © ordfeminine ª guillemotleft « guillemotright » logicalnot ¬ registered ® macron ¯ degree ° plusminus ± acute ´ mu µ mu1 µ
paragraph ¶ periodcentered · middot · cedilla ¸ ordmasculine º onequarter ¼ onehalf ½ threequarters ¾ questiondown ¿
onesuperior ¹ twosuperior ² threesuperior ³ multiply × divide ÷ germandbls ß
Agrave À Aacute Á Acircumflex Â Atilde Ã Adieresis Ä Aring Å AE Æ Ccedilla Ç Egrave È Eacute É Ecircumflex Ê Edieresis Ë
Igrave Ì Iacute Í Icircumflex Î Idieresis Ï Ntilde Ñ Ograve Ò Oacute Ó Ocircumflex Ô Otilde Õ Odieresis Ö Oslash Ø
Ugrave Ù Uacute Ú Ucircumflex Û Udieresis Ü Yacute Ý
agrave à aacute á acircumflex â atilde ã adieresis ä aring å ae æ ccedilla ç egrave è eacute é ecircumflex ê edieresis ë
igrave ì iacute í icircumflex î idieresis ï ntilde ñ ograve ò oacute ó ocircumflex ô otilde õ odieresis ö oslash ø
ugrave ù uacute ú ucircumflex û udieresis ü yacute ý ydieresis ÿ
Gbreve Ğ gbreve ğ Idotaccent İ Idot İ dotlessi ı Scedilla Ş scedilla ş Scommaaccent Ș scommaaccent ș
OE Œ oe œ Scaron Š scaron š Zcaron Ž zcaron ž Ydieresis Ÿ Lslash Ł lslash ł florin ƒ Euro €
circumflex ˆ tilde ˜ breve ˘ dotaccent ˙ ring ˚ caron ˇ quoteleft ‘ quoteright ’ quotesinglbase ‚ quotedblleft “ quotedblright ”
quotedblbase „ guilsinglleft ‹ guilsinglright › endash – emdash — bullet • dagger † daggerdbl ‡ ellipsis … perthousand ‰ trademark ™
fraction ⁄ fi ﬁ fl ﬂ ff ﬀ ffi ﬃ ffl ﬄ
Alpha Α Beta Β Gamma Γ Delta ∆ Epsilon Ε Zeta Ζ Eta Η Theta Θ Iota Ι Kappa Κ Lambda Λ Mu Μ Nu Ν Xi Ξ Omicron Ο Pi Π Rho Ρ Sigma Σ
Tau Τ Upsilon Υ Phi Φ Chi Χ Psi Ψ Omega Ω Ohm Ω
alpha α beta β gamma γ delta δ epsilon ε zeta ζ eta η theta θ iota ι kappa κ lambda λ nu ν xi ξ omicron ο pi π rho ρ sigma σ
tau τ upsilon υ phi φ chi χ psi ψ omega ω
infinity ∞ lessequal ≤ greaterequal ≥ notequal ≠ approxequal ≈ equivalence ≡ partialdiff ∂ summation ∑ product ∏ radical √ integral ∫
lozenge ◊ arrowleft ← arrowup ↑ arrowright → arrowdown ↓ arrowboth ↔ proportional ∝ similar ∼ congruent ≅ element ∈ angle ∠ minute ′ second ″`

func initPDFEncodings() {
	pdfEncodingOnce.Do(func() {
		for c := range winAnsiTable {
			winAnsiTable[c] = decodeWinAnsiByte(byte(c))
			if c < 0x80 {
				macRomanTable[c] = winAnsiTable[c]
			}
			if c >= 0x20 && c < 0x40 || c >= 0x5B && c < 0x60 || c >= 0x7B && c < 0x7F {
				symbolTable[c] = rune(c)
			}
		}
		i := 0x80
		for _, r := range macRomanUpper {
			if r != '\uf8ff' {
				macRomanTable[i] = r
			}
			i++
		}
		for i, r := range []rune(symbolUpper) {
			symbolTable[0x41+i] = r
		}
		for i, r := range []rune(symbolLower) {
			symbolTable[0x61+i] = r
		}
		for c, r := range symbolOther {
			symbolTable[c] = r
		}
		words := strings.Fields(glyphNamePairs)
		glyphNames = make(map[string]rune, len(words)/2+2)
		for i := 0; i+1 < len(words); i += 2 {
			r, _ := utf8.DecodeRuneInString(words[i+1])
			glyphNames[words[i]] = r
		}
		glyphNames["space"], glyphNames["nbspace"] = ' ', ' '
	})
}

// glyphRune returns the character of an Adobe glyph name, or 0 when the name
// says nothing reliable ("g23", "cid42").
func glyphRune(name string) rune {
	name, _, _ = strings.Cut(name, ".")
	if len(name) == 1 && (name[0] >= 'a' && name[0] <= 'z' || name[0] >= 'A' && name[0] <= 'Z') {
		return rune(name[0])
	}
	if r := glyphNames[name]; r != 0 {
		return r
	}
	hex, ok := strings.CutPrefix(name, "uni")
	if !ok || len(hex) != 4 {
		if hex, ok = strings.CutPrefix(name, "u"); !ok || len(hex) < 4 || len(hex) > 6 {
			return 0
		}
	}
	v, err := strconv.ParseUint(hex, 16, 32)
	if err != nil || v < 0x20 || v > utf8.MaxRune || !utf8.ValidRune(rune(v)) || v >= 0xE000 && v <= 0xF8FF || rune(v) == LostGlyph {
		return 0
	}
	return rune(v)
}

// fontFamily returns the lowercase font name without its subset prefix.
func fontFamily(font pdfDict) string {
	name := asName(font["BaseFont"])
	if i := strings.IndexByte(name, '+'); i == 6 {
		name = name[i+1:]
	}
	return strings.ToLower(name)
}

// publicText replaces private-use characters. Office tools map Symbol glyphs
// to U+F020 to U+F0FF, where U+F057 is an ohm sign. Other private characters
// mean nothing outside their font.
func publicText(s string, symbolFont bool) string {
	if strings.IndexFunc(s, isPrivateUse) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if !isPrivateUse(r) {
			return r
		}
		if symbolFont && r >= 0xF020 && r <= 0xF0FF && symbolTable[r-0xF000] != 0 {
			return symbolTable[r-0xF000]
		}
		return LostGlyph
	}, s)
}

func isPrivateUse(r rune) bool { return r >= 0xE000 && r <= 0xF8FF }

// simpleFontEncoding builds the code table of a Type1, TrueType or Type3 font
// from what the PDF states about it.
func (pe *pageExtractor) simpleFontEncoding(font pdfDict, base string, encoding pdfDict) (*byteEncoding, error) {
	initPDFEncodings()
	low := fontFamily(font)
	var table byteEncoding
	switch {
	case base == "MacRomanEncoding":
		table = macRomanTable
	case base != "":
		table = winAnsiTable
	case strings.HasPrefix(low, "symbol"):
		table = symbolTable
	case strings.Contains(low, "dingbats") || strings.HasPrefix(low, "wingdings") || strings.HasPrefix(low, "webdings"):
		// Pictures. Reading them as letters would invent text.
	case asName(font["Subtype"]) == "Type3":
		// Glyphs are drawings. Only /Differences or /ToUnicode can name them.
	default:
		table = winAnsiTable
	}
	if encoding == nil {
		return &table, nil
	}
	dv, err := pe.doc.resolve(encoding["Differences"])
	if err != nil {
		return nil, err
	}
	diffs, _ := dv.([]any)
	code := 0
	for _, d := range diffs {
		if f, ok := asFloat(d); ok {
			code = int(f)
		} else if n, ok := d.(pdfName); ok {
			if code >= 0 && code < len(table) {
				table[code] = glyphRune(string(n))
			}
			code++
		}
	}
	return &table, nil
}

// decodeGBK reads one GBK-EUC code. Only ASCII, full-width ASCII, Greek and
// common measurement signs are known. Han characters are reported as unreadable.
func decodeGBK(raw []byte) (r rune, size int) {
	if raw[0] < 0x81 || len(raw) == 1 {
		return decodeWinAnsiByte(raw[0] & 0x7F), 1
	}
	hi, lo := raw[0], raw[1]
	switch {
	case hi == 0xA3 && lo >= 0xA1 && lo <= 0xFD:
		return rune(lo - 0x80), 2
	case hi == 0xA6 && lo >= 0xA1 && lo <= 0xB8:
		return []rune("ΑΒΓΔΕΖΗΘΙΚΛΜΝΞΟΠΡΣΤΥΦΧΨΩ")[lo-0xA1], 2
	case hi == 0xA6 && lo >= 0xC1 && lo <= 0xD8:
		return []rune("αβγδεζηθικλμνξοπρστυφχψω")[lo-0xC1], 2
	case hi == 0xA1:
		return map[byte]rune{0xA1: ' ', 0xA2: '、', 0xA3: '。', 0xAB: '~', 0xAD: '…', 0xC0: '±', 0xC1: '×', 0xC2: '÷', 0xC3: '∶',
			0xD6: '≈', 0xD9: '≠', 0xDC: '≤', 0xDD: '≥', 0xDE: '∞', 0xE3: '°', 0xE6: '℃'}[lo], 2
	}
	return 0, 2
}
