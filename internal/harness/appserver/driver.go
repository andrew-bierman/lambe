// SPDX-License-Identifier: GPL-3.0-or-later

// Package appserver drives a local Codex app-server over its v2 stdio protocol.
package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/proc"
)

const (
	defaultReadTimeout = 10 * time.Second
	defaultSilence     = 5 * time.Minute
)

// ErrThreadUnavailable indicates a durable conversation could not be found.
var ErrThreadUnavailable = errors.New("app-server thread unavailable")

// Options holds one app-server process configuration.
type Options struct {
	// Argv is the configured executable and its arguments.
	Argv []string
	// Dir is the working directory and the sandbox's workspace.
	Dir string
	// CWD is the workspace path reported to the agent when it differs from
	// Dir, because Argv runs the agent on another host. Empty means Dir.
	CWD string
	// Env is the child process environment.
	Env []string
	// Stderr receives diagnostics, separate from JSONL protocol stdout.
	Stderr io.Writer
	// ThreadID resumes a previously persisted thread when supplied.
	ThreadID string
	// Model selects the thread's model; empty keeps the Codex default.
	Model string
	// ApprovalPolicy overrides Codex policy for thread and turn requests.
	ApprovalPolicy json.RawMessage
	// ThreadSandbox sets Codex sandbox mode at thread startup.
	ThreadSandbox string
	// TurnSandboxPolicy overrides the thread sandbox for a turn.
	TurnSandboxPolicy json.RawMessage
	// Persist records the process group before the first protocol request.
	Persist func(pgid int, threadID string) error
	// ReadTimeout bounds an individual protocol request.
	ReadTimeout time.Duration
	// SilenceAfter bounds how long a turn may go without protocol activity.
	// Zero uses the default; a negative value disables the silence timer. A
	// running tool call does not count as silence, unless TurnSilenceAfter is
	// set: Symphony, which sets it, defines its stall timeout without that
	// exemption.
	SilenceAfter time.Duration
	// TurnSilenceAfter bounds how long an active turn may go without any
	// valid app-server frame. Non-positive values disable this transport timer.
	TurnSilenceAfter time.Duration
	// MaxRun optionally bounds total turn runtime.
	MaxRun time.Duration
}

// Driver implements harness.Driver for the Codex app-server.
type Driver struct {
	opts Options

	lifecycle sync.Mutex
	consumeMu sync.Mutex
	mu        sync.Mutex
	client    *client
	lifetime  context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
	closeDone chan struct{}
	closeErr  error
	events    chan harness.Event
	emitMu    sync.RWMutex

	stats    harness.SessionStats
	active   *turn
	lastTurn string
}

type turn struct {
	id          string
	ready       bool
	finished    bool
	result      chan harness.Outcome
	started     time.Time
	tools       map[string]struct{} // tool calls in flight
	watchdog    *proc.Watchdog
	transport   *proc.Watchdog
	queued      []frame
	queuedBytes int
}

// New constructs a driver without launching the process.
func New(opts Options) (*Driver, error) {
	if len(opts.Argv) == 0 || strings.TrimSpace(opts.Argv[0]) == "" {
		return nil, errors.New("app-server requires an executable")
	}
	if opts.Dir == "" {
		return nil, errors.New("app-server requires a workspace directory")
	}
	dir, err := filepath.Abs(opts.Dir)
	if err != nil {
		return nil, err
	}
	opts.Dir = dir
	if opts.CWD == "" {
		opts.CWD = dir
	}
	if len(opts.ApprovalPolicy) == 0 {
		opts.ApprovalPolicy = json.RawMessage(`"never"`)
	}
	if !json.Valid(opts.ApprovalPolicy) || len(opts.TurnSandboxPolicy) != 0 && !json.Valid(opts.TurnSandboxPolicy) {
		return nil, errors.New("invalid app-server policy JSON")
	}
	if len(opts.TurnSandboxPolicy) == 0 && opts.ThreadSandbox == "" {
		opts.TurnSandboxPolicy, err = json.Marshal(workspaceSandbox{
			Type: "workspaceWrite", WritableRoots: []string{opts.CWD}, ExcludeSlashTmp: true, ExcludeTmpdirEnvVar: true,
		})
		if err != nil {
			return nil, fmt.Errorf("encode app-server sandbox: %w", err)
		}
	}
	if opts.ThreadSandbox == "" {
		opts.ThreadSandbox = "workspace-write"
	}
	opts.ApprovalPolicy = append(json.RawMessage(nil), opts.ApprovalPolicy...)
	opts.TurnSandboxPolicy = append(json.RawMessage(nil), opts.TurnSandboxPolicy...)
	opts.Argv = append([]string(nil), opts.Argv...)
	opts.Env = append(opts.Env[:0:0], opts.Env...)
	if opts.ReadTimeout <= 0 {
		opts.ReadTimeout = defaultReadTimeout
	}
	if opts.SilenceAfter == 0 {
		opts.SilenceAfter = defaultSilence
	}
	lifetime, cancel := context.WithCancel(context.Background())
	return &Driver{
		opts: opts, lifetime: lifetime, cancel: cancel,
		closeDone: make(chan struct{}), events: make(chan harness.Event, 256),
	}, nil
}

