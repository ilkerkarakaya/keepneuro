package extract

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"
	"time"
)

const (
	StatusOK            = "ok"
	StatusGlyphLoss     = "glyph_loss"
	StatusNoText        = "no_text"
	StatusEncrypted     = "encrypted"
	StatusUnsupported   = "unsupported"
	StatusLimitExceeded = "limit_exceeded"

	MaxDecompressedBytes   = 64 * 1024 * 1024
	DefaultWatchdogTimeout = 30 * time.Second
	MaxFormXObjectDepth    = 16

	maxResolveDepth   = 32
	maxObjStmCount    = 100_000
	maxXRefEntries    = 2_000_000
	maxCMapEntries    = 65_536
	maxFormInvokes    = 1024
	maxExtractedBytes = 16 * 1024 * 1024
	maxOperands       = 4096
	maxFontStack      = 256
)

type PageText struct {
	Page         int
	Text, Status string
	Glyphs, Lost int // decoded glyphs and how many of them are unreadable
}

// Readable reports whether the page has usable text. A page with unreadable
// glyphs stays usable while most of it can be read. Every gap is marked.
func (p PageText) Readable() bool {
	return strings.TrimSpace(p.Text) != "" && (p.Status == StatusOK || p.Status == StatusGlyphLoss && p.Lost*4 <= p.Glyphs)
}

type ExtractError struct{ Status, Message string }

func (e *ExtractError) Error() string { return e.Status + ": " + e.Message }
func fail(status, msg string) error   { return &ExtractError{status, msg} }

// DocumentStatus returns the canonical document extraction status.
func DocumentStatus(pages []PageText, err error) string {
	if err != nil {
		var ee *ExtractError
		if errors.As(err, &ee) {
			return ee.Status
		}
		return StatusUnsupported
	}
	hasLoss, hasOK := false, false
	for _, p := range pages {
		switch p.Status {
		case StatusLimitExceeded, StatusEncrypted, StatusUnsupported:
			return p.Status
		case StatusGlyphLoss:
			hasLoss = true
		case StatusOK:
			hasOK = true
		}
	}
	if hasLoss {
		return StatusGlyphLoss
	}
	if hasOK {
		return StatusOK
	}
	return StatusNoText
}

// ExtractPDFBytes extracts per-page text from PDF bytes with bounded memory and time.
func ExtractPDFBytes(data []byte) (pages []PageText, retErr error) {
	defer func() {
		if r := recover(); r != nil {
			pages, retErr = nil, fail(StatusUnsupported, fmt.Sprintf("panic: %v", r))
		}
	}()
	if int64(len(data)) > MaxDecompressedBytes {
		return nil, fail(StatusLimitExceeded, "PDF exceeds 64 MiB limit")
	}
	if hdr := min(len(data), 1024); hdr < 8 || !bytes.Contains(data[:hdr], []byte("%PDF-")) {
		return nil, fail(StatusUnsupported, "missing %PDF- header")
	}
	doc := &pdfDoc{
		data: data, xref: map[int]xrefEntry{}, objCache: map[int]any{},
		objStmCache: map[int]map[int]any{}, resolving: map[int]bool{},
		deadline: time.Now().Add(DefaultWatchdogTimeout), fonts: map[int]*pdfFont{},
	}
	if err := doc.loadXRef(); err != nil {
		return nil, err
	}
	if enc, ok := doc.trailer["Encrypt"]; ok && enc != nil {
		return nil, fail(StatusEncrypted, "PDF contains /Encrypt")
	}
	catalog, err := doc.resolveDict(doc.trailer["Root"])
	if err != nil {
		return nil, err
	}
	if catalog == nil {
		return nil, fail(StatusUnsupported, "invalid /Root")
	}
	var leafPages []pageNode
	if err := doc.collectPages(catalog["Pages"], nil, map[int]bool{}, &leafPages); err != nil {
		return nil, err
	}
	if len(leafPages) == 0 {
		return nil, fail(StatusUnsupported, "no pages found")
	}
	pages = make([]PageText, 0, len(leafPages))
	for i, pn := range leafPages {
		if err := doc.checkWatchdog(); err != nil {
			return nil, err
		}
		pt, err := doc.extractPage(i+1, pn)
		if err != nil {
			return nil, err
		}
		doc.totalTextBytes += len(pt.Text)
		if doc.totalTextBytes > maxExtractedBytes {
			return nil, fail(StatusLimitExceeded, "extracted text limit exceeded")
		}
		pages = append(pages, pt)
	}
	return pages, nil
}

