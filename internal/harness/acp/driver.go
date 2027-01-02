// Package acp implements lambe's second harness.Driver over the Agent
// Client Protocol (ACP): JSON-RPC 2.0 over the agent's stdio, using the
// coder/acp-go-sdk client side. ACP is lambe's gateway to the forty-plus
// agents that speak it.
//
// Protocol-to-harness mappings, each deliberate:
//
//   - Completion: ACP signals that an agent has no remaining automatic work
//     only via the session/prompt response's stop reason — the protocol's
//     stop event. The driver maps it to [harness.AgentSettledEvent] (and a
//     settled Outcome), with stopReason "cancelled" mapping to the aborted
//     flag and "max_tokens" to a retryable failure, because the last reply
//     was cut off. session/update notifications — message chunks, tool-call
//     updates, plans — are progress and never settle a run, so a streaming
//     agent cannot fool the supervisor into an early completion. Likewise
//     one completed tool call or message chunk is a milestone, not
//     completion.
//   - Interruption: [Driver.Abort] sends the session/cancel notification;
//     an agent that honors it answers the prompt with stopReason
//     "cancelled", which surfaces as a settled, aborted run.
//   - Permissions: lambe is unattended, so session/request_permission is
//     always auto-denied (the reject option when offered, else cancelled)
//     and surfaced as a [harness.DiagnosticEvent]; the agent sees the denial
//     and continues or fails on its own.
//   - Resume: advertised session/resume avoids replaying long histories;
//     session/load is the compatible fallback. Unsupported backends return
//     [ErrResumeNotSupported] rather than silently starting a new thread.
//   - Silence: ACP agents can go quiet without dying, so Run arms the
//     internal/proc watchdog on inbound-traffic silence. A silent agent is
//     killed via the group kill ladder and reported as a retryable
//     [harness.OutcomeWatchdogKilled].
package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/proc"
)

// ErrResumeNotSupported reports a backend that does not advertise session/load.
var ErrResumeNotSupported = errors.New("acp: backend does not support loading saved sessions")

// ErrSessionNotFound identifies a backend that explicitly has no saved conversation for the requested ID.
var ErrSessionNotFound = errors.New("acp: saved backend session does not exist")

// Driver tuning defaults.
const (
	// DefaultCallTimeout bounds one correlated ACP request.
	DefaultCallTimeout = 30 * time.Second
	// DefaultStopFlush bounds the wait for a stop response that raced the
	// process exit before Run concludes the process exited unsettled.
	DefaultStopFlush = 250 * time.Millisecond
)

// Options configures one ACP driver.
type Options struct {
	// SessionID loads a saved backend conversation when nonempty.
	SessionID string
	// Argv launches the agent in ACP mode, e.g. ["opencode", "acp"];
	// typically obtained from Lookup. Mutually exclusive with Agent.
	Argv []string
	// Agent is a harness-level agent name resolved through Lookup;
	// a convenience over Argv for the known agents.
	Agent string
	// Dir is the workspace directory the agent runs in and the ACP
	// session cwd; empty means the parent's directory.
	Dir string
	// CWD is the workspace path reported to the agent when it differs from
	// Dir, because Argv runs the agent on another host. Empty means Dir.
	CWD string
	// Env is the child environment; nil inherits the parent's.
	Env []string
	// Stderr receives the agent's diagnostics; never parsed as protocol.
	Stderr io.Writer
	// Logger receives driver lifecycle events; nil discards them.
	Logger *slog.Logger
	// Persist is the proc crash-recovery seam: it runs with the pgid and
	// session label after the process exists and before Start returns.
	Persist func(pgid int, session string) error
	// WaitDelay bounds post-exit pipe waits; zero means the proc default.
	WaitDelay time.Duration
	// SilenceAfter arms the silence watchdog for every run: an agent that
	// sends nothing — no updates, no responses — for this long is killed
	// via the ladder. Zero or less disables it unless MaxRun is set.
	SilenceAfter time.Duration
	// MaxRun bounds one supervised turn; zero disables the deadline.
	MaxRun time.Duration
	// TerminateGrace is the wait between kill-ladder rungs; zero means
	// the proc default.
	TerminateGrace time.Duration
	// CallTimeout bounds one correlated ACP request; zero means
	// DefaultCallTimeout.
	CallTimeout time.Duration
	// LimitHorizon is the suggested wait after a provider limit that came
	// without a reset time; zero means harness.DefaultLimitHorizon.
	LimitHorizon time.Duration
	// Stats, when set, records per-turn usage into the attempt record.
	Stats harness.TurnStatsRecorder
}

