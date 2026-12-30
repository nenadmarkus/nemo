//go:build unix

package nemo

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// configureShellCommand places the child shell in its own process group so
// cancelling or timing out the context kills the whole subtree (not just sh)
// and caps WaitDelay so orphaned pipe holders cannot hang cmd.Run().
func configureShellCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		return nil
	}
	cmd.WaitDelay = 200 * time.Millisecond
}
