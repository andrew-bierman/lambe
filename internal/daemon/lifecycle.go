package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/mcp"
	"github.com/andrew-bierman/lambe/internal/overrides"
	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/surface/rex"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// ShutdownBound is the wall-clock bound for the shutdown ladder: SIGTERM to
// every child group, at most this long of grace, then SIGKILL, then exit.
const ShutdownBound = 30 * time.Second

// Options configures one daemon life.
type Options struct {
	// SymphonyProfile uses the spec's workflow-owned scheduler and task reads.
	SymphonyProfile bool
	// SymphonyInitialWorkflow binds startup tracker and workspace resources to
	// the workflow settings that selected them.
	SymphonyInitialWorkflow *symphony.Workflow
	// Config is the resolved daemon configuration.
	Config *config.Config
	// StateDir holds the lock file and workspaces; it is created as needed.
	StateDir string
	// LockName is the single-instance lock file name inside StateDir.
	// Empty defaults to "lambe.lock"; InstanceLockName derives a
	// per-tracker name so disjoint configs can run concurrent instances.
	LockName string
	// Machine is this machine's configured identity for the label-skip rule.
	Machine string
	// Actor is the daemon's tracker identity for claims and heartbeats.
	Actor string
	// BdBin is the bd binary path; empty means PATH lookup.
	BdBin string
	// WorkflowPath is the WORKFLOW.md the symphony loop runs; empty skips
	// loop construction and keeps only the tick cadence.
	WorkflowPath string
	// ConfigPath is the file configuration was loaded from; a SIGHUP
	// re-reads it and an invalid reload is logged without effect.
	ConfigPath string
	// Version is the daemon build version reported by the state-surface
	// descriptor; empty resolves to "dev".
	Version string
	// Log receives lifecycle events; nil uses the default logger.
	Log *slog.Logger
	// Wire is the single assembly point for units not owned by this
	// package. It runs before trackers open and may fill any Assembly
	// field; whatever it leaves unset gets the local default.
	Wire func(*Assembly) error
	// Overrides supplies the run-setting layers above WORKFLOW.md; nil means
	// none. It is re-read before every cycle.
	Overrides *overrides.Set
	// QuotaCollector overrides the host read-only cswap/ccusage telemetry
	// collector served by GET /api/v1/quota; nil uses the default cached collector.
	QuotaCollector *HostQuotaCollector
	// mux is set when a Mux drives this daemon as one of its stores. The Mux
	// then owns signals, tick scheduling, the state listener, and the shared
	// limits; everything else stays private to the store.
	mux *muxStore
}

// Assembly carries the seams this package consumes but other units own: the
// agent runner and gate evaluator (harness and gate packages), the label
// source, the hub syncer, and the child supervisor. The orchestrator
// finalizes these in Options.Wire after those units land.
type Assembly struct {
	// Trackers, when set, replaces the trackers opened from configuration
	// (used by tests and by wired-in tracker sources).
	Trackers []tracker.Tracker
	// Runner executes agent turns; defaults to a placeholder that fails
	// every turn until the harness driver is wired.
	Runner symphony.AgentRunner
	// Gates judge settled turns; defaults to a placeholder that errors
	// every evaluation until the gate runner is wired.
	Gates symphony.GateEvaluator
	// Labels resolves issue labels; defaults to MetadataLabelSource.
	Labels LabelSource
	// Sync synchronizes the hub; defaults to NopSyncer.
	Sync Syncer
	// Supervisor terminates live children at shutdown; defaults to an
	// empty ChildSet.
	Supervisor *ChildSet
	// Children is the registry live runners add spawned children to so
	// shutdown reaches their process groups.
	Children *ChildSet
	// Registry is the live run state the Control and StateSource adapters
	// read; defaults to an empty registry.
	Registry *RunRegistry
	// Reports caches the morning report between ticks for the read-only
	// HTTP state surface; defaults to an empty cache.
	Reports *ReportCache
	// Surface receives run lifecycle events. When nil and Rex is enabled,
	// the daemon detects Rex and degrades to a no-op when absent.
	Surface *rex.Adapter
}

// placeholderRunner is the pre-wiring stand-in for the harness driver: it
// fails every turn so the loop retries nothing destructively.
type placeholderRunner struct{}

// RunTurn implements symphony.AgentRunner.
func (placeholderRunner) RunTurn(_ context.Context, _ symphony.TurnRequest) (symphony.TurnResult, error) {
	return symphony.TurnResult{Exit: symphony.TurnFailure}, errors.New("agent harness not wired")
}

// placeholderGates is the pre-wiring stand-in for the gate runner: every
// evaluation errors, which the loop treats as a gate retry.
type placeholderGates struct{}

// Evaluate implements symphony.GateEvaluator.
func (placeholderGates) Evaluate(_ context.Context, _ symphony.GateRequest) (symphony.GateOutcome, error) {
	return symphony.GateOutcome{Verdict: symphony.GateErr}, errors.New("gate runner not wired")
}

