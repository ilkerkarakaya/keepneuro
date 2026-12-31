package index

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// backgroundEnv marks the process tree of a background sync.
const backgroundEnv = "KEEPNEURO_BACKGROUND"

// SpawnBackgroundSync launches a detached, short-lived "<binaryPath> sync --bg --root <projectRoot>"
// process and immediately releases it so hooks exit in milliseconds without waiting.
//
// A background sync never starts another one. A test program never starts any:
// it would ignore the arguments, run all of its tests again and multiply.
func SpawnBackgroundSync(binaryPath, projectRoot string) error {
	cmd, err := buildBackgroundSyncCmd(binaryPath, projectRoot)
	if err != nil {
		return err
	}
	if os.Getenv(backgroundEnv) != "" || flag.Lookup("test.v") != nil {
		return nil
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
	cmd.Env = append(os.Environ(), backgroundEnv+"=1")
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	configureDetachedProcess(cmd)
	return cmd, nil
}
