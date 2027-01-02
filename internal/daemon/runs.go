package daemon

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/andrew-bierman/lambe/internal/mcp"
	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/surface/rex"
)

// maxRunTail bounds the per-run output tail the registry retains for the
// Control adapter; the MCP server caps whatever it returns regardless.
const maxRunTail = 4096

// Run is one supervised run's live state. It is the daemon-side record the
// Control and StateSource adapters read; run execution itself belongs to the
// symphony loop and its wired runner. The run's identifier is the issue id:
// one run per issue at a time.
type Run struct {
	// ProjectionOnly marks loop-owned observations without a control cancellation hook.
	ProjectionOnly bool

	// IssueID is the tracker issue the run works on; it doubles as the
	// run's handle on the wire surface.
	IssueID string
	// Identifier is the tracker's display identifier when it differs from IssueID.
	Identifier string
	// Session is the harness session identifier once one exists.
	Session string
	// Agent names the supervised agent for surfaces, e.g. "issues".
	Agent string
	// Prompt is the run's initial prompt.
	Prompt string
	// Workspace is the run's working directory.
	Workspace string
	// Depth is the supervision depth the run executes at.
	Depth int
	// State is the run's typed lifecycle state.
	State mcp.RunState
	// Attempt is the current attempt number, starting at 1.
	Attempt int
	// LastEventAt is when the run last produced an observed event; zero
	// when none.
	LastEventAt time.Time
	// WakeAt is when a deferred run wakes; zero unless deferred.
	WakeAt time.Time
	// Outcome describes how a finished run ended.
	Outcome string
	// PGID is the run's live process group; zero when none is recorded.
	PGID int
	// Tail is the trailing slice of the run's recent output.
	Tail string
}

// RunRegistry is the daemon's live supervised-run state: registration,
// lifecycle transitions, and the feed to the Rex surface. It is safe for
// concurrent use; the mcp Control adapter, the httpstate StateSource
// adapter, and the tick loop all read and write it.
type RunRegistry struct {
	mu      sync.RWMutex
	runs    map[string]*Run
	order   []string
	surface *rex.Adapter
	log     *slog.Logger
	// phases is the last loop phase seen per issue, so a repeated phase
	// does not repeat its badge.
	phases map[string]string
	// effects queues Rex effects so badges apply in transition order; one
	// drain goroutine runs while the queue is not empty.
	effects     []func()
	effectsHead int
	draining    bool
	// usage aggregates what every run's agent reports.
	usage usageTotals
}

// maxEffects bounds the queued Rex effects.
const maxEffects = 256

// NewRunRegistry returns an empty registry. surface, when non-nil, receives
// run lifecycle events; log receives surface errors.
func NewRunRegistry(surface *rex.Adapter, log *slog.Logger) *RunRegistry {
	if log == nil {
		log = slog.Default()
	}
	return &RunRegistry{runs: map[string]*Run{}, surface: surface, log: log, phases: map[string]string{}}
}

// SetSurface attaches (or replaces) the Rex surface after assembly; events
// from transitions after this call feed it.
func (r *RunRegistry) SetSurface(surface *rex.Adapter, log *slog.Logger) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.surface = surface
	if log != nil {
		r.log = log
	}
}

// Register adds a new pending run for the issue and returns its record. The
// handle is the issue id: one run per issue at a time.
func (r *RunRegistry) Register(issueID, agent, prompt, workspace string, depth int) Run {
	now := time.Now()
	run := &Run{
		IssueID:     issueID,
		Agent:       agent,
		Prompt:      prompt,
		Workspace:   workspace,
		Depth:       depth,
		State:       mcp.StatePending,
		Attempt:     1,
		LastEventAt: now,
	}
	r.mu.Lock()
	if _, exists := r.runs[issueID]; !exists {
		r.order = append(r.order, issueID)
	}
	r.runs[issueID] = run
	result := *run
	r.mu.Unlock()
	return result
}