// Daemon is the assembled supervisor: lock, trackers, recovery, heartbeat,
// tick loop, and signal handling for one daemon life.
type Daemon struct {
	opts Options
	// cfg is the running configuration. SIGHUP reload swaps it while the
	// heartbeat, tick, and state-surface goroutines read it, so every reader
	// goes through config() and opts.Config is only the initial value.
	cfg      atomic.Pointer[config.Config]
	asm      Assembly
	log      *slog.Logger
	lock     *StateLock
	cancel   context.CancelFunc
	runCtx   context.Context
	primary  tracker.Tracker
	loop     Ticker
	workflow *symphony.Loader
	// eligible reports whether any machine of this daemon could run an issue
	// with these labels; the loop wiring sets it.
	eligible func(labels []string) bool
	flusher  Flusher
	poking   atomic.Int32
	// cycleMu serializes cycles: the Symphony loop requires one tick at a
	// time, so the poke path must never interleave with (or run beside) a
	// tick cycle.
	cycleMu sync.Mutex
	// tickCount counts completed non-immediate cycles and drives the
	// report-cache refresh cadence.
	tickCount atomic.Int64
	// quota serves read-only cached host cswap + optional offline ccusage spend.
	quota *HostQuotaCollector
	// unpushed records that the last hub push failed, so the next cycle
	// pushes again even if it writes nothing. cycleMu guards it.
	unpushed bool
	// stateapi is the bound HTTP state surface for this daemon life; nil
	// when the surface is disabled or failed to start.
	stateapi *stateAPISurface
	// outcome is what the last completed cycle left the loop waiting for.
	outcome atomic.Pointer[tickOutcome]
	// loaders are the workflow files a multiplexed store re-reads before
	// each scan, in place of one file watcher per store.
	loaders []*symphony.Loader
	// live is the projection the cycle stamps its heartbeat on; nil before
	// Run starts it.
	live *liveView
	// handOver stops the startup signal watcher before serve takes over sig.
	handOver func()
}

// config returns the running configuration snapshot; it never changes in
// place, a reload publishes a fresh one.
func (d *Daemon) config() *config.Config { return d.cfg.Load() }

// Registry returns the daemon's live run registry. Wired runners record
// their runs' lifecycle transitions here; the Control and StateSource
// adapters read it.
func (d *Daemon) Registry() *RunRegistry { return d.asm.Registry }

// Control returns the mcp.Control adapter over the daemon's live run state,
// for the MCP server surface to proxy tool calls into.
func (d *Daemon) Control() mcp.Control {
	return &ControlAdapter{Registry: d.asm.Registry, Tracker: d.primary, Log: d.log}
}

// OpenControl assembles the control stack without a daemon life: it opens
// the configured trackers, takes no state lock, and starts no tick loop or
// heartbeats. It is the constructor behind `lambe mcp` — an MCP server
// process proxies tool calls into the returned control, whose spawns
// register runs in the registry the running daemon's next tick dispatches.
// The returned release func drops the assembled stack; trackers are
// shell-transport locals that need no explicit close today.
func OpenControl(ctx context.Context, opts Options) (mcp.Control, func(), error) {
	opts.WorkflowPath = "" // no loop, no workflow
	d, err := New(opts)
	if err != nil {
		return nil, nil, err
	}
	trackers, err := d.trackers(ctx)
	if err != nil {
		return nil, nil, err
	}
	control := &ControlAdapter{Registry: d.asm.Registry, Tracker: trackers[0], Log: d.log}
	return control, d.cancel, nil
}

// StateSource returns the httpstate.StateSource adapter over the daemon's
// live run state, cached report, and operator parity operations.
// The adapter also serves the daemon identity block and reads the live
// projection file for the operator phases, gate rejections, and restart
// history the registry alone does not carry.
func (d *Daemon) StateSource() httpstate.StateSource {
	return d.stateSourceAdapter()
}

func (d *Daemon) stateSourceAdapter() *StateSourceAdapter {
	src := NewStateSource(d.asm.Registry, d.asm.Reports, d.poke)
	src.enqueue = d.enqueue
	src.actFn = d.act
	if d.opts.mux != nil {
		src.actFn = d.opts.mux.act
	}
	src.configFn = d.configSummary
	src.claimsFn = d.listClaims
	src.releaseClaimFn = d.releaseClaim
	src.spawnRunFn = d.spawnRunHTTP
	src.cancelRunFn = d.cancelRunHTTP
	src.quotaFn = d.quotaSummary
	src.Identify(d.opts.Machine, d.opts.Version, d.opts.ConfigPath)
	src.SetActor(d.opts.Actor)
	src.SetStallAfter(func() time.Duration { return d.config().Supervisor.StallAfter })
	src.WatchLive(LivePath(d.opts.StateDir, d.config()))
	return src
}

// New assembles the daemon: it runs the Wire hook, applies defaults to
// every unset seam, and validates the resolved options. It does not touch
// the lock or any tracker; that ordering belongs to Run.
func New(opts Options) (*Daemon, error) {
	if opts.Config == nil {
		return nil, errors.New("daemon: config is required")
	}
	if opts.StateDir == "" {
		return nil, errors.New("daemon: state dir is required")
	}
	if opts.Machine == "" {
		return nil, errors.New("daemon: machine identity is required")
	}
	if opts.Actor == "" {
		opts.Actor = "lambe@" + opts.Machine
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}

	// A Mux detects Rex once and shares the adapter through Wire.
	asm, err := assemble(opts.Wire, log, opts.Config.RexEnabled && opts.mux == nil)
	if err != nil {
		return nil, err
	}

	quota := opts.QuotaCollector
	if quota == nil {
		quota = NewHostQuotaCollector(HostQuotaOptions{})
	}
	runCtx, cancel := context.WithCancel(context.Background())
	d := &Daemon{opts: opts, asm: asm, log: log, runCtx: runCtx, cancel: cancel, quota: quota}
	d.cfg.Store(opts.Config)
	return d, nil
}

