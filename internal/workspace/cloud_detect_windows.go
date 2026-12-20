//go:build windows

package workspace

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

const (
	winDriveRemote                 = 4 // DRIVE_REMOTE
	winFileAttrPinned              = 0x00080000
	winFileAttrUnpinned            = 0x00100000
	winFileAttrRecallOnOpen        = 0x00040000
	winFileAttrRecallOnDataAccess  = 0x00400000
	winCloudFilesAttrMask          = winFileAttrPinned | winFileAttrUnpinned | winFileAttrRecallOnOpen | winFileAttrRecallOnDataAccess
)

func detectPlatformExternalStorageReason(clean string) string {
	// 1. Network UNC shares or mapped network drives (DRIVE_REMOTE).
	vol := filepath.VolumeName(clean)
	if strings.HasPrefix(vol, `\\`) || strings.HasPrefix(clean, `\\`) {
		return "network_share"
	}
	if vol != "" {
		if rootPtr, err := windows.UTF16PtrFromString(vol + `\`); err == nil {
			if windows.GetDriveType(rootPtr) == winDriveRemote {
				return "network_share"
			}
		}
	}
	// 2. OneDrive environment roots (consumer + commercial).
	getenvFn, _ := getCloudEnvFuncs()
	for _, envKey := range []string{"OneDrive", "OneDriveCommercial", "OneDriveConsumer"} {
		od := strings.TrimSpace(getenvFn(envKey))
		if od == "" {
			continue
		}
		if resolved, err := ResolveRoot(od); err == nil {
			od = resolved
		}
		if isWithinPath(od, clean) {
			return "onedrive"
		}
	}
	// 3. Windows Cloud Files API attributes on canonRoot or its existing ancestors
	// (catches OneDrive, iCloud Drive for Windows, Google Drive desktop, Box Drive).
	cur := clean
	for depth := 0; depth < 16; depth++ {
		if p16, err := windows.UTF16PtrFromString(cur); err == nil {
			if attrs, aerr := windows.GetFileAttributes(p16); aerr == nil {
				if attrs&winCloudFilesAttrMask != 0 {
					return "cloud_files"
				}
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	// 4. Common Windows iCloud Drive / Google Drive path segments under user profile.
	if home, err := cloudUserHomeDirFn(); err == nil && strings.TrimSpace(home) != "" {
		for _, spec := range []struct {
			rel    string
			reason string
		}{
			{"OneDrive", "onedrive"},
			{"iCloudDrive", "icloud"},
			{"Google Drive", "google_drive"},
		} {
			cand := filepath.Join(home, spec.rel)
			if _, serr := os.Stat(cand); serr == nil {
				if resolved, rerr := ResolveRoot(cand); rerr == nil {
					cand = resolved
				}
				if isWithinPath(cand, clean) {
					return spec.reason
				}
			}
		}
	}
	return ""
}
