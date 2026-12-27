// SPDX-License-Identifier: GPL-3.0-or-later

package clistream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
)

const (
	// maxLine bounds one output line. Tool results can embed whole images.
	maxLine = 32 << 20
	// exitGrace is how long an agent gets to save its conversation after
	// stdin closes, and again after SIGTERM, before the next rung.
	exitGrace = 2 * time.Second
	// writeTimeout bounds one stdin write when the caller sets no deadline.
	writeTimeout = 10 * time.Second
	// stderrTail is how much recent stderr is kept to explain an exit.
	stderrTail = 2 << 10
)

var errDisconnected = errors.New("agent process ended")

// process is one running CLI in its own process group.
type process struct {
	name    string
	input   *os.File
	output  *os.File
	pgid    int
	dialect dialect
	stderr  *tail

	ready     chan struct{} // closed when the CLI reports readiness
	readyOnce sync.Once
	readEnd   chan struct{} // closed when stdout ends
	waitEnd   chan struct{} // closed when the process is reaped
	stop      chan struct{} // closed when shutdown begins
	waitErr   error         // read after waitEnd closes
	readErr   error         // read after readEnd closes
	closeOnce sync.Once
	closeErr  error
	writeGate chan struct{}
}

// spawn launches argv and records its process group before returning, so a
// crashed daemon can always find the agent again.
func spawn(opts Options, argv []string, sessionID string, d dialect, onLine func(*process, []byte)) (*process, error) {
	stdin, input, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	output, stdout, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		_ = input.Close()
		return nil, err
	}
	p := &process{
		name: opts.Protocol.String(), input: input, output: output, dialect: d,
		stderr: &tail{next: opts.Stderr},
		ready:  make(chan struct{}), readEnd: make(chan struct{}), waitEnd: make(chan struct{}),
		stop: make(chan struct{}), writeGate: make(chan struct{}, 1),
	}
	cmd := exec.Command(argv[0], argv[1:]...) // #nosec G204 -- explicit operator-configured agent argv
	cmd.Dir, cmd.Env, cmd.Stderr = opts.Dir, opts.Env, p.stderr
	cmd.Stdin, cmd.Stdout = stdin, stdout
	proc.PrepareGroup(cmd)
	cmd.WaitDelay = proc.DefaultWaitDelay
	err = cmd.Start()
	_ = stdin.Close()
	_ = stdout.Close()
	if err != nil {
		_ = input.Close()
		_ = output.Close()
		return nil, fmt.Errorf("start %s: %w", p.name, err)
	}
	releaseGroup := proc.AttachGroup(cmd)
	p.pgid = cmd.Process.Pid
	if opts.Persist != nil {
		if err := opts.Persist(p.pgid, sessionID); err != nil {
			proc.AbortStart(cmd, input, output)
			releaseGroup()
			return nil, fmt.Errorf("%w: %w", proc.ErrBindingUnavailable, err)
		}
	}
	go func() {
		defer releaseGroup()
		p.waitErr = cmd.Wait()
		if errors.Is(p.waitErr, exec.ErrWaitDelay) {
			p.waitErr = nil // a clean exit; only a descendant kept stderr open
		}
		close(p.waitEnd)
		// A descendant can hold stdout open after the agent is gone.
		select {
		case <-p.readEnd:
		case <-time.After(proc.DefaultWaitDelay):
			_ = p.output.Close()
		}
	}()
	go p.read(onLine)
	return p, nil
}

func (p *process) read(onLine func(*process, []byte)) {
	defer close(p.readEnd)
	defer func() { _ = p.output.Close() }()
	scanner := bufio.NewScanner(p.output)
	scanner.Buffer(make([]byte, 0, 64<<10), maxLine)
	for scanner.Scan() {
		if line := bytes.TrimSpace(scanner.Bytes()); len(line) > 0 {
			onLine(p, line)
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, os.ErrClosed) {
		p.readErr = err
	}
}

// ended reports whether the process can no longer produce output.
func (p *process) ended() bool {
	select {
	case <-p.readEnd:
		return true
	default:
		return false
	}
}

// exitError explains why the stream ended. Call it after readEnd closes.
func (p *process) exitError() error {
	select {
	case <-p.waitEnd:
	case <-time.After(proc.DefaultWaitDelay + exitGrace): // reaping itself can take the wait delay
	}
	parts := []error{fmt.Errorf("%s: %w", p.name, errDisconnected)}
	if p.readErr != nil {
		parts = append(parts, p.readErr)
	}
	select {
	case <-p.waitEnd:
		if p.waitErr != nil {
			parts = append(parts, p.waitErr)
		}
		if text := p.stderr.String(); text != "" {
			parts = append(parts, errors.New(text))
		}
	default:
	}
	return errors.Join(parts...)
}

// exitClean reports a zero exit. Call it after exitError.
func (p *process) exitClean() bool {
	select {
	case <-p.waitEnd:
		return p.waitErr == nil && p.readErr == nil
	default:
		return false
	}
}

// write sends one JSON line. A caller's cancellation interrupts a blocked
// write, so a wedged agent cannot hold the supervisor.
func (p *process) write(ctx context.Context, msg any) error {
	line, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	select {
	case p.writeGate <- struct{}{}:
		defer func() { <-p.writeGate }()
	case <-p.stop:
		return errDisconnected
	case <-ctx.Done():
		return ctx.Err()
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	if err := p.input.SetWriteDeadline(time.Time{}); err != nil {
		return err
	}
	woken := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = p.input.SetWriteDeadline(time.Now())
		close(woken)
	})
	_, err = p.input.Write(append(line, '\n'))
	if !stop() {
		<-woken // join before the next writer resets the deadline
	}
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (p *process) close(ctx context.Context) error {
	p.closeOnce.Do(func() { p.closeErr = p.shutdown(ctx) })
	return p.closeErr
}

func (p *process) shutdown(ctx context.Context) error {
	close(p.stop)
	_ = p.input.Close()
	timer := time.NewTimer(exitGrace)
	defer timer.Stop()
	select {
	case <-p.waitEnd:
	case <-timer.C:
	case <-ctx.Done():
	}
	if proc.GroupAlive(p.pgid) {
		if err := proc.TerminateGroup(ctx, p.pgid, exitGrace); err != nil {
			return err
		}
	}
	// The group is gone or has been sent SIGKILL, so reaping is prompt even
	// when the caller's context is already done.
	reap := time.NewTimer(proc.DefaultWaitDelay + exitGrace)
	defer reap.Stop()
	_ = p.output.Close()
	for _, end := range []chan struct{}{p.waitEnd, p.readEnd} {
		select {
		case <-end:
		case <-reap.C:
			return fmt.Errorf("%s process group %d was not reaped", p.name, p.pgid)
		}
	}
	return nil
}

// tail forwards stderr and remembers the end of it.
type tail struct {
	next io.Writer
	mu   sync.Mutex
	buf  []byte
}

// Write implements io.Writer.
func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	t.buf = append(t.buf, b...)
	if extra := len(t.buf) - stderrTail; extra > 0 {
		t.buf = append(t.buf[:0], t.buf[extra:]...)
	}
	t.mu.Unlock()
	if t.next == nil {
		return len(b), nil
	}
	return t.next.Write(b)
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(strings.ToValidUTF8(string(t.buf), ""))
}
