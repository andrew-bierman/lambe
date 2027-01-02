package pi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/proc"
)

// Driver tuning defaults. The silence ladder mirrors the supervision
// contract: steer-probe, then kill ladder.
const (
	// DefaultCallTimeout bounds one correlated command.
	DefaultCallTimeout = 30 * time.Second
	// DefaultSteerProbeMessage is the liveness probe sent on the first
	// silence expiry.
	DefaultSteerProbeMessage = "Report your current status in one line."
	// DefaultProbeWindow bounds the wait for any response to the steer
	// probe before the kill ladder runs.
	DefaultProbeWindow = 30 * time.Second
	// DefaultLimitHorizon is how far ahead a LimitSuspected outcome
	// suggests waking.
	DefaultLimitHorizon = 15 * time.Minute
	// DefaultStatsTimeout bounds the per-turn stats fetch.
	DefaultStatsTimeout = 5 * time.Second
	// exitDrain bounds the wait for records read before the stream ended to
	// be applied. They normally are at once; a slow event consumer delays it.
	exitDrain = 30 * time.Second
)

// Options configures one Pi driver.
type Options struct {
	// Path is the pi executable; empty means "pi".
	Path string
	// Args are extra command-line arguments after the mode and session
	// arguments.
	Args []string
	// Wrap, when set, turns the complete Pi argv into the one to spawn, for
	// example an ssh command that runs Pi in a workspace on another host.
	// Dir and Env then apply only to the spawned command.
	Wrap func(argv []string) []string
	// Dir is the workspace directory Pi runs in; it controls Pi's config
	// discovery. Empty means the parent's directory.
	Dir string
	// Env is the child environment; nil inherits the parent's.
	Env []string
	// SessionID, when set, opens-or-creates the session with that id;
	// resuming is spawning again with the same id.
	SessionID string
	// Stderr receives Pi's diagnostics; never parsed as protocol.
	Stderr io.Writer
	// Logger receives driver lifecycle events; nil discards them.
	Logger *slog.Logger
	// Persist is the proc crash-recovery seam: it runs with the pgid and
	// session id after the process exists and before Start returns.
	Persist func(pgid int, session string) error
	// WaitDelay bounds post-exit pipe waits; zero means the proc default.
	WaitDelay time.Duration
	// SilenceAfter arms the silence watchdog for every run; zero disables
	// it unless MaxRun is set.
	SilenceAfter time.Duration
	// ProbeWindow bounds the escalation wait after the steer probe;
	// zero means DefaultProbeWindow.
	ProbeWindow time.Duration
	// MaxRun bounds one supervised turn; zero disables the deadline.
	MaxRun time.Duration
	// TerminateGrace is the wait between kill-ladder rungs; zero means
	// the proc default.
	TerminateGrace time.Duration
	// SteerProbeMessage is the liveness probe text; empty means
	// DefaultSteerProbeMessage.
	SteerProbeMessage string
	// LimitHorizon is the suggested wake-at lead for LimitSuspected
	// outcomes; zero means DefaultLimitHorizon.
	LimitHorizon time.Duration
	// CallTimeout bounds one correlated command; zero means
	// DefaultCallTimeout.
	CallTimeout time.Duration
	// Stats, when set, records per-turn usage into the attempt record.
	Stats harness.TurnStatsRecorder
}

// Driver drives one Pi agent process over its RPC protocol. It implements
// harness.Driver. Runs are serialized: one Run at a time. Events must be
// consumed concurrently with Run.
type Driver struct {
	opts Options
	log  *slog.Logger

	classifier *LimitClassifier
	sessionID  string // adopted from get_state when Options.SessionID is empty
	// sessionFile is where Pi keeps the conversation, from get_state.
	sessionFile string

	runMu  sync.Mutex // serializes Run
	lifeMu sync.Mutex // serializes Start, Resume and Close

	mu        sync.Mutex // guards the fields below and every turn's fields
	client    *Client
	loopDone  chan struct{}
	streaming bool
	turn      *turn               // the active Run; nil between runs
	tools     map[string]struct{} // tool executions in flight in client
	swarmSeen time.Time           // last live swarm status; zero when no swarm is live
	failure   string              // why the latest model request failed; empty once one succeeded

	swarmGrace time.Duration
	swarmStale time.Duration

	// abortSent wakes the event loop after Abort, because an idle session
	// answers an abort without settling again.
	abortSent chan struct{}

	events    chan harness.Event
	closeOnce sync.Once
	closed    chan struct{}
}

// turn is the state of one Run. Outcomes and watchdog expiries are bound to
// the turn they belong to, so a late one cannot end the next Run. Fields other
// than result are guarded by Driver.mu.
type turn struct {
	result   chan harness.Outcome // buffered; the first outcome wins
	start    time.Time
	watchdog *proc.Watchdog
	armed    int  // identifies the current watchdog; an expiry of an older one is stale
	probing  bool // the silence probe was sent and has not been answered
	held     bool // the agent settled while its swarm was still going
	// heldAborted is the aborted flag of the settle being held.
	heldAborted bool
	// abortAsked is set once Driver.Abort was called during this turn. It
	// tells lambe's own abort from one an extension made: pi-swarm aborts its
	// coordinator's turn while the members keep working.
	abortAsked bool
}

