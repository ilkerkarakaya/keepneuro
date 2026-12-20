package extract

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
)

const (
	maxDOCXEntries       = 2048
	maxDOCXHeaderFooters = 16
)

func extractDOCX(relPath string, data []byte) (fe FileExtract, retErr error) {
	fe = FileExtract{RelPath: relPath, Kind: "docx", Status: StatusUnsupported}
	defer func() {
		if r := recover(); r != nil {
			fe.Status, retErr = StatusUnsupported, fail(StatusUnsupported, fmt.Sprintf("docx panic: %v", r))
		}
	}()
	if int64(len(data)) > MaxDecompressedBytes {
		fe.Status = StatusLimitExceeded
		return fe, fail(StatusLimitExceeded, "docx exceeds 64 MiB limit")
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return fe, fail(StatusUnsupported, fmt.Sprintf("invalid docx zip: %v", err))
	}
	if len(zr.File) > maxDOCXEntries {
		fe.Status = StatusLimitExceeded
		return fe, fail(StatusLimitExceeded, "docx zip entry limit exceeded")
	}
	var docFile *zip.File
	var extras []*zip.File
	for _, f := range zr.File {
		if f.Name == "word/document.xml" {
			docFile = f
		} else if (strings.HasPrefix(f.Name, "word/header") || strings.HasPrefix(f.Name, "word/footer")) && strings.HasSuffix(f.Name, ".xml") {
			extras = append(extras, f)
		}
	}
	if docFile == nil {
		return fe, fail(StatusUnsupported, "docx missing word/document.xml")
	}
	sort.Slice(extras, func(i, j int) bool { return extras[i].Name < extras[j].Name })
	if len(extras) > maxDOCXHeaderFooters {
		extras = extras[:maxDOCXHeaderFooters]
	}

	remaining := int64(MaxDecompressedBytes)
	docXML, err := readZipBounded(docFile, &remaining)
	if err != nil {
		fe.Status = DocumentStatus(nil, err)
		return fe, err
	}
	paraIdx := 0
	if err := parseDOCXDocument(docXML, relPath, &fe, &paraIdx); err != nil {
		fe.Status = DocumentStatus(nil, err)
		return fe, err
	}
	for _, ef := range extras {
		xmlBytes, err := readZipBounded(ef, &remaining)
		if err != nil {
			fe.Status = DocumentStatus(nil, err)
			return fe, err
		}
		var tmp FileExtract
		if parseDOCXDocument(xmlBytes, relPath, &tmp, &paraIdx) == nil {
			label := "Header"
			if strings.HasPrefix(ef.Name, "word/footer") {
				label = "Footer"
			}
			for _, p := range tmp.Passages {
				p.HeadingPath = sanitizeTextBlock(firstNonEmpty(p.HeadingPath, label))
				fe.Passages = append(fe.Passages, p)
			}
		}
	}
	fe.Status = StatusOK
	if len(fe.Passages) == 0 && len(fe.Claims) == 0 {
		fe.Status = StatusNoText
	}
	return fe, nil
}