type (
	pdfName   string
	pdfRef    int
	pdfDict   map[string]any
	pdfStream struct {
		dict pdfDict
		raw  []byte
	}
	xrefEntry struct{ typ, offset, idx int }
	pageNode  struct{ dict, res pdfDict }
	pdfDoc    struct {
		data                                      []byte
		xref                                      map[int]xrefEntry
		trailer                                   pdfDict
		objCache                                  map[int]any
		objStmCache                               map[int]map[int]any
		resolving                                 map[int]bool
		resolveDepth, formInvokes, totalTextBytes int
		decompressed, processedBytes              int64
		deadline                                  time.Time
		fonts                                     map[int]*pdfFont
	}
)

func asDict(v any) pdfDict {
	switch x := v.(type) {
	case pdfDict:
		return x
	case pdfStream:
		return x.dict
	}
	return nil
}
func asInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case float64:
		return int64(x), true
	}
	return 0, false
}
func asFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int64:
		return float64(x), true
	}
	return 0, false
}
func asName(v any) string { n, _ := v.(pdfName); return string(n) }

func (d *pdfDoc) checkWatchdog() error {
	if time.Now().After(d.deadline) {
		return fail(StatusLimitExceeded, "30s watchdog exceeded")
	}
	return nil
}

// --- XRef loading (classic table + PDF 1.5+ XRef streams) ---

func (d *pdfDoc) loadXRef() error {
	tail := max(0, len(d.data)-4096)
	idx := bytes.LastIndex(d.data[tail:], []byte("startxref"))
	if idx < 0 {
		return fail(StatusUnsupported, "missing startxref")
	}
	p := pdfParser{data: d.data, pos: tail + idx + 9}
	p.skipWS()
	off, ok := p.readInt()
	if !ok || off < 0 || off >= int64(len(d.data)) {
		return fail(StatusUnsupported, "invalid startxref")
	}
	seen := map[int]bool{}
	for cur := int(off); cur >= 0 && !seen[cur]; {
		seen[cur] = true
		if err := d.checkWatchdog(); err != nil {
			return err
		}
		tr, err := d.parseXRefAt(cur)
		if err != nil {
			return err
		}
		if d.trailer == nil {
			d.trailer = tr
		}
		if prev, ok := asInt(tr["Prev"]); ok && prev >= 0 && prev < int64(len(d.data)) {
			cur = int(prev)
		} else {
			break
		}
	}
	if d.trailer == nil {
		return fail(StatusUnsupported, "missing trailer")
	}
	return nil
}