// Interface conformance check.
var _ harness.Driver = (*Driver)(nil)

// New returns a driver for the given options. The process is not spawned
// until Start, Resume, or Run.
func New(opts Options) *Driver {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if opts.SteerProbeMessage == "" {
		opts.SteerProbeMessage = DefaultSteerProbeMessage
	}
	if opts.LimitHorizon <= 0 {
		opts.LimitHorizon = DefaultLimitHorizon
	}
	if opts.CallTimeout <= 0 {
		opts.CallTimeout = DefaultCallTimeout
	}
	if opts.ProbeWindow <= 0 {
		opts.ProbeWindow = DefaultProbeWindow
	}
	return &Driver{
		opts:       opts,
		log:        logger,
		classifier: NewLimitClassifier(opts.LimitHorizon),
		swarmGrace: defaultSwarmGrace,
		swarmStale: defaultSwarmStale,
		abortSent:  make(chan struct{}, 1),
		events:     make(chan harness.Event, 1024),
		closed:     make(chan struct{}),
	}
}

// Capabilities reports the driver's features: limit detection is
// heuristic but present.
func (d *Driver) Capabilities() harness.Capabilities {
	return harness.Capabilities{LimitSignal: true}
}

// Start spawns Pi in RPC mode in the target directory: the session id is
// persisted through the proc seam before spawn returns, the event loop is
// attached before any prompt can be sent, and the streaming state is
// synced from get_state so prompt-vs-steer never races a resumed run. It is a
// no-op while the agent runs; an agent that ended since the last turn is
// replaced on the same session.
func (d *Driver) Start(ctx context.Context) error {
	d.lifeMu.Lock()
	defer d.lifeMu.Unlock()
	return d.start(ctx)
}

// start is Start for callers that hold lifeMu.
func (d *Driver) start(ctx context.Context) error {
	select {
	case <-d.closed:
		return errClosed
	default:
	}
	d.mu.Lock()
	client, busy := d.client, d.turn != nil
	d.mu.Unlock()
	if client != nil {
		// An active Run still has to report how its process ended.
		if busy || (!client.ended() && !client.killed.Load()) {
			return nil
		}
		if err := d.shutdown(context.WithoutCancel(ctx)); err != nil {
			return err
		}
		d.mu.Lock()
		if d.opts.SessionID == "" {
			d.opts.SessionID = d.sessionID
		}
		d.mu.Unlock()
	}

	path := d.opts.Path
	if path == "" {
		path = "pi"
	}
	args := []string{"--mode", "rpc"}
	if d.opts.SessionID != "" {
		args = append(args, "--session-id", d.opts.SessionID)
	}
	args = append(args, d.opts.Args...)
	if d.opts.Wrap != nil {
		argv := d.opts.Wrap(append([]string{path}, args...))
		if len(argv) == 0 {
			return errors.New("pi: Wrap returned an empty argv")
		}
		path, args = argv[0], argv[1:]
	}

	client, err := StartClient(ClientOptions{
		Path:      path,
		Args:      args,
		Dir:       d.opts.Dir,
		Env:       d.opts.Env,
		Stderr:    d.opts.Stderr,
		Logger:    d.log,
		Session:   d.opts.SessionID,
		Persist:   d.opts.Persist,
		WaitDelay: d.opts.WaitDelay,
		OnRecord:  d.recordSeen,
	})
	if err != nil {
		return err
	}
	d.mu.Lock()
	d.client = client
	loopDone := make(chan struct{})
	d.loopDone = loopDone
	d.streaming = false
	d.failure = ""
	d.tools = map[string]struct{}{}
	d.swarmSeen = time.Time{}
	d.mu.Unlock()

	go d.loop(client, loopDone)

	// Close waits for lifeMu, so it must be able to cut the handshake short.
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-d.closed:
			cancel()
		case <-sctx.Done():
		}
	}()
	if err := d.refreshState(sctx, client); err != nil {
		disconnected := client.ended() || proc.IsBrokenPipe(err)
		_ = client.Close(context.WithoutCancel(ctx), d.opts.TerminateGrace)
		if disconnected {
			err = harness.WithExit(err, client.WaitErr())
		}
		d.mu.Lock()
		if d.client == client {
			d.client = nil
		}
		d.mu.Unlock()
		<-loopDone
		return err
	}
	return nil
}

// Events returns the typed event stream; it closes when Close completes.
func (d *Driver) Events() <-chan harness.Event { return d.events }

// Prompt submits a prompt, steering instead when the agent is mid-run so
// prompting never races a streaming agent.
func (d *Driver) Prompt(ctx context.Context, text string) error {
	client, err := d.ensureRunning(ctx)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, d.opts.CallTimeout)
	defer cancel()
	_, err = d.submitPrompt(cctx, client, text)
	return err
}

// Steer queues a steering message for an in-flight run.
func (d *Driver) Steer(ctx context.Context, text string) error {
	client, err := d.ensureStarted(ctx)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, d.opts.CallTimeout)
	defer cancel()
	_, err = client.Call(cctx, Command{Type: CmdSteer, Message: text})
	return err
}

