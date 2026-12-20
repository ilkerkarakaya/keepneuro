//go:build !windows

package workspace

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func detectPlatformExternalStorageReason(clean string) string {
	getenvFn, homeFn := getCloudEnvFuncs()
	slash := filepath.ToSlash(clean)
	// Honor explicit OneDrive env roots consistently across platforms when configured.
	for _, envKey := range []string{"OneDrive", "OneDriveCommercial", "OneDriveConsumer"} {
		if root := strings.TrimSpace(getenvFn(envKey)); root != "" {
			if resolved, err := ResolveRoot(root); err == nil {
				root = resolved
			}
			if isWithinPath(root, clean) {
				return "onedrive"
			}
		}
	}
	if home, err := homeFn(); err == nil && strings.TrimSpace(home) != "" {
		homeClean := filepath.Clean(home)
		if resolved, rerr := ResolveRoot(homeClean); rerr == nil {
			homeClean = resolved
		}
		if runtime.GOOS == "darwin" {
			cloudStorage := filepath.Join(homeClean, "Library", "CloudStorage")
			if isWithinPath(cloudStorage, clean) {
				low := strings.ToLower(slash)
				switch {
				case strings.Contains(low, "onedrive"):
					return "onedrive"
				case strings.Contains(low, "dropbox"):
					return "dropbox"
				case strings.Contains(low, "googledrive"):
					return "google_drive"
				default:
					return "cloud_files"
				}
			}
			mobileDocs := filepath.Join(homeClean, "Library", "Mobile Documents")
			if isWithinPath(mobileDocs, clean) {
				return "icloud"
			}
		}
		// Linux/macOS common OneDrive / Google Drive folders under $HOME.
		for _, spec := range []struct {
			rel    string
			reason string
		}{
			{"OneDrive", "onedrive"},
			{"Google Drive", "google_drive"},
		} {
			if isWithinPath(filepath.Join(homeClean, spec.rel), clean) {
				return spec.reason
			}
		}
	}
	// Linux real mountinfo network/cloud FUSE detection + GVFS/autofs path hints.
	if runtime.GOOS == "linux" {
		if reason := detectLinuxMountInfoReason(clean); reason != "" {
			return reason
		}
		if strings.Contains(slash, "/gvfs/") || strings.HasPrefix(slash, "/net/") {
			return "network_share"
		}
	}
	return ""
}

// detectLinuxMountInfoReason inspects /proc/self/mountinfo (longest-prefix mountpoint match)
// to detect network or cloud-FUSE filesystems (NFS, CIFS/SMB, sshfs, rclone, gdrive, s3fs, gcsfuse, etc.).
func detectLinuxMountInfoReason(cleanPath string) string {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil || len(data) == 0 {
		return ""
	}
	return parseLinuxMountInfoReason(string(data), cleanPath)
}