// errClosed rejects work on a driver after Close.
var errClosed = errors.New("acp: driver is closed")

// Driver drives one ACP agent process. It implements harness.Driver. Runs
// are serialized: one Run at a time. Events must be consumed concurrently
// with Run.
type Driver struct {
	opts Options
	log  *slog.Logger

	mu            sync.Mutex // guards client and turn state
	client        *client
	sessionID     string
	streaming     bool
	result        chan harness.Outcome
	abortRequests int
	stats         harness.SessionStats
	// pendingMessage buffers streamed assistant-message chunks until the
	// next boundary (tool call or stop) completes the message.
	pendingMessage string
	replaying      bool

	runMu sync.Mutex // serializes Run

	// startGate serializes spawning, so racing callers share one process. It
	// is a channel so a waiter can give up with its context.
	startGate chan struct{}

	wdMu     sync.Mutex // guards watchdog, runStart, tools
	watchdog *proc.Watchdog
	runStart time.Time           // start of the armed run
	tools    map[string]struct{} // tool calls in flight this run

	events    chan harness.Event
	emitMu    sync.RWMutex // emit holds RLock so Close never closes events under a sender
	closeOnce sync.Once
	closed    chan struct{}
}

// Interface conformance check.
var _ harness.Driver = (*Driver)(nil)

// New returns a driver for the given options. The process is not spawned
// until Start or Run.
func New(opts Options) (*Driver, error) {
	argv := opts.Argv
	if len(argv) == 0 && opts.Agent != "" {
		resolved, err := Lookup(opts.Agent)
		if err != nil {
			return nil, err
		}
		argv = resolved
	}
	if len(argv) == 0 {
		return nil, fmt.Errorf("acp: no agent argv and no agent name")
	}
	opts.Argv = argv
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if opts.CallTimeout <= 0 {
		opts.CallTimeout = DefaultCallTimeout
	}
	if opts.LimitHorizon <= 0 {
		opts.LimitHorizon = harness.DefaultLimitHorizon
	}
	return &Driver{
		opts:   opts,
		log:    logger,
		events: make(chan harness.Event, 1024),
		closed: make(chan struct{}),

		startGate: make(chan struct{}, 1),
	}, nil
}

// Capabilities reports the driver's features. Provider rate-limit and quota
// errors in prompt failures are classified into OutcomeLimitSuspected.
func (d *Driver) Capabilities() harness.Capabilities {
	return harness.Capabilities{LimitSignal: true}
}

// Start spawns the agent in ACP mode, performs the initialize handshake,
// and creates or loads a session rooted at the configured directory. The event
// loop is attached before Start returns, so no inbound update can be missed.
// Start is a no-op while the agent is connected; an agent that has disconnected
// is replaced on the same conversation, or fails with [ErrResumeNotSupported]
// when it cannot restore one.
func (d *Driver) Start(ctx context.Context) error {
	if err := d.lockStart(ctx); err != nil {
		return err
	}
	defer d.unlockStart()
	return d.start(ctx)
}

func (d *Driver) lockStart(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case d.startGate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-d.closed:
		return errClosed
	}
}

func (d *Driver) unlockStart() { <-d.startGate }

