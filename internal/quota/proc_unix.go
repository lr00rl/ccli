//go:build !windows

package quota

import (
	"os/exec"
	"syscall"
)

func isolateGroup(cmd *exec.Cmd) {
	// Its own process group, so a timeout or a kill ends whatever the tool
	// started as well.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killGroup kills the tool and everything in its process group. It is only
// called while the tool is running, so its group id cannot have been reused.
func killGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
