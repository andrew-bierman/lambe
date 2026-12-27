//go:build unix

package sshtest

import (
	"os/exec"
	"syscall"
)

func prepareSession(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
