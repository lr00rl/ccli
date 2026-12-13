//go:build !windows

package cli

import (
	"os/exec"
	"syscall"
)

func detachCmd(cmd *exec.Cmd) {
	// A session of its own: closing the terminal does not stop the read.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func execReplace(bin string, argv, env []string) error {
	return syscall.Exec(bin, argv, env)
}