func (d *pdfDoc) parseXRefAt(offset int) (pdfDict, error) {
	p := pdfParser{data: d.data, pos: offset}
	if p.consume("xref") {
		for {
			if p.consume("trailer") {
				if v, err := p.parseValue(0); err == nil && asDict(v) != nil {
					return asDict(v), nil
				}
				return nil, fail(StatusUnsupported, "malformed trailer")
			}
			startObj, count, ok := p.readIntPair()
			if !ok || count < 0 || count > maxXRefEntries {
				return nil, fail(StatusUnsupported, "malformed xref subsection")
			}
			for i := int64(0); i < count; i++ {
				if len(d.xref) >= maxXRefEntries {
					return nil, fail(StatusLimitExceeded, "xref entry limit")
				}
				off, _, ok := p.readIntPair()
				p.skipWS()
				if !ok || p.pos >= len(d.data) {
					return nil, fail(StatusUnsupported, "truncated xref entry")
				}
				flag := d.data[p.pos]
				p.pos++
				if obj := int(startObj + i); flag == 'n' && d.xref[obj].typ == 0 {
					d.xref[obj] = xrefEntry{typ: 1, offset: int(off)}
				}
			}
		}
	}
	val, err := d.parseIndirectObjectAt(p.pos, -1)
	if err != nil {
		return nil, err
	}
	stm, ok := val.(pdfStream)
	if !ok || asName(stm.dict["Type"]) != "XRef" {
		return nil, fail(StatusUnsupported, "expected xref")
	}
	dec, err := d.decodeStream(stm)
	if err != nil {
		return nil, err
	}
	wArr, _ := stm.dict["W"].([]any)
	if len(wArr) != 3 {
		return nil, fail(StatusUnsupported, "invalid XRef /W")
	}
	var w [3]int
	for i := range 3 {
		wi, ok := asInt(wArr[i])
		if !ok || wi < 0 || wi > 8 {
			return nil, fail(StatusUnsupported, "invalid XRef /W width")
		}
		w[i] = int(wi)
	}
	rowSize := w[0] + w[1] + w[2]
	if rowSize <= 0 {
		return nil, fail(StatusUnsupported, "invalid XRef row size")
	}
	var idxPairs []int64
	if arr, ok := stm.dict["Index"].([]any); ok && len(arr)%2 == 0 {
		for _, it := range arr {
			n, _ := asInt(it)
			idxPairs = append(idxPairs, n)
		}
	} else {
		sz, _ := asInt(stm.dict["Size"])
		idxPairs = []int64{0, sz}
	}
	pos := 0
	readBE := func(n int) (v int64) {
		for range n {
			v, pos = (v<<8)|int64(dec[pos]), pos+1
		}
		return v
	}
	for i := 0; i+1 < len(idxPairs); i += 2 {
		startObj, count := idxPairs[i], idxPairs[i+1]
		if count < 0 || count > maxXRefEntries {
			return nil, fail(StatusUnsupported, "invalid XRef /Index")
		}
		for j := int64(0); j < count && pos+rowSize <= len(dec); j++ {
			if len(d.xref) >= maxXRefEntries {
				return nil, fail(StatusLimitExceeded, "xref entry limit")
			}
			typ := int64(1)
			if w[0] > 0 {
				typ = readBE(w[0])
			}
			f2, f3 := readBE(w[1]), readBE(w[2])
			if obj := int(startObj + j); d.xref[obj].typ == 0 && (typ == 1 || typ == 2) {
				d.xref[obj] = xrefEntry{int(typ), int(f2), int(f3)}
			}
		}
	}
	return stm.dict, nil
}

// --- Object resolution with cycle detection ---

func (d *pdfDoc) resolve(v any) (any, error) {
	ref, ok := v.(pdfRef)
	if !ok {
		return v, nil
	}
	objNum := int(ref)
	if d.resolving[objNum] {
		return nil, fail(StatusUnsupported, "cyclic indirect reference")
	}
	if cached, ok := d.objCache[objNum]; ok {
		return cached, nil
	}
	if d.resolveDepth >= maxResolveDepth {
		return nil, fail(StatusUnsupported, "indirect ref depth exceeded")
	}
	entry, ok := d.xref[objNum]
	if !ok {
		return nil, nil
	}
	d.resolving[objNum] = true
	d.resolveDepth++
	defer func() { delete(d.resolving, objNum); d.resolveDepth-- }()

	var (
		res any
		err error
	)
	if entry.typ == 1 {
		res, err = d.parseIndirectObjectAt(entry.offset, objNum)
	} else if entry.typ == 2 {
		res, err = d.resolveFromObjStm(entry.offset, objNum)
	}
	if err != nil {
		return nil, err
	}
	if _, isRef := res.(pdfRef); isRef {
		if res, err = d.resolve(res); err != nil {
			return nil, err
		}
	}
	d.objCache[objNum] = res
	return res, nil
}

func (d *pdfDoc) resolveDict(v any) (pdfDict, error) {
	if v == nil {
		return nil, nil
	}
	r, err := d.resolve(v)
	return asDict(r), err
}