func (d *Daemon) quotaSummary(ctx context.Context, req httpstate.QuotaRequest) (httpstate.QuotaSummary, error) {
	if d.quota == nil {
		return httpstate.QuotaSummary{}, httpstate.ErrQuotaUnavailable
	}
	return d.quota.Read(ctx, req)
}

// assemble runs the Wire hook and fills every seam it left unset.
func assemble(wire func(*Assembly) error, log *slog.Logger, rexEnabled bool) (Assembly, error) {
	asm := Assembly{
		Runner: placeholderRunner{},
		Gates:  placeholderGates{},
	}
	if wire != nil {
		if err := wire(&asm); err != nil {
			return asm, fmt.Errorf("wire assembly: %w", err)
		}
	}
	// The single defaults site: whatever Wire left unset gets the local
	// default, with the Supervisor = Children alias applied last so a Wire
	// that fills only one of them still yields a consistent pair.
	if asm.Sync == nil {
		asm.Sync = NopSyncer{}
	}
	if asm.Children == nil {
		asm.Children = NewChildSet()
	}
	if asm.Registry == nil {
		asm.Registry = NewRunRegistry(nil, log)
	}
	if asm.Reports == nil {
		asm.Reports = &ReportCache{}
	}
	if asm.Supervisor == nil {
		asm.Supervisor = asm.Children
	}
	if rexEnabled && asm.Surface == nil {
		av := rex.Detector{Env: os.Getenv, Runner: execCommand}.Detect(context.Background())
		if av.Available {
			asm.Surface = rex.NewAdapter(av, rex.NewShellClient(execCommand), os.Stdout)
		}
	}
	if asm.Surface != nil {
		asm.Registry.SetSurface(asm.Surface, log)
	}
	return asm, nil
}

// Trackers opens the configured task stores unless the assembly supplied
// its own. The first tracker is primary: it
// backs recovery, heartbeats, dispatch, and status.
func (d *Daemon) trackers(ctx context.Context) ([]tracker.Tracker, error) {
	if len(d.asm.Trackers) > 0 {
		return d.asm.Trackers, nil
	}
	if d.opts.mux == nil {
		tracker.SetLimits(trackerLimits(d.config().Supervisor))
	}
	var trackers []tracker.Tracker
	for _, t := range d.config().Trackers {
		local, err := OpenTracker(t, d.opts.BdBin, d.opts.Actor)
		if err != nil {
			return nil, fmt.Errorf("open tracker %s: %w", t.Name, err)
		}
		if err := local.Init(ctx); err != nil {
			return nil, fmt.Errorf("init tracker %s: %w", t.Name, err)
		}
		trackers = append(trackers, local)
	}
	if len(trackers) == 0 {
		return nil, errors.New("no trackers configured")
	}
	return trackers, nil
}

// trackerLimits maps the supervisor's bd settings onto the process-wide
// tracker limits.
func trackerLimits(sup config.Supervisor) tracker.Limits {
	return tracker.Limits{
		MaxConcurrent: sup.BdMaxConcurrency,
		Timeout:       sup.BdTimeout,
		WriteTimeout:  sup.BdWriteTimeout,
		QueueWait:     sup.BdQueueWait,
	}
}

// Run executes one daemon life in the mandated order — acquire lock, open
// trackers, recovery, tick loop — until SIGTERM or SIGINT arrives. On a
// terminating signal it forwards the bounded kill ladder to every live
// child, releases the lock, and returns. A held lock returns an error
// wrapping ErrLockHeld immediately, with the holder unaffected.
//
// The deferred teardown order is load-bearing (LIFO): the state surface
// descriptor is removed, then the live projection closes, and only then does
// the instance lock return.
func (d *Daemon) Run(ctx context.Context) error {
	runCtx := d.runCtx
	defer d.cancel()
	stopCancel := context.AfterFunc(ctx, d.cancel)
	defer stopCancel()

	sig := make(chan os.Signal, 1)
	if d.opts.mux == nil {
		notifyLifecycleSignals(sig)
		defer signal.Stop(sig)
		// serve is the only reader of sig, so without a startup watcher a
		// SIGTERM during a slow tracker open or recovery would sit unread
		// until startup finished.
		serving := make(chan struct{})
		var handOver sync.Once
		stopWatching := func() { handOver.Do(func() { close(serving) }) }
		watched := d.watchStartupSignals(sig, serving)
		defer func() { stopWatching(); <-watched }()
		d.handOver = func() { stopWatching(); <-watched }
	}

	lockName := d.lockName()
	lock, err := AcquireStateLock(filepath.Join(d.opts.StateDir, lockName))
	if err != nil {
		return err
	}
	d.lock = lock
	defer func() { _ = lock.Release() }()
	d.log.Info("state lock acquired", "path", lock.path, "pid_hint", lock.PidHint())
	if store := storeLockName(d.opts.Config); lockName == InstanceLockName(d.opts.Config) && store != lockName {
		storeLock, err := AcquireStateLock(filepath.Join(d.opts.StateDir, store))
		if err != nil {
			return err
		}
		defer func() { _ = storeLock.Release() }()
	}

	trackers, err := d.trackers(runCtx)
	if err != nil {
		if runCtx.Err() != nil {
			// The stop interrupted the open; nothing has been claimed yet.
			d.log.Info("stopped during startup", "error", err)
			return nil
		}
		return err
	}
	primary := trackers[0]
	d.primary = primary
	if f, ok := primary.(Flusher); ok {
		d.flusher = f
	}

	// Start the live projection before recovery so viewers see the new
	// daemon as running while startup reconciliation is still in flight.
	view := newLiveView(LivePath(d.opts.StateDir, d.config()), func(err error) { d.log.Warn("live view update failed", "error", err) })
	view.registry = d.asm.Registry
	if d.opts.mux != nil {
		view.changed = d.opts.mux.viewChanged
	}
	d.live = view
	view.start()
	defer view.close()
	if d.opts.mux == nil {
		// Shared by every store of a Mux, which clears it once at the end.
		defer d.asm.Registry.ClearSurface()
	}

	// The state surface binds after the instance lock is held and the
	// trackers are open: its descriptor advertises a listener only this
	// instance owns. A failure here is logged and the daemon continues —
	// a viewer surface never kills the daemon.
	// Operator requests can arrive before startup finishes wiring the tick loop.
	d.cycleMu.Lock()
	d.stateapi = d.startStateAPI()
	if d.stateapi != nil {
		// The teardown must cover every later startup failure: the
		// workflow block below can return before the loop ever starts.
		// Registered after the lock-release defer, LIFO order runs this
		// teardown before the lock returns, so no abandoned descriptor
		// or listener survives a failed startup. The Once in shutdown
		// collapses the graceful path's own call into the same
		// execution — never a double shutdown.
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), ShutdownBound)
			defer cancel()
			d.stateapi.shutdown(ctx, d.log)
		}()
	}

	starting := true
	defer func() {
		if starting {
			d.cancel()
			d.cycleMu.Unlock()
		}
	}()
	if !d.opts.SymphonyProfile {
		d.recoverOrphans(runCtx, primary)
	}

	var orphans *symphony.OrphanRegistry
	if d.opts.WorkflowPath != "" {
		if orphans, err = d.startLoop(runCtx, primary, view, lockName); err != nil {
			return err
		}
	}

	starting = false
	d.cycleMu.Unlock()
	if !d.opts.SymphonyProfile {
		d.startBackground(runCtx, primary, orphans)
	}
	d.logRunning(len(trackers))
	ticksDone := d.startTicks(runCtx)
	if d.handOver != nil {
		d.handOver()
	}
	return d.serve(ctx, sig, ticksDone)
}

