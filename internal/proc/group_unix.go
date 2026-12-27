// SPDX-License-Identifier: GPL-3.0-or-later

//go:build unix

package proc

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// PrepareGroup configures cmd to start in its own process group so signals
// and cancellation reach the child and every descendant it spawns.
func PrepareGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// AttachGroup binds a newly started child to platform process-tree tracking.
// On Unix, Setpgid already groups descendants by pgid, so cleanup is a no-op.
func AttachGroup(_ *exec.Cmd) func() {
	return func() {}
}

// Kill sends sig to every process in the process group identified by pgid.
// The negative pid form is what makes this a group-wide signal.
func Kill(pgid int, sig syscall.Signal) error {
	return syscall.Kill(-pgid, sig)
}

// KillProcess sends sig to a single process rather than a whole process group.
func KillProcess(pid int, sig syscall.Signal) error {
	return syscall.Kill(pid, sig)
}

// GroupAlive reports whether any process still exists in the process group.
// Zombies still count until reaped, so callers must reap the direct child
// before using this to assert a group is gone.
func GroupAlive(pgid int) bool {
	return syscall.Kill(-pgid, 0) == nil
}

// ProcessAlive reports whether a single process still exists and is signalable.
func ProcessAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// ProcessGone reports whether pid is provably absent (ESRCH).
func ProcessGone(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// CancelGroup terminates cmd's process group for use as exec.Cmd.Cancel,
// mapping an already-gone group to os.ErrProcessDone.
func CancelGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return os.ErrProcessDone
	}
	err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}

// IsBrokenPipe reports whether err is a broken-pipe write error.
func IsBrokenPipe(err error) bool {
	return errors.Is(err, syscall.EPIPE)
}

// killGroupGraceful sends SIGTERM to the group and reports that the graceful
// rung was attempted.
func killGroupGraceful(pgid int) (bool, error) {
	return true, Kill(pgid, syscall.SIGTERM)
}
