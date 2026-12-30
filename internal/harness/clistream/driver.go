// SPDX-License-Identifier: GPL-3.0-or-later

package clistream

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/proc"
)

const (
	// DefaultStartTimeout bounds process startup. Agents load MCP servers and
	// plugins before they report readiness.
	DefaultStartTimeout = time.Minute
	// DefaultLimitHorizon is the suggested wait after a provider limit that
	// came without a reset time.
	DefaultLimitHorizon = 15 * time.Minute
)

// Options configures one command-line agent.
type Options struct {
	// Protocol selects the wire format Argv speaks.
	Protocol Protocol
	// Argv is the executable and any extra flags. The driver appends the
	// protocol and session flags.
	Argv []string
	// Wrap, when set, turns the complete agent argv into the one to spawn,
	// for example an ssh command that runs the agent in a workspace on
	// another host. Dir and Env then apply only to the spawned command.
	Wrap func(argv []string) []string
	// Dir is the task workspace the agent runs in.
	Dir string
	// Env is the child environment; nil inherits the parent's.
	Env []string
	// Stderr receives the agent's diagnostics.
	Stderr io.Writer
	// SessionID resumes a saved conversation; empty starts a new one.
	SessionID string
	// Persist records the process group before Start returns. The session ID
	// is empty when the agent has not announced it yet.
	Persist func(pgid int, sessionID string) error
	// StartTimeout bounds startup; zero means DefaultStartTimeout.
	StartTimeout time.Duration
	// SilenceAfter kills a turn that produces no output for this long while
	// no tool is running. Zero disables it.
	SilenceAfter time.Duration
	// MaxRun bounds one turn, tools included. Zero disables it.
	MaxRun time.Duration
	// LimitHorizon is the wait suggested for a limit without a reset time;
	// zero means DefaultLimitHorizon.
	LimitHorizon time.Duration
}

// Driver implements harness.Driver for a stream-json command-line agent.
type Driver struct {
	opts Options

	lifecycle sync.Mutex // serializes start, resume, and shutdown
	lifetime  context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
	closeDone chan struct{}
	closeErr  error
	emitMu    sync.RWMutex // held for reading while sending on events
	events    chan harness.Event

	mu       sync.Mutex // guards the fields below
	process  *process
	stats    harness.SessionStats
	saved    bool  // the conversation exists on disk and can be resumed
	startErr error // failure the CLI reported before it was ready
	active   *turn
}

var _ harness.Driver = (*Driver)(nil)

// turn is one supervised turn. A steering message joins the turn that is
// running, so the turn lasts until the agent has answered every message.
type turn struct {
	pending  []string // messages sent but not yet answered or read
	aborting bool
	finished bool
	result   chan harness.Outcome
	// held is a success that arrived while a steering message was still
	// queued; it stands if that message turns out never to run.
	held bool
	// settled is a finished turn's outcome until its event is queued.
	settled  *harness.Outcome
	tools    map[string]struct{}
	started  time.Time
	watchdog *proc.Watchdog
}

// newUUID returns a random version 4 UUID.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails; crypto/rand aborts the program instead
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// New constructs a driver without launching the agent.
func New(opts Options) (*Driver, error) {
	if _, err := newDialect(opts.Protocol); err != nil {
		return nil, err
	}
	if len(opts.Argv) == 0 || strings.TrimSpace(opts.Argv[0]) == "" {
		return nil, fmt.Errorf("%s requires an executable", opts.Protocol)
	}
	if opts.Dir == "" {
		return nil, fmt.Errorf("%s requires a workspace directory", opts.Protocol)
	}
	dir, err := filepath.Abs(opts.Dir)
	if err != nil {
		return nil, err
	}
	opts.Dir, opts.Argv, opts.Env = dir, slices.Clone(opts.Argv), slices.Clone(opts.Env)
	if opts.StartTimeout <= 0 {
		opts.StartTimeout = DefaultStartTimeout
	}
	if opts.LimitHorizon <= 0 {
		opts.LimitHorizon = DefaultLimitHorizon
	}
	lifetime, cancel := context.WithCancel(context.Background())
	return &Driver{
		opts: opts, lifetime: lifetime, cancel: cancel, closeDone: make(chan struct{}),
		events: make(chan harness.Event, 256),
		stats:  harness.SessionStats{SessionID: opts.SessionID}, saved: opts.SessionID != "",
	}, nil
}

// Capabilities reports that provider limits are detected.
func (d *Driver) Capabilities() harness.Capabilities { return harness.Capabilities{LimitSignal: true} }