// watchStartupSignals reads sig until serving closes, so a terminating signal
// that arrives while startup is still opening trackers or recovering orphans
// cancels the daemon instead of waiting for startup to finish. The signal is
// handed back on sig for serve, so the graceful shutdown still runs. A reload
// signal is held and handed back the same way. The returned channel closes
// when the watcher has stopped reading sig.
func (d *Daemon) watchStartupSignals(sig chan os.Signal, serving <-chan struct{}) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		var held os.Signal
		requeue := func(s os.Signal) {
			select {
			case sig <- s:
			default: // a newer signal already waits; it carries the same intent
			}
		}
		for {
			select {
			case <-serving:
				if held != nil {
					requeue(held)
				}
				return
			case s := <-sig:
				if isReloadSignal(s) {
					held = s
					continue
				}
				d.log.Info("stop signal during startup, cancelling", "signal", s.String())
				d.cancel()
				requeue(s)
				return
			}
		}
	}()
	return done
}

// lockName is the single-instance lock file name for this life.
func (d *Daemon) lockName() string {
	if d.opts.LockName == "" {
		if trackers := d.opts.Config.Trackers; len(trackers) > 0 && trackers[0].Type == "command" {
			return InstanceLockName(d.opts.Config)
		}
		return "lambe.lock"
	}
	return d.opts.LockName
}

// recoverOrphans runs startup recovery against the primary tracker. A failure
// is logged and startup continues without adoption.
func (d *Daemon) recoverOrphans(ctx context.Context, primary tracker.Tracker) {
	adopted, err := Recover(ctx, TrackerOrphans{Tracker: primary}, primary, d.opts.Actor,
		ShutdownBound, d.log)
	if err != nil {
		d.log.Error("startup recovery incomplete, continuing without adoption",
			"category", ErrorCategory(err), "error", err)
	}
	for _, a := range adopted {
		d.log.Info("session adopted at startup", "issue", a.SessionID, "pgid", a.PGID)
	}
}

// startBackground launches the heartbeat loop and, when enabled, the
// auto-reclaim loop.
func (d *Daemon) startBackground(runCtx context.Context, primary tracker.Tracker, orphans *symphony.OrphanRegistry) {
	go RunHeartbeats(runCtx, HeartbeatConfig{
		Tracker:  d.opts.mux.ownHeartbeats(primary),
		Actor:    d.opts.Actor,
		Interval: func() time.Duration { return d.config().Supervisor.HeartbeatInterval },
		Log:      d.log,
		Orphans:  orphans,
		Idle:     d.holdsNoClaims,
	})

	// A multiplexed store reclaims as part of its own scans.
	if sup := d.config().Supervisor; sup.AutoReclaim && d.opts.mux == nil {
		d.log.Info("auto reclaim enabled", "grace", sup.ReclaimGrace.String())
		go ReclaimLoop(runCtx, primary, time.Duration(sup.TickSeconds)*time.Second, sup.ReclaimGrace, d.log)
	}
}

// logRunning emits the startup summary record.
func (d *Daemon) logRunning(trackerCount int) {
	runningAttrs := []any{
		"machine", d.opts.Machine, "actor", d.opts.Actor,
		"tick_seconds", d.config().Supervisor.TickSeconds,
		"trackers", trackerCount,
	}
	if d.stateapi != nil && d.stateapi.server != nil {
		// The bound addr, never the token: the Summary must not leak the
		// credential that guards the surface.
		runningAttrs = append(runningAttrs, "stateapi_addr", d.stateapi.server.Addr().String())
	}
	d.log.Info("lambe daemon running", runningAttrs...)
}

