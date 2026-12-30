package workspace

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

type chunkedEOFReader struct {
	data      []byte
	pos       int
	chunkSize int
	eofWithN  bool
}

func (r *chunkedEOFReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := r.chunkSize
	if n > len(p) {
		n = len(p)
	}
	if r.pos+n > len(r.data) {
		n = len(r.data) - r.pos
	}
	copy(p, r.data[r.pos:r.pos+n])
	r.pos += n
	if r.pos >= len(r.data) && r.eofWithN {
		return n, io.EOF
	}
	return n, nil
}

func TestHashEvidenceReaderCRLFEdgeCases(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"plain_lf", "line1\nline2\n", "line1\nline2\n"},
		{"crlf", "line1\r\nline2\r\n", "line1\nline2\n"},
		{"trailing_cr_eof", "line1\r\nend\r", "line1\nend\r"},
		{"double_cr_lf", "a\r\r\nb\r\r\n", "a\r\nb\r\n"},
		{"standalone_cr", "a\rb\rc", "a\rb\rc"},
		{"mixed_endings", "a\r\nb\nc\rd\r\r\n\r", "a\nb\nc\rd\r\n\r"},
	}

	for _, tc := range cases {
		wantSum := sha256.Sum256([]byte(tc.want))
		wantCanon := hex.EncodeToString(wantSum[:])
		rawSum := sha256.Sum256([]byte(tc.raw))
		wantRaw := hex.EncodeToString(rawSum[:])

		for _, chunkSize := range []int{1, 2, 3, 5, 32 * 1024} {
			for _, eofWithN := range []bool{false, true} {
				rd := &chunkedEOFReader{data: []byte(tc.raw), chunkSize: chunkSize, eofWithN: eofWithN}
				canon, raw, isBin, err := HashEvidenceReader("src/main.go", rd, 1024*1024)
				if err != nil {
					t.Fatalf("%s (chunk=%d eofWithN=%v): unexpected err: %v", tc.name, chunkSize, eofWithN, err)
				}
				if isBin {
					t.Fatalf("%s: expected text file, got binary", tc.name)
				}
				if canon != wantCanon || raw != wantRaw {
					t.Fatalf("%s (chunk=%d eofWithN=%v): canon=%s want=%s | raw=%s want=%s",
						tc.name, chunkSize, eofWithN, canon, wantCanon, raw, wantRaw)
				}
			}
		}
	}
}

func TestHashEvidenceReaderBinaryAndSizeLimit(t *testing.T) {
	// NUL-free PDF must still stay raw (never CRLF-normalized).
	pdfBytes := []byte("%PDF-1.4\r\n1 0 obj\r\n<<>>\r\nendobj\r\n")
	rawSum := sha256.Sum256(pdfBytes)
	wantRaw := hex.EncodeToString(rawSum[:])
	canon, raw, isBin, err := HashEvidenceReader("specs/system.pdf", bytes.NewReader(pdfBytes), 1024)
	if err != nil || !isBin || canon != wantRaw || raw != wantRaw {
		t.Fatalf("expected NUL-free PDF to remain raw binary: canon=%s raw=%s isBin=%v err=%v", canon, raw, isBin, err)
	}

	// NUL byte inside first 8 KiB marks generic file binary.
	binBytes := []byte("abc\x00def\r\nghi")
	binSum := sha256.Sum256(binBytes)
	wantBin := hex.EncodeToString(binSum[:])
	canon, raw, isBin, err = HashEvidenceReader("data/blob.txt", bytes.NewReader(binBytes), 1024)
	if err != nil || !isBin || canon != wantBin || raw != wantBin {
		t.Fatalf("expected NUL-containing file binary: canon=%s raw=%s isBin=%v err=%v", canon, raw, isBin, err)
	}

	// Exceeding maxBytes fails closed.
	big := strings.Repeat("a", 65)
	if _, _, _, err := HashEvidenceReader("src/a.go", strings.NewReader(big), 64); err == nil {
		t.Fatalf("expected error when stream exceeds maxBytes")
	}
}

func TestVerifyEvidenceFileThreeStatesAndCrossOS(t *testing.T) {
	dir := testutil.TempDir(t)
	lfContent := "package app\nconst Timeout = 30\n"
	crlfContent := "package app\r\nconst Timeout = 30\r\n"
	lfSHA, _, _ := HashEvidenceBytes("app.go", []byte(lfContent))
	_, crlfRawSHA, _ := HashEvidenceBytes("app.go", []byte(crlfContent))

	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte(crlfContent), 0o644); err != nil {
		t.Fatal(err)
	}
	rh, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer rh.Close()

	// Canonical LF pin matches CRLF checkout.
	if got := VerifyEvidenceFile(rh, "app.go", lfSHA, 4096); got != EvidenceMatch {
		t.Fatalf("expected canonical LF pin to match CRLF file, got %v", got)
	}
	// Legacy same-checkout raw CRLF pin still matches.
	if got := VerifyEvidenceFile(rh, "app.go", crlfRawSHA, 4096); got != EvidenceMatch {
		t.Fatalf("expected legacy raw CRLF pin to match CRLF file, got %v", got)
	}
	// Missing file returns EvidenceUnreadable (never EvidenceDrift).
	if got := VerifyEvidenceFile(rh, "missing.go", lfSHA, 4096); got != EvidenceUnreadable {
		t.Fatalf("expected missing file to return EvidenceUnreadable, got %v", got)
	}
	// Oversized file returns EvidenceUnreadable (never EvidenceDrift).
	if got := VerifyEvidenceFile(rh, "app.go", lfSHA, 8); got != EvidenceUnreadable {
		t.Fatalf("expected oversized file to return EvidenceUnreadable, got %v", got)
	}
	// Actual content change returns EvidenceDrift.
	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("package app\r\nconst Timeout = 60\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := VerifyEvidenceFile(rh, "app.go", lfSHA, 4096); got != EvidenceDrift {
		t.Fatalf("expected modified content to return EvidenceDrift, got %v", got)
	}
}