// Capabilities reports which optional harness features the driver supplies.
func (d *Driver) Capabilities() harness.Capabilities { return harness.Capabilities{LimitSignal: true} }

// Events returns the typed agent updates.
func (d *Driver) Events() <-chan harness.Event { return d.events }

// Start launches the configured process and establishes the backend thread.
func (d *Driver) Start(ctx context.Context) error {
	d.lifecycle.Lock()
	defer d.lifecycle.Unlock()
	return d.start(ctx)
}

func (d *Driver) start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-d.lifetime.Done():
		return errors.New("app-server driver is closed")
	default:
	}
	d.mu.Lock()
	c := d.client
	d.mu.Unlock()
	if c != nil {
		select {
		case <-c.readEnd:
		case <-c.stop:
		default:
			return nil
		}
		d.mu.Lock()
		d.opts.ThreadID = d.stats.SessionID
		d.mu.Unlock()
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		err := d.shutdownClient(closeCtx)
		cancel()
		if err != nil {
			return err
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(d.lifetime, cancel)
	defer stop()
	c, err := spawn(d.opts, d.onMessage, d.onTraffic)
	if err != nil {
		return err
	}
	threadID, err := d.initialize(ctx, c)
	if err != nil {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		disconnected := errors.Is(err, errDisconnected) || proc.IsBrokenPipe(err)
		if cerr := c.close(closeCtx); cerr != nil {
			return errors.Join(err, cerr)
		}
		if disconnected {
			err = harness.WithExit(err, c.waitErr) // set before close returned
		}
		return err
	}
	d.mu.Lock()
	d.client = c
	d.stats = harness.SessionStats{SessionID: threadID}
	d.lastTurn = ""
	d.mu.Unlock()
	return nil
}

// Resume restarts the app-server process on a previously saved thread.
func (d *Driver) Resume(ctx context.Context, threadID string) error {
	if threadID == "" {
		return errors.New("resume requires a Codex thread ID")
	}
	d.lifecycle.Lock()
	defer d.lifecycle.Unlock()
	if err := d.shutdownClient(ctx); err != nil {
		return err
	}
	d.opts.ThreadID = threadID
	return d.start(ctx)
}

// SessionStats returns the established thread ID and most recent usage.
func (d *Driver) SessionStats(context.Context) (harness.SessionStats, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stats, nil
}

// Prompt submits a new turn, or steers an already active turn.
func (d *Driver) Prompt(ctx context.Context, text string) error {
	d.mu.Lock()
	active := d.active != nil
	d.mu.Unlock()
	if active {
		return d.Steer(ctx, text)
	}
	c, _, err := d.begin(ctx, text)
	if err != nil && c != nil {
		d.stopFailedRun(ctx, c)
	}
	return err
}

// Steer sends a user message to the current turn.
func (d *Driver) Steer(ctx context.Context, text string) error {
	c, threadID, turnID := d.turnIdentity()
	if turnID == "" {
		return errors.New("app-server has no identified turn to steer")
	}
	ctx, cancel := context.WithTimeout(ctx, d.opts.ReadTimeout)
	defer cancel()
	var result struct {
		TurnID string `json:"turnId"`
	}
	err := call(ctx, c, "turn/steer", steerParams{ThreadID: threadID, ExpectedTurnID: turnID, Input: userText(text)}, &result)
	if err == nil && result.TurnID != turnID {
		return errors.New("app-server steered a different turn")
	}
	return err
}

// Abort interrupts the active turn if it still exists.
func (d *Driver) Abort(ctx context.Context) error {
	c, threadID, turnID := d.turnIdentity()
	if turnID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, d.opts.ReadTimeout)
	defer cancel()
	return call(ctx, c, "turn/interrupt", turnIdentity{ThreadID: threadID, TurnID: turnID}, &struct{}{})
}