// ExtractDOCXParagraphRange extracts the exact sanitized text of 1-based paragraph indices
// [lineStart..lineEnd] from word/document.xml using the same paragraph/table-row numbering as extractDOCX.
// Returns an error if lineStart/lineEnd are out of bounds for the document.
func ExtractDOCXParagraphRange(data []byte, lineStart, lineEnd int) (string, error) {
	if lineStart < 1 || lineEnd < lineStart {
		return "", fmt.Errorf("invalid DOCX paragraph range L%d-L%d", lineStart, lineEnd)
	}
	if int64(len(data)) > MaxDecompressedBytes {
		return "", fail(StatusLimitExceeded, "docx exceeds 64 MiB limit")
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fail(StatusUnsupported, fmt.Sprintf("invalid docx zip: %v", err))
	}
	if len(zr.File) > maxDOCXEntries {
		return "", fail(StatusLimitExceeded, "docx zip entry limit exceeded")
	}
	var docFile *zip.File
	var extras []*zip.File
	for _, f := range zr.File {
		if f.Name == "word/document.xml" {
			docFile = f
		} else if (strings.HasPrefix(f.Name, "word/header") || strings.HasPrefix(f.Name, "word/footer")) && strings.HasSuffix(f.Name, ".xml") {
			extras = append(extras, f)
		}
	}
	if docFile == nil {
		return "", fail(StatusUnsupported, "docx missing word/document.xml")
	}
	sort.Slice(extras, func(i, j int) bool { return extras[i].Name < extras[j].Name })
	if len(extras) > maxDOCXHeaderFooters {
		extras = extras[:maxDOCXHeaderFooters]
	}
	remaining := int64(MaxDecompressedBytes)
	paraIdx := 0
	var selected []string
	scanPart := func(zf *zip.File) error {
		xmlBytes, rerr := readZipBounded(zf, &remaining)
		if rerr != nil {
			return rerr
		}
		dec := xml.NewDecoder(bytes.NewReader(xmlBytes))
		for {
			tok, err := dec.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				return fail(StatusUnsupported, fmt.Sprintf("docx xml: %v", err))
			}
			se, ok := tok.(xml.StartElement)
			if !ok {
				continue
			}
			switch se.Name.Local {
			case "p":
				text, _, err := readDOCXParagraph(dec)
				if err != nil {
					return err
				}
				paraIdx++
				if text != "" && paraIdx >= lineStart && paraIdx <= lineEnd {
					selected = append(selected, sanitizeTextBlock(text))
				}
			case "tbl":
				rows, err := readDOCXTable(dec)
				if err != nil {
					return err
				}
				var headers []string
				for rIdx, cells := range rows {
					paraIdx++
					if rIdx == 0 {
						headers = cells
						if paraIdx >= lineStart && paraIdx <= lineEnd {
							selected = append(selected, sanitizeTextBlock("| "+strings.Join(sanitizeTableCells(nil, cells), " | ")+" |"))
						}
						continue
					}
					safe := sanitizeTableCells(headers, cells)
					if paraIdx >= lineStart && paraIdx <= lineEnd {
						selected = append(selected, sanitizeTextBlock("| "+strings.Join(safe, " | ")+" |"))
					}
				}
			}
		}
		return nil
	}
	if err := scanPart(docFile); err != nil {
		return "", err
	}
	for _, ef := range extras {
		if err := scanPart(ef); err != nil {
			return "", err
		}
	}
	if lineEnd > paraIdx {
		return "", fmt.Errorf("DOCX paragraph range L%d-L%d out of bounds (1..%d)", lineStart, lineEnd, paraIdx)
	}
	if len(selected) == 0 {
		return "", fmt.Errorf("DOCX paragraph range L%d-L%d contains no extractable text", lineStart, lineEnd)
	}
	return strings.Join(selected, "\n"), nil
}

func readZipBounded(f *zip.File, remaining *int64) ([]byte, error) {
	if f.UncompressedSize64 > uint64(*remaining) {
		return nil, fail(StatusLimitExceeded, "docx uncompressed size exceeds 64 MiB limit")
	}
	rc, err := f.Open()
	if err != nil {
		return nil, fail(StatusUnsupported, fmt.Sprintf("open %s: %v", f.Name, err))
	}
	defer rc.Close()
	buf, err := io.ReadAll(io.LimitReader(rc, *remaining+1))
	if err != nil {
		return nil, fail(StatusUnsupported, fmt.Sprintf("read %s: %v", f.Name, err))
	}
	if int64(len(buf)) > *remaining {
		return nil, fail(StatusLimitExceeded, "docx decompressed payload exceeds 64 MiB limit")
	}
	*remaining -= int64(len(buf))
	return buf, nil
}

