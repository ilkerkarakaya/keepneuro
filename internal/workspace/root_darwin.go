//go:build darwin

package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Apple XNU <sys/unistd.h> permanent ABI constant _PC_CASE_SENSITIVE = 11.
// pathconf returns 1 on case-sensitive volumes (e.g. Case-Sensitive APFS) and 0 on case-insensitive volumes.
const darwinPCCaseSensitive = 11

func darwinPathconfCaseInsensitive(dir string) (bool, bool) {
	cur := filepath.Clean(dir)
	for i := 0; i < 32; i++ {
		fi, lerr := os.Lstat(cur)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) || errors.Is(lerr, unix.ENOTDIR) {
				parent := filepath.Dir(cur)
				if parent == cur {
					return false, false
				}
				cur = parent
				continue
			}
			return false, false
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return false, false
		}
		val, err := unix.Pathconf(cur, darwinPCCaseSensitive)
		if err != nil {
			return false, false
		}
		if val == 0 {
			return true, true
		}
		if val == 1 {
			return false, true
		}
		return false, false
	}
	return false, false
}

// darwinCanonicalFDPath resolves the exact canonical on-disk path (including true APFS casing)
// directly from an already-open file descriptor via macOS F_GETPATH (zero pathname TOCTOU).
func darwinCanonicalFDPath(f *os.File) (string, error) {
	if f == nil {
		return "", errors.New("nil file handle")
	}
	var buf [unix.PathMax]byte
	_, _, errno := unix.Syscall(unix.SYS_FCNTL, f.Fd(), unix.F_GETPATH, uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return "", errno
	}
	return unix.ByteSliceToString(buf[:]), nil
}
