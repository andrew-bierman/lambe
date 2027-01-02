package daemon

// This file is the wiring for units this package consumes but does not own:
// the harness driver (Pi by default, ACP by configuration) adapted to the
// symphony AgentRunner seam, and the verified-completion gate runner.
// DefaultWire is the Options.Wire implementation the lambe binary installs.
import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/harness"
	acpdrv "github.com/andrew-bierman/lambe/internal/harness/acp"
	"github.com/andrew-bierman/lambe/internal/harness/appserver"
	"github.com/andrew-bierman/lambe/internal/harness/clistream"
	pidrv "github.com/andrew-bierman/lambe/internal/harness/pi"
	"github.com/andrew-bierman/lambe/internal/logging"
	"github.com/andrew-bierman/lambe/internal/mcp"
	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/remote"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
	"github.com/andrew-bierman/lambe/internal/worker"
)

// Driver lifecycle bounds. A wedged agent shutdown must never stall the
// loop, and the persist seam must never hang a turn start.
const (
	// driverCloseBound bounds one driver Close call.
	driverCloseBound = 30 * time.Second
	// persistBound is the floor for one persist-seam tracker round trip; the
	// effective bound is raised to the bd write timeout so a slow hub is not
	// cut off before bd's own limit.
	persistBound = 10 * time.Second
	// Leave time for subprocess cleanup before the daemon's shutdown deadline.
	persistTransactionBound = ShutdownBound - 5*time.Second
	// settleDrainBound bounds how long a settled turn waits for the
	// event drain to deliver the final assistant message.
	settleDrainBound = 500 * time.Millisecond
)

// DefaultWire fills the Assembly with the first-party implementations: the
// configured harness driver as the agent runner, and the gate runner over
// the primary tracker's formula directory. The gate hub doubles as the
// escalation KV store, so counters persist in the same tracker metadata as
// the work itself.
func DefaultWire(cfg *config.Config, bdBin, actor string) func(*Assembly) error {
	return func(asm *Assembly) error {
		for _, h := range cfg.Harnesses() {
			one := *cfg
			one.Harness = h
			if _, err := HarnessCommand(&one); err != nil {
				return err
			}
		}
		log := logging.Default()

		primary := config.Tracker{}
		if len(cfg.Trackers) > 0 {
			primary = cfg.Trackers[0]
		}
		var hub gateStore
		var persist func(string, int) error
		switch primary.Type {
		case "command":
			command, err := tracker.NewCommand(primary.Command, primary.Path, actor)
			if err != nil {
				return err
			}
			hub = commandGateStore{command}
			save := newAttemptPersisterFrom(func(context.Context) (tracker.Tracker, error) {
				return command, nil
			}, log, proc.ProcessIdentity)
			persist = func(sessionID string, pgid int) error {
				return save(context.Background(), sessionID, pgid)
			}
		case "github-project", "github":
			gh, err := newGitHubProjectTracker(primary, actor)
			if err != nil {
				return fmt.Errorf("wire github project tracker: %w", err)
			}
			if asm.Trackers == nil {
				asm.Trackers = []tracker.Tracker{gh}
			}
			hub = githubGateStore{gh}
			save := newAttemptPersisterFrom(func(context.Context) (tracker.Tracker, error) {
				return gh, nil
			}, log, proc.ProcessIdentity)
			persist = func(sessionID string, pgid int) error {
				return save(context.Background(), sessionID, pgid)
			}
		default:
			beads, err := gate.NewBdHub(bdBin, primary.Path, actor)
			if err != nil {
				return fmt.Errorf("wire gate hub: %w", err)
			}
			// Older bd versions fall back to blocked when the custom status is unavailable.
			bootCtx, cancelBoot := context.WithTimeout(context.Background(), persistBound)
			if err := beads.EnsureNeedsHumanStatus(bootCtx); err != nil {
				log.Warn("needs-human custom status not configured; escalations will park as blocked", "error", err)
			}
			cancelBoot()
			hub = beads
			persist = newAttemptPersister(bdBin, primary.Path, actor, log)
		}
		esc := gate.NewEscalator(hub)
		if attemptCap := cfg.Supervisor.AttemptCap; attemptCap > 0 {
			esc.AttemptCap = attemptCap
		}
		gates := gate.NewRunner(primary.FormulasDir(), hub, esc, actor, log)
		gates.CheckTimeout = gateCheckTimeout(cfg)
		gates.ReviewBuilder = func(req symphony.GateRequest) symphony.HarnessChoice {
			name := cfg.HarnessFor(req.Issue.Labels)
			if name == "" {
				name = "pi"
			}
			return symphony.HarnessChoice{Name: name}
		}
		asm.Gates = gates

		name := "pi"
		if cfg.Harness != "" {
			name = cfg.Harness
		}
		log.Info("agent harness configured", "harness", name)
		runner := newHarnessRunner(name, cfg)
		runner.persist = persist
		asm.Runner = runner
		return nil
	}
}