func parseDOCXDocument(xmlBytes []byte, relPath string, fe *FileExtract, paraCounter *int) error {
	dec := xml.NewDecoder(bytes.NewReader(xmlBytes))
	var stack []headingEntry
	var cur []string
	curStart, curEnd, curLen := 0, 0, 0

	flush := func() {
		if len(cur) > 0 {
			text := sanitizeTextBlock(strings.Join(cur, "\n"))
			fe.Passages = append(fe.Passages, Passage{HeadingPath: joinHeadingStack(stack), Text: text, LineStart: curStart, LineEnd: curEnd})
			cur, curStart, curEnd, curLen = nil, 0, 0, 0
		}
	}
	addPara := func(idx int, text string) {
		if curLen > 0 && curLen+len(text)+1 > targetPassageChars {
			flush()
		}
		if curStart == 0 {
			curStart = idx
		}
		cur, curEnd, curLen = append(cur, text), idx, curLen+len(text)+1
	}

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fail(StatusUnsupported, fmt.Sprintf("docx xml: %v", err))
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "p":
			text, lvl, err := readDOCXParagraph(dec)
			if err != nil {
				return err
			}
			*paraCounter++
			if text == "" {
				continue
			}
			if lvl > 0 {
				flush()
				stack = pushHeading(stack, lvl, sanitizeTextBlock(text))
			}
			addPara(*paraCounter, text)
		case "tbl":
			rows, err := readDOCXTable(dec)
			if err != nil {
				return err
			}
			leaf := fileStem(relPath)
			if len(stack) > 0 {
				leaf = stack[len(stack)-1].title
			}
			var headers []string
			for rIdx, cells := range rows {
				*paraCounter++
				if rIdx == 0 {
					headers = cells
					addPara(*paraCounter, "| "+strings.Join(sanitizeTableCells(nil, cells), " | ")+" |")
					continue
				}
				safe := sanitizeTableCells(headers, cells)
				addPara(*paraCounter, "| "+strings.Join(safe, " | ")+" |")
				fe.Claims = append(fe.Claims, emitTableClaims(headers, cells, *paraCounter, leaf, joinHeadingStack(stack), relPath)...)
			}
		}
	}
	flush()
	return nil
}

func readDOCXParagraph(dec *xml.Decoder) (string, int, error) {
	var b strings.Builder
	lvl := 0
	for depth := 1; depth > 0; {
		tok, err := dec.Token()
		if err != nil {
			return "", 0, fail(StatusUnsupported, fmt.Sprintf("docx paragraph xml: %v", err))
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			switch t.Name.Local {
			case "pStyle":
				for _, a := range t.Attr {
					if a.Name.Local == "val" {
						if l := parseDOCXHeadingLevel(a.Value); l > 0 {
							lvl = l
						}
					}
				}
			case "tab":
				b.WriteByte('\t')
			case "br", "cr":
				b.WriteByte('\n')
			case "t":
				var txt string
				if err := dec.DecodeElement(&txt, &t); err != nil {
					return "", 0, fail(StatusUnsupported, fmt.Sprintf("docx text xml: %v", err))
				}
				b.WriteString(txt)
				depth--
			}
		case xml.EndElement:
			depth--
		}
	}
	return strings.TrimSpace(b.String()), lvl, nil
}

func readDOCXTable(dec *xml.Decoder) ([][]string, error) {
	var rows [][]string
	var curRow, curCell []string
	inRow, inCell := false, false
	tblDepth := 1
	for tblDepth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return nil, fail(StatusUnsupported, fmt.Sprintf("docx table xml: %v", err))
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "tbl":
				tblDepth++
			case "tr":
				if tblDepth == 1 {
					inRow, curRow = true, nil
				}
			case "tc":
				if tblDepth == 1 {
					inCell, curCell = true, nil
				}
			case "p":
				if inCell {
					txt, _, err := readDOCXParagraph(dec)
					if err != nil {
						return nil, err
					}
					if txt != "" {
						curCell = append(curCell, txt)
					}
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "tbl":
				tblDepth--
			case "tc":
				if tblDepth == 1 && inCell {
					curRow, inCell = append(curRow, strings.TrimSpace(strings.Join(curCell, " "))), false
				}
			case "tr":
				if tblDepth == 1 && inRow {
					if len(curRow) > 0 {
						rows = append(rows, curRow)
					}
					inRow = false
				}
			}
		}
	}
	return rows, nil
}

func parseDOCXHeadingLevel(val string) int {
	low := strings.ToLower(strings.TrimSpace(val))
	if low == "title" {
		return 1
	}
	if strings.HasPrefix(low, "heading") {
		if n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(low, "heading"))); err == nil && n >= 1 && n <= 6 {
			return n
		}
	}
	return 0
}
