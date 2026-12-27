// Package remote runs commands on other hosts over SSH or a Rex server.
//
// It is deliberately small: a Transport runs one bounded command and returns
// its separate output streams, and a Streamer additionally yields an argv
// whose local process carries the remote command's stdio. Only SSH streams.
// Rex starts programs in terminals, which cannot carry a JSONL protocol, so a
// Rex host serves bounded commands such as cross-host queries.
package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
)

// ErrUnreachable reports that the host could not be contacted, or that the
// connection failed before the command's result was known. It never means the
// command itself failed: a command that ran reports its status in Result.
var ErrUnreachable = errors.New("remote host unreachable")

// ErrOutputTooLarge reports a command whose output exceeded MaxOutputBytes.
var ErrOutputTooLarge = errors.New("remote command output too large")

// MaxOutputBytes bounds each captured output stream.
const MaxOutputBytes = 8 << 20

// Kind names a transport implementation.
type Kind string

// The supported transports.
const (
	// KindSSH runs commands with the system ssh client.
	KindSSH Kind = "ssh"
	// KindRex runs commands through `rex -S <host>`.
	KindRex Kind = "rex"
)

// Command is one POSIX shell script to run on a host.
type Command struct {
	// Script is executed by sh -c on the host.
	Script string
	// Args are the script's positional parameters, starting at $1.
	Args []string
	// Stdin is the script's complete standard input. The Rex transport
	// does not support it.
	Stdin []byte
}

// Result is the outcome of a command that ran to completion.
type Result struct {
	// Stdout and Stderr are the captured streams.
	Stdout, Stderr []byte
	// ExitCode is the remote command's exit status.
	ExitCode int
}

// Transport runs bounded commands on one host. Implementations are safe for
// concurrent use.
type Transport interface {
	// Run executes cmd and waits for it. A non-zero exit is reported in the
	// Result with a nil error. An error wraps ErrUnreachable when the host
	// could not be reached, or the context's error when ctx ended first.
	Run(ctx context.Context, cmd Command) (Result, error)
}

// Streamer is a Transport that can also carry a long-lived command's stdio.
type Streamer interface {
	Transport
	// StreamArgv returns the local argv whose stdin, stdout, and stderr are
	// those of cmd on the host. Command.Stdin is ignored.
	StreamArgv(cmd Command) []string
}

// Exec runs one local argv. A non-zero exit belongs in Result; an error means
// the program could not be run or ctx ended. It is the seam tests replace.
type Exec func(ctx context.Context, stdin []byte, argv ...string) (Result, error)

// Options describes how to reach one host.
type Options struct {
	// Kind selects the transport.
	Kind Kind
	// Target is the ssh destination, or the Rex host label or address.
	Target string
	// ConnectTimeout bounds connection setup; zero means 10 seconds.
	ConnectTimeout time.Duration
	// Exec overrides local process execution; nil runs real processes.
	Exec Exec
}

// New returns the transport for opts.
func New(opts Options) (Transport, error) {
	if err := ValidateTarget(opts.Target); err != nil {
		return nil, err
	}
	if opts.ConnectTimeout <= 0 {
		opts.ConnectTimeout = 10 * time.Second
	}
	if opts.Exec == nil {
		opts.Exec = osExec
	}
	switch opts.Kind {
	case KindSSH:
		return &SSH{target: opts.Target, connect: opts.ConnectTimeout, exec: opts.Exec}, nil
	case KindRex:
		return &Rex{target: opts.Target, connect: opts.ConnectTimeout, exec: opts.Exec}, nil
	default:
		return nil, fmt.Errorf("unknown remote transport %q; choose ssh or rex", opts.Kind)
	}
}

// ValidateTarget rejects destinations that a client could read as an option
// or that contain whitespace or control characters.
func ValidateTarget(target string) error {
	if target == "" || strings.HasPrefix(target, "-") ||
		strings.ContainsFunc(target, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return fmt.Errorf("invalid remote target %q", target)
	}
	return nil
}

// quoted escapes what cannot stand inside single quotes. POSIX shells take a
// backslash there literally, but fish does not, so it goes outside as well.
var quoted = strings.NewReplacer(`'`, `'\''`, `\`, `'\\'`)

// Quote returns s as one POSIX shell word, which fish reads the same way.
func Quote(s string) string {
	return "'" + quoted.Replace(s) + "'"
}

// shellLine renders cmd as a command line for the host's login shell.
func shellLine(cmd Command) string {
	words := make([]string, 0, len(cmd.Args)+4)
	words = append(words, "sh", "-c", Quote(cmd.Script), "lambe")
	for _, arg := range cmd.Args {
		words = append(words, Quote(arg))
	}
	return strings.Join(words, " ")
}

// limitedBuffer keeps at most MaxOutputBytes and records any overflow.
// The buffer is not embedded: its ReadFrom would bypass Write's bound.
type limitedBuffer struct {
	buf      bytes.Buffer
	overflow bool
}

// Write implements io.Writer. It never fails, so an overlong stream cannot
// block the child.
func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := MaxOutputBytes - b.buf.Len(); len(p) > room {
		b.overflow = true
		b.buf.Write(p[:room])
		return len(p), nil
	}
	return b.buf.Write(p)
}

// osExec runs argv in its own process group so cancellation also reaches the
// client's helpers, such as an ssh ProxyCommand.
func osExec(ctx context.Context, stdin []byte, argv ...string) (Result, error) {
	//nolint:gosec // G204: argv is a fixed client plus validated configuration.
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	var stdout, stderr limitedBuffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	proc.PrepareGroup(cmd)
	cmd.Cancel = func() error { return proc.CancelGroup(cmd) }
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Start()
	if err == nil {
		release := proc.AttachGroup(cmd)
		defer release()
		err = cmd.Wait()
	}
	res := Result{Stdout: stdout.buf.Bytes(), Stderr: stderr.buf.Bytes()}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if stdout.overflow || stderr.overflow {
		return res, ErrOutputTooLarge
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() >= 0 {
		res.ExitCode = exit.ExitCode()
		return res, nil
	}
	if exit != nil { // a signal ended the client, so the command's fate is unknown
		return res, fmt.Errorf("%w: client ended: %w", ErrUnreachable, err)
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return res, nil
	}
	return res, err
}

// detail condenses a client's stderr into one short error line.
func detail(res Result) string {
	text := strings.Join(strings.Fields(strings.ToValidUTF8(string(res.Stderr), "?")), " ")
	if text == "" {
		return fmt.Sprintf("exit %d", res.ExitCode)
	}
	if len(text) > 300 {
		text = strings.ToValidUTF8(text[:300], "") + "…"
	}
	return text
}