// Events returns the typed event stream; it closes when Close completes.
func (d *Driver) Events() <-chan harness.Event { return d.events }

// Start launches the agent and waits until it is ready and its conversation
// ID is known. It is a no-op while the agent runs, and resumes the
// conversation when the agent has exited since the last turn.
func (d *Driver) Start(ctx context.Context) error {
	d.lifecycle.Lock()
	defer d.lifecycle.Unlock()
	return d.start(ctx)
}

func (d *Driver) start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.lifetime.Err() != nil {
		return fmt.Errorf("%s driver is closed", d.opts.Protocol)
	}
	d.mu.Lock()
	current := d.process
	d.mu.Unlock()
	if current != nil {
		if !current.ended() {
			return nil
		}
		if err := d.stopProcess(ctx); err != nil {
			return err
		}
	}

	ctx, cancel := context.WithTimeout(ctx, d.opts.StartTimeout)
	defer cancel()
	stop := context.AfterFunc(d.lifetime, cancel)
	defer stop()

	dial, err := newDialect(d.opts.Protocol)
	if err != nil {
		return err
	}
	d.mu.Lock()
	sessionID, resume := d.stats.SessionID, d.saved
	if !resume {
		sessionID = dial.newSessionID()
	}
	d.stats, d.startErr = harness.SessionStats{SessionID: sessionID}, nil
	d.mu.Unlock()

	argv := append(slices.Clone(d.opts.Argv), dial.args(sessionID, resume)...)
	if d.opts.Wrap != nil {
		if argv = d.opts.Wrap(argv); len(argv) == 0 {
			return fmt.Errorf("%s: Wrap returned an empty argv", d.opts.Protocol)
		}
	}
	p, err := spawn(d.opts, argv, sessionID, dial, d.onLine)
	if err != nil {
		return err
	}
	if err := d.awaitReady(ctx, p); err != nil {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), exitGrace)
		defer cancel()
		return errors.Join(err, p.close(closeCtx))
	}
	d.mu.Lock()
	d.process = p
	d.mu.Unlock()
	return nil
}

func (d *Driver) awaitReady(ctx context.Context, p *process) error {
	if hello := p.dialect.handshake(); hello != nil {
		// A CLI that refuses to start closes stdin first. Its own report,
		// read below, explains more than the broken pipe.
		if err := p.write(ctx, hello); err != nil && ctx.Err() != nil {
			return fmt.Errorf("start %s: %w", p.name, err)
		}
	}
	select {
	case <-p.ready:
	case <-p.readEnd:
	case <-ctx.Done():
		return fmt.Errorf("start %s: %w", p.name, ctx.Err())
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.startErr != nil {
		return d.startErr
	}
	select {
	case <-p.ready:
		return nil
	default:
		return fmt.Errorf("start %s: %w", p.name, p.exitError())
	}
}

// Resume restarts the agent on a saved conversation.
func (d *Driver) Resume(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return fmt.Errorf("resume requires a saved %s conversation ID", d.opts.Protocol)
	}
	d.lifecycle.Lock()
	defer d.lifecycle.Unlock()
	if err := d.stopProcess(ctx); err != nil {
		return err
	}
	d.mu.Lock()
	d.stats, d.saved = harness.SessionStats{SessionID: sessionID}, true
	d.mu.Unlock()
	return d.start(ctx)
}

// SessionStats returns the conversation ID and its latest usage. Usage totals
// come from the agent; agy counts from when its process started.
func (d *Driver) SessionStats(context.Context) (harness.SessionStats, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stats, nil
}

// Prompt submits a turn, or steers the one that is running.
func (d *Driver) Prompt(ctx context.Context, text string) error {
	d.mu.Lock()
	active := d.active != nil
	d.mu.Unlock()
	if active {
		return d.Steer(ctx, text)
	}
	_, _, err := d.begin(ctx, text)
	return err
}

// Steer sends a message into the running turn. Claude Code reads it as soon
// as its current tool calls finish. agy has no mid-turn input and answers it
// right after the current response; either way the turn stays open for it.
func (d *Driver) Steer(ctx context.Context, text string) error {
	id := newUUID()
	d.mu.Lock()
	p, t := d.process, d.active
	if p == nil || t == nil {
		d.mu.Unlock()
		return fmt.Errorf("%s has no running turn to steer", d.opts.Protocol)
	}
	// Register first: the turn must not settle between the write and its reply.
	t.pending = append(t.pending, id)
	d.mu.Unlock()
	if err := p.write(ctx, p.dialect.userMessage(id, text)); err != nil {
		d.mu.Lock()
		d.dropLocked(t, id)
		d.mu.Unlock()
		d.deliver(p, t)
		return fmt.Errorf("steer %s: %w", d.opts.Protocol, err)
	}
	return nil
}