// startTicks runs periodic ticks and task-store notifications until runCtx ends.
func (d *Daemon) startTicks(runCtx context.Context) <-chan struct{} {
	cfg := d.config()
	if d.opts.mux != nil {
		return d.opts.mux.serveTicks(runCtx, d)
	}
	ticksDone := make(chan struct{})
	go func() {
		defer close(ticksDone)
		var wake sync.WaitGroup
		if !d.opts.SymphonyProfile && len(cfg.WakeCommand) != 0 && len(cfg.Trackers) != 0 {
			wake.Go(func() {
				d.watchWakeCommand(runCtx, cfg.Trackers[0].Path, cfg.WakeCommand)
			})
		}
		if d.opts.SymphonyProfile {
			retries, _ := d.loop.(symphonyRetrySchedule)
			runSymphonyTicks(runCtx, d.published(func() time.Duration {
				return d.workflow.Current().PollInterval
			}), retries, d.tickCycle)
		} else {
			events := tickEvents{nextAt: d.nextEvent, cycle: d.eventCycle}
			if loop, ok := d.loop.(*symphony.Loop); ok {
				events.wakeups = loop.Wakeups()
			}
			runEventTicks(runCtx, d.published(func() time.Duration {
				return time.Duration(d.config().Supervisor.TickSeconds) * time.Second
			}), d.tickCycle, events)
		}
		wake.Wait()
	}()
	return ticksDone
}

// published returns interval with each value the tick loop reads also recorded
// in the live view, whose heartbeat limits follow the wait the loop is in.
func (d *Daemon) published(interval func() time.Duration) func() time.Duration {
	if d.live == nil {
		return interval
	}
	read := func() time.Duration {
		tick := interval()
		d.live.setInterval(tick)
		return tick
	}
	read() // the first cycle runs before the loop reads the interval
	return read
}

type symphonyRetrySchedule interface {
	Wakeups() <-chan struct{}
	NextRetryAt() (time.Time, bool)
}

// Run due retries independently of the state-list polling cadence. Worker
// completion is only a signal to collect; the scheduler still owns every tick.
func runSymphonyTicks(ctx context.Context, interval func() time.Duration, retries symphonyRetrySchedule, cycle func(context.Context)) {
	var wakeups <-chan struct{}
	if retries != nil {
		wakeups = retries.Wakeups()
	}
	cycle(ctx)
	lastCycle := time.Now()
	lastPoll := lastCycle
	for ctx.Err() == nil {
		nextPoll := lastPoll.Add(interval())
		next := nextPoll
		if retries != nil {
			if deadline, ok := retries.NextRetryAt(); ok {
				if !deadline.After(lastCycle) {
					// Invalid workflows and unavailable trackers can leave an
					// overdue retry queued. Avoid polling it in a tight loop.
					deadline = lastCycle.Add(symphony.ContinuationRetry)
				}
				if deadline.Before(next) {
					next = deadline
				}
			}
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-wakeups:
			timer.Stop()
		case <-timer.C:
		}
		periodic := !time.Now().Before(nextPoll)
		cycle(ctx)
		lastCycle = time.Now()
		if periodic {
			lastPoll = lastCycle
		}
	}
}

// serve blocks until ctx ends or a terminating signal arrives, then runs the
// shutdown ladder. SIGHUP reloads the configuration and keeps serving.
func (d *Daemon) serve(ctx context.Context, sig <-chan os.Signal, ticksDone <-chan struct{}) error {
	for {
		select {
		case <-ctx.Done():
			return d.shutdown(ticksDone)
		case s, ok := <-sig:
			if !ok {
				continue
			}
			if isReloadSignal(s) {
				d.reload()
				continue
			}
			return d.shutdown(ticksDone)
		}
	}
}