func (d *Driver) turnIdentity() (*client, string, string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.client == nil || d.active == nil || d.active.finished {
		return nil, "", ""
	}
	return d.client, d.stats.SessionID, d.active.id
}

func (d *Driver) begin(ctx context.Context, text string) (*client, *turn, error) {
	if err := d.Start(ctx); err != nil {
		return nil, nil, err
	}
	d.mu.Lock()
	c, threadID := d.client, d.stats.SessionID
	if c == nil || d.active != nil {
		d.mu.Unlock()
		return nil, nil, errors.New("app-server cannot start a concurrent turn")
	}
	t := &turn{result: make(chan harness.Outcome, 1), tools: make(map[string]struct{})}
	d.active = t
	d.mu.Unlock()

	d.emit(c, harness.AgentStartedEvent{})
	ctx, cancel := context.WithTimeout(ctx, d.opts.ReadTimeout)
	defer cancel()
	var reply turnResult
	err := call(ctx, c, "turn/start", startTurnParams{
		ThreadID: threadID, CWD: d.opts.CWD, Input: userText(text), ApprovalPolicy: d.opts.ApprovalPolicy,
		Sandbox: d.opts.TurnSandboxPolicy,
	}, &reply)

	d.consumeMu.Lock()
	defer d.consumeMu.Unlock()
	d.mu.Lock()
	if err != nil || d.client != c || d.active != t || reply.Turn.ID == "" || reply.Turn.ID == d.lastTurn {
		var pendingLimits []frame
		if d.active == t {
			for _, msg := range t.queued {
				if msg.Method == "account/rateLimits/updated" {
					pendingLimits = append(pendingLimits, msg)
				}
			}
			t.queued = nil
			d.active = nil
		}
		d.mu.Unlock()
		for _, msg := range pendingLimits {
			_ = d.observeLimits(c, msg.Params)
		}
		if err == nil {
			err = errors.New("app-server returned invalid turn identity")
		}
		return c, nil, err
	}
	t.id, t.ready = reply.Turn.ID, true
	d.stats.TurnID = t.id
	turnEvent := harness.TurnStartedEvent{
		SessionID: d.stats.TurnSessionID(), ThreadID: threadID, TurnID: t.id, PGID: c.pgid,
	}
	t.started = time.Now()
	d.arm(c, t, d.opts.MaxRun)
	if d.opts.TurnSilenceAfter > 0 {
		t.transport = proc.NewWatchdog(0, d.opts.TurnSilenceAfter, func(proc.ExpiryReason) {
			d.expire(c, t, "transport silence")
		})
	}
	queued := t.queued
	t.queued = nil
	d.mu.Unlock()
	d.emit(c, turnEvent)
	for _, msg := range queued {
		if err := d.onUpdate(c, msg); err != nil {
			return c, nil, err
		}
	}
	return c, t, nil
}

func (d *Driver) onTraffic(c *client) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if t := d.active; d.client == c && t != nil && t.transport != nil && !t.finished {
		t.transport.FrameSeen()
	}
}

// arm starts the turn's watchdog with maxRun left to go. Caller holds d.mu.
func (d *Driver) arm(c *client, t *turn, maxRun time.Duration) {
	t.watchdog = proc.NewWatchdog(maxRun, d.opts.SilenceAfter, func(reason proc.ExpiryReason) {
		if reason != proc.ReasonSilence || !d.toolRunning(c, t) {
			d.expire(c, t, reason.String())
		}
	})
}

