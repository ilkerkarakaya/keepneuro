//go:build windows

package workspace

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

const openRegularReadFlags = os.O_RDONLY

func expandLongPath(p string) (string, error) {
	in, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return "", fmt.Errorf("encode path: %w", err)
	}
	buf := make([]uint16, max(len(p)+64, 260))
	for {
		n, err := windows.GetLongPathName(in, &buf[0], uint32(len(buf)))
		if err != nil {
			return "", fmt.Errorf("GetLongPathName(%q): %w", p, err)
		}
		if n == 0 {
			return "", fmt.Errorf("GetLongPathName(%q): empty result", p)
		}
		if int(n) < len(buf) {
			return windows.UTF16ToString(buf[:n]), nil
		}
		buf = make([]uint16, n+1)
	}
}

// finalPathByHandle resolves the exact canonical long pathname directly from an open
// kernel file HANDLE (eliminating pathname TOCTOU when checking Windows 8.3 aliases).
func finalPathByHandle(f *os.File) (string, error) {
	if f == nil {
		return "", fmt.Errorf("nil file handle")
	}
	h := windows.Handle(f.Fd())
	buf := make([]uint16, 260)
	// Win32 flags: FILE_NAME_NORMALIZED (0x0) | VOLUME_NAME_DOS (0x0)
	const fileNameNormalizedDOS = 0x0
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), fileNameNormalizedDOS)
		if err != nil {
			return "", fmt.Errorf("GetFinalPathNameByHandle: %w", err)
		}
		if n == 0 {
			return "", fmt.Errorf("GetFinalPathNameByHandle: empty result")
		}
		if int(n) < len(buf) {
			s := windows.UTF16ToString(buf[:n])
			if strings.HasPrefix(s, `\\?\UNC\`) {
				s = `\\` + s[len(`\\?\UNC\`):]
			} else if strings.HasPrefix(s, `\\?\`) {
				s = s[len(`\\?\`):]
			}
			return s, nil
		}
		buf = make([]uint16, n+1)
	}
}

func sameDevice(_, _ os.FileInfo) bool {
	return true
}