// Abort interrupts the running turn, if any. Run then returns a settled
// outcome marked Aborted.
func (d *Driver) Abort(ctx context.Context) error {
	d.mu.Lock()
	p, t := d.process, d.active
	if p == nil || t == nil {
		d.mu.Unlock()
		return nil
	}
	first := !t.aborting
	t.aborting = true
	d.mu.Unlock()
	err := p.interrupt(ctx)
	if err != nil && first {
		// The agent was not told, so whatever ends the turn is not this abort.
		d.mu.Lock()
		t.aborting = false
		d.mu.Unlock()
	}
	return err
}

// interrupt tells the agent to stop its turn.
func (p *process) interrupt(ctx context.Context) error {
	mode, msg := p.dialect.interrupt()
	if mode == interruptBySignal {
		if err := proc.Kill(p.pgid, syscall.SIGINT); err != nil && !errors.Is(err, syscall.ESRCH) {
			return fmt.Errorf("interrupt %s: %w", p.name, err)
		}
		return nil
	}
	return p.write(ctx, msg)
}

func (d *Driver) begin(ctx context.Context, text string) (*process, *turn, error) {
	if err := d.Start(ctx); err != nil {
		return nil, nil, err
	}
	id := newUUID()
	d.mu.Lock()
	p := d.process
	if p == nil || d.active != nil {
		d.mu.Unlock()
		return nil, nil, fmt.Errorf("%s is already running a turn", d.opts.Protocol)
	}
	t := &turn{pending: []string{id}, result: make(chan harness.Outcome, 1), tools: make(map[string]struct{}), started: time.Now()}
	t.watchdog = proc.NewWatchdog(d.opts.MaxRun, d.opts.SilenceAfter, func(r proc.ExpiryReason) { d.expire(p, t, r) })
	d.active, d.saved = t, true
	d.stats.TurnID = id
	started := harness.TurnStartedEvent{SessionID: d.stats.TurnSessionID(), ThreadID: d.stats.SessionID, TurnID: id, PGID: p.pgid}
	d.mu.Unlock()

	d.emit(p, harness.AgentStartedEvent{})
	d.emit(p, started)
	if err := p.write(ctx, p.dialect.userMessage(id, text)); err != nil {
		err = fmt.Errorf("prompt %s: %w", d.opts.Protocol, err)
		d.mu.Lock()
		d.finishLocked(t, harness.Outcome{Kind: harness.OutcomeFailed, Retryable: true, AttemptConsumed: true, Err: err})
		d.mu.Unlock()
		d.stopIfCurrent(ctx, p)
		return p, t, err
	}
	return p, t, nil
}

// Run submits one prompt and blocks until the turn ends.
func (d *Driver) Run(ctx context.Context, text string) (harness.Outcome, error) {
	p, t, err := d.begin(ctx, text)
	if t == nil {
		out := harness.Outcome{Kind: harness.OutcomeFailed, Retryable: true, AttemptConsumed: true, Err: err}
		return out, out.RunError()
	}
	var out harness.Outcome
	select {
	case out = <-t.result:
	case <-p.readEnd:
		// Every line read before the stream ended has been applied, so a
		// final result is already waiting if there was one.
		select {
		case out = <-t.result:
		default:
			out = d.exited(p, t)
		}
	case <-ctx.Done():
		out = harness.Outcome{Kind: harness.OutcomeFailed, Retryable: true, AttemptConsumed: true, Err: ctx.Err()}
		d.mu.Lock()
		d.finishLocked(t, out)
		d.mu.Unlock()
	}
	// Only a normal settle leaves the agent idle and reusable. After anything
	// else it may still be working, so stop it before reporting.
	if out.Kind != harness.OutcomeSettled || out.Aborted {
		d.stopIfCurrent(ctx, p)
	}
	if out.Kind == harness.OutcomeFailed {
		return out, out.Err
	}
	return out, out.RunError()
}

func (d *Driver) exited(p *process, t *turn) harness.Outcome {
	err := p.exitError()
	d.mu.Lock()
	out := harness.Outcome{Kind: harness.OutcomeProcessExited, ExitClean: p.exitClean(), Retryable: true, AttemptConsumed: true, Err: err}
	if t.aborting {
		out = harness.Outcome{Kind: harness.OutcomeSettled, Aborted: true}
	}
	d.finishLocked(t, out)
	d.mu.Unlock()
	d.deliver(p, t)
	// The turn is finished, by this call or by one racing it, so its outcome
	// is here or about to be.
	return <-t.result
}

