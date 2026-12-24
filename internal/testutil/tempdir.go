// Package testutil contains helpers for isolated integration tests.
package testutil

import (
	"errors"
	"os"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// TempDir is t.TempDir with a bounded Windows-only cleanup for test trees.
// Go retries sharing violations, but Windows can also report DIR_NOT_EMPTY
// just after the final file disappears. Never retry a product operation.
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
			for _, delay := range []time.Duration{10, 25, 50, 100, 200} {
				if !transientEmptyDir(err) {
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

func transientEmptyDir(err error) bool {
	const dirNotEmpty = syscall.Errno(145) // Windows ERROR_DIR_NOT_EMPTY
	var pathErr *os.PathError
	if !errors.Is(err, dirNotEmpty) || !errors.As(err, &pathErr) {
		return false
	}
	entries, readErr := os.ReadDir(pathErr.Path)
	return errors.Is(readErr, os.ErrNotExist) || (readErr == nil && len(entries) == 0)
}
