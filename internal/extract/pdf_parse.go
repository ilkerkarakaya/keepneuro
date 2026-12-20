package extract

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
)

func decodeHexBytes(src []byte, stopAtGT bool) []byte {
	var digits []byte
	for _, b := range src {
		if stopAtGT && b == '>' {
			break
		}
		if isHexDigit(b) {
			digits = append(digits, b)
		}
	}
	if len(digits)%2 == 1 {
		digits = append(digits, '0')
	}
	out := make([]byte, len(digits)/2)
	for i := range out {
		out[i] = (hexVal(digits[2*i]) << 4) | hexVal(digits[2*i+1])
	}
	return out
}

type pdfParser struct {
	data []byte
	pos  int
}

func isPDFWS(b byte) bool {
	return b == 0 || b == '\t' || b == '\n' || b == '\f' || b == '\r' || b == ' '
}
func isPDFDelim(b byte) bool { return bytes.IndexByte([]byte("()<>[]{}/%"), b) >= 0 }
func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}
func hexVal(b byte) byte {
	if b <= '9' {
		return b - '0'
	}
	if b >= 'a' {
		return b - 'a' + 10
	}
	return b - 'A' + 10
}

func (p *pdfParser) skipWS() {
	for p.pos < len(p.data) {
		if isPDFWS(p.data[p.pos]) {
			p.pos++
		} else if p.data[p.pos] == '%' {
			for p.pos < len(p.data) && p.data[p.pos] != '\n' && p.data[p.pos] != '\r' {
				p.pos++
			}
		} else {
			return
		}
	}
}

func (p *pdfParser) consume(s string) bool {
	p.skipWS()
	if !bytes.HasPrefix(p.data[p.pos:], []byte(s)) {
		return false
	}
	p.pos += len(s)
	return true
}

func (p *pdfParser) readWord() string {
	s := p.pos
	for p.pos < len(p.data) && !isPDFWS(p.data[p.pos]) && !isPDFDelim(p.data[p.pos]) {
		p.pos++
	}
	return string(p.data[s:p.pos])
}

func (p *pdfParser) readInt() (int64, bool) {
	saved := p.pos
	if v, err := strconv.ParseInt(p.readWord(), 10, 64); err == nil {
		return v, true
	}
	p.pos = saved
	return 0, false
}

func (p *pdfParser) readIntPair() (int64, int64, bool) {
	p.skipWS()
	a, ok1 := p.readInt()
	p.skipWS()
	b, ok2 := p.readInt()
	return a, b, ok1 && ok2
}

func (p *pdfParser) parseValue(depth int) (any, error) {
	if depth > 64 {
		return nil, errors.New("nesting depth exceeded")
	}
	p.skipWS()
	if p.pos >= len(p.data) {
		return nil, io.EOF
	}
	switch p.data[p.pos] {
	case '/':
		p.pos++
		var buf bytes.Buffer
		for p.pos < len(p.data) && !isPDFWS(p.data[p.pos]) && !isPDFDelim(p.data[p.pos]) {
			if p.data[p.pos] == '#' && p.pos+2 < len(p.data) && isHexDigit(p.data[p.pos+1]) && isHexDigit(p.data[p.pos+2]) {
				buf.WriteByte((hexVal(p.data[p.pos+1]) << 4) | hexVal(p.data[p.pos+2]))
				p.pos += 3
				continue
			}
			buf.WriteByte(p.data[p.pos])
			p.pos++
		}
		return pdfName(buf.String()), nil
	case '(':
		return p.parseLiteralString()
	case '<':
		if p.pos+1 < len(p.data) && p.data[p.pos+1] == '<' {
			p.pos += 2
			dict := pdfDict{}
			for !p.consume(">>") {
				k, err := p.parseValue(depth + 1)
				key, ok := k.(pdfName)
				if err != nil || !ok {
					return nil, errors.New("expected dict key")
				}
				v, err := p.parseValue(depth + 1)
				if err != nil {
					return nil, err
				}
				dict[string(key)] = v
			}
			return dict, nil
		}
		return p.parseHexString()
	case '[':
		p.pos++
		var arr []any
		for !p.consume("]") {
			v, err := p.parseValue(depth + 1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
		}
		return arr, nil
	default:
		saved, w := p.pos, p.readWord()
		switch w {
		case "":
			return nil, fmt.Errorf("unexpected byte 0x%02x", p.data[p.pos])
		case "null":
			return nil, nil
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
		if iv, err := strconv.ParseInt(w, 10, 64); err == nil {
			after := p.pos
			p.skipWS()
			if _, okG := p.readInt(); okG {
				p.skipWS()
				if p.pos < len(p.data) && p.data[p.pos] == 'R' && (p.pos+1 >= len(p.data) || isPDFWS(p.data[p.pos+1]) || isPDFDelim(p.data[p.pos+1])) {
					p.pos++
					return pdfRef(iv), nil
				}
			}
			p.pos = after
			return iv, nil
		}
		if fv, err := strconv.ParseFloat(w, 64); err == nil {
			return fv, nil
		}
		p.pos = saved
		return nil, fmt.Errorf("unexpected token %q", w)
	}
}

var litEsc = map[byte]byte{'n': '\n', 'r': '\r', 't': '\t', 'b': '\b', 'f': '\f', '(': '(', ')': ')', '\\': '\\'}

func (p *pdfParser) parseLiteralString() ([]byte, error) {
	p.pos++
	var out bytes.Buffer
	for depth := 1; p.pos < len(p.data) && depth > 0; {
		b := p.data[p.pos]
		p.pos++
		switch b {
		case '(':
			depth++
			out.WriteByte('(')
		case ')':
			depth--
			if depth > 0 {
				out.WriteByte(')')
			}
		case '\\':
			if p.pos >= len(p.data) {
				break
			}
			esc := p.data[p.pos]
			p.pos++
			if repl, ok := litEsc[esc]; ok {
				out.WriteByte(repl)
			} else if esc == '\r' || esc == '\n' {
				if esc == '\r' && p.pos < len(p.data) && p.data[p.pos] == '\n' {
					p.pos++
				}
			} else if esc >= '0' && esc <= '7' {
				oct := int(esc - '0')
				for k := 0; k < 2 && p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '7'; k++ {
					oct, p.pos = oct*8+int(p.data[p.pos]-'0'), p.pos+1
				}
				out.WriteByte(byte(oct))
			} else {
				out.WriteByte(esc)
			}
		default:
			out.WriteByte(b)
		}
	}
	return out.Bytes(), nil
}

func (p *pdfParser) parseHexString() ([]byte, error) {
	p.pos++
	end := bytes.IndexByte(p.data[p.pos:], '>')
	if end < 0 {
		return nil, errors.New("unterminated hex string")
	}
	raw := decodeHexBytes(p.data[p.pos:p.pos+end], false)
	p.pos += end + 1
	return raw, nil
}