// githubGateStore adapts the GitHub Project tracker to the gate writeback
// contract, translating its sentinel errors onto gate's close sentinels.
type githubGateStore struct {
	*tracker.GitHubProject
}

// Close moves the issue to Done and closes it, translating lost race and
// comment-only failures into the gate's sentinel errors.
func (s githubGateStore) Close(ctx context.Context, issue, assignee, reason string) error {
	err := s.GitHubProject.Close(ctx, issue, assignee, reason)
	if errors.Is(err, tracker.ErrLostRace) {
		err = errors.Join(gate.ErrCloseRace, err)
	}
	if errors.Is(err, tracker.ErrCloseComment) {
		err = errors.Join(gate.ErrCloseComment, err)
	}
	return err
}

var _ gateStore = githubGateStore{}

// harnessRunner adapts harness drivers to the symphony AgentRunner seam.
// One driver belongs to one issue workspace. Pi reopens the stable backend
// session; ACP currently creates a new conversation after process retirement.
type harnessRunner struct {
	name     string
	live     *liveView
	cfg      *config.Config
	workflow func() *symphony.Workflow
	// hosts finds worker hosts; nil means agents only run on this host.
	hosts hostLookup

	// persist records an agent process group id onto the session's
	// latest attempt bead for crash recovery; nil disables the seam.
	persist func(sessionID string, pgid int) error
	// factory constructs drivers; nil means newDriver. Tests substitute
	// fakes here.
	factory func(req symphony.TurnRequest) (harness.Driver, error)

	mu      sync.Mutex
	drivers map[string]*supervisedDriver
}

func newHarnessRunner(name string, cfg *config.Config) *harnessRunner {
	return &harnessRunner{name: name, cfg: cfg, drivers: make(map[string]*supervisedDriver)}
}

// supervisedDriver pairs one driver with its event-drain goroutine. The
// drain keeps the driver's buffered event stream flowing (a full stream
// blocks the driver's emit path and gets a healthy agent watchdog-killed)
// and remembers the last assistant message so a settled turn can hand the
// agent's own summary to the gate.
type supervisedDriver struct {
	drv harness.Driver
	// host is where the agent runs, and remote is its process there; remote
	// is nil on this host.
	host     string
	remote   *remoteAgent
	done     chan struct{} // closed when the drain goroutine exits
	barriers chan chan struct{}

	mu            sync.Mutex
	lastAssistant string
	onEvent       func(harness.Event)
}

type agentStderr struct{ log *slog.Logger }

func (w agentStderr) Write(p []byte) (int, error) {
	w.log.Warn("agent stderr", "output", string(p))
	return len(p), nil
}

func newSupervisedDriver(drv harness.Driver) *supervisedDriver {
	return &supervisedDriver{drv: drv, done: make(chan struct{}), barriers: make(chan chan struct{})}
}

// drain consumes the driver's event stream until Close closes it, logging
// each event at debug level and tracking the last assistant message.
func (sd *supervisedDriver) drain(log *slog.Logger) {
	defer close(sd.done)
	log = log.With("component", "harness")
	events := sd.drv.Events()
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return
			}
			sd.recordEvent(ev, log)
		case barrier := <-sd.barriers:
			// Run has returned; consume its queued events before acknowledging.
			for len(events) > 0 {
				sd.recordEvent(<-events, log)
			}
			close(barrier)
		}
	}
}

func (sd *supervisedDriver) recordEvent(ev harness.Event, log *slog.Logger) {
	if sd.onEvent != nil {
		sd.onEvent(ev)
	}
	switch event := ev.(type) {
	case harness.TurnStartedEvent:
		log.Info("agent turn started", "session_id", event.SessionID, "thread_id", event.ThreadID, "turn_id", event.TurnID, "pgid", event.PGID)
	case harness.TokenUsageEvent:
		log.Debug("agent token usage", "session_id", event.Stats.TurnSessionID(), "total_tokens", event.Stats.TotalTokens)
	case harness.RateLimitsEvent:
		log.Debug("agent rate limits", "bucket", event.Snapshot.ID, "reached_type", event.Snapshot.ReachedType)
	}
	if msg, ok := ev.(harness.MessageCompletedEvent); ok && msg.Role == "assistant" && msg.Text != "" {
		sd.mu.Lock()
		sd.lastAssistant = msg.Text
		sd.mu.Unlock()
	}
	log.Debug("agent event", "type", fmt.Sprintf("%T", ev))
}

// resetAssistant forgets the previous turn's message so a settled turn
// reports this turn's summary, not a stale one.
func (sd *supervisedDriver) resetAssistant() {
	sd.mu.Lock()
	defer sd.mu.Unlock()
	sd.lastAssistant = ""
}

