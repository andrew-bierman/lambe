// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package proc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// markedPoll is how often TerminateMarkedGroup rescans a group it signaled.
const markedPoll = 50 * time.Millisecond

// environSettle bounds how long one scan waits for members that are in the
// middle of execve or exit to have a readable environment or be dead.
const environSettle = 500 * time.Millisecond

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
	bootID, err := linuxBootID()
	if err != nil {
		return false
	}
	prefix := "linux:" + bootID + ":"
	return strings.HasPrefix(identity, prefix) && len(identity) > len(prefix)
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

// readProcNames lists raw entry names in /proc without sorting or per-entry
// stat metadata.
func readProcNames() ([]string, error) {
	dir, err := os.Open("/proc")
	if err != nil {
		return nil, err
	}
	names, readErr := dir.Readdirnames(-1)
	_ = dir.Close()
	return names, readErr
}

// signalMarked verifies every live member of the group and only then sends sig
// to each of them; signal 0 just verifies. It reports whether any was live.
func signalMarked(pgid int, marker string, sig unix.Signal) (live bool, err error) {
	names, err := readProcNames()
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
	deadline := time.Now().Add(environSettle)
	var statBuf [512]byte
	for _, name := range names {
		if len(name) == 0 || name[0] < '0' || name[0] > '9' {
			continue
		}
		pid, err := strconv.Atoi(name)
		if err != nil || pid <= 1 {
			continue
		}
		if group, _, ok := processGroupBuf(pid, statBuf[:]); !ok || group != pgid {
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
		// A member that is calling execve or exiting has no readable
		// environment for a moment, which says nothing about its marker. Look
		// again until it has one or is dead, and give up at the deadline.
		environ, whole, group, zombie, ok := readEnvironAndStat(pid, statBuf[:])
		sigErr := unix.PidfdSendSignal(fd, 0, nil, 0)
		for !whole && ok && !zombie && sigErr == nil && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
			environ, whole, group, zombie, ok = readEnvironAndStat(pid, statBuf[:])
			sigErr = unix.PidfdSendSignal(fd, 0, nil, 0)
		}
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
		marked := hasEnvEntry(environ, want)
		if sigErr != nil || !whole || !ok || group != pgid || !marked {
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

// hasEnvEntry reports whether a NUL-separated /proc/<pid>/environ payload
// contains an exact entry matching want without allocating a split slice.
func hasEnvEntry(environ, want []byte) bool {
	for len(environ) > 0 {
		if i := bytes.IndexByte(environ, 0); i >= 0 {
			if bytes.Equal(environ[:i], want) {
				return true
			}
			environ = environ[i+1:]
			continue
		}
		return bytes.Equal(environ, want)
	}
	return false
}

// readEnvironAndStat reads a process's environment and parses its stat line in
// a single /proc/<pid>/stat read. The kernel returns an empty or cut-off
// environment, without an error, while execve or exit replaces the address
// space, so the length is compared with env_start and env_end in stat. An
// empty environment never counts as whole: execve sets both bounds to the same
// address before it fills the environment in.
func readEnvironAndStat(pid int, statBuf []byte) (environ []byte, whole bool, pgid int, zombie, ok bool) {
	environ, envErr := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ") // #nosec G304 -- /proc/<pid>/environ from validated integer pid
	data, statErr := readProcStatFile(pid, statBuf)
	if statErr != nil {
		return nil, false, 0, false, false
	}
	var envStart, envEnd uint64
	var hasEnv bool
	pgid, zombie, envStart, envEnd, hasEnv, ok = parseProcGroupAndEnv(data)
	if !ok {
		return nil, false, 0, false, false
	}
	if envErr != nil || !hasEnv || len(environ) == 0 || envEnd < envStart || uint64(len(environ)) != envEnd-envStart {
		return environ, false, pgid, zombie, true
	}
	return environ, true, pgid, zombie, true
}

// processGroupBuf reads a process's group id and whether it is already dead,
// reusing statBuf to avoid per-process heap allocations when scanning /proc.
func processGroupBuf(pid int, statBuf []byte) (pgid int, zombie, ok bool) {
	data, err := readProcStatFile(pid, statBuf)
	if err != nil {
		return 0, false, false
	}
	return parseProcGroup(data)
}

func parseProcGroup(data []byte) (pgid int, zombie, ok bool) {
	split := bytes.LastIndexByte(data, ')')
	if split < 0 {
		return 0, false, false
	}
	rest := data[split+1:]
	state, rest := nextStatField(rest)
	if len(state) == 0 {
		return 0, false, false
	}
	_, rest = nextStatField(rest) // ppid
	pgidField, _ := nextStatField(rest)
	if len(pgidField) == 0 {
		return 0, false, false
	}
	pgid, err := strconv.Atoi(string(pgidField))
	return pgid, state[0] == 'Z' || state[0] == 'X', err == nil
}

// parseProcGroupAndEnv parses state, pgid, env_start (field 50), and env_end
// (field 51) in a single zero-allocation scan over /proc/<pid>/stat.
func parseProcGroupAndEnv(data []byte) (pgid int, zombie bool, envStart, envEnd uint64, hasEnv, ok bool) {
	split := bytes.LastIndexByte(data, ')')
	if split < 0 {
		return 0, false, 0, 0, false, false
	}
	rest := data[split+1:]
	for idx := 0; idx <= 48; idx++ {
		var field []byte
		field, rest = nextStatField(rest)
		if len(field) == 0 {
			return pgid, zombie, 0, 0, false, ok
		}
		switch idx {
		case 0:
			zombie = field[0] == 'Z' || field[0] == 'X'
		case 2:
			n, err := strconv.Atoi(string(field))
			if err != nil {
				return 0, false, 0, 0, false, false
			}
			pgid, ok = n, true
		case 47:
			n, err := strconv.ParseUint(string(field), 10, 64)
			if err != nil {
				return pgid, zombie, 0, 0, false, ok
			}
			envStart = n
		case 48:
			n, err := strconv.ParseUint(string(field), 10, 64)
			if err != nil {
				return pgid, zombie, 0, 0, false, ok
			}
			envEnd, hasEnv = n, true
		}
	}
	return pgid, zombie, envStart, envEnd, hasEnv, ok
}