// startStateAPI binds and serves the bearer-guarded HTTP state surface
// when the configuration enables it, publishing its descriptor for
// per-instance discovery. Any failure — token generation, bind, descriptor
// write — is logged and the daemon continues without the surface, or
// serving it unadvertised if only the descriptor failed. The bearer token
// lives only in memory and the 0600 descriptor file: it never reaches
// logs, the startup summary, or error strings. The surface binds once per
// daemon life; a SIGHUP that changes stateapi settings takes effect on the
// next daemon start.
func (d *Daemon) startStateAPI() *stateAPISurface {
	cfg := d.config()
	if !cfg.StateAPI.Enable {
		return nil
	}
	token, err := newStateAPIToken()
	if err != nil {
		d.log.Warn("stateapi token generation failed; continuing without the state surface", "error", err)
		return nil
	}
	var ln net.Listener
	if d.opts.mux != nil {
		ln, err = d.opts.mux.mux.stateListener()
	} else {
		ln, err = httpstate.Listen(cfg.StateAPI.Addr)
	}
	if err != nil {
		d.log.Warn("stateapi bind failed; continuing without the state surface",
			"addr", cfg.StateAPI.Addr, "error", err)
		return nil
	}
	srv := httpstate.New(d.StateSource(), ln)
	srv.SetLogger(func(format string, args ...any) {
		d.log.Warn("stateapi server error", "detail", fmt.Sprintf(format, args...))
	})
	// Mount the Streamable HTTP MCP surface behind the same loopback Host
	// check and per-start bearer token so /api/v1/* and /mcp share one auth
	// boundary and one per-store router in multiplexed daemons.
	srv.SetMCPHandler(d.MCPServer(mcp.Options{Version: d.opts.Version}).HTTPHandler())
	// One middleware in front of every route; the §13.7 handlers, parity
	// routes, and /mcp stay untouched behind it.
	srv.Wrap(httpstate.BearerAuth(token, loopbackHost(ln.Addr())))

	descriptorPath := StateAPIPath(d.opts.StateDir, cfg)
	desc := StateAPIDescriptor{
		SchemaVersion: StateAPIDescriptorSchemaVersion,
		Instance:      strings.TrimSuffix(InstanceLockName(cfg), ".lock"),
		Addr:          ln.Addr().String(),
		Store:         cfg.Store,
		BearerToken:   token,
		PID:           os.Getpid(),
		Version:       d.opts.Version,
		ConfigPath:    d.opts.ConfigPath,
		StartedAt:     time.Now().UTC().Format(time.RFC3339),
	}
	if id, err := proc.ProcessIdentity(os.Getpid()); err == nil {
		desc.Identity = id
	}
	surface := &stateAPISurface{server: srv}
	if d.opts.mux != nil {
		// The Mux serves every store's routes from one listener and picks
		// the store by its bearer token.
		surface.server = nil
		surface.unregister = d.opts.mux.mux.api.register(token, srv.Handler())
	}
	if err := WriteStateAPIDescriptor(descriptorPath, desc); err != nil {
		d.log.Warn("stateapi descriptor write failed; serving unadvertised", "path", descriptorPath, "error", err)
	} else {
		surface.descriptor = descriptorPath
		d.log.Info("stateapi listening", "addr", desc.Addr, "descriptor", descriptorPath)
	}
	if d.opts.mux == nil {
		go func() {
			if err := srv.Start(); err != nil {
				d.log.Warn("stateapi server stopped", "error", err)
			}
		}()
	}
	return surface
}

// loopbackHost returns the host part of a bound TCP address for the
// middleware's strict Host check.
func loopbackHost(addr net.Addr) string {
	if ta, ok := addr.(*net.TCPAddr); ok {
		return ta.IP.String()
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return addr.String()
	}
	return host
}

// reload applies a SIGHUP: the configuration file is re-read and, when
// valid, replaces the running configuration from the next heartbeat and
// tick read. An invalid reload is logged and the running configuration
// stays in force.
func (d *Daemon) reload() {
	if d.opts.SymphonyProfile {
		if d.workflow != nil {
			if err := d.workflow.Reload(); err != nil {
				d.log.Warn("workflow reload rejected", "error", err)
			}
		}
		return
	}
	d.log.Info("reload requested")
	if d.opts.ConfigPath == "" {
		d.log.Warn("reload skipped: no config file path known")
		return
	}
	cfg, err := config.Load(config.Options{File: d.opts.ConfigPath})
	if err == nil && !sameTrackerConfig(d.config().Trackers, cfg.Trackers) {
		err = errors.New("task-store changes require a daemon restart")
	}
	if err != nil {
		d.log.Error("config reload rejected, keeping running config",
			"category", CategoryUnknown, "error", err)
		return
	}
	cfg.Overrides = d.config().Overrides
	if hostsChanged(d.config(), cfg) {
		d.log.Warn(hostsNeedRestart)
	}
	d.cfg.Store(cfg)
	d.log.Info("config reloaded", "config", cfg.Summary())
}

// shutdown forwards the bounded ladder to every live child and returns once
// every group is gone or the bound expires; the deferred Release returns
// the lock. ticksDone is joined first so no tick is mid-write while the
// ladder runs.
func (d *Daemon) shutdown(ticksDone <-chan struct{}) error {
	d.log.Info("shutdown: forwarding kill ladder to children", "bound", ShutdownBound.String())
	ctx, cancel := context.WithTimeout(context.Background(), ShutdownBound)
	defer cancel()
	// The descriptor must stop advertising before the instance lock is
	// released: Run releases the lock only after shutdown returns, so
	// removing it here — ahead of every other teardown step — keeps that
	// ordering.
	d.stateapi.shutdown(ctx, d.log)
	if d.cancel != nil {
		d.cancel()
	}
	terminated := make(chan error, 1)
	go func() { terminated <- d.asm.Supervisor.TerminateAll(ctx) }()
	select {
	case <-ticksDone:
	case <-ctx.Done():
		d.log.Warn("tick shutdown bound expired")
	}
	if d.awaitCycleLock(ctx) {
		d.closeLoop(ctx)
		d.cycleMu.Unlock()
	} else {
		d.log.Error("cycle shutdown bound expired")
	}
	select {
	case err := <-terminated:
		if err != nil {
			d.log.Error("shutdown ladder reported errors", "error", err)
		}
	case <-ctx.Done():
		d.log.Error("shutdown bound expired before all children exited")
	}
	d.log.Info("lambe daemon stopped")
	return nil
}

// awaitCycleLock queues for the cycle mutex until it is taken or ctx ends,
// reporting whether it was taken. It must queue rather than poll: a tick that
// outlasts the tick interval is followed at once by the next, and only a
// blocked Lock is handed the mutex between them.
func (d *Daemon) awaitCycleLock(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	taken, abandoned := make(chan struct{}), make(chan struct{})
	go func() {
		d.cycleMu.Lock()
		select {
		case taken <- struct{}{}:
		case <-abandoned:
			d.cycleMu.Unlock()
		}
	}()
	select {
	case <-taken:
		return true
	case <-ctx.Done():
		close(abandoned)
		return false
	}
}