// awaitAssistantText synchronizes with the event reader after Run returns,
// so the gate sees the final assistant message rather than an earlier one.
func (sd *supervisedDriver) awaitAssistantText(bound time.Duration) string {
	timer := time.NewTimer(bound)
	defer timer.Stop()
	barrier := make(chan struct{})
	select {
	case sd.barriers <- barrier:
		select {
		case <-barrier:
		case <-sd.done:
		case <-timer.C:
		}
	case <-sd.done:
	case <-timer.C:
	}
	sd.mu.Lock()
	defer sd.mu.Unlock()
	return sd.lastAssistant
}

// close shuts the driver down under a bounded context so a wedged agent
// shutdown cannot stall the loop. For an agent on a worker host it then stops
// the agent there, keeping half the time for that, and returns its result.
func (sd *supervisedDriver) close(ctx context.Context, bound time.Duration) (worker.AgentState, error) {
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	if sd.remote == nil {
		_ = sd.drv.Close(ctx)
		return "", nil
	}
	closeCtx, cancelClose := context.WithTimeout(ctx, bound/2)
	defer cancelClose()
	_ = sd.drv.Close(closeCtx)
	state, err := sd.remote.stop(ctx)
	if err != nil {
		logging.Default().Warn("remote agent not confirmed stopped", "host", sd.host, "error", err)
	}
	return state, err
}

// RunTurn implements symphony.AgentRunner: it drives exactly one turn on
// the issue's driver and maps the typed harness outcome onto the loop's
// turn exits. Settled is the only completion signal; a suspected provider
// limit defers the attempt without consuming it. Supervision outcomes that
// leave the driver's process dead (watchdog kill, limit kill, exit,
// outright failure) retire the driver so the next turn starts fresh
// instead of reusing a Start no-op.
func (r *harnessRunner) RunTurn(ctx context.Context, req symphony.TurnRequest) (symphony.TurnResult, error) {
	if err := ctx.Err(); err != nil {
		return symphony.TurnResult{Exit: symphony.TurnFailure}, err
	}
	name, cfg := r.harnessFor(req)
	isPi := cfg.Profile(name).Driver == "pi"
	backend := backendKey(name, cfg)
	origin := req.ThreadHarness
	if origin == "" {
		origin = backend // saved by a version that did not record it, on this host
	}
	if req.Harness.Model != "" {
		// Another model starts over instead of inheriting the conversation.
		backend += "@" + req.Harness.Model
	}
	if req.Host != symphony.LocalHost {
		// Saved conversations live on the host that held them.
		backend += "@" + req.Host
	}
	foreign := origin != backend || (!isPi && req.ThreadID == r.sessionID(req.SessionID))
	if foreign && req.ThreadID != "" {
		if req.Turn > 1 {
			return symphony.TurnResult{Exit: symphony.TurnFailure}, symphony.ErrRestartFromFullPrompt
		}
		r.issueLog(req).Warn("harness or host changed; starting from the full task prompt", "issue", req.SessionID)
		req.ThreadID = ""
		if isPi {
			req.ThreadID = r.sessionID(req.SessionID) + "-" + rand.Text()
		}
	}
	sd, err := r.open(ctx, req)
	if threadUnavailable(err) && ctx.Err() == nil && req.Turn == 1 && req.ThreadID != "" {
		// Reconstruct at a full-prompt boundary; a continuation fragment cannot replace lost context.
		r.issueLog(req).Warn("saved conversation unavailable; reconstructing from the full task prompt", "issue", req.SessionID, "thread", req.ThreadID, "error", err)
		_, _ = r.retire(req.SessionID, sd)
		req.ThreadID = ""
		sd, err = r.open(ctx, req)
	}
	if err != nil {
		if req.Turn > 1 && threadUnavailable(err) {
			return symphony.TurnResult{Exit: symphony.TurnFailure}, symphony.ErrRestartFromFullPrompt
		}
		return symphony.TurnResult{Exit: symphony.TurnFailure}, err
	}
	if err := ctx.Err(); err != nil {
		_, _ = r.retire(req.SessionID, sd)
		return symphony.TurnResult{Exit: symphony.TurnFailure}, err
	}
	thread := r.sessionID(req.SessionID)
	previousTurn := ""
	if isPi {
		if req.ThreadID != "" {
			thread = req.ThreadID
		}
	} else {
		stats, statsErr := sd.drv.SessionStats(ctx)
		if statsErr != nil || stats.SessionID == "" {
			_, _ = r.retire(req.SessionID, sd)
			unbound := fmt.Errorf("%w: backend did not supply its session identity", proc.ErrBindingUnavailable)
			if statsErr != nil {
				unbound = fmt.Errorf("%w: %w", unbound, statsErr)
			}
			return symphony.TurnResult{Exit: symphony.TurnFailure}, unbound
		}
		thread, previousTurn = stats.SessionID, stats.TurnID
	}
	if req.RecordThread != nil {
		if err := req.RecordThread(thread, backend); err != nil {
			_, _ = r.retire(req.SessionID, sd)
			return symphony.TurnResult{Exit: symphony.TurnFailure}, fmt.Errorf("%w: save backend session: %w", proc.ErrBindingUnavailable, err)
		}
	}
	if err := ctx.Err(); err != nil {
		_, _ = r.retire(req.SessionID, sd)
		return symphony.TurnResult{Exit: symphony.TurnFailure}, err
	}
	if sd.remote != nil && sd.remote.disconnected() {
		return symphony.TurnResult{Exit: symphony.TurnFailure}, r.failBeforePrompt(ctx, req.SessionID, sd, errors.New("ssh client exited before the prompt was sent"), true)
	}
	sd.resetAssistant()
	endTurn := func() {}
	if r.live != nil && r.live.registry != nil {
		endTurn = r.live.registry.usage.turn()
	}
	outcome, err := sd.drv.Run(ctx, req.Prompt)
	endTurn()
	if outcome.PromptNotTaken && (sd.remote == nil || !sd.remote.disconnected()) {
		cause := outcome.Err
		if cause == nil {
			cause = errors.New("agent exited")
		}
		err = fmt.Errorf("%w: %w", symphony.ErrPromptNotTaken, cause)
	}
	if !isPi { // Pi has no turn ids, and reading its stats is a request to the agent.
		// An unchanged turn means the backend never opened this one.
		stats, _ := sd.drv.SessionStats(ctx)
		if id := stats.TurnSessionID(); id != "" && stats.TurnID != previousTurn {
			r.issueLog(req).Info("agent turn ended", "session_id", id, "outcome", outcome.Kind.String(), "error", err)
		}
	}
	if deadOutcome(outcome.Kind) {
		_, _ = r.retire(req.SessionID, sd)
	}
	res := symphony.TurnResult{ThreadID: thread, ThreadHarness: backend}
	switch outcome.Kind {
	case harness.OutcomeSettled:
		res.Exit = symphony.TurnSuccess
		res.Settled = true
	case harness.OutcomeLimitSuspected:
		res.Exit = symphony.TurnDeferred
		res.WakeAt = outcome.WakeAt
	case harness.OutcomeWatchdogKilled:
		res.Exit = symphony.TurnTimeout
	default:
		res.Exit = symphony.TurnFailure
	}
	if outcome.Kind == harness.OutcomeSettled {
		// The gate judges the agent's own account of the work; prefer
		// the last assistant message over bare outcome diagnostics.
		res.Output = sd.awaitAssistantText(settleDrainBound)
	}
	if res.Output == "" && outcome.Err != nil {
		res.Output = outcome.Err.Error()
	}
	return res, err
}