// Abort asks the agent to abort its current operation. It also ends a Run
// that is only waiting for a swarm: the session is idle then, and Pi may not
// settle again.
func (d *Driver) Abort(ctx context.Context) error {
	client, err := d.ensureStarted(ctx)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, d.opts.CallTimeout)
	defer cancel()
	d.mu.Lock()
	t := d.turn
	first := t != nil && !t.abortAsked
	if first {
		t.abortAsked = true
	}
	d.mu.Unlock()
	_, err = client.Call(cctx, Command{Type: CmdAbort})
	var refused *CommandError
	if errors.As(err, &refused) {
		if first {
			d.mu.Lock()
			t.abortAsked = false
			d.mu.Unlock()
		}
		return err
	}
	select {
	case d.abortSent <- struct{}{}:
	default: // a wake-up is already pending
	}
	return err
}

// Resume restarts the driver's process, continuing the session with the
// given backend session id: spawning with the same id opens-or-creates
// that session for the working directory.
func (d *Driver) Resume(ctx context.Context, sessionID string) error {
	d.lifeMu.Lock()
	defer d.lifeMu.Unlock()
	select {
	case <-d.closed:
		return errClosed
	default:
	}
	if err := d.shutdown(context.WithoutCancel(ctx)); err != nil {
		return err
	}
	d.mu.Lock()
	d.opts.SessionID = sessionID
	d.sessionID = ""
	d.mu.Unlock()
	return d.start(ctx)
}

// SessionStats returns the session's current usage snapshot.
func (d *Driver) SessionStats(ctx context.Context) (harness.SessionStats, error) {
	client, err := d.ensureStarted(ctx)
	if err != nil {
		return harness.SessionStats{}, err
	}
	cctx, cancel := context.WithTimeout(ctx, d.opts.CallTimeout)
	defer cancel()
	rec, err := client.Call(cctx, Command{Type: CmdGetSessionStat})
	if err != nil {
		return harness.SessionStats{}, err
	}
	return d.decodeStats(rec)
}