// start is Start for a caller that holds the start gate.
func (d *Driver) start(ctx context.Context) error {
	select {
	case <-d.closed:
		return errClosed
	default:
	}

	d.mu.Lock()
	old := d.client
	if old != nil {
		if !old.ended() && !old.killed.Load() {
			d.mu.Unlock()
			return nil
		}
		d.client = nil
		if d.sessionID != "" {
			d.opts.SessionID = d.sessionID
		}
	}
	d.mu.Unlock()
	if old != nil {
		// The leader may be gone while its group is not.
		if err := old.Close(context.WithoutCancel(ctx), d.opts.TerminateGrace); err != nil {
			return err
		}
	}

	dir := d.opts.CWD
	if dir == "" {
		dir = d.opts.Dir
	}
	if dir == "" {
		abs, err := filepath.Abs(".")
		if err != nil {
			return fmt.Errorf("acp: resolve cwd: %w", err)
		}
		dir = abs
	}
	client, err := startClient(clientOptions{
		Argv:       d.opts.Argv,
		Dir:        d.opts.Dir,
		Env:        d.opts.Env,
		Stderr:     d.opts.Stderr,
		Logger:     d.log,
		Session:    d.sessionID,
		Persist:    d.opts.Persist,
		WaitDelay:  d.opts.WaitDelay,
		OnActivity: d.activitySeen,
	}, d)
	if err != nil {
		return err
	}
	d.mu.Lock()
	select {
	case <-d.closed:
		// Close ran while the process was spawning and could not see it.
		d.mu.Unlock()
		return errors.Join(errClosed, client.Close(context.WithoutCancel(ctx), d.opts.TerminateGrace))
	default:
	}
	d.client = client
	d.mu.Unlock()

	ictx, cancel := context.WithTimeout(ctx, d.opts.CallTimeout)
	defer cancel()
	if err := client.initialize(ictx); err != nil {
		err = d.closeFailed(ctx, client, err)
		d.mu.Lock()
		if d.client == client {
			d.client = nil
		}
		d.mu.Unlock()
		return err
	}
	sessionID := d.opts.SessionID
	d.mu.Lock()
	d.replaying = sessionID != ""
	d.mu.Unlock()
	if sessionID == "" {
		sessionID, err = client.newSession(ictx, dir)
	} else {
		err = client.load(ictx, sessionID, dir)
	}
	if err != nil {
		err = d.closeFailed(ctx, client, err)
		d.mu.Lock()
		d.replaying = false
		if d.client == client {
			d.client = nil
		}
		d.mu.Unlock()
		return err
	}
	d.mu.Lock()
	d.sessionID = sessionID
	d.replaying = false
	// session/load replays history before returning; it is not output from the next turn.
	d.pendingMessage = ""
	d.stats = harness.SessionStats{SessionID: sessionID}
	d.mu.Unlock()
	d.log.Info("acp session ready", "session_id", sessionID, "cwd", dir)
	return nil
}

// closeFailed closes a client that failed to start and adds its exit status
// to err when it had ended by itself.
func (d *Driver) closeFailed(ctx context.Context, client *client, err error) error {
	// A failed write can precede the reader's EOF.
	disconnected := false
	select {
	case <-client.Done():
		disconnected = true
	case <-time.After(DefaultStopFlush):
	}
	if cerr := client.Close(context.WithoutCancel(ctx), d.opts.TerminateGrace); cerr != nil || !disconnected {
		return err
	}
	return harness.WithExit(err, client.WaitErr())
}

// Events returns the typed event stream; it closes when Close completes.
func (d *Driver) Events() <-chan harness.Event { return d.events }

// Prompt submits a prompt as a new ACP turn. The stop response is consumed
// by the driver's turn machinery and surfaced on the event stream; callers
// that need the turn's outcome use Run.
func (d *Driver) Prompt(ctx context.Context, text string) error {
	client, sessionID, err := d.ensureStarted(ctx)
	if err != nil {
		return err
	}
	return d.submitTurn(ctx, client, sessionID, text)
}

// steerRefusal is how long Steer waits for the agent to refuse a message sent
// into a running turn.
const steerRefusal = time.Second

