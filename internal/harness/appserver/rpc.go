// SPDX-License-Identifier: GPL-3.0-or-later

package appserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
)

var errDisconnected = errors.New("app-server disconnected")

type frame struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("RPC %d: %s", e.Code, e.Message) }

// Stdio frames intentionally omit the jsonrpc field, per the app-server protocol.
type request[P any] struct {
	ID     uint64 `json:"id,omitempty"`
	Method string `json:"method"`
	Params P      `json:"params"`
}

type client struct {
	input     *os.File
	output    *os.File
	pgid      int
	readEnd   chan struct{}
	waitEnd   chan struct{}
	stop      chan struct{} // closed once shutdown begins; see retire
	stopOnce  sync.Once
	waitErr   error
	readErr   error // read after readEnd closes
	closeOnce sync.Once
	closeErr  error

	writeGate   chan struct{}
	mu          sync.Mutex
	nextID      uint64
	pending     map[string]chan frame
	limitResets map[string]time.Time
}

func spawn(opts Options, incoming func(*client, frame) error, activity func(*client)) (*client, error) {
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
	cmd := exec.Command(opts.Argv[0], opts.Argv[1:]...) // #nosec G204 -- explicit operator-configured agent driver argv
	cmd.Dir, cmd.Env, cmd.Stderr = opts.Dir, opts.Env, opts.Stderr
	cmd.Stdin, cmd.Stdout = stdin, stdout
	proc.PrepareGroup(cmd)
	cmd.WaitDelay = proc.DefaultWaitDelay
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = input.Close()
		_ = output.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("start Codex app-server: %w", err)
	}
	releaseGroup := proc.AttachGroup(cmd)
	_ = stdin.Close()
	_ = stdout.Close()
	pgid := cmd.Process.Pid
	if opts.Persist != nil {
		if err := opts.Persist(pgid, opts.ThreadID); err != nil {
			proc.AbortStart(cmd, input, output)
			releaseGroup()
			return nil, fmt.Errorf("%w: %w", proc.ErrBindingUnavailable, err)
		}
	}
	c := &client{
		input: input, output: output, pgid: pgid,
		readEnd: make(chan struct{}), waitEnd: make(chan struct{}),
		stop: make(chan struct{}), writeGate: make(chan struct{}, 1), pending: make(map[string]chan frame),
		limitResets: make(map[string]time.Time),
	}
	go func() {
		defer releaseGroup()
		c.waitErr = cmd.Wait()
		close(c.waitEnd)
		select {
		case <-c.readEnd:
		case <-time.After(proc.DefaultWaitDelay):
			_ = c.output.Close()
		}
	}()
	go c.read(incoming, activity)
	return c, nil
}

func (c *client) read(incoming func(*client, frame) error, activity func(*client)) {
	defer close(c.readEnd)
	defer func() { _ = c.output.Close() }()
	scanner := bufio.NewScanner(c.output)
	scanner.Buffer(make([]byte, 0, 64*1024), 10<<20)
	for scanner.Scan() {
		var msg frame
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			c.readErr = fmt.Errorf("invalid Codex app-server frame: %w", err)
			return
		}
		if msg.Method != "" {
			activity(c)
			if err := incoming(c, msg); err != nil {
				c.readErr = err
				return
			}
			continue
		}
		if len(msg.ID) == 0 || (len(msg.Result) == 0) == (msg.Error == nil) {
			c.readErr = errors.New("invalid Codex app-server response envelope")
			return
		}
		activity(c)
		c.mu.Lock()
		response := c.pending[string(msg.ID)]
		delete(c.pending, string(msg.ID))
		c.mu.Unlock()
		if response != nil {
			response <- msg
		}
	}
	c.readErr = scanner.Err()
}

// awaitExit gives a server whose stdout just closed a moment to be reaped, so
// that disconnected can say how it exited. A broken stream explains itself.
func (c *client) awaitExit(ctx context.Context) {
	if c.readErr != nil {
		return
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-c.waitEnd:
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (c *client) disconnected() error {
	if c.readErr != nil {
		return errors.Join(errDisconnected, c.readErr)
	}
	select {
	case <-c.waitEnd:
		return errors.Join(errDisconnected, c.waitErr)
	default:
		return errDisconnected
	}
}

func (c *client) write(ctx context.Context, line []byte) error {
	select {
	case c.writeGate <- struct{}{}:
		defer func() { <-c.writeGate }()
	case <-c.stop:
		return errDisconnected
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(defaultReadTimeout)
	}
	if err := c.input.SetWriteDeadline(deadline); err != nil {
		return err
	}
	woken := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = c.input.SetWriteDeadline(time.Now())
		close(woken)
	})
	defer func() {
		// Join before letting the next writer set its deadline.
		if !stop() {
			<-woken
		}
	}()
	_, err := c.input.Write(append(line, '\n'))
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func writeMessage[T any](ctx context.Context, c *client, msg T) error {
	line, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return c.write(ctx, line)
}

func call[P, R any](ctx context.Context, c *client, method string, params P, result *R) error {
	response := make(chan frame, 1)
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	key := strconv.FormatUint(id, 10)
	c.pending[key] = response
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
	}()
	if err := writeMessage(ctx, c, request[P]{ID: id, Method: method, Params: params}); err != nil {
		return fmt.Errorf("write %s: %w", method, err)
	}
	var msg frame
	select {
	case msg = <-response:
	case <-ctx.Done():
		return fmt.Errorf("read %s: %w", method, ctx.Err())
	case <-c.readEnd:
		select {
		case msg = <-response: // the reader drained a final reply before EOF
		default:
			return c.disconnected()
		}
	}
	if msg.Error != nil {
		return fmt.Errorf("%s: %w", method, msg.Error)
	}
	if len(msg.Result) == 0 || string(msg.Result) == "null" {
		return fmt.Errorf("%s: missing response result", method)
	}
	if err := json.Unmarshal(msg.Result, result); err != nil {
		return fmt.Errorf("decode %s result: %w", method, err)
	}
	return nil
}

// retire marks the client unusable: pending writers and emitters give up, and
// the driver replaces it instead of starting another turn on it.
func (c *client) retire() { c.stopOnce.Do(func() { close(c.stop) }) }

func (c *client) close(ctx context.Context) error {
	c.closeOnce.Do(func() { c.closeErr = c.shutdown(ctx) })
	return c.closeErr
}

func (c *client) shutdown(ctx context.Context) error {
	defer func() { _ = c.output.Close() }()
	c.retire()
	_ = c.input.Close()
	// Let EOF stop stdio normally before terminating any process group
	// still holding the pipes.
	timer := time.NewTimer(150 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-c.waitEnd:
	case <-ctx.Done():
	case <-timer.C:
	}
	if proc.GroupAlive(c.pgid) {
		if err := proc.TerminateGroup(ctx, c.pgid, 150*time.Millisecond); err != nil {
			return err
		}
	}
	_ = c.output.Close()
	// The group is gone, but a process that left it can hold stderr open, which
	// delays the reap by up to the wait delay whatever the caller's deadline.
	reap := time.NewTimer(proc.DefaultWaitDelay + 2*time.Second)
	defer reap.Stop()
	for _, end := range []chan struct{}{c.waitEnd, c.readEnd} {
		select {
		case <-end:
		case <-reap.C:
			return fmt.Errorf("app-server process group %d was not reaped", c.pgid)
		}
	}
	return nil
}
