//go:build !windows

package workspace

import "os/exec"

func hideConsole(*exec.Cmd) {}
