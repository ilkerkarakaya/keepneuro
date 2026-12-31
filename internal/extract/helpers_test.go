package extract

import (
	"fmt"
	"io"
	"os"
)

// Shorter call forms used only by the tests of this package.

// ExtractFile opens absPath, verifies it is a regular file within size bounds, reads bounded bytes, and routes by extension.
func ExtractFile(absPath, relPath string) (FileExtract, error) {
	if relPath == "" {
		relPath = absPath
	}
	kind, limit, err := kindAndLimit(relPath)
	if err != nil {
		return FileExtract{RelPath: relPath, Kind: "unsupported", Status: StatusUnsupported}, err
	}
	f, err := os.Open(absPath)
	if err != nil {
		return FileExtract{RelPath: relPath, Kind: kind, Status: StatusUnsupported}, fail(StatusUnsupported, fmt.Sprintf("open: %v", err))
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return FileExtract{RelPath: relPath, Kind: kind, Status: StatusUnsupported}, fail(StatusUnsupported, fmt.Sprintf("stat: %v", err))
	}
	if !fi.Mode().IsRegular() {
		return FileExtract{RelPath: relPath, Kind: kind, Status: StatusUnsupported}, fail(StatusUnsupported, "not a regular file")
	}
	if fi.Size() > limit {
		return FileExtract{RelPath: relPath, Kind: kind, Status: StatusLimitExceeded}, fail(StatusLimitExceeded, "file size limit exceeded")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return FileExtract{RelPath: relPath, Kind: kind, Status: StatusUnsupported}, fail(StatusUnsupported, fmt.Sprintf("read: %v", err))
	}
	if int64(len(data)) > limit {
		return FileExtract{RelPath: relPath, Kind: kind, Status: StatusLimitExceeded}, fail(StatusLimitExceeded, "file size limit exceeded")
	}
	return ExtractBytes(relPath, data)
}

// ExtractPDF stats and reads path (bounded to 64 MiB), then extracts per-page text.
func ExtractPDF(path string) ([]PageText, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fail(StatusUnsupported, fmt.Sprintf("stat: %v", err))
	}
	if fi.Size() > MaxDecompressedBytes {
		return nil, fail(StatusLimitExceeded, "PDF file exceeds 64 MiB limit")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fail(StatusUnsupported, fmt.Sprintf("read: %v", err))
	}
	return ExtractPDFBytes(data)
}
