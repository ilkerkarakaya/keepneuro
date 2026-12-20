package workspace

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
)

// EvidenceVerifyStatus distinguishes verified freshness, actual content drift, and read/safety failures.
type EvidenceVerifyStatus int

const (
	EvidenceUnreadable EvidenceVerifyStatus = iota
	EvidenceMatch
	EvidenceDrift
)

var knownBinaryEvidenceExts = map[string]bool{
	".pdf": true, ".docx": true, ".zip": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".mp4": true,
	".exe": true, ".dll": true, ".so": true, ".dylib": true,
	".sqlite": true, ".sqlite3": true, ".db": true,
}

// IsKnownBinaryEvidencePath reports whether relPath has an extension that must always
// be hashed as raw bytes without CRLF normalization (even if no NUL byte appears in the first 8 KiB).
func IsKnownBinaryEvidencePath(relPath string) bool {
	ext := strings.ToLower(path.Ext(strings.ReplaceAll(strings.TrimSpace(relPath), `\`, "/")))
	return knownBinaryEvidenceExts[ext]
}

// HashEvidenceReader computes both the raw SHA-256 and, for text files, the canonical LF-normalized
// SHA-256 (CRLF -> LF only) in a single streaming pass bounded by maxBytes.
// Binary files (known binary extension or NUL byte in the first 8 KiB) always return canonicalSHA == rawSHA.
func HashEvidenceReader(relPath string, r io.Reader, maxBytes int64) (canonicalSHA, rawSHA string, isBinary bool, err error) {
	isBinary = IsKnownBinaryEvidencePath(relPath)
	rawH := sha256.New()
	lfH := sha256.New()
	buf := make([]byte, 32*1024)
	var lfScratch []byte
	var total int64
	pendingCR := false

	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			prevTotal := total
			total += int64(n)
			if maxBytes > 0 && total > maxBytes {
				return "", "", isBinary, fmt.Errorf("evidence file %q exceeds %d-byte limit", relPath, maxBytes)
			}
			_, _ = rawH.Write(chunk)
			if !isBinary && prevTotal < 8192 {
				inspect := chunk
				if rem := int(8192 - prevTotal); rem < len(inspect) {
					inspect = inspect[:rem]
				}
				if bytes.IndexByte(inspect, 0) >= 0 {
					isBinary = true
				}
			}
			if !isBinary {
				if !pendingCR && bytes.IndexByte(chunk, '\r') < 0 {
					_, _ = lfH.Write(chunk)
				} else {
					lfScratch = lfScratch[:0]
					for _, b := range chunk {
						if pendingCR {
							if b == '\n' {
								lfScratch = append(lfScratch, '\n')
								pendingCR = false
								continue
							}
							lfScratch = append(lfScratch, '\r')
							pendingCR = false
						}
						if b == '\r' {
							pendingCR = true
							continue
						}
						lfScratch = append(lfScratch, b)
					}
					if len(lfScratch) > 0 {
						_, _ = lfH.Write(lfScratch)
					}
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", "", isBinary, rerr
		}
	}
	if !isBinary && pendingCR {
		_, _ = lfH.Write([]byte{'\r'})
	}
	rawHex := hex.EncodeToString(rawH.Sum(nil))
	if isBinary {
		return rawHex, rawHex, true, nil
	}
	return hex.EncodeToString(lfH.Sum(nil)), rawHex, false, nil
}

// HashEvidenceBytes hashes an in-memory buffer with the exact same canonical LF/binary rules as HashEvidenceReader.
func HashEvidenceBytes(relPath string, data []byte) (canonicalSHA, rawSHA string, isBinary bool) {
	c, r, bin, _ := HashEvidenceReader(relPath, bytes.NewReader(data), int64(len(data))+1)
	return c, r, bin
}

// HashEvidenceFile safely opens relPath under root via step-by-step os.Root directory handles
// (rejecting parent or leaf symlinks, non-regular files, and oversized files) and computes its
// canonical LF and raw SHA-256 digests in a single pass.
func HashEvidenceFile(root *os.Root, relPath string, maxBytes int64) (canonicalSHA, rawSHA string, isBinary bool, err error) {
	if root == nil {
		return "", "", false, fmt.Errorf("invalid evidence path %q", relPath)
	}
	return HashEvidenceFileWithMatcher(root, root.Name(), relPath, maxBytes, nil)
}

// HashEvidenceFileWithMatcher opens relPath strictly through root with full FD-bound symlink,
// ignore, and Windows 8.3 handle-path checks, then computes canonical LF and raw SHA-256 digests.
func HashEvidenceFileWithMatcher(root *os.Root, canonRoot, relPath string, maxBytes int64, matcher *IgnoreMatcher) (canonicalSHA, rawSHA string, isBinary bool, err error) {
	if root == nil || strings.TrimSpace(relPath) == "" || strings.ContainsRune(relPath, 0) {
		return "", "", false, fmt.Errorf("invalid evidence path %q", relPath)
	}
	if strings.TrimSpace(canonRoot) == "" {
		canonRoot = root.Name()
	}
	exactRel, f, _, err := OpenNonIgnoredRegularFile(root, canonRoot, relPath, maxBytes, matcher)
	if err != nil {
		return "", "", false, err
	}
	defer f.Close()
	return HashEvidenceReader(exactRel, f, maxBytes)
}

// VerifyEvidenceFile verifies relPath against expectedSHA, distinguishing unreadable/unsafe files
// from genuine content drift. For text files, both raw SHA-256 (backward compatible with same-checkout
// legacy pins) and canonical LF SHA-256 (cross-OS CRLF/LF compatible) are accepted.
func VerifyEvidenceFile(root *os.Root, relPath, expectedSHA string, maxBytes int64) EvidenceVerifyStatus {
	if root == nil {
		return EvidenceUnreadable
	}
	return VerifyEvidenceFileWithMatcher(root, root.Name(), relPath, expectedSHA, maxBytes, nil)
}

// VerifyEvidenceFileWithMatcher verifies relPath against expectedSHA while enforcing active ignore
// rules and Windows 8.3 canonical handle expansion on the exact open file handle.
func VerifyEvidenceFileWithMatcher(root *os.Root, canonRoot, relPath, expectedSHA string, maxBytes int64, matcher *IgnoreMatcher) EvidenceVerifyStatus {
	st, _ := VerifyEvidenceFileDetailed(root, canonRoot, relPath, expectedSHA, maxBytes, matcher)
	return st
}

// VerifyEvidenceFileDetailed verifies relPath against expectedSHA while also returning the underlying
// open/read error (such as ErrFileTooLarge or ErrIgnoredPath) when status is EvidenceUnreadable.
func VerifyEvidenceFileDetailed(root *os.Root, canonRoot, relPath, expectedSHA string, maxBytes int64, matcher *IgnoreMatcher) (EvidenceVerifyStatus, error) {
	expected := strings.ToLower(strings.TrimSpace(expectedSHA))
	if root == nil || expected == "" || strings.ContainsRune(relPath, 0) {
		return EvidenceUnreadable, fmt.Errorf("invalid evidence verification arguments for %q", relPath)
	}
	canonical, raw, isBin, err := HashEvidenceFileWithMatcher(root, canonRoot, relPath, maxBytes, matcher)
	if err != nil {
		return EvidenceUnreadable, err
	}
	if raw == expected || (!isBin && canonical == expected) {
		return EvidenceMatch, nil
	}
	return EvidenceDrift, nil
}