// closeLoop joins the loop's workers; the caller holds the cycle mutex.
func (d *Daemon) closeLoop(ctx context.Context) {
	if closer, ok := d.loop.(interface{ Close(context.Context) error }); ok {
		if err := closer.Close(ctx); err != nil {
			d.log.Error("worker shutdown incomplete", "error", err)
		}
	}
}

// reportRefreshTicks is the report-cache refresh cadence, in ticks: with
// the default 10s tick the cache refreshes about once a minute. Pokes
// always refresh immediately through the cycle's immediate path.
const reportRefreshTicks = 6

// tickCycle is the tick loop's body: one non-immediate cycle. The report
// refresh cadence is applied inside the cycle from the tick counter.
func (d *Daemon) tickCycle(ctx context.Context) {
	d.cycle(ctx, "tick", false)
}

// eventCycle follows up on a finished worker or a due retry between ticks.
func (d *Daemon) eventCycle(ctx context.Context) {
	d.runCycle(ctx, "event", cycleEvent)
}

// nextEvent is when the last cycle's schedule needs an event cycle, or zero.
func (d *Daemon) nextEvent() time.Time {
	if last := d.outcome.Load(); last != nil {
		return last.eventAt()
	}
	return time.Time{}
}

// cycleKind says what a cycle is for.
type cycleKind int

const (
	cycleRegular   cycleKind = iota
	cycleImmediate           // requested, or the store changed: always pushes and refreshes the report
	cycleEvent               // only advances the loop's own work
)

// advancer is the loop's short path for event cycles.
type advancer interface {
	Advance(ctx context.Context) error
}

// cycle runs one pull → tick → flush → push → report sequence; it is the
// shared body of the tick loop and the poke path, with prefix ("tick" or
// "poke") labeling its log lines. immediate marks the poke path: its push
// and report refresh run unconditionally, while the tick path skips the
// hub push when the tick queued no writes and refreshes the report cache
// only on the reportRefreshTicks cadence. Cycles are serialized (the loop
// requires non-interleaved ticks). Hub I/O is bounded separately from agent
// execution, whose runner owns the turn and silence deadlines. Every failure
// is logged with its category and the daemon keeps running.
func (d *Daemon) cycle(ctx context.Context, prefix string, immediate bool) {
	kind := cycleRegular
	if immediate {
		kind = cycleImmediate
	}
	d.runCycle(ctx, prefix, kind)
}

// runCycle is cycle for any kind. An event cycle keeps the pull, because it
// may claim work, but runs Loop.Advance and leaves the report alone.
func (d *Daemon) runCycle(ctx context.Context, prefix string, kind cycleKind) {
	immediate := kind == cycleImmediate
	d.cycleMu.Lock()
	defer d.cycleMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	bound := d.cycleBound() // one value for the whole cycle, as published
	if d.live != nil {
		d.live.tick(bound)
		defer d.live.tick(bound)
	}
	cctx, cancel := context.WithTimeout(ctx, bound)
	if err := d.asm.Sync.Pull(cctx); err != nil {
		d.log.Warn(prefix+": hub pull failed, continuing on local state",
			"category", ErrorCategory(err), "error", err)
	}
	cancel()
	// A requested cycle follows a change, so it must see the store as it is now.
	scope := tracker.WithPollingSnapshotScope
	if immediate {
		scope = tracker.WithReadSnapshotScope
	}
	cycleCtx, releaseSnapshot := scope(ctx)
	defer releaseSnapshot()
	if d.loop != nil {
		d.applyLabels()
		d.opts.Overrides.Refresh()
		started, step := time.Now(), d.loop.Tick
		if loop, ok := d.loop.(advancer); ok && kind == cycleEvent {
			step = loop.Advance
		}
		err := step(cycleCtx)
		if err != nil {
			d.log.Warn(prefix+": tick failed, continuing",
				"category", ErrorCategory(err), "error", err)
		}
		if loop, ok := d.loop.(interface{ Activity() symphony.Activity }); ok {
			d.outcome.Store(&tickOutcome{Activity: loop.Activity(), started: started, err: err})
		}
	}
	wctx, wcancel := context.WithTimeout(cycleCtx, bound)
	defer wcancel()
	ctx = wctx
	hasWrites := immediate
	if !immediate {
		if c, ok := d.flusher.(WriteCounter); !ok || c.BufferedWrites() > 0 {
			hasWrites = true
		}
	}
	if hasWrites && d.flusher != nil {
		if err := d.flusher.FlushWrites(ctx); err != nil {
			d.log.Warn(prefix+": write batch flush failed, writes stay queued",
				"category", ErrorCategory(err), "error", err)
		}
	}
	if hasWrites || d.unpushed {
		err := PushAfterWrites(ctx, d.asm.Sync)
		d.unpushed = err != nil
		if err != nil {
			d.log.Warn(prefix+": hub push failed, local writes stay ahead",
				"category", ErrorCategory(err), "error", err)
		}
	}
	if d.opts.mux != nil && !d.config().StateAPI.Enable {
		return // nothing else reads the cached report
	}
	if kind == cycleEvent {
		return
	}
	if immediate || d.tickCount.Add(1)%reportRefreshTicks == 1 {
		d.refreshReport(ctx)
	}
}

// applyLabels gives the loop the work lane of the running configuration, which
// a reload may have changed; the caller holds the cycle mutex. Named workflows
// are wired at startup and replace the lane, so a reload to or from them keeps
// the current one: dropping it would open the whole tracker for claims.
func (d *Daemon) applyLabels() {
	cfg := d.config()
	loop, ok := d.loop.(*symphony.Loop)
	if ok && cfg != nil && len(cfg.Workflows) == 0 && len(loop.WorkflowRoutes) == 0 {
		loop.DispatchLabels = cfg.Labels
	}
}

