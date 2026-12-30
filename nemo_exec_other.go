//go:build !unix

package nemo

import "os/exec"

func configureShellCommand(cmd *exec.Cmd) {}