// toolRunning reports whether a tool call excuses the turn's silence, and if so
// rearms the watchdog: a long build prints nothing, so only MaxRun bounds it.
func (d *Driver) toolRunning(c *client, t *turn) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.opts.TurnSilenceAfter > 0 || len(t.tools) == 0 || t.finished {
		return false
	}
	t.watchdog.Stop()
	remaining := time.Duration(0)
	if d.opts.MaxRun > 0 {
		remaining = max(time.Millisecond, d.opts.MaxRun-time.Since(t.started))
	}
	d.arm(c, t, remaining)
	return true
}

// expire reports the watchdog kill, then shuts the server down in order. A
// bare SIGKILL would orphan its tools: they run in their own process groups,
// which only the server can stop.
func (d *Driver) expire(c *client, t *turn, reason string) {
	d.mu.Lock()
	if d.client != c || d.active != t || t.finished {
		d.mu.Unlock()
		return
	}
	d.finish(t, harness.Outcome{Kind: harness.OutcomeWatchdogKilled, Retryable: true, AttemptConsumed: true, Err: fmt.Errorf("app-server %s timeout", reason)})
	c.retire()
	d.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = c.close(ctx)
}

// Run submits a single turn and waits for its authoritative terminal update.
func (d *Driver) Run(ctx context.Context, text string) (harness.Outcome, error) {
	c, t, err := d.begin(ctx, text)
	if err != nil {
		if c != nil {
			d.stopFailedRun(ctx, c)
		}
		out := d.runFailure(err)
		return out, out.RunError()
	}
	var out harness.Outcome
	select {
	case out = <-t.result:
	case <-c.readEnd:
		select {
		case out = <-t.result:
		default:
			c.awaitExit(ctx)
			out = d.runFailure(c.disconnected())
			d.stopFailedRun(ctx, c)
		}
	case <-ctx.Done():
		out = d.runFailure(ctx.Err())
	}
	if ctx.Err() != nil {
		d.stopFailedRun(ctx, c)
		return d.runFailure(ctx.Err()), ctx.Err()
	}
	return out, out.RunError()
}

func (d *Driver) stopFailedRun(ctx context.Context, c *client) {
	d.lifecycle.Lock()
	defer d.lifecycle.Unlock()
	d.mu.Lock()
	current := d.client
	d.mu.Unlock()
	if c != current {
		return
	}
	controlCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 250*time.Millisecond)
	_ = d.Abort(controlCtx)
	cancel()
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_ = d.shutdownClient(closeCtx)
}

func (d *Driver) runFailure(err error) harness.Outcome {
	kind := harness.OutcomeFailed
	if errors.Is(err, errDisconnected) {
		kind = harness.OutcomeProcessExited
	}
	return harness.Outcome{Kind: kind, Retryable: true, AttemptConsumed: true, Err: err}
}

// Close shuts down the process group and closes the event stream.
func (d *Driver) Close(ctx context.Context) error {
	d.closeOnce.Do(func() {
		d.cancel()
		go d.closeDriver()
	})
	select {
	case <-d.closeDone:
		return d.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *Driver) closeDriver() {
	defer close(d.closeDone)
	d.lifecycle.Lock()
	defer d.lifecycle.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	d.closeErr = d.shutdownClient(ctx)
	d.emitMu.Lock()
	close(d.events)
	d.emitMu.Unlock()
}

func (d *Driver) shutdownClient(ctx context.Context) error {
	d.mu.Lock()
	c := d.client
	d.client = nil
	if d.active != nil {
		d.finish(d.active, d.runFailure(errDisconnected))
		d.active = nil
	}
	d.mu.Unlock()
	if c == nil {
		return nil
	}
	return c.close(ctx)
}

// Caller holds d.mu.
func (d *Driver) finish(t *turn, out harness.Outcome) {
	if t.finished {
		return
	}
	t.finished = true
	if t.watchdog != nil {
		t.watchdog.Stop()
	}
	if t.transport != nil {
		t.transport.Stop()
	}
	if t.ready {
		d.lastTurn, d.active = t.id, nil
	}
	stats := d.stats
	out.Stats = &stats
	harness.DeliverResult(t.result, out)
}

func (d *Driver) emit(c *client, event harness.Event) {
	d.emitMu.RLock()
	defer d.emitMu.RUnlock()
	select {
	case <-d.lifetime.Done():
		return
	default:
	}
	select {
	case d.events <- event:
	case <-c.stop:
	case <-d.lifetime.Done():
	}
}

var _ harness.Driver = (*Driver)(nil)
