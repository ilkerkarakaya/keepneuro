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

func TestTransientSharingDuringTestCleanup(t *testing.T) {
	if !transientCleanup(&os.PathError{Op: "remove", Path: "open.tmp", Err: syscall.Errno(32)}) {
		t.Error("sharing violation should be retried during Windows teardown")
	}
	if !transientCleanup(&os.PathError{Op: "remove", Path: "bin/kn.exe", Err: syscall.Errno(5)}) {
		t.Error("an executable that has just exited should be retried")
	}
	if transientCleanup(&os.PathError{Op: "remove", Path: "index.sqlite3", Err: syscall.Errno(5)}) {
		t.Error("must not retry access denied for data files")
	}
	if transientCleanup(&os.PathError{Op: "remove", Path: "blocked", Err: os.ErrPermission}) {
		t.Error("must not retry generic permission errors")
	}
}