// Lookup returns a copy of one run's state; ok is false for unknown runs.
func (r *RunRegistry) Lookup(handle string) (Run, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	run, ok := r.runs[handle]
	if !ok {
		return Run{}, false
	}
	return *run, true
}

// find returns the run named by its id, else by its display identifier. Two
// issues can share an identifier: a live run wins, then the latest one.
func (r *RunRegistry) find(name string) (Run, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if run, ok := r.runs[name]; ok {
		return *run, true
	}
	if name == "" {
		return Run{}, false
	}
	var found *Run
	for _, id := range r.order {
		run, ok := r.runs[id]
		if !ok || run.Identifier != name || (found != nil && runLive(found.State) && !runLive(run.State)) {
			continue
		}
		found = run
	}
	if found == nil {
		return Run{}, false
	}
	return *found, true
}

// List returns every run in registration order.
func (r *RunRegistry) List() []Run {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Run, 0, len(r.order))
	for _, id := range r.order {
		if run, ok := r.runs[id]; ok {
			out = append(out, *run)
		}
	}
	return out
}

// SetState moves a run to the given state, records the outcome text, and
// stamps the event time. Unknown handles are ignored. State changes feed the
// Rex surface.
func (r *RunRegistry) SetState(handle string, state mcp.RunState, outcome string) {
	r.mu.Lock()
	run, ok := r.runs[handle]
	if !ok {
		r.mu.Unlock()
		return
	}
	prev := run.State
	run.State = state
	run.Outcome = outcome
	run.LastEventAt = time.Now()
	if state != mcp.StateDeferred {
		run.WakeAt = time.Time{}
	}
	agent := run.Agent
	r.mu.Unlock()

	if state != prev {
		r.emit(handle, agent, state)
	}
}

// MarkRunning records that a run's agent attempt is in flight.
func (r *RunRegistry) MarkRunning(handle string) { r.SetState(handle, mcp.StateRunning, "") }

// MarkSettled records a normally finished run.
func (r *RunRegistry) MarkSettled(handle, outcome string) {
	r.SetState(handle, mcp.StateSettled, outcome)
}

// MarkFailed records a run that exhausted its attempts or errored out.
func (r *RunRegistry) MarkFailed(handle, outcome string) {
	r.SetState(handle, mcp.StateFailed, outcome)
}

// MarkCanceled records a caller-requested cancel.
func (r *RunRegistry) MarkCanceled(handle string) {
	r.SetState(handle, mcp.StateCanceled, "canceled by caller")
}

// MarkDeferred parks a run until its wake time.
func (r *RunRegistry) MarkDeferred(handle string, wakeAt time.Time) {
	r.mu.Lock()
	run, ok := r.runs[handle]
	if !ok {
		r.mu.Unlock()
		return
	}
	prev := run.State
	run.State = mcp.StateDeferred
	run.WakeAt = wakeAt
	run.LastEventAt = time.Now()
	agent := run.Agent
	r.mu.Unlock()

	if prev != mcp.StateDeferred {
		r.emit(handle, agent, mcp.StateDeferred)
	}
}

// SetSession records the harness session identifier and stamps the event time.
func (r *RunRegistry) SetSession(handle, session string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if run, ok := r.runs[handle]; ok {
		run.Session = session
		run.LastEventAt = time.Now()
	}
}

// SetAttempt records the current attempt number.
func (r *RunRegistry) SetAttempt(handle string, attempt int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if run, ok := r.runs[handle]; ok {
		run.Attempt = attempt
	}
}

// SetPGID records the run's live process group so cancel and shutdown can
// reach it.
func (r *RunRegistry) SetPGID(handle string, pgid int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if run, ok := r.runs[handle]; ok {
		run.PGID = pgid
	}
}

// Touch stamps the run's last-event time.
func (r *RunRegistry) Touch(handle string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if run, ok := r.runs[handle]; ok {
		run.LastEventAt = time.Now()
	}
}

