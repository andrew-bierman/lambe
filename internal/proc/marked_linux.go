// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package proc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// markedPoll is how often TerminateMarkedGroup rescans a group it signaled.
const markedPoll = 50 * time.Millisecond

// TerminateMarkedGroup stops what is left of a process group whose leader has
// exited, so that the group id alone no longer proves who owns it. leader is
// the exited leader's recorded ProcessIdentity and must be from this boot. It signals
// only when every live member carries AgentRunEnv with exactly this marker in
// its own environment; otherwise it returns ErrGroupUnverified. Each member is
// checked and signaled through one process handle, so a recycled pid can never
// receive the signal. The group is checked again before SIGKILL. A group with
// no live member left is a success.
func TerminateMarkedGroup(ctx context.Context, pgid int, leader, marker string, grace time.Duration) error {
	if pgid <= 1 || marker == "" || !fromThisBoot(leader) {
		return ErrGroupUnverified
	}
	if grace <= 0 {
		grace = TerminateGrace
	}
	live, err := signalMarked(pgid, marker, unix.SIGTERM)
	if err != nil || !live {
		return err
	}
	if gone, err := awaitMarked(ctx, pgid, marker, grace); err != nil || gone {
		return err
	}
	// Killing must finish even when ctx has ended. A member can fork between
	// the scan and its own death, so repeat until none is left.
	for deadline := time.Now().Add(killSettle); ; {
		live, err := signalMarked(pgid, marker, unix.SIGKILL)
		if err != nil || !live {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("process group %d survived SIGKILL", pgid)
		}
		time.Sleep(time.Millisecond)
	}
}

// fromThisBoot reports whether a recorded ProcessIdentity was read since the
// machine last started.
func fromThisBoot(identity string) bool {
	self, err := ProcessIdentity(os.Getpid())
	if err != nil {
		return false
	}
	boot := self[:strings.LastIndexByte(self, ':')+1]
	return strings.HasPrefix(identity, boot) && len(identity) > len(boot)
}

// awaitMarked waits up to grace for a signaled group to exit.
func awaitMarked(ctx context.Context, pgid int, marker string, grace time.Duration) (gone bool, err error) {
	timer := time.NewTimer(grace)
	defer timer.Stop()
	poll := time.NewTicker(markedPoll)
	defer poll.Stop()
	for {
		select {
		case <-timer.C:
			return false, nil
		case <-ctx.Done():
			return false, nil
		case <-poll.C:
			live, err := signalMarked(pgid, marker, 0)
			if err != nil || !live {
				return !live, err
			}
		}
	}
}

// signalMarked verifies every live member of the group and only then sends sig
// to each of them; signal 0 just verifies. It reports whether any was live.
func signalMarked(pgid int, marker string, sig unix.Signal) (live bool, err error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return true, fmt.Errorf("%w: %w", ErrGroupUnverified, err)
	}
	var members []int
	defer func() {
		for _, fd := range members {
			_ = unix.Close(fd)
		}
	}()
	want := []byte(AgentRunEnv + "=" + marker)
	dead := false
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 {
			continue
		}
		if group, _, ok := processGroup(pid); !ok || group != pgid {
			continue
		}
		// Take the handle first and check through it last: if it still has a
		// process then, the pid was not recycled and every read below was
		// about that process.
		fd, err := unix.PidfdOpen(pid, 0)
		if errors.Is(err, unix.ESRCH) {
			dead = true
			continue
		}
		if err != nil {
			return true, fmt.Errorf("%w: %w", ErrGroupUnverified, err)
		}
		members = append(members, fd)
		// A dying process loses its environment before it turns into a
		// zombie, so read the environment before the state.
		environ, readErr := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ")
		group, zombie, ok := processGroup(pid)
		sigErr := unix.PidfdSendSignal(fd, 0, nil, 0)
		if zombie {
			if tasks, err := os.ReadDir("/proc/" + strconv.Itoa(pid) + "/task"); err == nil && len(tasks) > 1 {
				return true, ErrGroupUnverified // only its main thread has exited
			}
		}
		if zombie || errors.Is(sigErr, unix.ESRCH) {
			dead = true
			members = members[:len(members)-1]
			_ = unix.Close(fd)
			continue
		}
		marked := slices.ContainsFunc(bytes.Split(environ, []byte{0}), func(kv []byte) bool { return bytes.Equal(kv, want) })
		if sigErr != nil || readErr != nil || !ok || group != pgid || !marked {
			return true, ErrGroupUnverified
		}
	}
	if len(members) == 0 {
		if !dead && GroupAlive(pgid) {
			return true, ErrGroupUnverified // a member this process cannot see
		}
		return false, nil
	}
	if sig == 0 {
		return true, nil
	}
	for _, fd := range members {
		if err := unix.PidfdSendSignal(fd, sig, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
			return true, fmt.Errorf("signal member of process group %d: %w", pgid, err)
		}
	}
	return true, nil
}

// processGroup reads a process's group id and whether it is already dead.
func processGroup(pid int) (pgid int, zombie, ok bool) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, false, false
	}
	// The command name may contain spaces and parentheses.
	fields := bytes.Fields(data[bytes.LastIndexByte(data, ')')+1:])
	if len(fields) < 3 {
		return 0, false, false
	}
	pgid, err = strconv.Atoi(string(fields[2]))
	return pgid, fields[0][0] == 'Z' || fields[0][0] == 'X', err == nil
}
