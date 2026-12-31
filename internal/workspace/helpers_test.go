package workspace

import (
	"os"
	"time"
)

// Shorter call forms used only by the tests of this package.

// VerifyEvidenceFile verifies relPath against expectedSHA, distinguishing unreadable/unsafe files
// from genuine content drift. For text files, both raw SHA-256 (backward compatible with same-checkout
// legacy pins) and canonical LF SHA-256 (cross-OS CRLF/LF compatible) are accepted.
func VerifyEvidenceFile(root *os.Root, relPath, expectedSHA string, maxBytes int64) EvidenceVerifyStatus {
	if root == nil {
		return EvidenceUnreadable
	}
	return VerifyEvidenceFileWithMatcher(root, root.Name(), relPath, expectedSHA, maxBytes, nil)
}

func acquireLockWithAge(lockPath string, timeout, staleAge time.Duration) (func(), error) {
	fl, err := acquireManagedLockWithAge(lockPath, timeout, staleAge)
	if err != nil {
		return nil, err
	}
	return fl.Release, nil
}
