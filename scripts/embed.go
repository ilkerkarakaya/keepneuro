// Package scripts holds the official installers, so that kn update runs the
// same checked steps as a new installation.
package scripts

import _ "embed"

//go:embed install.ps1
var InstallPS1 []byte

//go:embed install.sh
var InstallSh []byte