// CloseSession implements symphony.SessionCloser: it shuts the issue's
// driver down under a bounded context and forgets it. The next turn for
// the issue constructs a fresh driver resuming the same backend session.
func (r *harnessRunner) CloseSession(ctx context.Context, sessionID string) {
	r.mu.Lock()
	sd, ok := r.drivers[sessionID]
	if ok {
		delete(r.drivers, sessionID)
	}
	r.mu.Unlock()
	if !ok {
		return
	}
	bound := driverCloseBound
	if deadline, ok := ctx.Deadline(); ok {
		bound = min(bound, time.Until(deadline))
	}
	_, _ = sd.close(context.WithoutCancel(ctx), bound)
}

// DiscardSession implements symphony.SessionDiscarder. A driver that cannot
// discard its conversation is only closed.
func (r *harnessRunner) DiscardSession(ctx context.Context, sessionID string) {
	r.mu.Lock()
	sd := r.drivers[sessionID]
	r.mu.Unlock()
	if sd != nil {
		if d, ok := sd.drv.(interface{ DiscardSession() error }); ok {
			if err := d.DiscardSession(); err != nil {
				slog.Default().Warn("discard agent session", "issue", sessionID, "error", err)
			}
		}
	}
	r.CloseSession(ctx, sessionID)
}

// open returns the session's started driver. A failure to start a remote
// agent retires the driver, because its launch cannot be repeated.
func (r *harnessRunner) open(ctx context.Context, req symphony.TurnRequest) (*supervisedDriver, error) {
	sd, err := r.driverFor(ctx, req)
	if err != nil {
		return nil, err
	}
	err = sd.drv.Start(ctx)
	if err != nil && sd.remote != nil {
		err = r.failBeforePrompt(ctx, req.SessionID, sd, err, false)
	}
	return sd, r.startFailure(ctx, err)
}

// startFailure marks err as the harness's fault, so that the loop can fail
// over, unless something else kept the agent from starting: shutdown, a lost
// conversation or host, or a process record that could not be saved. The
// Symphony profile has no failover and keeps the plain error.
func (r *harnessRunner) startFailure(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil || r.workflow != nil || threadUnavailable(err) ||
		errors.Is(err, remote.ErrUnreachable) || errors.Is(err, proc.ErrBindingUnavailable) {
		return err
	}
	return fmt.Errorf("%w: %w", symphony.ErrHarnessStart, err)
}

