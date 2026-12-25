package remote

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"time"
)

// sshFailure is the status ssh itself exits with on a connection failure. A
// remote command that exits 255 is indistinguishable and reads as unreachable.
const sshFailure = 255

// SSH runs commands with the system ssh client, so the user's keys, agent,
// config aliases, and known_hosts apply. It never prompts.
type SSH struct {
	target  string
	connect time.Duration
	exec    Exec
}

var _ Streamer = (*SSH)(nil)

func (s *SSH) argv(cmd Command) []string {
	seconds := max(1, int(math.Ceil(s.connect.Seconds())))
	return []string{
		"ssh", "-T",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=" + strconv.Itoa(seconds),
		// Notice a dead peer in about 45 seconds instead of at TCP's leisure.
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"--", s.target, shellLine(cmd),
	}
}

// Run implements Transport.
func (s *SSH) Run(ctx context.Context, cmd Command) (Result, error) {
	res, err := s.exec(ctx, cmd.Stdin, s.argv(cmd)...)
	if err != nil {
		return res, fmt.Errorf("ssh %s: %w", s.target, err)
	}
	if res.ExitCode == sshFailure {
		return res, fmt.Errorf("ssh %s: %w: %s", s.target, ErrUnreachable, detail(res))
	}
	return res, nil
}

// StreamArgv implements Streamer.
func (s *SSH) StreamArgv(cmd Command) []string { return s.argv(cmd) }
