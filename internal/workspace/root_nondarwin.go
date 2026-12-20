//go:build !darwin

package workspace

import "os"

func darwinPathconfCaseInsensitive(_ string) (bool, bool) {
	return false, false
}

func darwinCanonicalFDPath(_ *os.File) (string, error) {
	return "", nil
}