// driverFor returns the supervised driver for the session, constructing
// and draining a new one when none is live on the requested host.
func (r *harnessRunner) driverFor(ctx context.Context, req symphony.TurnRequest) (*supervisedDriver, error) {
	r.mu.Lock()
	live, ok := r.drivers[req.SessionID]
	r.mu.Unlock()
	if ok {
		if live.host == req.Host && (live.remote == nil || !live.remote.disconnected()) {
			return live, nil
		}
		_, _ = r.retire(req.SessionID, live)
	}
	var agent *remoteAgent
	if req.Host != symphony.LocalHost {
		var err error
		if agent, err = r.prepareAgent(ctx, req); err != nil {
			return nil, err
		}
	}
	var drv harness.Driver
	var err error
	if r.factory != nil {
		drv, err = r.factory(req)
	} else {
		drv, err = r.newDriver(req, agent)
	}
	if err != nil {
		if agent != nil {
			_, _ = agent.stop(ctx)
		}
		return nil, r.startFailure(ctx, err)
	}
	sd := newSupervisedDriver(drv)
	sd.host, sd.remote = req.Host, agent
	if r.live != nil {
		counter := ""
		if name, cfg := r.harnessFor(req); cfg.Profile(name).Driver == "agy" {
			counter = rand.Text() // agy counts per process, not per conversation
		}
		sd.onEvent = func(ev harness.Event) {
			r.live.event(issueOf(req), ev)
			if r.live.registry != nil {
				r.live.registry.usage.observe(counter, ev)
			}
		}
	}
	r.mu.Lock()
	r.drivers[req.SessionID] = sd
	r.mu.Unlock()
	go sd.drain(r.issueLog(req))
	return sd, nil
}

// issueLog is the logger for one issue's agent. In Symphony mode it carries
// the identity fields §13.1 requires.
func (r *harnessRunner) issueLog(req symphony.TurnRequest) *slog.Logger {
	log := logging.Default()
	if r.workflow != nil {
		log = log.With("issue_id", req.Issue.ID, "issue_identifier", req.Issue.Identifier)
	}
	return log
}

// retire closes a dead driver and removes it from the table (only when it
// is still the mapped one) so the next turn constructs a fresh driver. For a
// worker host it returns what became of the agent there.
func (r *harnessRunner) retire(sessionID string, sd *supervisedDriver) (worker.AgentState, error) {
	r.mu.Lock()
	if r.drivers[sessionID] == sd {
		delete(r.drivers, sessionID)
	}
	r.mu.Unlock()
	return sd.close(context.Background(), driverCloseBound)
}

// deadOutcome reports whether a run outcome leaves the driver's process
// unusable: watchdog and limit kills tear down the process group, an exit
// or outright failure means there is nothing left to reuse. Settled and
// handled turns leave a live process for the session's next turn.
func deadOutcome(kind harness.OutcomeKind) bool {
	switch kind {
	case harness.OutcomeSettled, harness.OutcomeHandled:
		return false
	default:
		return true
	}
}

func threadUnavailable(err error) bool {
	return errors.Is(err, acpdrv.ErrSessionNotFound) ||
		errors.Is(err, acpdrv.ErrResumeNotSupported) ||
		errors.Is(err, appserver.ErrThreadUnavailable) ||
		errors.Is(err, clistream.ErrSessionUnavailable)
}

// streamProtocols maps driver names to the CLIs driven over stream-json.
var streamProtocols = map[string]clistream.Protocol{
	"claude": clistream.ProtocolClaude,
	"agy":    clistream.ProtocolAgy,
}