// Run supervises one full turn: it submits the prompt (steering if the
// agent is mid-run) and blocks until the turn settles, a provider limit is
// suspected, the watchdog kills the process group, or the process exits.
// Completion is reported only on agent_settled, never on agent_end. While a
// pi-swarm swarm started by the agent is still going, a settle is held back
// until the swarm is over and the session idle, unless Abort was called during
// this run. Every other way for a run to end applies to a held run too. A
// session that settles on a failed model request did not finish its work: the
// run is then limit-suspected or failed.
//
// Pi compacts a conversation that has outgrown its context before it answers
// the prompt, which takes a model request and often longer than CallTimeout.
// The turn's watchdog therefore bounds that wait; CallTimeout does so only when
// no watchdog is configured.
func (d *Driver) Run(ctx context.Context, promptText string) (harness.Outcome, error) {
	d.runMu.Lock()
	defer d.runMu.Unlock()

	client, err := d.ensureRunning(ctx)
	if err != nil {
		return harness.Outcome{Kind: harness.OutcomeFailed, Err: err}, err
	}
	d.mu.Lock()
	loopDone := d.loopDone
	d.mu.Unlock()

	d.classifier.Reset()
	t := d.beginTurn()
	defer d.endTurn(t)

	sctx, cancel := ctx, func() {}
	if d.opts.SilenceAfter <= 0 && d.opts.MaxRun <= 0 {
		sctx, cancel = context.WithTimeout(ctx, d.opts.CallTimeout)
	}
	ackRec, err := d.submitPrompt(sctx, client, promptText)
	cancel()
	notTaken := err != nil
	// finish reports how the turn ended, and whether that was before the agent
	// took the prompt.
	finish := func(out harness.Outcome) (harness.Outcome, error) {
		switch out.Kind {
		case harness.OutcomeFailed, harness.OutcomeProcessExited, harness.OutcomeWatchdogKilled:
			out.PromptNotTaken = notTaken
		case harness.OutcomeSettled, harness.OutcomeHandled, harness.OutcomeLimitSuspected:
		}
		return out, out.RunError()
	}
	if err != nil {
		select {
		case out := <-t.result:
			return finish(out)
		default:
		}
		// A cancelled run or a dead agent is handled below, as it is once the
		// prompt has been accepted.
		if ctx.Err() == nil && !client.ended() {
			return finish(harness.Outcome{Kind: harness.OutcomeFailed, Err: err})
		}
	}
	var ack PromptAck
	if len(ackRec.Data) > 0 {
		if jerr := json.Unmarshal(ackRec.Data, &ack); jerr != nil {
			d.log.Warn("decode prompt ack", "err", jerr)
		}
	}
	if ack.Disposition == DispositionHandled {
		// A handler consumed the prompt; no run started and no settle
		// event will follow.
		return harness.Outcome{Kind: harness.OutcomeHandled}, nil
	}

	select {
	case out := <-t.result:
		return finish(out)
	case <-ctx.Done():
		return d.cancelled(ctx, client, t)
	case <-client.Done():
		if out, found := takeResult(ctx, t, loopDone); found {
			return finish(out)
		}
		// The stream can end while the process lives on: it closed stdout,
		// or wrote a record over the frame limit. Such an agent can no
		// longer be supervised, so it is not left running.
		waitDelay := d.opts.WaitDelay
		if waitDelay <= 0 {
			waitDelay = proc.DefaultWaitDelay
		}
		timer := time.NewTimer(waitDelay)
		defer timer.Stop()
		select {
		case <-client.proc.WaitDone():
		case <-ctx.Done():
			return d.cancelled(ctx, client, t)
		case <-timer.C:
			d.log.Warn("agent output ended but its process is still running; terminating it")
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
		return finish(harness.Outcome{
			Kind:            harness.OutcomeProcessExited,
			ExitClean:       clean,
			Retryable:       true,
			AttemptConsumed: true,
			Err:             outErr,
		})
	}
}

// Close shuts the agent down — orderly stdin close, a grace period, then
// the group kill ladder — and closes the event stream. It is idempotent.
func (d *Driver) Close(ctx context.Context) error {
	var err error
	d.closeOnce.Do(func() {
		close(d.closed)
		d.lifeMu.Lock()
		defer d.lifeMu.Unlock()
		err = d.shutdown(ctx)
		close(d.events)
	})
	return err
}

// DiscardSession renames the conversation file so that the next start under
// the same session id begins a new one. The old file is kept for reading.
func (d *Driver) DiscardSession() error {
	d.mu.Lock()
	path := d.sessionFile
	d.mu.Unlock()
	if path == "" {
		return nil
	}
	if err := os.Rename(path, path+".discarded"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("discard session: %w", err)
	}
	return nil
}

// --- internals ---

// errClosed is returned for a Start or Resume after Close: a process spawned
// then would have no owner.
var errClosed = errors.New("pi driver is closed")

// cancelled ends a run whose context is done: it claims the process's kill,
// runs the ladder in the background, and fails the run as retryable. The claim
// is taken before the run hands back, so a Start that follows at once sees a
// dying agent and replaces it instead of reusing a process the ladder has not
// signaled yet.
func (d *Driver) cancelled(ctx context.Context, client *Client, t *turn) (harness.Outcome, error) {
	if client.killed.CompareAndSwap(false, true) {
		go d.runKill(client, t, "run context cancelled") //nolint:gosec // G118: deliberate; ctx is the thing being cancelled.
	}
	return harness.Outcome{
		Kind:            harness.OutcomeFailed,
		Retryable:       true,
		AttemptConsumed: true,
		Err:             ctx.Err(),
	}, ctx.Err()
}

// ensureRunning is ensureStarted for work that may replace an agent that has
// ended since the last turn.
func (d *Driver) ensureRunning(ctx context.Context) (*Client, error) {
	if err := d.Start(ctx); err != nil {
		return nil, err
	}
	return d.ensureStarted(ctx)
}

// ensureStarted returns the current client, starting the process if there is
// none.
func (d *Driver) ensureStarted(ctx context.Context) (*Client, error) {
	d.mu.Lock()
	client := d.client
	d.mu.Unlock()
	if client != nil {
		return client, nil
	}
	if err := d.Start(ctx); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.client == nil {
		return nil, errClosed
	}
	return d.client, nil
}

// submitPrompt sends prompt or steer depending on the tracked streaming
// state, so a prompt during streaming never hits the protocol error. The
// caller bounds the wait for the answer.
func (d *Driver) submitPrompt(ctx context.Context, client *Client, text string) (Record, error) {
	d.mu.Lock()
	streaming := d.streaming
	d.mu.Unlock()
	if streaming {
		d.log.Info("agent is streaming; steering instead of prompting")
		return client.Call(ctx, Command{Type: CmdSteer, Message: text})
	}
	return client.Call(ctx, Command{Type: CmdPrompt, Message: text})
}

// refreshState syncs the tracked streaming state and session id from
// get_state.
func (d *Driver) refreshState(ctx context.Context, client *Client) error {
	cctx, cancel := context.WithTimeout(ctx, d.opts.CallTimeout)
	defer cancel()
	rec, err := client.Call(cctx, Command{Type: CmdGetState})
	if err != nil {
		return fmt.Errorf("get_state: %w", err)
	}
	var state StateResponse
	if uerr := json.Unmarshal(rec.Data, &state); uerr != nil {
		return fmt.Errorf("decode get_state: %w", uerr)
	}
	d.mu.Lock()
	d.streaming = state.IsStreaming
	d.sessionFile = state.SessionFile
	if d.sessionID == "" {
		d.sessionID = state.SessionID
	}
	d.mu.Unlock()
	d.log.Info("agent state synced",
		"is_streaming", state.IsStreaming, "session_id", state.SessionID, "session_file", state.SessionFile)
	return nil
}

// eventLoop is the state only the loop goroutine touches.
type eventLoop struct {
	client *Client
	// grace runs while a held turn waits out swarmGrace; nil otherwise.
	grace *time.Timer
	// settles tracks the settles still fetching stats.
	settles sync.WaitGroup
}

// stopGrace cancels the pending completion of a held turn, if any.
func (l *eventLoop) stopGrace() {
	if l.grace != nil {
		l.grace.Stop()
		l.grace = nil
	}
}

// loop consumes client records until the stream ends, converting each to a
// typed event and applying driver state updates. After Close it keeps
// draining: an abandoned stream would block the client's reader for good.
func (d *Driver) loop(client *Client, done chan struct{}) {
	l := &eventLoop{client: client}
	defer close(done)
	defer l.settles.Wait()
	defer l.stopGrace()
	for {
		var graceOver <-chan time.Time
		if l.grace != nil {
			graceOver = l.grace.C
		}
		select {
		case rec, ok := <-client.Events():
			if !ok {
				// An exit within the grace period still completes the turn.
				if l.grace != nil {
					d.releaseHeld(l, false)
				}
				return
			}
			select {
			case <-d.closed:
			default:
				d.handleRecord(l, rec)
			}
		case <-graceOver:
			if len(client.Events()) > 0 {
				// A record that is already here may start another turn.
				l.grace.Reset(time.Millisecond)
				continue
			}
			l.grace = nil
			d.releaseHeld(l, false)
		case <-d.abortSent:
			d.releaseHeld(l, true)
		}
	}
}

// handleRecord processes one record.
func (d *Driver) handleRecord(l *eventLoop, rec Record) {
	client := l.client
	if showsProgress(rec.Type) {
		d.probeAnswered()
	}
	switch rec.Type {
	case EventAgentStart:
		l.stopGrace()
		d.mu.Lock()
		d.streaming = true
		d.failure = ""
		if d.turn != nil {
			d.turn.held = false
		}
		d.mu.Unlock()
		d.emit(harness.AgentStartedEvent{})
	case EventAgentEnd:
		// Pi still counts as streaming here: a retry, a compaction or queued
		// work may follow, and it refuses a plain prompt until it settles.
		d.emit(harness.AgentEndedEvent{WillRetry: rec.WillRetry})
	case EventAgentSettled:
		l.stopGrace()
		d.emit(harness.AgentSettledEvent{Aborted: rec.Aborted})
		d.agentSettled(l, rec.Aborted)
	case EventExtensionUI:
		d.extensionUI(l, rec)
	case EventMessageEnd:
		if rec.Message == nil {
			d.emit(harness.UnknownEvent{Type: rec.Type})
			return
		}
		ev := harness.MessageCompletedEvent{
			Role:       rec.Message.Role,
			Text:       rec.Message.Text(),
			StopReason: rec.Message.StopReason,
		}
		if ev.StopReason == "error" && rec.Message.ErrorMessage != "" {
			ev.Text = strings.TrimSpace(ev.Text + "\n" + rec.Message.ErrorMessage)
		}
		if ev.Role == "assistant" {
			d.mu.Lock()
			d.failure = ""
			switch ev.StopReason {
			case "error":
				d.failure = cmp.Or(ev.Text, "no reason given")
			case "length":
				d.failure = harness.ReasonOutputLimit
			}
			d.mu.Unlock()
		}
		d.emit(ev)
		if ev.StopReason == "error" {
			d.observeError(client, "message error: "+ev.Text)
		} else {
			d.classifier.Progress()
		}
	case EventToolExecStart:
		d.toolInFlight(rec.ToolCallID, true)
		d.emit(harness.ToolExecutionStartedEvent{ToolName: rec.ToolName})
	case EventToolExecEnd:
		d.toolInFlight(rec.ToolCallID, false)
		d.emit(harness.ToolExecutionEndedEvent{ToolName: rec.ToolName, IsError: rec.IsError})
		if rec.IsError {
			d.observeError(client, "tool error: "+rec.ToolName)
		} else {
			d.classifier.Progress()
		}
	case EventAutoRetrySt:
		d.emit(harness.AutoRetryScheduledEvent{
			Attempt:      rec.Attempt,
			MaxAttempts:  rec.MaxAttempts,
			Delay:        time.Duration(rec.DelayMs) * time.Millisecond,
			ErrorMessage: rec.ErrorMessage,
		})
		d.observeError(client, rec.ErrorMessage)
	case EventAutoRetryEnd:
		retrySuccess := rec.IsSuccess() != nil && *rec.IsSuccess()
		d.emit(harness.AutoRetryEndedEvent{Success: retrySuccess, FinalError: rec.FinalError})
		if rec.FinalError != "" {
			d.observeError(client, rec.FinalError)
		} else {
			d.classifier.Progress()
		}
	case EventExtensionErr:
		d.emit(harness.DiagnosticEvent{Message: rec.Error})
		d.observeError(client, rec.Error)
	default:
		d.emit(harness.UnknownEvent{Type: rec.Type})
	}
}

// extensionUI handles one extension UI request. lambe runs unattended, so a
// dialog is always dismissed and never approved; an extension that should go
// ahead without a user has to be configured to (pi-swarm: autoStart). A method
// this driver does not know is dismissed as well: Pi ignores a response nobody
// waits for, while an unanswered dialog would block its tool call for good.
func (d *Driver) extensionUI(l *eventLoop, rec Record) {
	switch rec.Method {
	case uiSetStatus:
		if rec.StatusKey == swarmStatusKey {
			d.swarmStatus(l, rec.StatusText)
		}
		d.emit(harness.UnknownEvent{Type: rec.Type})
	case uiNotify, uiSetWidget, uiSetTitle, uiSetEditorText:
		d.emit(harness.UnknownEvent{Type: rec.Type})
	default:
		known := rec.Method == uiSelect || rec.Method == uiConfirm || rec.Method == uiInput || rec.Method == uiEditor
		d.log.Warn("dismissing extension dialog; no user is attached",
			"method", rec.Method, "known_method", known, "title", rec.Title, "id", rec.ID)
		if err := l.client.cancelDialog(rec.ID); err != nil {
			d.log.Warn("dismiss extension dialog", "id", rec.ID, "err", err)
		}
		d.emit(harness.DiagnosticEvent{
			Message: fmt.Sprintf("extension dialog dismissed (no user attached): %s %q", rec.Method, rec.Title),
		})
	}
}

// swarmStatus applies one pi-swarm status. A swarm that ends while a turn is
// held starts the grace period after which the turn completes.
func (d *Driver) swarmStatus(l *eventLoop, text string) {
	live := swarmLive(text)
	d.mu.Lock()
	held := d.turn != nil && d.turn.held
	if live {
		d.swarmSeen = time.Now()
	} else {
		d.swarmSeen = time.Time{}
	}
	d.mu.Unlock()
	switch {
	case !held:
	case live:
		l.stopGrace()
		d.probeAnswered()
	case l.grace == nil:
		l.grace = time.NewTimer(d.swarmGrace)
	}
}

// agentSettled completes the active turn, or holds it while a swarm is still
// going. Without a swarm every settle completes it. With one, an aborted settle
// is held like any other unless lambe asked for the abort.
func (d *Driver) agentSettled(l *eventLoop, aborted bool) {
	d.mu.Lock()
	d.streaming = false
	clear(d.tools)
	t := d.turn
	hold := t != nil && !t.abortAsked && !d.swarmSeen.IsZero()
	if t != nil {
		t.held = hold
		t.heldAborted = aborted
	}
	d.mu.Unlock()
	if hold {
		d.log.Info("agent settled while its swarm is still running; holding the turn", "aborted", aborted)
		return
	}
	d.settle(l, t, aborted)
}

// releaseHeld completes the active turn if it is still held. With onAbort set
// it does so only if Abort was called during this turn, and reports the turn
// as aborted; otherwise the outcome reflects the settle that was held.
func (d *Driver) releaseHeld(l *eventLoop, onAbort bool) {
	d.mu.Lock()
	t := d.turn
	release := t != nil && t.held && (!onAbort || t.abortAsked)
	aborted := onAbort
	if release {
		t.held = false
		aborted = onAbort || t.heldAborted
	}
	d.mu.Unlock()
	if release {
		l.stopGrace()
		d.log.Info("completing the held turn", "abort_requested", onAbort)
		d.settle(l, t, aborted)
	}
}

// showsProgress reports whether an event proves that the agent itself is
// moving. Command responses, queue updates and extension UI requests do not:
// Pi sends those even when the model call or tool it waits for is stuck.
func showsProgress(eventType string) bool {
	switch eventType {
	case EventAgentStart, EventAgentEnd, EventMessageEnd, EventToolExecStart, EventToolExecEnd,
		EventAutoRetrySt, EventAutoRetryEnd,
		"turn_start", "turn_end", "message_start", "message_update", "tool_execution_update":
		return true
	default:
		return false
	}
}

// emit delivers one typed event, aborting when the driver closes.
func (d *Driver) emit(ev harness.Event) {
	harness.Emit(d.events, ev, d.closed)
}

// settle completes a run: fetch per-turn stats, record them, deliver the
// outcome to t (nil when no Run is active). The outcome is settled unless the
// last model request failed or its reply was cut off. The fetch runs off the
// loop: a burst of events ahead of the stats response would otherwise fill the
// event buffer and keep the response from ever being read.
func (d *Driver) settle(l *eventLoop, t *turn, aborted bool) {
	out := harness.Outcome{
		Kind:            harness.OutcomeSettled,
		Aborted:         aborted,
		AttemptConsumed: true,
	}
	d.mu.Lock()
	failure := d.failure
	d.mu.Unlock()
	if failure != "" && !aborted {
		out = d.failedTurn(failure)
	}
	l.settles.Go(func() {
		cctx, cancel := context.WithTimeout(context.Background(), DefaultStatsTimeout)
		defer cancel()
		if rec, err := l.client.Call(cctx, Command{Type: CmdGetSessionStat}); err == nil {
			if stats, serr := d.decodeStats(rec); serr == nil {
				out.Stats = &stats
				if d.opts.Stats != nil {
					d.opts.Stats.RecordTurnStats(d.sessionFor(stats), stats)
				}
			} else {
				d.log.Warn("decode session stats", "err", serr)
			}
		} else {
			d.log.Warn("fetch session stats", "err", err)
		}
		deliver(t, out)
	})
}

// failedTurn is the outcome of a run that ended on a failed model request or
// a reply that was cut off.
func (d *Driver) failedTurn(reason string) harness.Outcome {
	out := harness.Outcome{
		Kind: harness.OutcomeFailed, Retryable: true, AttemptConsumed: true,
		Err: fmt.Errorf("pi turn failed: %s", reason), //nolint:err113 // the typed outcome carries it; error text is diagnostic only.
	}
	if confidence := d.classifier.Classify(reason); confidence > 0 {
		out.Kind, out.AttemptConsumed = harness.OutcomeLimitSuspected, false
		out.Confidence, out.WakeAt = confidence, time.Now().Add(d.classifier.WakeHorizon())
	}
	return out
}

// decodeStats decodes a get_session_stats response into the harness type.
func (d *Driver) decodeStats(rec Record) (harness.SessionStats, error) {
	var s StatsResponse
	if err := json.Unmarshal(rec.Data, &s); err != nil {
		return harness.SessionStats{}, fmt.Errorf("decode get_session_stats: %w", err)
	}
	stats := harness.SessionStats{
		SessionID:        s.SessionID,
		InputTokens:      s.Tokens.Input,
		OutputTokens:     s.Tokens.Output,
		CacheReadTokens:  s.Tokens.CacheRead,
		CacheWriteTokens: s.Tokens.CacheWrite,
		TotalTokens:      s.Tokens.Total,
		CostUSD:          s.Cost,
	}
	if s.ContextUsage != nil {
		stats.ContextWindow = s.ContextUsage.ContextWindow
		if s.ContextUsage.Tokens != nil {
			stats.ContextTokens = s.ContextUsage.Tokens
		}
		if s.ContextUsage.Percent != nil {
			stats.ContextPercent = s.ContextUsage.Percent
		}
	}
	return stats, nil
}

// sessionFor picks the session id stats should be recorded under.
func (d *Driver) sessionFor(stats harness.SessionStats) string {
	if stats.SessionID != "" {
		return stats.SessionID
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sessionID
}

// observeError feeds the limit classifier and, on suspicion, delivers the
// retryable LimitSuspected outcome (no attempt consumed) and kills the
// process group. The kill is claimed before the outcome is delivered, for the
// reason given on cancelled: the outcome wakes Run, and a Start that follows
// it must not reuse the dying agent.
func (d *Driver) observeError(client *Client, text string) {
	if text == "" {
		return
	}
	if !d.classifier.ObserveError(text) {
		return
	}
	confidence, evidence := d.classifier.Suspicion()
	d.log.Warn("provider limit suspected",
		"confidence", confidence, "wake_horizon", d.classifier.WakeHorizon(), "evidence", evidence)
	d.mu.Lock()
	t := d.turn
	d.mu.Unlock()
	claimed := client.killed.CompareAndSwap(false, true)
	deliver(t, harness.Outcome{
		Kind:            harness.OutcomeLimitSuspected,
		WakeAt:          time.Now().Add(d.classifier.WakeHorizon()),
		Confidence:      confidence,
		Retryable:       true,
		AttemptConsumed: false,
	})
	if claimed {
		go d.runKill(client, t, "limit suspected") //nolint:gosec // G118: deliberate; the ladder must outlive the run that observed the limit.
	}
}

// takeResult returns the outcome of a turn whose stream has ended, once the
// event loop has applied every record read before that, and reports whether
// there is one.
func takeResult(ctx context.Context, t *turn, loopDone <-chan struct{}) (harness.Outcome, bool) {
	timer := time.NewTimer(exitDrain)
	defer timer.Stop()
	select {
	case out := <-t.result:
		return out, true
	case <-loopDone:
	case <-ctx.Done():
	case <-timer.C:
	}
	select {
	case out := <-t.result:
		return out, true
	default:
		return harness.Outcome{}, false
	}
}

// deliver hands one outcome to a turn, if there is one.
func deliver(t *turn, out harness.Outcome) {
	if t != nil {
		harness.DeliverResult(t.result, out)
	}
}

// beginTurn registers a new active turn and arms its watchdog. When
// SilenceAfter is unset but MaxRun is set, the deadline alone arms it.
func (d *Driver) beginTurn() *turn {
	t := &turn{result: make(chan harness.Outcome, 1), start: time.Now()}
	silence := d.opts.SilenceAfter
	if maxRun := d.opts.MaxRun; silence <= 0 || (maxRun > 0 && maxRun < silence) {
		silence = maxRun
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.turn = t
	if silence > 0 {
		d.arm(t, silence)
	}
	return t
}

// endTurn disarms the turn's watchdog and unregisters it.
func (d *Driver) endTurn(t *turn) {
	d.mu.Lock()
	defer d.mu.Unlock()
	t.disarm()
	if d.turn == t {
		d.turn = nil
	}
}

// arm replaces the turn's watchdog with one that waits silence, keeping the
// original MaxRun deadline. Caller holds mu.
func (d *Driver) arm(t *turn, silence time.Duration) {
	t.disarm()
	var remaining time.Duration
	if d.opts.MaxRun > 0 {
		remaining = max(time.Millisecond, d.opts.MaxRun-time.Since(t.start))
	}
	armed := t.armed
	t.watchdog = proc.NewWatchdog(remaining, silence, func(reason proc.ExpiryReason) {
		d.onExpiry(t, armed, reason)
	})
}

// disarm stops the watchdog and makes an expiry already under way stale.
// Caller holds Driver.mu.
func (t *turn) disarm() {
	t.armed++
	if t.watchdog != nil {
		t.watchdog.Stop()
		t.watchdog = nil
	}
}

// recordSeen is the liveness hook: every valid stdout record resets the
// silence timer.
func (d *Driver) recordSeen() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.turn != nil && d.turn.watchdog != nil {
		d.turn.watchdog.FrameSeen()
	}
}

// probeAnswered ends the probe window once the agent moves again, so its next
// quiet spell gets the full SilenceAfter and a probe of its own.
func (d *Driver) probeAnswered() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if t := d.turn; t != nil && t.probing && t.watchdog != nil {
		t.probing = false
		d.arm(t, d.opts.SilenceAfter)
	}
}

// toolInFlight records a tool execution starting or ending. A tool that is
// still running keeps a quiet agent alive: see onExpiry.
func (d *Driver) toolInFlight(id string, running bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if running {
		d.tools[id] = struct{}{}
	} else {
		delete(d.tools, id)
	}
}

// onExpiry runs the escalation ladder. The first silence expiry sends a
// steer probe and re-arms for one probe window; a second expiry, or a
// deadline expiry, aborts and runs the kill ladder, delivering a
// retryable watchdog-kill outcome. Silence while a tool execution is in
// flight is not a stall: a long build or test run is quiet by nature, so the
// silence timer re-arms instead and only MaxRun bounds the tool. The same goes
// for a held turn whose swarm reported itself recently. A held turn with a
// stale swarm gets the probe window but no steer: its session is idle, and Pi
// only queues a steer until some later turn.
func (d *Driver) onExpiry(t *turn, armed int, reason proc.ExpiryReason) {
	d.mu.Lock()
	client := d.client
	if t.armed != armed || client == nil {
		d.mu.Unlock()
		return
	}
	silenceAfter := d.opts.SilenceAfter
	held := t.held
	if reason == proc.ReasonSilence && silenceAfter > 0 {
		swarming := held && !d.swarmSeen.IsZero() && time.Since(d.swarmSeen) < d.swarmStale
		if len(d.tools) > 0 || swarming {
			t.probing = false
			d.arm(t, silenceAfter)
			d.mu.Unlock()
			return
		}
	}
	if reason == proc.ReasonDeadline || t.probing {
		t.disarm()
		d.mu.Unlock()
		d.kill(client, t, reason.String())
		return
	}
	t.probing = true
	d.arm(t, d.opts.ProbeWindow)
	d.mu.Unlock()
	if held {
		d.log.Warn("held turn went silent; its swarm stopped reporting", "silence_after", silenceAfter)
		return
	}
	d.log.Warn("silence watchdog fired; sending steer probe", "silence_after", silenceAfter)
	if err := client.Notify(Command{Type: CmdSteer, Message: d.opts.SteerProbeMessage}); err != nil {
		d.log.Warn("steer probe failed", "err", err)
	}
}

// kill aborts the agent best-effort, delivers the retryable watchdog-kill
// outcome to t, then runs the group kill ladder. The outcome is delivered
// before the ladder so a Run racing process-exit still reports the kill.
// Idempotent per process.
func (d *Driver) kill(client *Client, t *turn, reason string) {
	if !client.killed.CompareAndSwap(false, true) {
		return
	}
	d.runKill(client, t, reason)
}

// runKill is the ladder half of kill, for a caller that already holds the
// process's kill claim. A cancelled run and a suspected provider limit take
// that claim before they hand the run back and run the ladder on another
// goroutine, so the ladder never delays the return.
func (d *Driver) runKill(client *Client, t *turn, reason string) {
	d.log.Warn("killing agent process group", "reason", reason)
	ctx, cancel := context.WithTimeout(context.Background(), DefaultCallTimeout)
	defer cancel()
	_ = client.Notify(Command{Type: CmdAbort})
	deliver(t, harness.Outcome{
		Kind:            harness.OutcomeWatchdogKilled,
		Retryable:       true,
		AttemptConsumed: true,
		Err:             fmt.Errorf("watchdog kill: %s", reason), //nolint:err113 // the typed outcome carries it; error text is diagnostic only.
	})
	if err := client.Terminate(ctx, d.opts.TerminateGrace); err != nil {
		d.log.Warn("kill ladder failed", "err", err)
	}
}

// shutdown tears the process down and waits for the event loop; it does
// not close the event stream, so Resume can restart. Caller holds lifeMu.
func (d *Driver) shutdown(ctx context.Context) error {
	d.mu.Lock()
	client := d.client
	d.client = nil
	if d.turn != nil {
		d.turn.disarm()
	}
	done := d.loopDone
	d.mu.Unlock()
	if client == nil {
		return nil
	}
	err := client.Close(ctx, d.opts.TerminateGrace)
	<-done
	return err
}