func (d *pdfDoc) resolveFromObjStm(stmObjNum, targetObjNum int) (any, error) {
	if m, ok := d.objStmCache[stmObjNum]; ok {
		return m[targetObjNum], nil
	}
	stmVal, err := d.resolve(pdfRef(stmObjNum))
	if err != nil {
		return nil, err
	}
	stm, ok := stmVal.(pdfStream)
	if !ok {
		return nil, fail(StatusUnsupported, "ObjStm not a stream")
	}
	dec, err := d.decodeStream(stm)
	if err != nil {
		return nil, err
	}
	nVal, okN := asInt(stm.dict["N"])
	firstVal, okF := asInt(stm.dict["First"])
	if !okN || !okF || nVal < 0 || firstVal < 0 || firstVal > int64(len(dec)) || nVal > maxObjStmCount || nVal > int64(len(dec)/2) {
		return nil, fail(StatusUnsupported, "invalid ObjStm /N or /First")
	}
	hp, objs := pdfParser{data: dec}, make(map[int]any, int(nVal))
	for range int(nVal) {
		num, off, ok := hp.readIntPair()
		if !ok {
			break
		}
		if absOff := int(firstVal) + int(off); absOff >= int(firstVal) && absOff < len(dec) {
			op := pdfParser{data: dec, pos: absOff}
			if val, err := op.parseValue(0); err == nil {
				objs[int(num)] = val
			}
		}
	}
	d.objStmCache[stmObjNum] = objs
	return objs[targetObjNum], nil
}

func (d *pdfDoc) parseIndirectObjectAt(offset, ownerObjNum int) (any, error) {
	if offset < 0 || offset >= len(d.data) {
		return nil, fail(StatusUnsupported, "object offset out of range")
	}
	p := pdfParser{data: d.data, pos: offset}
	hdrObj, _, ok := p.readIntPair()
	if !ok || !p.consume("obj") {
		return nil, fail(StatusUnsupported, "malformed indirect object")
	}
	if hdrNum := int(hdrObj); hdrNum != ownerObjNum {
		if d.resolving[hdrNum] {
			return nil, fail(StatusUnsupported, "cyclic indirect object")
		}
		d.resolving[hdrNum] = true
		defer delete(d.resolving, hdrNum)
	}
	val, err := p.parseValue(0)
	if err != nil {
		return nil, fail(StatusUnsupported, fmt.Sprintf("malformed object: %v", err))
	}
	dict, isDict := val.(pdfDict)
	if !isDict || !p.consume("stream") {
		return val, nil
	}
	if p.pos < len(d.data) && d.data[p.pos] == '\r' {
		p.pos++
	}
	if p.pos < len(d.data) && d.data[p.pos] == '\n' {
		p.pos++
	}
	start, end := p.pos, -1
	if lenVal, ok := dict["Length"]; ok {
		resLen, err := d.resolve(lenVal)
		if err != nil {
			return nil, err
		}
		if l, ok := asInt(resLen); ok && l >= 0 && l <= int64(len(d.data)-start) {
			chk := start + int(l)
			for chk < len(d.data) && (d.data[chk] == '\r' || d.data[chk] == '\n' || d.data[chk] == ' ') {
				chk++
			}
			if bytes.HasPrefix(d.data[chk:], []byte("endstream")) {
				end = start + int(l)
			}
		}
	}
	if end < 0 {
		idx := bytes.Index(d.data[start:], []byte("endstream"))
		if idx < 0 {
			return nil, fail(StatusUnsupported, "truncated stream")
		}
		end = start + idx
		if end > start && d.data[end-1] == '\n' {
			end--
			if end > start && d.data[end-1] == '\r' {
				end--
			}
		}
	}
	return pdfStream{dict, d.data[start:end]}, nil
}

// --- Stream decoding & PNG predictor ---

