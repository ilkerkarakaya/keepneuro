//go:build !windows

package security

import "path/filepath"

func evalSymlinksPlatform(p string) (string, error) {
	return filepath.EvalSymlinks(p)
}