// newDriver constructs the configured harness driver bound to one issue's
// workspace and derived session id, wiring the persist seam so the process
// group id lands on the session's attempt bead before Start returns. With a
// remote agent the process is an ssh client: it keeps the daemon's
// environment, while the agent's overrides were already sent to its host.
func (r *harnessRunner) newDriver(req symphony.TurnRequest, agent *remoteAgent) (harness.Driver, error) {
	sess := r.sessionID(req.SessionID)
	if req.ThreadID != "" {
		sess = req.ThreadID
	}
	name, cfg := r.harnessFor(req)
	if cfg == nil {
		cfg = &config.Config{Harness: name}
	}
	profile := cfg.Profile(name)
	persist := recordAgent(req, r.persistFor(issueOf(req)))
	overlay := profile.Env
	if req.Run != nil {
		overlay = append(slices.Clone(overlay), req.Run.Env...)
	}
	env := agentEnvironment(overlay, cfg.Git)
	model := req.Harness.Model
	if req.AgentMark != "" {
		env = append(env, proc.AgentRunEnv+"="+req.AgentMark)
	}
	stderr := agentStderr{log: r.issueLog(req).With("session", sess)}
	dir, cwd := req.Workspace, ""
	wrap := func(argv []string) []string { return argv }
	if agent != nil {
		dir, cwd, env = remoteClientDir, req.Workspace, nil
		wrap, persist = agent.agent.Argv, agent.persist(persist)
	}
	if r.workflow != nil {
		wf := r.workflow()
		command, childEnv := symphonyChildEnvironment(wf, env)
		readTimeout := wf.CodexReadTimeout
		var clientPersist func(int, string) error
		if agent != nil {
			childEnv = nil
			readTimeout = max(readTimeout, remoteReadTimeout)
			clientPersist = persist
		}
		return appserver.New(appserver.Options{
			Argv: wrap([]string{"bash", "-lc", command}), Dir: dir, CWD: cwd, Persist: clientPersist,
			Env: childEnv, Stderr: stderr, ThreadID: req.ThreadID, ReadTimeout: readTimeout,
			ApprovalPolicy: wf.CodexApprovalPolicy, ThreadSandbox: wf.CodexThreadSandbox,
			TurnSandboxPolicy: wf.CodexTurnSandboxPolicy,
			SilenceAfter:      wf.CodexStallTimeout, TurnSilenceAfter: wf.CodexTurnTimeout,
		})
	}
	if profile.Driver == "pi" {
		argv, err := HarnessCommand(cfg)
		if err != nil {
			return nil, err
		}
		return pidrv.New(pidrv.Options{Path: argv[0], Args: slices.Concat(argv[1:], modelArgs(profile.Driver, model)), Wrap: wrap, SessionID: sess, Dir: dir, Env: env, Logger: logging.Default(), Stderr: stderr, Persist: persist, SilenceAfter: silenceTimeout(cfg), MaxRun: turnTimeout(cfg), ProbeWindow: cfg.Supervisor.ProbeWindow}), nil
	}
	var argv []string
	var err error
	var readTimeout time.Duration
	if agent != nil {
		// The executable and its runtime are the worker host's.
		argv, err = HarnessCommand(cfg)
		readTimeout = remoteReadTimeout
	} else {
		argv, err = launchCommand(cfg)
	}
	if err != nil {
		return nil, err
	}
	if protocol, ok := streamProtocols[profile.Driver]; ok {
		return clistream.New(clistream.Options{
			Protocol: protocol, Argv: slices.Concat(argv, modelArgs(profile.Driver, model)), Wrap: wrap, Dir: dir, Env: env, SessionID: req.ThreadID,
			Stderr: stderr, Persist: persist, SilenceAfter: silenceTimeout(cfg), MaxRun: turnTimeout(cfg),
		})
	}
	argv = wrap(argv)
	if profile.Driver == "codex-app-server" {
		return appserver.New(appserver.Options{
			Argv: argv, Dir: dir, CWD: cwd, Env: env, ThreadID: req.ThreadID, Model: model, ReadTimeout: readTimeout,
			Stderr: stderr, Persist: persist, SilenceAfter: silenceTimeout(cfg), MaxRun: turnTimeout(cfg),
		})
	}
	if len(profile.Command) == 0 && agent == nil {
		env = runtimeEnv(argv, env)
	}
	return acpdrv.New(acpdrv.Options{SessionID: req.ThreadID, Argv: argv, Dir: dir, CWD: cwd, Env: env, Logger: logging.Default(), Stderr: stderr, Persist: persist, SilenceAfter: silenceTimeout(cfg), MaxRun: turnTimeout(cfg)})
}

// agentEnvironment is the environment of an agent on this host.
func agentEnvironment(overrides []string, identity config.GitIdentity) []string {
	return append(os.Environ(), agentOverrides(overrides, identity)...)
}

// agentOverrides lists what an agent's environment adds to its host's.
func agentOverrides(overrides []string, identity config.GitIdentity) []string {
	var env []string
	if identity.Name != "" {
		env = append(env, "GIT_AUTHOR_NAME="+identity.Name, "GIT_COMMITTER_NAME="+identity.Name)
	}
	if identity.Email != "" {
		env = append(env, "GIT_AUTHOR_EMAIL="+identity.Email, "GIT_COMMITTER_EMAIL="+identity.Email)
	}
	// Supervised agents run at depth 1 so the MCP server refuses nested spawns.
	return append(append(env, overrides...), mcp.DepthEnvVar+"=1")
}

// persistFor binds the runner's persist seam to one issue. It returns nil
// when no persist function is configured, leaving the drivers'
// crash-recovery seam dormant.
func (r *harnessRunner) persistFor(issueID string) func(pgid int, session string) error {
	if r.persist == nil {
		return nil
	}
	return func(pgid int, _ string) error { return r.persist(issueID, pgid) }
}

