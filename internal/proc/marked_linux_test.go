// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package proc_test

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
)

// leaderlessGroup starts script as a group leader and waits for it to exit,
// leaving the background processes it started. The group is killed at cleanup.
func leaderlessGroup(t *testing.T, script string, env ...string) (pgid int, identity string) {
	t.Helper()
	leader := exec.Command("sh", "-c", script+"\nsleep 0.3") // #nosec G204 -- fixed test scripts
	leader.Env = append(os.Environ(), env...)
	leader.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := leader.Start(); err != nil {
		t.Fatal(err)
	}
	pgid = leader.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
	identity, err := proc.ProcessIdentity(pgid)
	if err != nil {
		t.Fatal(err)
	}
	if err := leader.Wait(); err != nil {
		t.Fatal(err)
	}
	if !proc.GroupAlive(pgid) {
		t.Fatal("no member outlived the leader")
	}
	return pgid, identity
}

func TestTerminateMarkedGroup(t *testing.T) {
	t.Parallel()
	const mine = proc.AgentRunEnv + "=mine"
	for _, tc := range []struct {
		name, script, env, marker string
		reaped                    bool
	}{
		{"every member marked", "sleep 30 & sleep 30 &", mine, "mine", true},
		{"member ignores SIGTERM", "(trap '' TERM; while :; do sleep 0.1; done) &", mine, "mine", true},
		{"member keeps calling execve", `trap '' TERM; again='exec sh -c "$0" "$0"'; sh -c "$again" "$again" &`, mine, "mine", true},
		{"no marker", "sleep 30 &", proc.AgentRunEnv + "=", "mine", false},
		{"different marker", "sleep 30 &", proc.AgentRunEnv + "=theirs", "mine", false},
		{"marker is only a prefix", "sleep 30 &", proc.AgentRunEnv + "=mine-too", "mine", false},
		{"one member unmarked", "sleep 30 & env -u " + proc.AgentRunEnv + " sleep 30 &", mine, "mine", false},
		{"empty marker never matches", "sleep 30 &", proc.AgentRunEnv + "=", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pgid, identity := leaderlessGroup(t, tc.script, tc.env)
			before := groupMembers(t, pgid)
			err := proc.TerminateMarkedGroup(t.Context(), pgid, identity, tc.marker, 200*time.Millisecond)
			if tc.reaped {
				if err != nil || len(groupMembers(t, pgid)) != 0 {
					t.Fatalf("group survived: %v", err)
				}
				return
			}
			if !errors.Is(err, proc.ErrGroupUnverified) {
				t.Fatalf("error = %v, want ErrGroupUnverified", err)
			}
			time.Sleep(50 * time.Millisecond)
			if after := groupMembers(t, pgid); len(after) != len(before) {
				t.Fatalf("signaled a group it could not verify: %d of %d members left", len(after), len(before))
			}
		})
	}
}

func TestTerminateMarkedGroupNeedsALeaderFromThisBoot(t *testing.T) {
	t.Parallel()
	pgid, identity := leaderlessGroup(t, "sleep 30 &", proc.AgentRunEnv+"=mine")
	start := identity[strings.LastIndexByte(identity, ':'):]
	for name, leader := range map[string]string{
		"not recorded": "",
		"earlier boot": "linux:00000000-0000-0000-0000-000000000000" + start,
		"no start":     strings.TrimSuffix(identity, start) + ":",
	} {
		if err := proc.TerminateMarkedGroup(t.Context(), pgid, leader, "mine", 200*time.Millisecond); !errors.Is(err, proc.ErrGroupUnverified) {
			t.Errorf("%s: error = %v, want ErrGroupUnverified", name, err)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if len(groupMembers(t, pgid)) != 1 {
		t.Fatal("signaled a group whose leader is not known to be from this boot")
	}
}

// groupMembers lists the live members of a group.
func groupMembers(t *testing.T, pgid int) []string {
	t.Helper()
	out, err := exec.Command("ps", "-eo", "pgid=,stat=,pid=").Output()
	if err != nil {
		t.Fatal(err)
	}
	return liveMembers(string(out), pgid)
}

// liveMembers picks the pids of a group from ps output, skipping zombies.
func liveMembers(out string, pgid int) []string {
	var pids []string
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) == 3 && f[0] == strconv.Itoa(pgid) && !strings.HasPrefix(f[1], "Z") {
			pids = append(pids, f[2])
		}
	}
	return pids
}