// Steer sends additional user input mid-turn. ACP has no dedicated steering
// method, so this submits a second session/prompt on the same session; agents
// typically queue it against the in-flight turn. It never races a streaming
// agent into protocol errors because prompts are per-session, not per-run.
//
// The answer to that prompt can take as long as the turn, and giving up on it
// would cancel the turn. While a Run is active, Steer therefore reports only a
// prompt refusal; a later failure becomes a [harness.DiagnosticEvent]. With no
// Run active it waits for the answer, bounded by CallTimeout.
func (d *Driver) Steer(ctx context.Context, text string) error {
	client, sessionID, err := d.ensureStarted(ctx)
	if err != nil {
		return err
	}
	d.mu.Lock()
	running := d.streaming
	d.mu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, d.opts.CallTimeout)
	defer cancel()
	if !running {
		return await(cctx, func() error {
			_, err := client.prompt(cctx, sessionID, text)
			return err
		})
	}
	answered, abandoned := make(chan error), make(chan struct{})
	defer close(abandoned)
	go func() { //nolint:gosec // G118: deliberate; ending this request's context would cancel the turn.
		_, err := client.prompt(context.Background(), sessionID, text)
		select {
		case answered <- err:
			return
		case <-abandoned:
		}
		select {
		case <-client.Done(): // the Run reports a lost agent
		default:
			if err != nil {
				d.emit(harness.DiagnosticEvent{Message: "steering message failed: " + err.Error()})
			}
		}
	}()
	timer := time.NewTimer(steerRefusal)
	defer timer.Stop()
	select {
	case err := <-answered:
		return err
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// await runs call, which may block on an agent that has stopped reading stdin,
// but no longer than ctx allows. A call left behind ends with the process.
func await(ctx context.Context, call func() error) error {
	done := make(chan error, 1)
	go func() { done <- call() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Abort asks the agent to abort its current operation via the session/cancel
// notification. Agents that honor it answer the in-flight prompt with
// stopReason "cancelled" or a cancellation error.
func (d *Driver) Abort(ctx context.Context) error {
	d.mu.Lock()
	client := d.client
	sessionID := d.sessionID
	var turn chan harness.Outcome
	if client != nil && d.streaming && d.result != nil && ctx.Err() == nil {
		turn = d.result
		d.abortRequests++
	}
	d.mu.Unlock()
	if client == nil {
		return fmt.Errorf("acp: abort before start")
	}
	cctx, cancel := context.WithTimeout(ctx, d.opts.CallTimeout)
	defer cancel()
	err := await(cctx, func() error { return client.cancel(cctx, sessionID) })
	if err != nil && turn != nil {
		d.mu.Lock()
		if d.result == turn {
			d.abortRequests--
		}
		d.mu.Unlock()
	}
	return err
}

// Resume replaces an idle agent process and loads the named backend conversation.
func (d *Driver) Resume(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return fmt.Errorf("acp: resume requires a session id")
	}
	if !d.runMu.TryLock() {
		return fmt.Errorf("acp: cannot resume during an active turn")
	}
	defer d.runMu.Unlock()
	if err := d.lockStart(ctx); err != nil {
		return err
	}
	defer d.unlockStart()
	d.mu.Lock()
	old := d.client
	d.client = nil
	d.opts.SessionID = sessionID
	d.mu.Unlock()
	if old != nil {
		if err := old.Close(ctx, d.opts.TerminateGrace); err != nil {
			return err
		}
	}
	return d.start(ctx)
}

// SessionStats returns the session's current usage snapshot, accumulated
// from usage updates and per-turn usage on stop responses. ACP usage is
// unstable and optional; zeros mean the agent did not report any.
func (d *Driver) SessionStats(context.Context) (harness.SessionStats, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stats, nil
}

// Run supervises one full turn: it submits the prompt and blocks until the
// agent answers with its stop reason (the only completion signal), the
// watchdog kills a silent agent, or the process exits. Update streams,
// tool-call milestones, and message chunks never end a run early.
func (d *Driver) Run(ctx context.Context, promptText string) (harness.Outcome, error) {
	d.runMu.Lock()
	defer d.runMu.Unlock()

	client, sessionID, err := d.ensureStarted(ctx)
	if err != nil {
		out := harness.Outcome{Kind: harness.OutcomeFailed, Err: err}
		return out, err
	}

	result := make(chan harness.Outcome, 1)
	d.mu.Lock()
	d.result = result
	d.abortRequests = 0
	d.mu.Unlock()
	d.armWatchdog()
	defer d.stopWatchdog()

	d.emit(harness.AgentStartedEvent{})
	d.setStreaming(true)
	err = d.submitTurn(ctx, client, sessionID, promptText)
	if err != nil {
		// The watchdog may have killed the process while the prompt was
		// in flight; its outcome wins over the transport error. (Kept as
		// a comment, unencoded: submitTurn submits on a background
		// goroutine and never fails in flight, so this race cannot be
		// reproduced through the real protocol; the branch guards the
		// transport-error path only.)
		if out, found := d.takeResult(0); found {
			d.finishRun()
			return out, out.RunError()
		}
		d.finishRun()
		out := harness.Outcome{Kind: harness.OutcomeFailed, Err: err}
		return out, err
	}

	select {
	case out := <-result:
		d.finishRun()
		return out, out.RunError()
	case <-ctx.Done():
		return d.cancelled(ctx, client)
	case <-client.Done():
		if out, found := d.takeResult(DefaultStopFlush); found {
			d.finishRun()
			return out, out.RunError()
		}
		// The connection can end while the process lives on: it closed stdout,
		// or wrote a message over the SDK's limit. Such an agent can no longer
		// be supervised, so it is not left running.
		waitDelay := d.opts.WaitDelay
		if waitDelay <= 0 {
			waitDelay = proc.DefaultWaitDelay
		}
		timer := time.NewTimer(waitDelay)
		defer timer.Stop()
		select {
		case <-client.proc.WaitDone():
		case <-ctx.Done():
			return d.cancelled(ctx, client)
		case <-timer.C:
			d.log.Warn("agent connection ended but its process is still running; terminating it")
			if err := client.Terminate(ctx, d.opts.TerminateGrace); err != nil {
				d.log.Warn("kill ladder failed", "err", err)
			}
		}
		waitErr := client.WaitErr()
		clean := waitErr == nil
		var outErr error
		if !clean {
			outErr = fmt.Errorf("agent exited: %w", waitErr)
		}
		out := harness.Outcome{
			Kind:            harness.OutcomeProcessExited,
			ExitClean:       clean,
			Retryable:       true,
			AttemptConsumed: true,
			Err:             outErr,
		}
		return out, out.RunError()
	}
}

// Close shuts the agent down — stdin close, a grace period, then the group
// kill ladder — and closes the event stream. It is idempotent.
func (d *Driver) Close(ctx context.Context) error {
	var err error
	d.closeOnce.Do(func() {
		close(d.closed)
		err = d.shutdown(ctx)
		// An inbound notification may still be mid-emit after shutdown;
		// closing under a sender would panic or race.
		d.emitMu.Lock()
		close(d.events)
		d.emitMu.Unlock()
	})
	return err
}

// --- inbound traffic (acp.Client callbacks land here) ---

// handleUpdate maps one session/update notification onto typed events.
// Updates are progress only; none of them settle a run.
func (d *Driver) handleUpdate(n acpsdk.SessionNotification) {
	d.mu.Lock()
	replaying := d.replaying
	d.mu.Unlock()
	if replaying {
		return
	}
	u := n.Update
	switch {
	case u.AgentMessageChunk != nil:
		text := ""
		if u.AgentMessageChunk.Content.Text != nil {
			text = u.AgentMessageChunk.Content.Text.Text
		}
		d.mu.Lock()
		d.pendingMessage += text
		d.mu.Unlock()
	case u.ToolCall != nil:
		d.flushMessage()
		status := u.ToolCall.Status
		if status == "" { // the protocol default
			status = acpsdk.ToolCallStatusPending
		}
		d.observeToolCall(u.ToolCall.ToolCallId, u.ToolCall.Title, status)
	case u.ToolCallUpdate != nil:
		d.flushMessage()
		title, _ := u.ToolCallUpdate.Title.Value()
		status, ok := u.ToolCallUpdate.Status.Value()
		if !ok {
			// Unchanged status: the call may already have finished, so
			// counting it as running would exempt a hung agent from the
			// silence watchdog.
			d.emit(harness.UnknownEvent{Type: "tool_call_update"})
			return
		}
		d.observeToolCall(u.ToolCallUpdate.ToolCallId, title, status)
	case u.UsageUpdate != nil:
		d.observeUsageUpdate(u.UsageUpdate)
	default:
		d.emit(harness.UnknownEvent{Type: "session_update"})
	}
}

// observeToolCall maps tool-call status onto the started/ended pair. A
// pending or in-progress status starts the execution; completed and failed
// end it, with failed carrying IsError.
func (d *Driver) observeToolCall(id acpsdk.ToolCallId, title string, status acpsdk.ToolCallStatus) {
	name := title
	if name == "" {
		name = string(id)
	}
	d.toolInFlight(string(id), status == acpsdk.ToolCallStatusPending || status == acpsdk.ToolCallStatusInProgress)
	switch status {
	case acpsdk.ToolCallStatusPending, acpsdk.ToolCallStatusInProgress:
		d.emit(harness.ToolExecutionStartedEvent{ToolName: name})
	case acpsdk.ToolCallStatusCompleted:
		d.emit(harness.ToolExecutionEndedEvent{ToolName: name, IsError: false})
	case acpsdk.ToolCallStatusFailed:
		d.emit(harness.ToolExecutionEndedEvent{ToolName: name, IsError: true})
	default:
		d.emit(harness.UnknownEvent{Type: "tool_call_status:" + string(status)})
	}
}

// handlePermissionDenied surfaces one auto-denied permission request. Lambe
// never grants interactive approvals; the diagnostic explains why the tool
// call did not proceed.
func (d *Driver) handlePermissionDenied(toolTitle string) {
	d.log.Warn("acp permission request auto-denied", "tool", toolTitle)
	d.emit(harness.DiagnosticEvent{Message: "permission auto-denied: " + toolTitle})
}

// --- internals ---

// cancelled ends a run whose context is done: the kill ladder runs in the
// background and the run fails as retryable.
func (d *Driver) cancelled(ctx context.Context, client *client) (harness.Outcome, error) {
	// Claim the kill before returning so a Run that follows at once sees the
	// client as dying and starts a fresh process instead of reusing it.
	if client.killed.CompareAndSwap(false, true) {
		d.stopWatchdog()
		resultCh := d.currentResult()
		go d.runKill(client, "run context cancelled", resultCh) //nolint:gosec // G118: deliberate; the kill ladder must outlive the cancelled run context.
	}
	return harness.Outcome{
		Kind:            harness.OutcomeFailed,
		Retryable:       true,
		AttemptConsumed: true,
		Err:             ctx.Err(),
	}, ctx.Err()
}

// ensureStarted returns the live client and session id, starting the
// process if needed.
func (d *Driver) ensureStarted(ctx context.Context) (*client, string, error) {
	if err := d.Start(ctx); err != nil {
		return nil, "", err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.client == nil { // closed since Start returned
		return nil, "", errClosed
	}
	return d.client, d.sessionID, nil
}

// submitTurn sends the session/prompt request on a background context (the
// turn's lifetime is the agent's, not the caller's) and routes the stop
// response into the run machinery.
func (d *Driver) submitTurn(_ context.Context, client *client, sessionID string, text string) error {
	d.mu.Lock()
	turn := d.result
	d.mu.Unlock()
	go func() { //nolint:gosec // G118: deliberate; the turn's lifetime is the agent's, not the caller's context's.
		ctx, cancel := context.WithTimeout(context.Background(), d.turnDeadline())
		defer cancel()
		resp, err := client.prompt(ctx, sessionID, text)
		d.onStop(turn, resp, err)
	}()
	return nil
}

// backstopSlack is how long the prompt context outlives MaxRun.
const backstopSlack = time.Minute

// turnDeadline bounds one submitted turn when no MaxRun is configured, so a
// prompt can never wait forever independent of the watchdog. It is no substitute
// for MaxRun: a turn that keeps showing progress has no other limit.
func (d *Driver) turnDeadline() time.Duration {
	if d.opts.MaxRun > 0 {
		// The watchdog owns the MaxRun deadline and reports it as a retryable
		// watchdog kill. This context is only a backstop, so it must outlive
		// the watchdog: with an equal deadline both fired together and the
		// prompt's "context deadline exceeded" raced the kill outcome.
		return d.opts.MaxRun + backstopSlack
	}
	return 24 * time.Hour
}

// onStop is the completion path: the prompt response carries the protocol's
// stop reason, the only signal that no automatic work remains.
func (d *Driver) onStop(turn chan harness.Outcome, resp acpsdk.PromptResponse, err error) {
	d.mu.Lock()
	if turn != d.result {
		d.mu.Unlock()
		return
	}
	abortRequested := d.abortRequests > 0
	d.mu.Unlock()
	aborted := resp.StopReason == acpsdk.StopReasonCancelled || (abortRequested && isPromptCancellation(err))
	if err != nil && !aborted {
		// Peek, never take: consuming a watchdog kill outcome here would drop
		// it and leave Run without a result.
		if !d.resultPending() {
			d.setStreaming(false)
			d.emit(harness.AgentEndedEvent{})
			if isDisconnect(err) {
				return // Run reports how the process ended
			}
			now := time.Now()
			if l := harness.ClassifyLimitText(err.Error(), now); l != nil {
				wake := l.WakeAt
				if wake.IsZero() {
					wake = now.Add(d.opts.LimitHorizon)
				}
				d.deliverResult(harness.Outcome{
					Kind:            harness.OutcomeLimitSuspected,
					WakeAt:          wake,
					Confidence:      l.Confidence,
					Retryable:       true,
					AttemptConsumed: false,
					Err:             fmt.Errorf("acp session/prompt: %w", err),
				})
				return
			}
			d.deliverResult(harness.Outcome{
				Kind:            harness.OutcomeFailed,
				Err:             fmt.Errorf("acp session/prompt: %w", err),
				Retryable:       true,
				AttemptConsumed: true,
			})
		}
		return
	}
	d.flushMessage()
	d.observeUsage(resp.Usage)
	d.setStreaming(false)
	d.emit(harness.AgentEndedEvent{})
	d.emit(harness.AgentSettledEvent{Aborted: aborted})
	out := harness.Outcome{
		Kind:            harness.OutcomeSettled,
		Aborted:         aborted,
		AttemptConsumed: true,
	}
	if resp.StopReason == acpsdk.StopReasonMaxTokens {
		out.Kind, out.Retryable = harness.OutcomeFailed, true
		out.Err = fmt.Errorf("acp turn failed: %s", harness.ReasonOutputLimit)
	}
	d.mu.Lock()
	stats := d.stats
	d.mu.Unlock()
	if stats.InputTokens != 0 || stats.OutputTokens != 0 || stats.TotalTokens != 0 {
		snapshot := stats
		out.Stats = &snapshot
		if d.opts.Stats != nil {
			d.opts.Stats.RecordTurnStats(snapshot.SessionID, snapshot)
		}
	}
	d.deliverResult(out)
}

func isPromptCancellation(err error) bool {
	var rpc *acpsdk.RequestError
	if errors.As(err, &rpc) && rpc.Code == -32800 { // Request cancelled.
		return true
	}
	return internalReason(err) == context.Canceled.Error()
}

// isDisconnect reports the SDK's own error for a connection that ended before
// the prompt was answered.
func isDisconnect(err error) bool {
	return strings.HasPrefix(internalReason(err), "peer disconnected ")
}

// internalReason extracts the reason from a JSON-RPC internal error, or "".
func internalReason(err error) string {
	var rpc *acpsdk.RequestError
	if !errors.As(err, &rpc) || rpc.Code != -32603 || len(rpc.Data) == 0 {
		return ""
	}
	var data struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(rpc.Data, &data) // non-object data: no reason, same as before
	return data.Error
}

// observeUsage folds an optional per-turn usage report into the cumulative
// snapshot.
func (d *Driver) observeUsage(u *acpsdk.Usage) {
	if u == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stats.InputTokens = int64(u.InputTokens)
	d.stats.OutputTokens = int64(u.OutputTokens)
	d.stats.TotalTokens = int64(u.TotalTokens)
	if u.CachedReadTokens != nil {
		d.stats.CacheReadTokens = int64(*u.CachedReadTokens)
	}
	if u.CachedWriteTokens != nil {
		d.stats.CacheWriteTokens = int64(*u.CachedWriteTokens)
	}
}

// observeUsageUpdate folds an unstable usage_update notification into the
// snapshot, including the context-window estimate.
func (d *Driver) observeUsageUpdate(u *acpsdk.SessionUsageUpdate) {
	d.mu.Lock()
	defer d.mu.Unlock()
	used := int64(u.Used)
	if u.Size > 0 {
		d.stats.ContextTokens = &used
		d.stats.ContextWindow = int64(u.Size)
		pct := float64(u.Used) / float64(u.Size) * 100
		d.stats.ContextPercent = &pct
	}
	if u.Cost != nil && u.Cost.Currency == "USD" {
		d.stats.CostUSD = u.Cost.Amount
	}
}

// flushMessage emits the buffered assistant message, if any. ACP has no
// per-message completion notification, so a streamed message is considered
// complete at the next boundary: a tool call starting, or the turn stopping.
func (d *Driver) flushMessage() {
	d.mu.Lock()
	text := d.pendingMessage
	d.pendingMessage = ""
	d.mu.Unlock()
	if text != "" {
		d.emit(harness.MessageCompletedEvent{Role: "assistant", Text: text})
	}
}

// emit delivers one typed event, aborting when the driver closes.
func (d *Driver) emit(ev harness.Event) {
	d.emitMu.RLock()
	defer d.emitMu.RUnlock()
	select {
	case <-d.closed: // events may already be closed
		return
	default:
	}
	harness.Emit(d.events, ev, d.closed)
}

// setStreaming updates the tracked streaming state.
func (d *Driver) setStreaming(v bool) {
	d.mu.Lock()
	d.streaming = v
	d.mu.Unlock()
}

// finishRun resets per-turn streaming bookkeeping.
func (d *Driver) finishRun() {
	d.setStreaming(false)
}

// takeResult waits up to window for the active Run's outcome and reports
// whether one arrived.
func (d *Driver) takeResult(window time.Duration) (harness.Outcome, bool) {
	d.mu.Lock()
	ch := d.result
	d.mu.Unlock()
	if ch == nil {
		return harness.Outcome{}, false
	}
	if window <= 0 {
		select {
		case out := <-ch:
			return out, true
		default:
			return harness.Outcome{}, false
		}
	}
	timer := time.NewTimer(window)
	defer timer.Stop()
	select {
	case out := <-ch:
		return out, true
	case <-timer.C:
		return harness.Outcome{}, false
	}
}

// resultPending reports whether an outcome is already queued for the active
// run, without consuming it.
func (d *Driver) resultPending() bool {
	d.mu.Lock()
	ch := d.result
	d.mu.Unlock()
	return len(ch) > 0
}

// deliverResult hands one outcome to the active Run, if any.
func (d *Driver) deliverResult(out harness.Outcome) {
	d.mu.Lock()
	ch := d.result
	d.mu.Unlock()
	harness.DeliverResult(ch, out)
}

// armWatchdog arms the silence/deadline watchdog for one run. Silence means
// no inbound ACP traffic at all; every byte read from the agent resets the
// silence timer through the activity hook.
func (d *Driver) armWatchdog() {
	d.stopWatchdog()
	silence := d.opts.SilenceAfter
	maxRun := d.opts.MaxRun
	if silence <= 0 {
		silence = maxRun
	}
	if silence <= 0 {
		return
	}
	if maxRun > 0 && maxRun < silence {
		silence = maxRun
	}
	d.wdMu.Lock()
	defer d.wdMu.Unlock()
	d.runStart = time.Now()
	d.tools = map[string]struct{}{}
	d.watchdog = proc.NewWatchdog(maxRun, silence, d.onExpiry)
}

// toolInFlight records a tool call starting or finishing. A call that is
// still running keeps a quiet agent alive: see onExpiry.
func (d *Driver) toolInFlight(id string, running bool) {
	d.wdMu.Lock()
	defer d.wdMu.Unlock()
	if d.tools == nil {
		return
	}
	if running {
		d.tools[id] = struct{}{}
	} else {
		delete(d.tools, id)
	}
}

// stopWatchdog disarms the watchdog, if armed.
func (d *Driver) stopWatchdog() {
	d.wdMu.Lock()
	defer d.wdMu.Unlock()
	if d.watchdog != nil {
		d.watchdog.Stop()
		d.watchdog = nil
	}
}

// activitySeen is the liveness hook: every byte read from the agent resets
// the silence timer.
func (d *Driver) activitySeen() {
	d.wdMu.Lock()
	defer d.wdMu.Unlock()
	if d.watchdog != nil {
		d.watchdog.FrameSeen()
	}
}

// onExpiry runs the kill ladder for a silent or over-deadline agent and
// delivers the retryable watchdog-kill outcome before the ladder so a Run
// racing process-exit still reports the kill.
func (d *Driver) onExpiry(reason proc.ExpiryReason) {
	select {
	case <-d.closed:
		return
	default:
	}
	d.stopWatchdog()
	d.mu.Lock()
	client := d.client
	d.mu.Unlock()
	if client == nil {
		return
	}
	// Silence while a tool call is in flight is not a stall (a long build or
	// test run is quiet by nature): re-arm, and let only MaxRun bound it.
	if reason == proc.ReasonSilence && d.opts.SilenceAfter > 0 {
		d.wdMu.Lock()
		busy := len(d.tools) > 0
		if busy {
			remaining := time.Duration(0)
			if d.opts.MaxRun > 0 {
				remaining = max(time.Millisecond, d.opts.MaxRun-time.Since(d.runStart))
			}
			d.watchdog = proc.NewWatchdog(remaining, d.opts.SilenceAfter, d.onExpiry)
		}
		d.wdMu.Unlock()
		if busy {
			return
		}
	}
	d.kill(client, reason.String())
}

// kill delivers the retryable watchdog-kill outcome, then runs the group
// kill ladder. Idempotent per driver once closed.
func (d *Driver) kill(client *client, reason string) {
	if !client.killed.CompareAndSwap(false, true) {
		return
	}
	d.stopWatchdog()
	d.runKill(client, reason, d.currentResult())
}

// currentResult returns the active run's result channel.
func (d *Driver) currentResult() chan harness.Outcome {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.result
}

// runKill delivers the outcome to the run that was active when the kill was
// claimed, so a later run on a fresh process never receives it, then runs
// the ladder. The caller has claimed client.killed.
func (d *Driver) runKill(client *client, reason string, resultCh chan<- harness.Outcome) {
	d.log.Warn("killing acp agent process group", "reason", reason)
	harness.DeliverResult(resultCh, harness.Outcome{
		Kind:            harness.OutcomeWatchdogKilled,
		Retryable:       true,
		AttemptConsumed: true,
		Err:             fmt.Errorf("watchdog kill: %s", reason), //nolint:err113 // the typed outcome carries it; error text is diagnostic only.
	})
	ctx, cancel := context.WithTimeout(context.Background(), proc.TerminateGrace)
	defer cancel()
	if err := client.Terminate(ctx, d.opts.TerminateGrace); err != nil {
		d.log.Warn("kill ladder failed", "err", err)
	}
}

// shutdown tears the process down; it does not close the event stream.
func (d *Driver) shutdown(ctx context.Context) error {
	d.stopWatchdog()
	d.mu.Lock()
	client := d.client
	d.client = nil
	d.result = nil
	d.mu.Unlock()
	if client == nil {
		return nil
	}
	return client.Close(ctx, d.opts.TerminateGrace)
}
