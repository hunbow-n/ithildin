//go:build !darwin

package agents

import (
	"errors"
	"os"
	"os/exec"
)

func startPTY(*exec.Cmd) (*os.File, error) {
	return nil, errors.New("typing into a session needs macOS")
}
