//go:build !windows

package workspace

import (
	"os"
	"syscall"
)

// openRegularReadFlags uses O_NONBLOCK on POSIX so opening a path swapped to a FIFO
// (named pipe with no writer) between Lstat and Open returns immediately instead of hanging.
const openRegularReadFlags = os.O_RDONLY | syscall.O_NONBLOCK

func expandLongPath(p string) (string, error) {
	return p, nil
}

func finalPathByHandle(_ *os.File) (string, error) {
	return "", nil
}

func sameDevice(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return false
	}
	sa, ok1 := a.Sys().(*syscall.Stat_t)
	sb, ok2 := b.Sys().(*syscall.Stat_t)
	return ok1 && ok2 && sa.Dev == sb.Dev
}