func (d *pdfDoc) decodeStream(stm pdfStream) ([]byte, error) {
	var rawFilters []any
	if fv, ok := stm.dict["Filter"]; ok {
		rf, err := d.resolve(fv)
		if err != nil {
			return nil, err
		}
		if arr, ok := rf.([]any); ok {
			rawFilters = arr
		} else if rf != nil {
			rawFilters = []any{rf}
		}
	}
	cur := stm.raw
	for _, rf := range rawFilters {
		if err := d.checkWatchdog(); err != nil {
			return nil, err
		}
		rf, err := d.resolve(rf)
		if err != nil {
			return nil, err
		}
		switch flt := asName(rf); flt {
		case "":
		case "FlateDecode", "Fl":
			rem := MaxDecompressedBytes - d.decompressed
			if rem < 0 {
				return nil, fail(StatusLimitExceeded, "decompression limit")
			}
			zr, err := zlib.NewReader(bytes.NewReader(cur))
			if err != nil {
				return nil, fail(StatusUnsupported, fmt.Sprintf("invalid FlateDecode: %v", err))
			}
			out, rerr := io.ReadAll(io.LimitReader(zr, rem+1))
			_ = zr.Close()
			if int64(len(out)) > rem {
				return nil, fail(StatusLimitExceeded, "FlateDecode exceeded 64 MiB cap")
			}
			if rerr != nil {
				return nil, fail(StatusUnsupported, fmt.Sprintf("corrupt FlateDecode: %v", rerr))
			}
			d.decompressed += int64(len(out))
			cur = out
			dp, err := d.resolveDict(stm.dict["DecodeParms"])
			if err != nil {
				return nil, err
			}
			if pred, _ := asInt(dp["Predictor"]); pred >= 10 {
				cols, _ := asInt(dp["Columns"])
				if cols == 0 {
					cols = 1
				}
				if cols < 0 || cols > int64(len(cur)) {
					return nil, fail(StatusUnsupported, "invalid PNG /Columns")
				}
				if cur, err = applyPNGPredictor(cur, int(cols)); err != nil {
					return nil, err
				}
			}
		case "ASCIIHexDecode", "AHx":
			cur = decodeHexBytes(cur, true)
		default:
			return nil, fail(StatusUnsupported, "unsupported filter /"+flt)
		}
	}
	return cur, nil
}

func applyPNGPredictor(data []byte, cols int) ([]byte, error) {
	if len(data) == 0 || cols <= 0 || cols > len(data)-1 || len(data)%(cols+1) != 0 {
		return nil, fail(StatusUnsupported, "invalid PNG predictor data")
	}
	stride := cols + 1
	rows := len(data) / stride
	out, prev := make([]byte, rows*cols), make([]byte, cols)
	for r := range rows {
		f, row, dst := data[r*stride], data[r*stride+1:(r+1)*stride], out[r*cols:(r+1)*cols]
		for i := range cols {
			a, b, c := 0, int(prev[i]), 0
			if i > 0 {
				a, c = int(dst[i-1]), int(prev[i-1])
			}
			switch f {
			case 1:
				dst[i] = row[i] + byte(a)
			case 2:
				dst[i] = row[i] + byte(b)
			case 3:
				dst[i] = byte(int(row[i]) + (a+b)/2)
			case 4:
				p := a + b - c
				pa, pb, pc, pr := max(p-a, a-p), max(p-b, b-p), max(p-c, c-p), c
				if pa <= pb && pa <= pc {
					pr = a
				} else if pb <= pc {
					pr = b
				}
				dst[i] = row[i] + byte(pr)
			default:
				dst[i] = row[i]
			}
		}
		copy(prev, dst)
	}
	return out, nil
}

// --- Page tree & content stream interpreter ---

func (d *pdfDoc) collectPages(ref any, inh pdfDict, visited map[int]bool, out *[]pageNode) error {
	if err := d.checkWatchdog(); err != nil {
		return err
	}
	if r, ok := ref.(pdfRef); ok {
		if visited[int(r)] {
			return nil
		}
		visited[int(r)] = true
	}
	dict, err := d.resolveDict(ref)
	if err != nil {
		return err
	}
	if dict == nil {
		return fail(StatusUnsupported, "invalid page tree node")
	}
	res := inh
	if rd, err := d.resolveDict(dict["Resources"]); err != nil {
		return err
	} else if rd != nil {
		res = make(pdfDict, len(inh)+len(rd))
		maps.Copy(res, inh)
		maps.Copy(res, rd)
	}
	switch asName(dict["Type"]) {
	case "Pages":
		kv, err := d.resolve(dict["Kids"])
		if err != nil {
			return err
		}
		kids, ok := kv.([]any)
		if !ok {
			return fail(StatusUnsupported, "/Kids not an array")
		}
		for _, k := range kids {
			if err := d.collectPages(k, res, visited, out); err != nil {
				return err
			}
		}
	case "Page":
		*out = append(*out, pageNode{dict, res})
	}
	return nil
}

type pageExtractor struct {
	doc        *pdfDoc
	out        strings.Builder
	glyphs     int
	lostGlyphs int
	st         graphicsState
	tm, tlm    pdfMatrix
	cur        textCursor
}