// appendBoundedTail appends text (and an optional trailing newline) to tail,
// retaining at most the trailing maxRunTail bytes without oversized
// intermediate allocations or pinning a large backing string.
func appendBoundedTail(tail, text string, newline bool) string {
	extra := len(text)
	if newline {
		extra++
	}
	if extra == 0 {
		return tail
	}
	if len(tail)+extra <= maxRunTail {
		if newline {
			return tail + text + "\n"
		}
		return tail + text
	}
	if extra >= maxRunTail {
		if newline {
			return text[len(text)-(maxRunTail-1):] + "\n"
		}
		if len(text) == maxRunTail {
			return text
		}
		return strings.Clone(text[len(text)-maxRunTail:])
	}
	keep := maxRunTail - extra
	var b strings.Builder
	b.Grow(maxRunTail)
	b.WriteString(tail[len(tail)-keep:])
	b.WriteString(text)
	if newline {
		b.WriteByte('\n')
	}
	return b.String()
}

// AppendTail appends output to the run's bounded tail.
func (r *RunRegistry) AppendTail(handle string, text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run, ok := r.runs[handle]
	if !ok {
		return
	}
	run.Tail = appendBoundedTail(run.Tail, text, false)
	run.LastEventAt = time.Now()
}

// TerminateGroup kills the run's recorded process group with the bounded
// ladder, if one is recorded and the run is still live. It is the cancel and
// shutdown path behind ControlAdapter.CancelRun.
func (r *RunRegistry) TerminateGroup(handle string, grace time.Duration) error {
	r.mu.RLock()
	pgid := 0
	if run, ok := r.runs[handle]; ok && runLive(run.State) {
		pgid = run.PGID
	}
	r.mu.RUnlock()
	if pgid <= 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	return proc.TerminateGroup(ctx, pgid, grace)
}

// emit feeds one state transition to the Rex surface.
func (r *RunRegistry) emit(handle, agent string, state mcp.RunState) {
	r.mu.RLock()
	adapter := r.surface
	r.mu.RUnlock()
	if adapter == nil {
		return
	}
	ev := rex.RunStateEvent{State: rexRunState(state), RunID: handle, Msg: handle + ": " + state.String()}
	r.effect("state badge", handle, func(ctx context.Context) error {
		if agent != "" && state == mcp.StateRunning {
			if err := adapter.Handle(ctx, rex.RunStartedEvent{Agent: agent}); err != nil {
				return err
			}
		}
		return adapter.Handle(ctx, ev)
	})
}

// effect queues one Rex effect. Rex effects are cosmetic: one worker runs
// them in order, each with its own timeout, and failures are logged, never
// propagated. A full queue drops the effect rather than slowing the loop.
func (r *RunRegistry) effect(what, handle string, do func(context.Context) error) {
	r.enqueue(what, handle, false, do)
}

// enqueue is effect with an override: a forced effect is queued even when the
// queue is full, for the shutdown clear whose loss would strand every badge.
func (r *RunRegistry) enqueue(what, handle string, force bool, do func(context.Context) error) {
	r.mu.Lock()
	log := r.log
	if len(r.effects)-r.effectsHead >= maxEffects && !force {
		r.mu.Unlock()
		log.Warn("rex surface: queue full, dropped "+what, "run", handle)
		return
	}
	if r.effectsHead > 0 && len(r.effects) == cap(r.effects) {
		n := copy(r.effects, r.effects[r.effectsHead:])
		clear(r.effects[n:])
		r.effects = r.effects[:n]
		r.effectsHead = 0
	}
	r.effects = append(r.effects, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := do(ctx); err != nil {
			log.Warn("rex surface: "+what, "run", handle, "error", err)
		}
	})
	start := !r.draining
	r.draining = true
	r.mu.Unlock()
	if !start {
		return
	}
	go func() {
		for {
			r.mu.Lock()
			if r.effectsHead >= len(r.effects) {
				r.effects = nil
				r.effectsHead = 0
				r.draining = false
				r.mu.Unlock()
				return
			}
			f := r.effects[r.effectsHead]
			r.effects[r.effectsHead] = nil
			r.effectsHead++
			if r.effectsHead == len(r.effects) {
				r.effects = r.effects[:0]
				r.effectsHead = 0
			}
			r.mu.Unlock()
			f()
		}
	}()
}

