package workspace

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

var (
	cloudEnvMu         sync.RWMutex
	cloudGetenvFn      = os.Getenv
	cloudUserHomeDirFn = os.UserHomeDir
)

func getCloudEnvFuncs() (func(string) string, func() (string, error)) {
	cloudEnvMu.RLock()
	genv, home := cloudGetenvFn, cloudUserHomeDirFn
	cloudEnvMu.RUnlock()
	return genv, home
}

// SetCloudEnvForTest overrides env and home lookups for deterministic cloud-sync detection tests.
func SetCloudEnvForTest(getenv func(string) string, home func() (string, error)) func() {
	cloudEnvMu.Lock()
	prevEnv, prevHome := cloudGetenvFn, cloudUserHomeDirFn
	if getenv != nil {
		cloudGetenvFn = getenv
	}
	if home != nil {
		cloudUserHomeDirFn = home
	}
	cloudEnvMu.Unlock()
	return func() {
		cloudEnvMu.Lock()
		cloudGetenvFn, cloudUserHomeDirFn = prevEnv, prevHome
		cloudEnvMu.Unlock()
	}
}

// DetectExternalStorageReason inspects canonRoot and returns a non-empty reason token
// ("onedrive", "dropbox", "icloud", "google_drive", "cloud_files", "network_share") when
// placing SQLite WAL files inside canonRoot is unsafe (cloud-synced folders or network mounts).
// Returns "" when local in-repo storage (.brain/.local/) is safe.
func DetectExternalStorageReason(canonRoot string) string {
	clean := filepath.Clean(strings.TrimSpace(canonRoot))
	if clean == "" || clean == "." {
		return ""
	}
	if reason := detectPlatformExternalStorageReason(clean); reason != "" {
		return reason
	}
	if isInsideDropboxRoot(clean) {
		return "dropbox"
	}
	return ""
}

func isInsideDropboxRoot(clean string) bool {
	getenvFn, homeFn := getCloudEnvFuncs()
	var infoPaths []string
	if runtime.GOOS == "windows" {
		for _, envName := range []string{"APPDATA", "LOCALAPPDATA"} {
			if base := strings.TrimSpace(getenvFn(envName)); base != "" {
				infoPaths = append(infoPaths, filepath.Join(base, "Dropbox", "info.json"))
			}
		}
	} else if home, err := homeFn(); err == nil && strings.TrimSpace(home) != "" {
		infoPaths = append(infoPaths, filepath.Join(home, ".dropbox", "info.json"))
	}
	for _, p := range infoPaths {
		raw, err := os.ReadFile(p)
		if err != nil || len(raw) == 0 || len(raw) > 256<<10 {
			continue
		}
		var parsed map[string]struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(raw, &parsed) != nil {
			continue
		}
		for _, acct := range parsed {
			dp := strings.TrimSpace(acct.Path)
			if dp == "" {
				continue
			}
			if resolved, rerr := ResolveRoot(dp); rerr == nil {
				dp = resolved
			}
			if isWithinPath(dp, clean) {
				return true
			}
		}
	}
	return false
}

// IsVolumeAccessible reports whether the storage volume or mount hosting targetPath is
// currently reachable (so offline USB drives, unmounted /Volumes, or disconnected UNC
// network shares are never mistaken for deleted projects during pruning).
func IsVolumeAccessible(targetPath string) bool {
	clean := filepath.Clean(strings.TrimSpace(targetPath))
	if clean == "" || clean == "." {
		return false
	}
	if runtime.GOOS == "windows" {
		vol := filepath.VolumeName(clean)
		if vol == "" {
			return false
		}
		if strings.HasPrefix(vol, `\\`) {
			// Never auto-prune UNC network shares that might simply be offline.
			return false
		}
		fi, err := os.Stat(vol + `\`)
		return err == nil && fi.IsDir()
	}
	// On macOS/Linux, guard removable and external mount prefixes: if targetPath lives
	// under /Volumes/<mount>, /mnt/<mount>, /media/<user>/<mount>, or /run/media/<user>/<mount>,
	// require the mount point itself to exist and be non-empty before treating targetPath as absent.
	slash := filepath.ToSlash(clean)
	parts := strings.Split(strings.TrimPrefix(slash, "/"), "/")
	var mountPoint string
	switch {
	case runtime.GOOS == "darwin" && len(parts) >= 2 && parts[0] == "Volumes":
		mountPoint = "/" + parts[0] + "/" + parts[1]
	case len(parts) >= 2 && parts[0] == "mnt":
		mountPoint = "/" + parts[0] + "/" + parts[1]
	case len(parts) >= 3 && parts[0] == "media":
		mountPoint = "/" + parts[0] + "/" + parts[1] + "/" + parts[2]
	case len(parts) >= 4 && parts[0] == "run" && parts[1] == "media":
		mountPoint = "/" + parts[0] + "/" + parts[1] + "/" + parts[2] + "/" + parts[3]
	}
	if mountPoint != "" {
		fi, err := os.Stat(mountPoint)
		if err != nil || !fi.IsDir() {
			return false
		}
		ents, rerr := os.ReadDir(mountPoint)
		if rerr != nil || len(ents) == 0 {
			return false
		}
	}
	return true
}

// parseLinuxMountInfoReason parses /proc/self/mountinfo lines using longest-prefix mountpoint
// matching to identify network shares and cloud FUSE mounts cleanly across all Linux layouts.
func parseLinuxMountInfoReason(mountInfo, cleanPath string) string {
	normTarget := filepath.ToSlash(filepath.Clean(cleanPath))
	bestLen := -1
	bestFS := ""
	for _, line := range strings.Split(mountInfo, "\n") {
		if line == "" {
			continue
		}
		sep := strings.Index(line, " - ")
		if sep < 0 {
			continue
		}
		left := strings.Fields(line[:sep])
		right := strings.Fields(line[sep+3:])
		if len(left) < 5 || len(right) < 1 {
			continue
		}
		mp := unescapeLinuxMountPath(left[4])
		fsType := strings.ToLower(strings.TrimSpace(right[0]))
		if mp == "" {
			continue
		}
		if mp != "/" {
			if normTarget != mp && !strings.HasPrefix(normTarget, mp+"/") {
				continue
			}
		} else if !strings.HasPrefix(normTarget, "/") {
			continue
		}
		if len(mp) > bestLen {
			bestLen = len(mp)
			bestFS = fsType
		}
	}
	switch bestFS {
	case "nfs", "nfs4", "cifs", "smb3", "smbfs", "9p", "afs", "davfs", "glusterfs", "ceph",
		"lustre", "gpfs", "virtiofs",
		"fuse.sshfs", "fuse.gvfsd-fuse", "fuse.smbnetfs":
		return "network_share"
	case "fuse.rclone", "fuse.gdrive", "fuse.google-drive-ocamlfuse", "fuse.onedrive",
		"fuse.s3fs", "fuse.gcsfuse", "fuse.blobfuse", "fuse.blobfuse2", "fuse.ossfs", "fuse.cosfs":
		return "cloud_files"
	default:
		return ""
	}
}

func unescapeLinuxMountPath(raw string) string {
	s := raw
	if strings.ContainsRune(s, '\\') {
		r := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
		s = r.Replace(s)
	}
	s = strings.ReplaceAll(s, `\`, "/")
	if !strings.HasPrefix(s, "/") {
		return ""
	}
	if len(s) > 1 {
		s = strings.TrimRight(s, "/")
	}
	return s
}