// recordAgent adds the turn's own process record, if it has one, ahead of the
// attempt's.
func recordAgent(req symphony.TurnRequest, persist func(int, string) error) func(int, string) error {
	if req.RecordAgent == nil {
		return persist
	}
	return func(pgid int, session string) error {
		if err := req.RecordAgent(pgid); err != nil || persist == nil {
			return err
		}
		return persist(pgid, session)
	}
}

// issueOf is the issue a turn belongs to. A stage has its own session id.
func issueOf(req symphony.TurnRequest) string {
	if req.Stage != "" {
		return req.Issue.ID
	}
	return req.SessionID
}

// newAttemptPersister returns the persist seam DefaultWire installs: when
// a driver's agent process exists, the latest attempt bead for the session
// is re-put with the process group id so orphan recovery can find and kill
// the group after a crash.
//
// The attempt number is the highest number already recorded for the
// session, because the loop records each attempt bead before it hands the
// turn to the runner: the latest bead at persist time is the running
// attempt. PutAttempt is an idempotent update for the same session and
// number, so the re-put only adds the pgid. When no attempt bead exists
// yet (a runner invoked outside the loop), number 1 is created.
//
// The tracker is opened lazily because the wire hook runs before the
// daemon opens its own trackers; bd's shell transport makes a second local
// over the same directory safe.
func newAttemptPersister(bdBin, dir, actor string, log *slog.Logger) func(sessionID string, pgid int) error {
	persist := newAttemptPersisterFrom(func(ctx context.Context) (tracker.Tracker, error) {
		local, err := tracker.NewLocal(bdBin, dir, actor)
		if err != nil {
			return nil, err
		}
		if err := local.Init(ctx); err != nil {
			return nil, err
		}
		return local, nil
	}, log, proc.ProcessIdentity)
	return func(sessionID string, pgid int) error {
		return persist(context.Background(), sessionID, pgid)
	}
}

// newAttemptPersisterFrom is newAttemptPersister with the tracker opener
// injected, so tests can substitute an in-memory tracker.
func newAttemptPersisterFrom(openTracker func(context.Context) (tracker.Tracker, error), log *slog.Logger, identity func(int) (string, error)) func(context.Context, string, int) error {
	// Serialize lazy initialization without blocking past a caller's deadline.
	opening := make(chan struct{}, 1)
	var opened tracker.Tracker
	open := func(ctx context.Context) (tracker.Tracker, error) {
		select {
		case opening <- struct{}{}:
			defer func() { <-opening }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if opened != nil {
			return opened, nil
		}
		var tr tracker.Tracker
		err := retryPersistTimeout(ctx, func(ctx context.Context) error {
			var err error
			tr, err = openTracker(ctx)
			return err
		})
		if err != nil {
			return nil, err
		}
		if tr == nil {
			return nil, errors.New("process binding tracker unavailable")
		}
		opened = tr
		return tr, nil
	}
	return func(ctx context.Context, sessionID string, pgid int) error {
		ctx, cancel := context.WithTimeout(ctx, persistTransactionBoundNow())
		defer cancel()
		tr, err := open(ctx)
		if err != nil {
			return err
		}

		var attempts []tracker.Attempt
		err = retryPersistTimeout(ctx, func(ctx context.Context) error {
			var readErr error
			attempts, readErr = tr.Attempts(ctx, sessionID)
			return readErr
		})
		if err != nil {
			log.Error("persist: read attempts", "session", sessionID, "error", err)
			return err
		}
		number := 0
		for _, a := range attempts {
			if a.Number > number {
				number = a.Number
			}
		}
		if number == 0 {
			number = 1
		}
		token, err := identity(pgid)
		if err != nil {
			return fmt.Errorf("read process identity: %w", err)
		}
		if err := retryPersistTimeout(ctx, func(ctx context.Context) error {
			return tr.PutAttempt(ctx, tracker.Attempt{SessionID: sessionID, Number: number, PGID: pgid, ProcessIdentity: token})
		}); err != nil {
			log.Error("persist: record pgid", "session", sessionID, "error", err)
			return err
		}
		return nil
	}
}

// persistAttemptBound is one persist round trip's deadline: persistBound, or
// the bd write timeout when that is longer.
func persistAttemptBound() time.Duration {
	return max(persistBound, tracker.WriteRunTimeout())
}

// persistTransactionBoundNow bounds a whole persist transaction (open, read,
// write, one retry each) and stretches with the per-attempt bound.
func persistTransactionBoundNow() time.Duration {
	return max(persistTransactionBound, 4*persistAttemptBound())
}

// retryPersistTimeout retries an idempotent tracker operation once after a timeout.
func retryPersistTimeout(ctx context.Context, operation func(context.Context) error) error {
	for i := 0; ; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		attemptCtx, cancel := context.WithTimeout(ctx, persistAttemptBound())
		err := operation(attemptCtx)
		cancel()
		if i > 0 || !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}
}

