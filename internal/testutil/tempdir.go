// Package testutil contains helpers for isolated integration tests.
package testutil

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TempDir is t.TempDir with a bounded Windows-only cleanup for test trees.
// Go retries sharing violations, but Windows can also report DIR_NOT_EMPTY
// just after the final file disappears, and a virus scanner can hold a program
// for a moment after it ran. Never retry a product operation.
func TempDir(t testing.TB) string {
	t.Helper()
	dir := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Cleanup(func() {
			start := time.Now()
			err := os.RemoveAll(dir)
			if err == nil {
				return
			}
			retries := 0
			for _, delay := range []time.Duration{10, 25, 50, 100, 200, 400, 800, 1600} {
				if !transientCleanup(err) {
					break
				}
				retries++
				time.Sleep(delay * time.Millisecond)
				err = os.RemoveAll(dir)
				if err == nil {
					break
				}
			}
			if retries > 0 {
				t.Logf("Windows TempDir cleanup retries=%d elapsed=%v", retries, time.Since(start))
			}
			if err != nil {
				t.Errorf("TempDir cleanup: %v", err)
			}
		})
	}
	return dir
}

// Only invoked on Windows, after the test has finished. A mapped executable
// or a recently closed SQLite handle may briefly block removal. Still fail
// the test if the handle outlives our bounded retries.
func transientCleanup(err error) bool {
	const sharingViolation = syscall.Errno(32)
	const accessDenied = syscall.Errno(5) // also reported for an executable that has just exited
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		return false
	}
	return transientEmptyDir(err) || errors.Is(pathErr.Err, sharingViolation) ||
		(pathErr.Err == accessDenied && strings.EqualFold(filepath.Ext(pathErr.Path), ".exe"))
}

func transientEmptyDir(err error) bool {
	const dirNotEmpty = syscall.Errno(145) // Windows ERROR_DIR_NOT_EMPTY
	var pathErr *os.PathError
	if !errors.Is(err, dirNotEmpty) || !errors.As(err, &pathErr) {
		return false
	}
	entries, readErr := os.ReadDir(pathErr.Path)
	return errors.Is(readErr, os.ErrNotExist) || (readErr == nil && len(entries) == 0)
}
