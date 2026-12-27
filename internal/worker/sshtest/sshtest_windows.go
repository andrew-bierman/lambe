//go:build windows

package sshtest

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

func prepareSession(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
	}
}