// onLine applies one output line. It runs on the process's reader goroutine.
func (d *Driver) onLine(p *process, line []byte) {
	now := time.Now()
	up, err := p.dialect.decode(line, now)
	if err != nil {
		// Something else in the agent's process printed to stdout. It is not
		// a sign of life, and it must not end a healthy turn either.
		d.emit(p, harness.DiagnosticEvent{Message: fmt.Sprintf("ignored %s output: %v", p.name, err)})
		return
	}
	d.mu.Lock()
	if up.sessionID != "" {
		d.stats.SessionID = up.sessionID
	}
	if up.stats != nil {
		up.stats(&d.stats)
	}
	stats := d.stats
	d.mu.Unlock()

	// Emit before settling, so the final message is queued when Run returns.
	for _, ev := range up.events {
		d.emit(p, ev)
	}
	if up.result != nil {
		d.emit(p, harness.TokenUsageEvent{Stats: stats})
	}
	if up.reply != nil {
		go func() { _ = p.write(d.lifetime, up.reply) }()
	}
	if up.ready {
		p.readyOnce.Do(func() { close(p.ready) })
	}

	d.mu.Lock()
	t := d.active
	d.applyLocked(p, up, now)
	d.mu.Unlock()
	if t != nil {
		d.deliver(p, t)
	}
}

// deliver reports a settled turn: first the event, then Run's outcome, so the
// event is already queued when Run returns.
func (d *Driver) deliver(p *process, t *turn) {
	d.mu.Lock()
	out := t.settled
	t.settled = nil
	d.mu.Unlock()
	if out == nil {
		return
	}
	d.emit(p, harness.AgentSettledEvent{Aborted: out.Aborted})
	harness.DeliverResult(t.result, *out)
}

// applyLocked advances the running turn. Caller holds d.mu and then calls
// deliver.
func (d *Driver) applyLocked(p *process, up update, now time.Time) {
	select {
	case <-p.ready:
	default:
		if up.result != nil && up.result.err != nil {
			d.startErr = up.result.err
		}
		return
	}
	t := d.active
	if t == nil || d.process != p {
		return
	}
	t.watchdog.FrameSeen()
	for _, id := range up.toolsStarted {
		t.tools[id] = struct{}{}
	}
	for _, id := range up.toolsEnded {
		delete(t.tools, id)
	}
	for _, id := range up.consumed {
		if t.drop(id) {
			t.held = false // a new backend turn is running and will report
		}
	}
	for _, id := range up.cancelled {
		d.dropLocked(t, id)
	}
	switch {
	case t.finished:
	case up.limit != nil:
		d.finishLocked(t, d.limited(up.limit, now))
	case up.result != nil:
		d.resultLocked(t, up.result, now)
	}
}

func (d *Driver) resultLocked(t *turn, res *turnResult, now time.Time) {
	switch {
	case res.oldest && len(t.pending) > 0:
		t.pending = t.pending[1:]
	default:
		for _, id := range res.messages {
			t.drop(id)
		}
	}
	clear(t.tools)
	switch {
	case t.aborting:
		// Even a turn that finished first is over; the caller wants to stop.
		// A message still queued counts as aborted, so Run stops the agent
		// before it can start on that message unsupervised.
		d.finishLocked(t, harness.Outcome{Kind: harness.OutcomeSettled, Aborted: res.err != nil || len(t.pending) > 0})
	case res.limit != nil:
		d.finishLocked(t, d.limited(res.limit, now))
	case res.outage:
		d.finishLocked(t, harness.ProviderDown(res.err))
	case res.err != nil:
		d.finishLocked(t, harness.Outcome{Kind: harness.OutcomeFailed, Retryable: true, AttemptConsumed: true, Err: res.err})
	case len(t.pending) > 0:
		// Either a queued message still needs its own answer, or this result
		// belongs to work the agent started by itself.
		t.held = true
	default:
		d.finishLocked(t, harness.Outcome{Kind: harness.OutcomeSettled})
	}
}

func (d *Driver) limited(l *limit, now time.Time) harness.Outcome {
	wake := l.wakeAt
	if wake.IsZero() {
		wake = now.Add(d.opts.LimitHorizon)
	}
	return harness.Outcome{
		Kind: harness.OutcomeLimitSuspected, WakeAt: wake, Confidence: l.confidence, Retryable: true,
		Err: fmt.Errorf("%s provider limit: %s", d.opts.Protocol, l.reason),
	}
}

