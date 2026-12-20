//go:build !windows

package workspace

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// FileIdentity returns a stable OS-level filesystem identity string ("unix:<dev>:<ino>")
// using pure os.Lstat without opening or closing a file descriptor, so POSIX advisory
// locks held by SQLite in the same process are never disturbed.
func FileIdentity(path string) (string, error) {
	if path == "" {
		return "", errors.New("empty path for file identity")
	}
	lfi, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: %q", ErrSymlinkPath, path)
	}
	st, ok := lfi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return "", fmt.Errorf("unsupported stat metadata for %q", path)
	}
	return fmt.Sprintf("unix:%d:%d", uint64(st.Dev), uint64(st.Ino)), nil
}

// regularFileIdentity stats path once via os.Lstat, rejects symlinks and non-regular files,
// and returns its OS FileIdentity and byte size without opening any file descriptor.
func regularFileIdentity(path string) (id string, size int64, exists bool, err error) {
	if path == "" {
		return "", 0, false, errors.New("empty path for file identity")
	}
	lfi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return "", 0, true, fmt.Errorf("%w: symlink rejected", ErrUntrustedState)
	}
	if !lfi.Mode().IsRegular() {
		return "", 0, true, fmt.Errorf("%w: non-regular sqlite path", ErrUntrustedState)
	}
	st, ok := lfi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return "", 0, true, fmt.Errorf("unsupported stat metadata for %q", path)
	}
	return fmt.Sprintf("unix:%d:%d", uint64(st.Dev), uint64(st.Ino)), lfi.Size(), true, nil
}
