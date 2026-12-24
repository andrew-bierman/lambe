// SPDX-License-Identifier: GPL-3.0-or-later

package proc_test

import (
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
)

// TestTerminateGroupReturnsWhenTheGroupExits pins that an orderly exit ends
// the ladder early: startup recovery terminates orphans serially, so waiting
// out the whole grace per group stalls the daemon.
func TestTerminateGroupReturnsWhenTheGroupExits(t *testing.T) {
	t.Parallel()
	cmd := exec.CommandContext(t.Context(), "sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := make(chan struct{})
	go func() {
		defer close(reaped)
		_ = cmd.Wait()
	}()

	const grace = 30 * time.Second
	start := time.Now()
	if err := proc.TerminateGroup(t.Context(), cmd.Process.Pid, grace); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > grace/3 {
		t.Fatalf("TerminateGroup took %s for a group that exits on SIGTERM", elapsed)
	}
	<-reaped
	if proc.GroupAlive(cmd.Process.Pid) {
		t.Fatal("group still alive after TerminateGroup")
	}
}
