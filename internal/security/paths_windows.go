//go:build windows

package security

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// evalSymlinksPlatform resolves symlinks, Windows NTFS directory junctions
// (IO_REPARSE_TAG_MOUNT_POINT), and 8.3 short paths using GetFinalPathNameByHandleW.
// Go 1.23+ (winsymlink=1) stopped resolving NTFS junctions in filepath.EvalSymlinks,
// so using the Windows kernel handle resolver keeps SafeJoin and ResolveRoot airtight.
func evalSymlinksPlatform(p string) (string, error) {
	in, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return "", &os.PathError{Op: "eval", Path: p, Err: err}
	}
	h, err := windows.CreateFile(
		in,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return "", &os.PathError{Op: "eval", Path: p, Err: os.ErrNotExist}
		}
		return "", &os.PathError{Op: "eval", Path: p, Err: err}
	}
	defer windows.CloseHandle(h)

	buf := make([]uint16, max(len(p)+64, 260))
	for {
		// flags=0 is FILE_NAME_NORMALIZED | VOLUME_NAME_DOS.
		n, gerr := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
		if gerr != nil {
			return "", &os.PathError{Op: "eval", Path: p, Err: gerr}
		}
		if n == 0 {
			return "", &os.PathError{Op: "eval", Path: p, Err: errors.New("empty final path")}
		}
		if int(n) < len(buf) {
			resolved := windows.UTF16ToString(buf[:n])
			switch {
			case strings.HasPrefix(resolved, `\\?\UNC\`):
				resolved = `\\` + resolved[len(`\\?\UNC\`):]
			case strings.HasPrefix(resolved, `\\?\`):
				resolved = resolved[len(`\\?\`):]
			}
			return filepath.Clean(resolved), nil
		}
		buf = make([]uint16, n+1)
	}
}