func (t *turn) drop(id string) bool {
	i := slices.Index(t.pending, id)
	if i < 0 {
		return false
	}
	t.pending = slices.Delete(t.pending, i, i+1)
	return true
}

// dropLocked forgets a message that will never run, settling the turn if only
// that message was keeping it open.
func (d *Driver) dropLocked(t *turn, id string) {
	if t.drop(id) && t.held && len(t.pending) == 0 {
		d.finishLocked(t, harness.Outcome{Kind: harness.OutcomeSettled})
	}
}

// finishLocked ends the turn once. A settled outcome waits for deliver; any
// other reaches Run at once. Caller holds d.mu.
func (d *Driver) finishLocked(t *turn, out harness.Outcome) {
	if t.finished {
		return
	}
	t.finished = true
	t.watchdog.Stop()
	if d.active == t {
		d.active = nil
	}
	stats := d.stats
	out.Stats = &stats
	if out.Kind == harness.OutcomeSettled {
		t.settled = &out
		return
	}
	harness.DeliverResult(t.result, out)
}

// expire handles a watchdog timer. Silence while a tool runs is normal (a
// long build prints nothing), so only MaxRun bounds that.
func (d *Driver) expire(p *process, t *turn, reason proc.ExpiryReason) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if t.finished {
		return
	}
	if reason == proc.ReasonSilence && len(t.tools) > 0 {
		remaining := time.Duration(0)
		if d.opts.MaxRun > 0 {
			remaining = max(time.Millisecond, d.opts.MaxRun-time.Since(t.started))
		}
		t.watchdog.Stop()
		t.watchdog = proc.NewWatchdog(remaining, d.opts.SilenceAfter, func(r proc.ExpiryReason) { d.expire(p, t, r) })
		return
	}
	d.finishLocked(t, harness.Outcome{
		Kind: harness.OutcomeWatchdogKilled, Retryable: true, AttemptConsumed: true,
		Err: fmt.Errorf("%s %s timeout", d.opts.Protocol, reason),
	})
	// Unblock the reader and any writer at once; Run's shutdown finishes the
	// ladder for anything that survives.
	_ = proc.Kill(p.pgid, syscall.SIGTERM)
}

// stopIfCurrent shuts p down unless it was already replaced. The agent gets its
// exit grace even when ctx is done: a cancelled turn must still be able to save
// its conversation and stop its tools.
func (d *Driver) stopIfCurrent(ctx context.Context, p *process) {
	d.lifecycle.Lock()
	defer d.lifecycle.Unlock()
	d.mu.Lock()
	current := d.process == p
	d.mu.Unlock()
	if current {
		_ = d.stopProcess(context.WithoutCancel(ctx))
	}
}

// stopProcess runs the shutdown ladder on the current process. Caller holds
// d.lifecycle.
func (d *Driver) stopProcess(ctx context.Context) error {
	d.mu.Lock()
	p := d.process
	d.process = nil
	if t := d.active; t != nil {
		d.finishLocked(t, harness.Outcome{Kind: harness.OutcomeProcessExited, Retryable: true, AttemptConsumed: true, Err: errDisconnected})
	}
	d.mu.Unlock()
	if p == nil {
		return nil
	}
	return p.close(ctx)
}

// Close shuts the agent down and closes the event stream. It is idempotent.
func (d *Driver) Close(ctx context.Context) error {
	d.closeOnce.Do(func() {
		d.cancel()
		// The ladder gets the caller's deadline but not its return: an
		// abandoned Close still finishes killing the agent.
		go d.finishClose(context.WithoutCancel(ctx))
	})
	select {
	case <-d.closeDone:
		return d.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *Driver) finishClose(ctx context.Context) {
	defer close(d.closeDone)
	d.lifecycle.Lock()
	defer d.lifecycle.Unlock()
	d.closeErr = d.stopProcess(ctx)
	d.emitMu.Lock()
	close(d.events)
	d.emitMu.Unlock()
}

// emit delivers one event unless the process or driver is shutting down, so
// an unread stream never blocks teardown.
func (d *Driver) emit(p *process, ev harness.Event) {
	d.emitMu.RLock()
	defer d.emitMu.RUnlock()
	if d.lifetime.Err() != nil {
		return
	}
	select {
	case d.events <- ev:
	case <-p.stop:
	case <-d.lifetime.Done():
	}
}
