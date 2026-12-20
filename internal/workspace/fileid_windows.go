//go:build windows

package workspace

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	winFileIdInfoClass             = 18 // FileIdInfo in FILE_INFO_BY_HANDLE_CLASS
	winFileAttrReparsePoint        = 0x0400
	winFileFlagOpenReparsePoint    = 0x00200000
	winFileFlagBackupSemantics     = 0x02000000
)

type winFileIDInfo struct {
	VolumeSerialNumber uint64
	FileID             [16]byte
}

// FileIdentity returns a stable OS-level filesystem identity string for path (regular file
// or directory) WITHOUT following symlinks/junctions or disturbing SQLite file locks.
// Uses a single CreateFile(FILE_READ_ATTRIBUTES | FILE_FLAG_OPEN_REPARSE_POINT) handle and
// Windows 128-bit FileIdInfo (NTFS + ReFS) with fallback to GetFileInformationByHandle.
func FileIdentity(path string) (string, error) {
	if path == "" {
		return "", errors.New("empty path for file identity")
	}
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", fmt.Errorf("encode path: %w", err)
	}
	h, err := windows.CreateFile(
		p16,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		winFileFlagBackupSemantics|winFileFlagOpenReparsePoint,
		0,
	)
	if err != nil {
		return "", &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer windows.CloseHandle(h)

	var byHandle windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &byHandle); err != nil {
		return "", fmt.Errorf("GetFileInformationByHandle(%q): %w", path, err)
	}
	if byHandle.FileAttributes&winFileAttrReparsePoint != 0 {
		return "", fmt.Errorf("%w: reparse point rejected at %q", ErrSymlinkPath, path)
	}

	var idInfo winFileIDInfo
	if err := windows.GetFileInformationByHandleEx(
		h,
		winFileIdInfoClass,
		(*byte)(unsafe.Pointer(&idInfo)),
		uint32(unsafe.Sizeof(idInfo)),
	); err == nil {
		return fmt.Sprintf("win128:%016x:%s", idInfo.VolumeSerialNumber, hex.EncodeToString(idInfo.FileID[:])), nil
	}
	return fmt.Sprintf("win64:%08x:%08x:%08x", byHandle.VolumeSerialNumber, byHandle.FileIndexHigh, byHandle.FileIndexLow), nil
}

// regularFileIdentity opens path once without following symlinks/reparse points, verifies it is
// a regular disk file, and returns its OS FileIdentity and byte size in a single kernel round-trip.
func regularFileIdentity(path string) (id string, size int64, exists bool, err error) {
	if path == "" {
		return "", 0, false, errors.New("empty path for file identity")
	}
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", 0, false, fmt.Errorf("encode path: %w", err)
	}
	h, err := windows.CreateFile(
		p16,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		winFileFlagBackupSemantics|winFileFlagOpenReparsePoint,
		0,
	)
	if err != nil {
		pe := &os.PathError{Op: "open", Path: path, Err: err}
		if errors.Is(pe, os.ErrNotExist) {
			return "", 0, false, nil
		}
		return "", 0, false, pe
	}
	defer windows.CloseHandle(h)

	var byHandle windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &byHandle); err != nil {
		return "", 0, true, fmt.Errorf("GetFileInformationByHandle(%q): %w", path, err)
	}
	if byHandle.FileAttributes&winFileAttrReparsePoint != 0 {
		return "", 0, true, fmt.Errorf("%w: symlink rejected", ErrUntrustedState)
	}
	if byHandle.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return "", 0, true, fmt.Errorf("%w: non-regular sqlite path", ErrUntrustedState)
	}
	if ft, fterr := windows.GetFileType(h); fterr != nil || ft != windows.FILE_TYPE_DISK {
		return "", 0, true, fmt.Errorf("%w: non-regular sqlite path", ErrUntrustedState)
	}
	sz := int64(uint64(byHandle.FileSizeHigh)<<32 | uint64(byHandle.FileSizeLow))
	var idInfo winFileIDInfo
	if err := windows.GetFileInformationByHandleEx(
		h,
		winFileIdInfoClass,
		(*byte)(unsafe.Pointer(&idInfo)),
		uint32(unsafe.Sizeof(idInfo)),
	); err == nil {
		return fmt.Sprintf("win128:%016x:%s", idInfo.VolumeSerialNumber, hex.EncodeToString(idInfo.FileID[:])), sz, true, nil
	}
	return fmt.Sprintf("win64:%08x:%08x:%08x", byHandle.VolumeSerialNumber, byHandle.FileIndexHigh, byHandle.FileIndexLow), sz, true, nil
}