func (d *pdfDoc) extractPage(pageNum int, pn pageNode) (PageText, error) {
	pe := &pageExtractor{doc: d, st: graphicsState{ctm: identityMatrix, scale: 1}, tm: identityMatrix, tlm: identityMatrix}
	cv, err := d.resolve(pn.dict["Contents"])
	if err != nil {
		return PageText{}, err
	}
	if cv == nil {
		return PageText{Page: pageNum, Status: StatusNoText}, nil
	}
	items, ok := cv.([]any)
	if !ok {
		items = []any{cv}
	}
	var streams [][]byte
	var totalStreamBytes int64
	for _, it := range items {
		if it, err = d.resolve(it); err != nil {
			return PageText{}, err
		}
		if stm, ok := it.(pdfStream); ok {
			b, err := d.decodeStream(stm)
			if err != nil {
				return PageText{}, err
			}
			totalStreamBytes += int64(len(b)) + 1
			if pe.doc.processedBytes+totalStreamBytes > MaxDecompressedBytes {
				return PageText{}, fail(StatusLimitExceeded, "page content streams exceeded 64 MiB cap")
			}
			streams = append(streams, b)
		}
	}
	if err := pe.execStream(bytes.Join(streams, []byte("\n")), pn.res, 0); err != nil {
		return PageText{}, err
	}
	var lines []string
	for _, ln := range strings.Split(pe.out.String(), "\n") {
		// Neighboring marks say no more than one.
		for strings.Contains(ln, "\uFFFD\uFFFD") {
			ln = strings.ReplaceAll(ln, "\uFFFD\uFFFD", "\uFFFD")
		}
		if ln = strings.Join(strings.Fields(ln), " "); ln != "" {
			lines = append(lines, ln)
		}
	}
	text, status := strings.Join(lines, "\n"), StatusOK
	if pe.lostGlyphs > 0 {
		status = StatusGlyphLoss
	} else if text == "" {
		status = StatusNoText
	}
	return PageText{Page: pageNum, Text: text, Status: status, Glyphs: pe.glyphs, Lost: pe.lostGlyphs}, nil
}

func (pe *pageExtractor) ensureNL() {
	if s := pe.out.String(); len(s) > 0 && s[len(s)-1] != '\n' {
		pe.out.WriteByte('\n')
	}
}

