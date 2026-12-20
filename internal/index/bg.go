package index

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// SpawnBackgroundSync launches a detached, short-lived "<binaryPath> sync --bg --root <projectRoot>"
// process and immediately releases it so hooks exit in milliseconds without waiting.
func SpawnBackgroundSync(binaryPath, projectRoot string) error {
	cmd, err := buildBackgroundSyncCmd(binaryPath, projectRoot)
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start background sync: %w", err)
	}
	if err := cmd.Process.Release(); err != nil {
		return fmt.Errorf("release background sync process: %w", err)
	}
	return nil
}

func buildBackgroundSyncCmd(binaryPath, projectRoot string) (*exec.Cmd, error) {
	bin := strings.TrimSpace(binaryPath)
	root := strings.TrimSpace(projectRoot)
	if bin == "" || strings.ContainsRune(bin, 0) {
		return nil, errors.New("binaryPath must be a non-empty valid path")
	}
	if root == "" || strings.ContainsRune(root, 0) {
		return nil, errors.New("projectRoot must be a non-empty valid path")
	}
	cmd := exec.Command(bin, "sync", "--bg", "--root", root)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	configureDetachedProcess(cmd)
	return cmd, nil
}