// ObservePhase maps the supervisor loop's phase for an issue to its Rex
// badge. Repeated phases are ignored.
func (r *RunRegistry) ObservePhase(issueID, phase string) {
	r.mu.Lock()
	adapter := r.surface
	same := r.phases[issueID] == phase
	r.phases[issueID] = phase
	r.mu.Unlock()
	if adapter == nil || same {
		return
	}
	ev, ok := rexEventForPhase(issueID, phase)
	if !ok {
		return
	}
	r.effect("phase badge", issueID, func(ctx context.Context) error { return adapter.Handle(ctx, ev) })
}

// ClearSurface removes every lambe badge record, for daemon shutdown. It
// waits for queued badges first so the clear is the last word.
func (r *RunRegistry) ClearSurface() {
	r.mu.RLock()
	adapter := r.surface
	r.mu.RUnlock()
	if adapter == nil {
		return
	}
	done := make(chan struct{})
	r.enqueue("clear", "", true, func(ctx context.Context) error {
		defer close(done)
		return adapter.Handle(ctx, rex.RunClearedEvent{})
	})
	select {
	case <-done:
	case <-time.After(6 * time.Second):
	}
}

// rexEventForPhase maps a loop phase to a badge. Phases that need a human
// become blocked (escalated gate, interrupted attempt) or error (red gate);
// stopped phases otherwise read as done. The stalled reason (rex.BlockStalled)
// has no phase of its own and needs a stall signal this registry lacks.
func rexEventForPhase(issue, phase string) (rex.RunStateEvent, bool) {
	ev := rex.RunStateEvent{RunID: issue}
	switch phase {
	case "":
		return ev, false
	case "stopped: gate escalation":
		ev.State, ev.Block, ev.Msg = rex.RunStateBlocked, rex.BlockGateEscalated, issue+": gate escalation, needs a human"
	case "interrupted":
		ev.State, ev.Block, ev.Msg = rex.RunStateBlocked, rex.BlockNeedsHuman, issue+": interrupted, needs a human"
	case "stopped: gate red":
		ev.State, ev.Msg = rex.RunStateFailed, issue+": gate failed"
	case "retry", "deferred":
		ev.State, ev.Msg = rex.RunStateDeferred, issue+": waiting to retry"
	default:
		if strings.HasPrefix(phase, "stopped:") {
			ev.State, ev.Msg = rex.RunStateSettled, issue+": "+strings.TrimPrefix(phase, "stopped: ")
		} else {
			ev.State, ev.Msg = rex.RunStateRunning, issue+": "+phase
		}
	}
	return ev, true
}

// rexRunState maps a daemon run state to the badge-facing Rex run state.
// Pending and canceled show as idle; Rex has no badge for them.
func rexRunState(s mcp.RunState) rex.RunState {
	switch s {
	case mcp.StateRunning:
		return rex.RunStateRunning
	case mcp.StateDeferred:
		return rex.RunStateDeferred
	case mcp.StateSettled:
		return rex.RunStateSettled
	case mcp.StateFailed:
		return rex.RunStateFailed
	default:
		return rex.RunStateIdle
	}
}

// runLive reports whether a run state leaves a process group that cancel and
// shutdown must reach.
func runLive(s mcp.RunState) bool {
	switch s {
	case mcp.StatePending, mcp.StateRunning, mcp.StateDeferred:
		return true
	default:
		return false
	}
}

// stateName returns the stable wire name of a run state.
func stateName(s mcp.RunState) string { return s.String() }
