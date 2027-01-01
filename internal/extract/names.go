package extract

import "github.com/ilkerkarakaya/keepneuro/internal/lazy"

var (
	// R101 on one board is not R101 on another board.
	designatorRe = lazy.Regexp(`^(?:R|C|L|D|Q|U|J|K|F|X|Y|T|TP|SW|FB|RV|CN|IC|LED|JP|H|M|P|GPIO|PA|PB|PC|PD|PF|ADC|PWM|TIM|CH|USART|SPI|I2C)\d+[A-Z]?$`)
	// Packages, encodings and buses connect everything and explain nothing.
	genericRe = lazy.Regexp(`^(?:SOT|SOD|SOIC|SOP|SSOP|TSSOP|MSOP|QFN|DFN|WQFN|VQFN|LQFP|TQFP|BGA|DO|TO|SO|SMA|SMB|SMC|SHA|MD|UTF|ISO|IEC|EN|IP|RFC|RS|USB|HTTP|TLS|SSL|IPV|MP|H|X|ARM|CORTEX|BT|COVID|FR|V|REV|MSL|IPC|JEDEC|JESD|AEC)-?\d`)
	rangeRe   = lazy.Regexp(`^[A-Z]{1,4}\d+-[A-Z]{0,4}\d+$`)
	brandRe   = lazy.Regexp(`^(?:GitHub|JavaScript|TypeScript|PowerShell|MacOs|VsCode|YouTube|LinkedIn|OpenAi|ChatGpt)$`)
	// VOUT1 and IOUT2 are signals of a part.
	signalRe = lazy.Regexp(`^[VIT][A-Z_]{1,8}\d{0,2}$`)
)

// IsPartName reports whether a word names a component or product, and not a
// place on a board, a package or a brand.
func IsPartName(s string) bool {
	return len(s) >= 5 && len(s) <= 40 && !designatorRe().MatchString(s) && !genericRe().MatchString(upperASCII(s)) && !rangeRe().MatchString(s) && !brandRe().MatchString(s)
}

func upperASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - 32
		}
	}
	return string(b)
}
