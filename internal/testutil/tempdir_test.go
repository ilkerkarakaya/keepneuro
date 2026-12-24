package testutil

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestTransientEmptyDir(t *testing.T) {
	dir := t.TempDir()
	err := &os.PathError{Op: "unlinkat", Path: dir, Err: syscall.Errno(145)}
	if !transientEmptyDir(err) {
		t.Fatal("missed an empty directory")
	}
	if transientEmptyDir(&os.PathError{Path: dir, Err: os.ErrPermission}) {
		t.Fatal("retried permission error")
	}
	if e := os.WriteFile(filepath.Join(dir, "live"), []byte("active"), 0600); e != nil {
		t.Fatal(e)
	}
	if transientEmptyDir(err) {
		t.Fatal("retried a nonempty directory")
	}
}