func (pe *pageExtractor) execStream(stream []byte, res pdfDict, depth int) error {
	if depth > MaxFormXObjectDepth {
		return nil
	}
	pe.doc.processedBytes += int64(len(stream))
	if pe.doc.processedBytes > MaxDecompressedBytes {
		return fail(StatusLimitExceeded, "processed stream bytes exceeded 64 MiB")
	}
	if err := pe.doc.checkWatchdog(); err != nil {
		return err
	}
	fonts, err := pe.loadFonts(res)
	if err != nil {
		return err
	}
	xobjects, err := pe.doc.resolveDict(res["XObject"])
	if err != nil {
		return err
	}

	var stack []graphicsState
	var ops []any
	p := pdfParser{data: stream}

	for tok := 0; ; tok++ {
		if tok&0xFF == 0 {
			if err := pe.doc.checkWatchdog(); err != nil {
				return err
			}
		}
		p.skipWS()
		if p.pos >= len(stream) {
			break
		}
		ch := stream[p.pos]
		if ch == '/' || ch == '(' || ch == '<' || ch == '[' || ch == '+' || ch == '-' || ch == '.' || (ch >= '0' && ch <= '9') {
			val, err := p.parseValue(0)
			if err != nil {
				p.pos++
				continue
			}
			if len(ops) >= maxOperands {
				return fail(StatusLimitExceeded, "operand stack limit")
			}
			ops = append(ops, val)
			continue
		}
		word := p.readWord()
		if word == "" {
			p.pos++
			continue
		}
		switch word {
		case "true", "false", "null":
			if len(ops) >= maxOperands {
				return fail(StatusLimitExceeded, "operand stack limit")
			}
			ops = append(ops, nil)
			continue
		case "q":
			if len(stack) >= maxFontStack {
				return fail(StatusLimitExceeded, "graphics state stack limit")
			}
			stack = append(stack, pe.st)
		case "Q":
			if n := len(stack); n > 0 {
				pe.st, stack = stack[n-1], stack[:n-1]
			}
		case "cm":
			if m, ok := matrixFrom(ops); ok {
				pe.st.ctm = m.mul(pe.st.ctm)
			}
		case "BT":
			pe.tm, pe.tlm, pe.cur.moved = identityMatrix, identityMatrix, true
		case "ET":
			pe.cur.moved = true
		case "Tm":
			pe.cur.moved = true
			if m, ok := matrixFrom(ops); ok {
				pe.tm, pe.tlm = m, m
			} else {
				pe.cur.known = false
			}
		case "T*":
			pe.cur.moved = true
			pe.nextLine(0, -pe.st.leading)
		case "Tf":
			if len(ops) >= 2 {
				pe.st.font = fonts[asName(ops[len(ops)-2])]
				pe.st.size, _ = asFloat(ops[len(ops)-1])
			}
		case "Tc", "Tw", "Tz", "TL", "Ts":
			if len(ops) >= 1 {
				if v, ok := asFloat(ops[len(ops)-1]); ok {
					switch word {
					case "Tc":
						pe.st.charSpace = v
					case "Tw":
						pe.st.wordSpace = v
					case "Tz":
						pe.st.scale = v / 100
					case "TL":
						pe.st.leading = v
					case "Ts":
						pe.st.rise = v
					}
				}
			}
		case "Td", "TD":
			if len(ops) >= 2 {
				tx, okX := asFloat(ops[len(ops)-2])
				ty, okY := asFloat(ops[len(ops)-1])
				if okX && okY {
					if word == "TD" {
						pe.st.leading = -ty
					}
					// Without glyph widths only a vertical move is a safe break.
					pe.cur.moved = pe.cur.moved || ty != 0
					pe.nextLine(tx, ty)
				}
			}
		case "Tj", "'", `"`:
			if word != "Tj" {
				if n := len(ops); word == `"` && n >= 3 {
					pe.st.wordSpace, _ = asFloat(ops[n-3])
					pe.st.charSpace, _ = asFloat(ops[n-2])
				}
				pe.cur.moved = true
				pe.nextLine(0, -pe.st.leading)
			}
			if len(ops) >= 1 {
				if raw, ok := ops[len(ops)-1].([]byte); ok {
					if err := pe.showText(raw); err != nil {
						return err
					}
				}
			}
		case "TJ":
			if len(ops) >= 1 {
				if arr, ok := ops[len(ops)-1].([]any); ok {
					for _, el := range arr {
						if raw, ok := el.([]byte); ok {
							if err := pe.showText(raw); err != nil {
								return err
							}
						} else if adj, ok := asFloat(el); ok {
							pe.kern(adj)
						}
					}
				}
			}
		case "Do":
			if len(ops) >= 1 && xobjects != nil {
				if err := pe.execForm(xobjects[asName(ops[len(ops)-1])], res, depth); err != nil {
					return err
				}
			}
		}
		ops = ops[:0]
	}
	return nil
}

func (pe *pageExtractor) execForm(xRef any, res pdfDict, depth int) error {
	if xRef == nil {
		return nil
	}
	xv, err := pe.doc.resolve(xRef)
	if err != nil {
		return err
	}
	stm, ok := xv.(pdfStream)
	if !ok || asName(stm.dict["Subtype"]) != "Form" {
		return nil
	}
	pe.doc.formInvokes++
	if pe.doc.formInvokes > maxFormInvokes {
		return fail(StatusLimitExceeded, "Form XObject invocation limit")
	}
	fb, err := pe.doc.decodeStream(stm)
	if err != nil {
		return err
	}
	fRes := res
	if fr, err := pe.doc.resolveDict(stm.dict["Resources"]); err != nil {
		return err
	} else if fr != nil {
		fRes = make(pdfDict, len(res)+len(fr))
		maps.Copy(fRes, res)
		maps.Copy(fRes, fr)
	}
	mv, err := pe.doc.resolve(stm.dict["Matrix"])
	if err != nil {
		return err
	}
	saved, savedTm, savedTlm := pe.st, pe.tm, pe.tlm
	if arr, ok := mv.([]any); ok {
		if m, ok := matrixFrom(arr); ok {
			pe.st.ctm = m.mul(pe.st.ctm)
		}
	}
	pe.ensureNL()
	if err := pe.execStream(fb, fRes, depth+1); err != nil {
		return err
	}
	pe.ensureNL()
	pe.st, pe.tm, pe.tlm = saved, savedTm, savedTlm
	return nil
}