// tickOutcome is what one completed cycle reported.
type tickOutcome struct {
	symphony.Activity
	started time.Time
	err     error
}

// eventAt is when the loop's schedule asks for an event cycle, or zero. Work
// that was already due when the cycle started is waiting for something else,
// such as a host, and stays with the regular ticks; so does everything after
// a failed cycle. A starved store is woken by the worker budget.
func (o *tickOutcome) eventAt() time.Time {
	if o.err != nil || o.Starved || !o.AdvanceAt.After(o.started) {
		return time.Time{}
	}
	return o.AdvanceAt
}

// holdsNoClaims reports that the last cycle succeeded and left no claim to
// heartbeat, so the heartbeat's tracker read can be skipped.
func (d *Daemon) holdsNoClaims() bool {
	last := d.outcome.Load()
	return last != nil && last.err == nil && !last.HoldsClaims
}

// cycleBound bounds control operations, not agent execution: half the
// silence timeout, never below a minute. A daemon without resolved config
// uses the minute floor.
func (d *Daemon) cycleBound() time.Duration { return controlTimeout(d.config()) }

// controlTimeout is the bound on control operations (hub pull, write flush):
// half the silence timeout, never below a minute.
func controlTimeout(cfg *config.Config) time.Duration {
	bound := time.Duration(0)
	if cfg != nil {
		bound = cfg.Supervisor.SilenceTimeout / 2
	}
	if bound < time.Minute {
		bound = time.Minute
	}
	return bound
}

// refreshReport rebuilds the morning report from the primary tracker into
// the report cache so the HTTP state surface serves tracker-derived
// sections — needs-human, queue readiness — without per-request tracker
// reads.
func (d *Daemon) refreshReport(ctx context.Context) {
	if d.primary == nil {
		return
	}
	if d.opts.SymphonyProfile {
		d.refreshSymphonyQueue(ctx)
		return
	}
	labels, routeLabels := queueLanes(d.config())
	rep, err := BuildReport(ctx, d.primary, labels, routeLabels)
	if err != nil {
		d.log.Warn("report refresh failed", "category", ErrorCategory(err), "error", err)
		return
	}
	d.asm.Reports.Store(rep)
}

const (
	pokeIdle int32 = iota
	pokeRunning
	pokePending
)

// poke is the advisory refresh behind the HTTP state surface: it runs one
// immediate pull → tick → flush → push → report-refresh cycle in the
// background. Overlapping pokes collapse; a poke never blocks its caller.
func (d *Daemon) poke() bool {
	if d.opts.mux != nil {
		return d.opts.mux.wake()
	}
	if !d.poking.CompareAndSwap(pokeIdle, pokeRunning) {
		return false
	}
	go func() {
		for {
			d.cycle(d.runCtx, "poke", true)
			if d.poking.CompareAndSwap(pokeRunning, pokeIdle) {
				return
			}
			d.poking.Store(pokeRunning)
		}
	}()
	return true
}

// scheduleDispatch retains one scan for a task change that arrives during a
// refresh, which may already have read the dispatch front.
func (d *Daemon) scheduleDispatch() {
	if d.opts.mux != nil {
		d.opts.mux.wake() // a wake during a scan is kept for the next one
		return
	}
	for d.runCtx.Err() == nil {
		switch d.poking.Load() {
		case pokeIdle:
			if d.poke() {
				return
			}
		case pokeRunning:
			if d.poking.CompareAndSwap(pokeRunning, pokePending) {
				return
			}
		case pokePending:
			return
		}
	}
}

// execCommand runs one command and returns its stdout, exit code, and
// error. It is the CommandRunner the daemon injects into the Rex detector
// and shell client.
func execCommand(ctx context.Context, name string, args ...string) (string, int, error) {
	cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 -- fixed argv against a named CLI
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err == nil {
		return string(out), 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return string(out), ee.ExitCode(), err
	}
	return "", -1, err
}

// StateDirSource says what chose the state directory.
type StateDirSource string

// State directory sources reported by ResolveStateDir.
const (
	// StateDirEnv means LAMBE_STATE_DIR chose the directory.
	StateDirEnv StateDirSource = "env"
	// StateDirDefault means the built-in ~/.local/state/lambe was used.
	StateDirDefault StateDirSource = "default"
)

// ResolveStateDir resolves the daemon state directory and says why:
// LAMBE_STATE_DIR (StateDirEnv) when set, otherwise ~/.local/state/lambe
// (StateDirDefault).
func ResolveStateDir() (dir string, source StateDirSource) {
	if dir := os.Getenv("LAMBE_STATE_DIR"); dir != "" {
		return dir, StateDirEnv
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "lambe-state", StateDirDefault
	}
	return filepath.Join(home, ".local", "state", "lambe"), StateDirDefault
}

// DefaultStateDir resolves the daemon state directory: LAMBE_STATE_DIR
// when set, otherwise ~/.local/state/lambe.
func DefaultStateDir() string {
	dir, _ := ResolveStateDir()
	return dir
}

// DefaultMachine resolves this machine's dispatch identity: LAMBE_MACHINE
// when set, otherwise the hostname's first label.
func DefaultMachine() string {
	if m := os.Getenv("LAMBE_MACHINE"); m != "" {
		return m
	}
	host, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	name, _, _ := strings.Cut(host, ".")
	return name
}
