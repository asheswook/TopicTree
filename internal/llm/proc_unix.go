//go:build unix

package llm

import (
	"os/exec"
	"syscall"
)

// killGroup starts cmd in a process group of its own and makes cancellation
// kill the whole group, so a CLI's child processes die with it.
func killGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