// sessionIDFor derives a stable backend session id from the issue id so
// restarts resume the same session.
func sessionIDFor(issueID string) string {
	return "lambe-" + issueID
}

// sessionID is sessionIDFor scoped to a multiplexed store: independent stores
// can use the same issue ids, and a shared backend session would mix their
// conversations.
func (r *harnessRunner) sessionID(issueID string) string {
	if r.cfg == nil || r.cfg.Store == "" {
		return sessionIDFor(issueID)
	}
	return strings.TrimSuffix(InstanceLockName(r.cfg), ".lock") + "-" + issueID
}

// gateCheckTimeout is the per-check gate bound: gate.check_timeout when set,
// otherwise the control timeout (half the silence timeout, floored at a minute).
func gateCheckTimeout(cfg *config.Config) time.Duration {
	if cfg != nil && cfg.Gate.CheckTimeout > 0 {
		return cfg.Gate.CheckTimeout
	}
	return controlTimeout(cfg)
}

func silenceTimeout(cfg *config.Config) time.Duration { return cfg.Supervisor.SilenceTimeout }
func turnTimeout(cfg *config.Config) time.Duration    { return cfg.Supervisor.TurnTimeout }

// HarnessCommand resolves the configured backend launch argv without invoking a shell.
func HarnessCommand(cfg *config.Config) ([]string, error) {
	profile := cfg.Profile(cfg.Harness)
	if len(profile.Command) > 0 {
		return append([]string(nil), profile.Command...), nil
	}
	if profile.Driver == "acp" {
		agent := cfg.ACP.Agent
		if agent == "" {
			agent = "opencode"
		}
		return acpdrv.Lookup(agent)
	}
	if argv, ok := config.PresetCommand(profile.Driver); ok {
		return argv, nil
	}
	return nil, fmt.Errorf("unknown harness %q; choose %s", cfg.Harness, strings.Join(config.BuiltinHarnessNames(), ", "))
}

// CheckHarness fails startup before claiming work when the backend executable is missing.
func CheckHarness(cfg *config.Config) error {
	for _, name := range cfg.Harnesses() {
		if err := checkOneHarness(cfg, name); err != nil {
			return err
		}
	}
	return nil
}

// harnessFor resolves the harness for one turn and the configuration to run it
// with, including the run's pinned supervision limits.
func (r *harnessRunner) harnessFor(req symphony.TurnRequest) (string, *config.Config) {
	name, cfg := r.configuredHarness(req)
	if req.Harness.Name == "" && req.Run == nil {
		return name, cfg
	}
	var one config.Config
	if cfg != nil {
		one = *cfg
	}
	if req.Harness.Name != "" {
		name = req.Harness.Name
		one.Harness = name
	} else if cfg == nil {
		one.Harness = name
	}
	if run := req.Run; run != nil {
		one.Supervisor.SilenceTimeout = cmp.Or(run.SilenceTimeout, one.Supervisor.SilenceTimeout)
		one.Supervisor.TurnTimeout = cmp.Or(run.TurnTimeout, one.Supervisor.TurnTimeout)
		one.Supervisor.ProbeWindow = cmp.Or(run.ProbeWindow, one.Supervisor.ProbeWindow)
	}
	return name, &one
}

// DefaultHarness implements symphony.AgentHarnessResolver: when a workflow
// pins no failover chain, the daemon still runs its configured harness (or
// the issue label's named workflow harness), so review gates can prove the
// reviewer differs from the actual builder.
func (r *harnessRunner) DefaultHarness(issue tracker.Issue) symphony.HarnessChoice {
	name, _ := r.configuredHarness(symphony.TurnRequest{Issue: issue})
	return symphony.HarnessChoice{Name: name}
}

// configuredHarness is a named workflow's harness when the issue carries that
// workflow's label, else the daemon's.
func (r *harnessRunner) configuredHarness(req symphony.TurnRequest) (string, *config.Config) {
	if r.cfg == nil {
		return r.name, nil
	}
	name := r.cfg.HarnessFor(req.Issue.Labels)
	if name == "" || name == r.cfg.Harness {
		return r.name, r.cfg
	}
	override := *r.cfg
	override.Harness = name
	return name, &override
}

// backendKey keeps saved conversations attached to their originating agent command.
func backendKey(name string, cfg *config.Config) string {
	if cfg == nil || (name != "acp" && cfg.HarnessProfiles[name].Driver == "") {
		return name
	}
	argv, err := HarnessCommand(cfg)
	if err != nil {
		return name
	}
	if profile, named := cfg.HarnessProfiles[name]; named {
		argv = append([]string{profile.Driver}, argv...)
	}
	sum := sha256.Sum256([]byte(strings.Join(argv, "\x00")))
	return fmt.Sprintf("%s:%x", name, sum[:8])
}
