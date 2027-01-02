package daemon

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/overrides"
	"github.com/andrew-bierman/lambe/internal/surface/rex"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

const (
	// muxOpenConcurrency bounds stores opening at once. Opening reads the
	// tracker several times, so a large deployment starts progressively.
	muxOpenConcurrency = 4
	// muxScanConcurrency bounds stores scanning at once. It exceeds the
	// default bd concurrency so a store waiting on a slow tracker does not
	// hold up the ones that are not.
	muxScanConcurrency = 8
)

// MuxOptions configures a Mux.
type MuxOptions struct {
	// Options holds the settings every store shares. Config is the whole
	// multiplexed configuration; Wire, LockName, Actor, and WorkflowPath are
	// derived per store and ignored here.
	Options
	// WireStore returns the assembly hook for one store's configuration.
	WireStore func(*config.Config) func(*Assembly) error
	// Preflight, when set, checks one store before each attempt to open it.
	// A failure keeps only that store down.
	Preflight func(*config.Config) error
	// LoadOverrides, when set, opens one store's run-setting layers.
	LoadOverrides func(*config.Config) (*overrides.Set, error)
}

// Mux supervises many independent task stores from one process. Each store is
// a complete Daemon with its own lock, actor, claims, checkpoints, workspaces,
// and snapshot, so stores cannot affect each other's state and a broken one
// stays down alone.
//
// What repeats per store in separate daemons is shared here: one scheduler
// that scans only stores with something to do, one worker budget, one state
// API listener, and one signal handler. A quiet embedded Beads store costs a
// small file read per tick and no subprocess.
type Mux struct {
	opts    MuxOptions
	cfg     atomic.Pointer[config.Config]
	log     *slog.Logger
	stores  []*muxStore
	budget  *workerBudget
	limits  symphony.HarnessLimits // stores run agents on the same accounts
	view    *muxView
	api     *muxAPI
	surface *rex.Adapter
	hosts   *hostPool

	openSlots chan struct{}
	scanSlots chan struct{}
	// nudge interrupts the scheduler's sleep.
	nudge chan struct{}
	scans sync.WaitGroup
}

// muxStore is one store's place in the schedule.
type muxStore struct {
	mux      *Mux
	name     string
	lockName string

	mu       sync.Mutex
	cfg      *config.Config
	daemon   *Daemon // set while the store is open and scannable
	live     *liveView
	opened   func() // reports the first successful open; nil afterwards
	err      error  // why the store is down or its last scan failed
	scanning bool
	forced   bool // someone asked for a scan
	granted  bool // a worker slot was offered during the running scan
	due      time.Time
	eventAt  time.Time // when to advance the store's own work, or zero
	finished bool      // a worker finished since the last scan began
	backoff  time.Duration
	stamped  time.Time // last heartbeat written to the store's own snapshot
	scanned  time.Time
	last     symphony.Activity
	seen     [sha256.Size]byte // the store as last reported, plus own heartbeats
	hasSeen  bool
	beats    beatWindow
}

// NewMux assembles a multiplexed daemon. It touches no lock or tracker.
func NewMux(opts MuxOptions) (*Mux, error) {
	if opts.Config == nil || !opts.Config.Multiplexed() {
		return nil, errors.New("daemon: a multiplexed configuration with several trackers is required")
	}
	if opts.StateDir == "" {
		return nil, errors.New("daemon: state dir is required")
	}
	if opts.WireStore == nil {
		return nil, errors.New("daemon: a store wire hook is required")
	}
	m := &Mux{
		opts: opts, log: opts.Log,
		openSlots: make(chan struct{}, muxOpenConcurrency),
		scanSlots: make(chan struct{}, muxScanConcurrency),
		nudge:     make(chan struct{}, 1),
	}
	if m.log == nil {
		m.log = slog.Default()
	}
	m.cfg.Store(opts.Config)
	m.budget = &workerBudget{max: opts.Config.Multiplex.MaxWorkers, wake: (*muxStore).reschedule}
	for _, cfg := range opts.Config.Stores(os.Hostname) {
		m.stores = append(m.stores, &muxStore{mux: m, name: cfg.Store, cfg: cfg, lockName: InstanceLockName(cfg)})
	}
	return m, nil
}

// Run supervises every store until ctx ends or a terminating signal arrives.
// It returns an error when the configuration is already being served, or when
// no store at all can be opened; otherwise stores that fail to open are
// retried with backoff while the rest run.
func (m *Mux) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Reloads have their own channel: one queued behind another must not
	// displace a terminating signal.
	stop, hup := make(chan os.Signal, 1), make(chan os.Signal, 1)
	notifyStopSignals(stop)
	defer signal.Stop(stop)
	notifyReloadSignals(hup)
	defer signal.Stop(hup)

	cfg := m.cfg.Load()
	lock, err := AcquireStateLock(filepath.Join(m.opts.StateDir, InstanceLockName(cfg)))
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()

	limits := trackerLimits(cfg.Supervisor)
	// Embedded databases serialize inside bd anyway; what this prevents is
	// one slow store occupying every slot.
	limits.MaxPerStore = max(1, cfg.Supervisor.BdMaxConcurrency/2)
	tracker.SetLimits(limits)

	if cfg.StateAPI.Enable {
		if m.api, err = startMuxAPI(cfg.StateAPI.Addr, m.log); err != nil {
			m.log.Warn("stateapi bind failed; continuing without the state surface", "addr", cfg.StateAPI.Addr, "error", err)
		}
		defer m.api.shutdown(m.log)
	}
	if cfg.RexEnabled {
		if av := (rex.Detector{Env: os.Getenv, Runner: execCommand}).Detect(ctx); av.Available {
			m.surface = rex.NewAdapter(av, rex.NewShellClient(execCommand), os.Stdout)
			defer func() {
				clearCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
				defer done()
				_ = m.surface.Handle(clearCtx, rex.RunClearedEvent{})
			}()
		}
	}
	if m.hosts, err = newHostPool(cfg, m.opts.Machine, false, m.log); err != nil {
		return err
	}
	m.hosts.start(ctx)
	m.view = newMuxView(LivePath(m.opts.StateDir, cfg), m.stores, m.log)
	m.view.start()
	defer m.view.close()

	// Stores stop before the shared pieces above are torn down.
	var running sync.WaitGroup
	defer running.Wait()
	defer cancel()

	opens := make(chan error, 2*len(m.stores)) // a failure, then a later success
	for _, s := range m.stores {
		running.Go(func() { s.supervise(ctx, opens) })
	}
	firstOpen := (<-chan error)(opens)
	running.Go(func() { m.schedule(ctx) })
	if len(cfg.WakeCommand) != 0 {
		running.Go(func() {
			watchWake(ctx, cfg.Trackers[0].Path, cfg.WakeCommand, m.wakePolled, m.log)
		})
	}
	m.log.Info("lambe multiplexed daemon running", "stores", len(m.stores),
		"max_workers", cfg.Multiplex.MaxWorkers, "idle_poll", cfg.Multiplex.IdlePoll.String())

	var failures []error
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-firstOpen:
			if err == nil {
				firstOpen = nil // one store works: failures are now partial
				continue
			}
			if failures = append(failures, err); len(failures) == len(m.stores) {
				return fmt.Errorf("no task store could be opened: %w", errors.Join(failures...))
			}
		case s := <-stop:
			m.log.Info("shutting down", "signal", s.String())
			return nil
		case <-hup:
			m.reload()
		}
	}
}

// reload applies a SIGHUP to every store. Like a single daemon, it rejects a
// changed store list.
func (m *Mux) reload() {
	if m.opts.ConfigPath == "" {
		m.log.Warn("reload skipped: no config file path known")
		return
	}
	cfg, err := config.Load(config.Options{File: m.opts.ConfigPath})
	if err == nil && (!cfg.Multiplexed() || !sameTrackerConfig(m.cfg.Load().Trackers, cfg.Trackers)) {
		err = errors.New("task-store changes require a daemon restart")
	}
	if err != nil {
		m.log.Error("config reload rejected, keeping running config", "error", err)
		return
	}
	cfg.Overrides = m.cfg.Load().Overrides
	cfg.KeepWorkflow(m.cfg.Load())
	if hostsChanged(m.cfg.Load(), cfg) {
		m.log.Warn(hostsNeedRestart)
	}
	m.cfg.Store(cfg)
	for i, one := range cfg.Stores(os.Hostname) {
		s := m.stores[i]
		s.mu.Lock()
		s.cfg = one
		if s.daemon != nil {
			s.daemon.cfg.Store(one)
		}
		s.mu.Unlock()
	}
	m.budget.setMax(cfg.Multiplex.MaxWorkers)
	m.log.Info("config reloaded", "config", cfg.Summary())
}

func (m *Mux) tickInterval() time.Duration {
	return time.Duration(m.cfg.Load().Supervisor.TickSeconds) * time.Second
}

// wakePolled scans the stores that have no change signal of their own.
func (m *Mux) wakePolled() {
	for _, s := range m.stores {
		if _, ok := storeFingerprint(s.config().Trackers[0]); !ok {
			s.wake()
		}
	}
}

// schedule starts scans until ctx ends. Between ticks it sleeps until the
// earliest due store or a nudge.
func (m *Mux) schedule(ctx context.Context) {
	defer m.scans.Wait()
	var nextTick time.Time
	var interval time.Duration // what nextTick was set from
	for ctx.Err() == nil {
		now := time.Now()
		boundary := !now.Before(nextTick)
		if boundary {
			interval = m.tickInterval()
			nextTick = now.Add(interval)
			m.view.tick(now, newLoopLimits(interval, controlTimeout(m.cfg.Load())))
		}
		until := nextTick
		for _, s := range m.stores {
			if view := s.view(); view != nil {
				view.setInterval(interval)
			}
			if due := s.consider(ctx, now, boundary); !due.IsZero() && due.Before(until) {
				until = due
			}
		}
		timer := time.NewTimer(time.Until(until))
		select {
		case <-ctx.Done():
		case <-m.nudge:
		case <-timer.C:
		}
		timer.Stop()
	}
}

func (m *Mux) wakeScheduler() {
	select {
	case m.nudge <- struct{}{}:
	default:
	}
}

func (s *muxStore) config() *config.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

// supervise keeps the store open until ctx ends, reopening it with backoff.
func (s *muxStore) supervise(ctx context.Context, firstOpen chan<- error) {
	report := sync.OnceFunc(func() { firstOpen <- nil })
	delay := s.mux.tickInterval()
	for first := true; ctx.Err() == nil; first = false {
		err := s.open(ctx, report)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = errors.New("store stopped unexpectedly")
		}
		s.mu.Lock()
		changed := s.err == nil || s.err.Error() != err.Error()
		s.err = err
		s.mu.Unlock()
		s.mux.view.changed(s)
		if changed {
			s.mux.log.Error("store unavailable; the other stores continue", "store", s.name, "error", err)
		}
		if first {
			firstOpen <- fmt.Errorf("%s: %w", s.name, err)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
		delay = min(2*delay, s.mux.cfg.Load().Multiplex.IdlePoll)
	}
}

// open runs one life of the store's daemon. It holds an open slot until the
// daemon is ready to be scheduled.
func (s *muxStore) open(ctx context.Context, report func()) error {
	m := s.mux
	select {
	case m.openSlots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	freeSlot := sync.OnceFunc(func() { <-m.openSlots })
	defer freeSlot()

	cfg := s.config()
	if m.opts.Preflight != nil {
		if err := m.opts.Preflight(cfg); err != nil {
			return err
		}
	}
	opts := m.opts.Options
	opts.Config, opts.Actor, opts.WorkflowPath = cfg, cfg.Actor, cfg.WorkflowPath
	opts.LockName, opts.Log, opts.mux = s.lockName, m.log.With("store", s.name), s
	if m.opts.LoadOverrides != nil {
		var err error
		if opts.Overrides, err = m.opts.LoadOverrides(cfg); err != nil {
			return err
		}
	}
	wire := m.opts.WireStore(cfg)
	opts.Wire = func(asm *Assembly) error {
		if m.surface != nil {
			asm.Surface = m.surface
		}
		return wire(asm)
	}
	d, err := New(opts)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.opened = func() {
		freeSlot()
		report()
	}
	s.mu.Unlock()
	defer m.view.changed(s)
	return d.Run(ctx)
}

// serveTicks puts an opened daemon on the schedule and returns a channel that
// closes once ctx has ended and no scan is running.
func (s *muxStore) serveTicks(ctx context.Context, d *Daemon) <-chan struct{} {
	s.mu.Lock()
	d.cfg.Store(s.cfg) // a reload during startup changed only s.cfg
	s.daemon, s.live, s.err = d, d.live, nil
	s.due, s.eventAt, s.finished, s.backoff, s.hasSeen = time.Now(), time.Time{}, false, 0, false
	opened := s.opened
	s.opened = nil
	s.mu.Unlock()
	if opened != nil {
		opened()
	}
	s.mux.view.changed(s)
	s.mux.wakeScheduler()

	done := make(chan struct{})
	var wakeups <-chan struct{}
	if loop, ok := d.loop.(*symphony.Loop); ok {
		wakeups = loop.Wakeups()
	}
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
			case <-wakeups:
				s.workerFinished()
			}
		}
		s.mu.Lock()
		s.daemon = nil
		s.mu.Unlock()
		s.budget().leave()
		// The daemon's cycle lock, taken at shutdown, waits for a scan that
		// is still finishing.
	}()
	return done
}

func (s *muxStore) budget() storeBudget {
	return storeBudget{workerBudget: s.mux.budget, store: s}
}

// wake requests an immediate scan and reports whether it queued a new one. A
// request made during a scan is kept for the next.
func (s *muxStore) wake() bool {
	s.mu.Lock()
	queued := !s.forced && s.daemon != nil
	s.forced = s.forced || s.daemon != nil
	s.mu.Unlock()
	s.mux.wakeScheduler()
	return queued
}

// reschedule makes the store due now, because a worker slot is free for it.
func (s *muxStore) reschedule() {
	s.mu.Lock()
	s.due, s.granted = time.Now(), s.scanning
	s.mu.Unlock()
	s.mux.wakeScheduler()
}

// workerFinished asks for an event scan that collects the worker.
func (s *muxStore) workerFinished() {
	s.mu.Lock()
	s.finished = true
	s.scheduleEvent(time.Time{})
	s.mu.Unlock()
	s.mux.wakeScheduler()
}

// scheduleEvent sets the next event scan: at the given time or, for a finished
// worker, as soon as the gap after the last scan allows. The caller holds mu.
func (s *muxStore) scheduleEvent(at time.Time) {
	earliest := s.scanned.Add(eventGap)
	switch {
	case s.finished:
		s.eventAt = earliest
	case !at.IsZero() && at.Before(earliest):
		s.eventAt = earliest
	default:
		s.eventAt = at
	}
}

func (s *muxStore) viewChanged() { s.mux.view.changed(s) }

func (s *muxStore) view() *liveView {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.live
}

// status describes the store for the combined snapshot.
func (s *muxStore) status() LiveStore {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := LiveStore{
		Name: s.name, Instance: strings.TrimSuffix(s.lockName, ".lock"),
		Path: s.cfg.Trackers[0].Path, State: StoreIdle, ScannedAt: s.scanned,
	}
	if s.err != nil {
		st.Error = s.err.Error()
	}
	switch {
	case s.daemon == nil && s.err != nil:
		st.State = StoreDown
	case s.daemon == nil || s.scanned.IsZero():
		st.State = StoreStarting
	case s.err != nil:
		st.State = StoreFailing
	case s.last.Starved:
		st.State = StoreWaiting
	case s.last.Busy || s.last.HoldsClaims:
		st.State = StoreActive
	}
	return st
}

// consider starts a scan when the store needs one, and otherwise returns when
// it is next due. A store needs a scan when it was asked for one, its time has
// come, or, checked once per tick, its database changed.
func (s *muxStore) consider(ctx context.Context, now time.Time, boundary bool) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.daemon == nil || s.scanning {
		return time.Time{} // opening, or its scan nudges the scheduler
	}
	kind := cycleRegular
	switch {
	case s.forced:
		kind = cycleImmediate
	case !now.Before(s.due):
	case !s.eventAt.IsZero() && !now.Before(s.eventAt):
		kind = cycleEvent
	default:
		next := s.due
		if !s.eventAt.IsZero() && s.eventAt.Before(next) {
			next = s.eventAt
		}
		if !boundary {
			return next
		}
		s.stampIdle(now)
		if !s.hasSeen {
			return next
		}
		sum, ok := storeFingerprint(s.cfg.Trackers[0])
		if ok && sum == s.seen {
			return next
		}
		kind = cycleImmediate
	}
	s.scanning, s.forced, s.granted, s.finished = true, false, false, false
	d := s.daemon
	s.mux.scans.Go(func() { s.scan(ctx, d, kind) })
	return time.Time{}
}

// stampIdle refreshes the heartbeat in an idle store's own snapshot, often
// enough that a viewer of that store does not report a wedged loop. The pace
// follows the limits viewers last saw, which a reload has not changed yet.
func (s *muxStore) stampIdle(now time.Time) {
	if now.Sub(s.stamped) >= s.daemon.live.publishedBound()/2 {
		s.stamped = now
		s.daemon.live.tick(controlTimeout(s.cfg))
	}
}

// observe records the store's fingerprint at the start of a scan and returns
// the kind of scan to run. signaled is false for a store without a fingerprint.
//
// Reading it first makes a write during the scan differ from it and cause
// another scan, instead of being missed. A regular scan that finds a change the
// tick did not see yet becomes an immediate one, and an event scan, which
// leaves the report alone, leaves the change for the next tick to find.
func (s *muxStore) observe(t config.Tracker, kind cycleKind) (_ cycleKind, signaled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sum, signaled := storeFingerprint(t)
	if kind == cycleEvent {
		return kind, signaled
	}
	if kind == cycleRegular && s.hasSeen && signaled && sum != s.seen {
		kind = cycleImmediate
	}
	s.seen, s.hasSeen = sum, signaled
	return kind, signaled
}

// scan runs one cycle of the store and schedules the next.
func (s *muxStore) scan(ctx context.Context, d *Daemon, kind cycleKind) {
	select {
	case s.mux.scanSlots <- struct{}{}:
		defer func() { <-s.mux.scanSlots }()
	case <-ctx.Done():
	}
	cfg := d.config()
	kind, signaled := s.observe(cfg.Trackers[0], kind)
	if ctx.Err() == nil {
		for _, loader := range d.loaders {
			_ = loader.Reload() // logs, and keeps the last good workflow
		}
		prefix := "tick"
		if kind == cycleEvent {
			prefix = "event"
		}
		d.runCycle(ctx, prefix, kind)
		if cfg.Supervisor.AutoReclaim && kind != cycleEvent {
			reclaimCtx, cancel := context.WithTimeout(ctx, heartbeatRoundBound)
			if err := d.primary.Reclaim(reclaimCtx, cfg.Supervisor.ReclaimGrace, nil); err != nil {
				d.log.Warn("reclaim failed", "category", ErrorCategory(err), "error", err)
			}
			cancel()
		}
	}
	outcome := d.outcome.Load()
	if outcome == nil {
		outcome = &tickOutcome{}
	}
	if !outcome.Starved {
		s.budget().leave()
	}

	now := time.Now()
	s.mu.Lock()
	s.scanning = false
	s.scanned, s.stamped, s.last, s.err = now, now, outcome.Activity, outcome.err
	if kind == cycleImmediate {
		s.backoff = 0
	}
	// Formula triggers are commands with no change signal, so a store that
	// has them is polled like one without a fingerprint.
	loop, _ := d.loop.(*symphony.Loop)
	polled := !signaled || (loop != nil && len(loop.Formulas) > 0)
	due, backoff := nextScan(now, *outcome, polled, s.backoff, s.mux.tickInterval(), s.mux.cfg.Load().Multiplex.IdlePoll)
	if kind != cycleEvent {
		s.due, s.backoff = due, backoff
	} else if due.Before(s.due) {
		// An event scan never postpones the regular one, which also runs
		// formula triggers and recovery.
		s.due = due
	}
	s.scheduleEvent(outcome.eventAt())
	if s.granted {
		// The offer may have come after this scan had already found no slot,
		// and the budget does not repeat it.
		s.due = now
	}
	s.mu.Unlock()
	s.mux.view.changed(s)
	s.mux.wakeScheduler()
}

// nextScan decides when a store is scanned again if nothing wakes it first.
//
//   - A busy store keeps the regular tick, which also collects its workers.
//   - A failing store, and a quiet one that must be polled, back off from the
//     tick toward idlePoll by doubling.
//   - A quiet store whose changes are observable goes straight to idlePoll,
//     which only catches what no write announces, such as a deferral expiring.
//   - A scheduled retry brings the scan forward, except while the store waits
//     for a worker slot: the budget wakes it when one is free.
func nextScan(now time.Time, last tickOutcome, polled bool, backoff, tick, idlePoll time.Duration) (due time.Time, nextBackoff time.Duration) {
	if last.err == nil && last.Busy {
		return now.Add(tick), 0
	}
	wait := idlePoll
	if last.err != nil || polled {
		backoff = min(max(2*backoff, tick), idlePoll)
		wait = backoff
	}
	due = now.Add(wait)
	if !last.Starved && !last.NextAt.IsZero() && last.NextAt.Before(due) {
		due = last.NextAt
		if earliest := now.Add(tick); due.Before(earliest) {
			due = earliest
		}
	}
	return due, backoff
}

// stateListener returns the listener every store's state API shares.
func (m *Mux) stateListener() (net.Listener, error) {
	if m.api == nil {
		return nil, errors.New("shared state listener unavailable")
	}
	return m.api.ln, nil
}

// muxAPI serves every store's state API from one listener. Each store has its
// own bearer token and descriptor, so clients see the same per-instance
// surface as with separate daemons; the token selects the store.
type muxAPI struct {
	ln     net.Listener
	server *httpstate.Server

	mu     sync.RWMutex
	routes map[[sha256.Size]byte]http.Handler
}

func startMuxAPI(addr string, log *slog.Logger) (*muxAPI, error) {
	ln, err := httpstate.Listen(addr)
	if err != nil {
		return nil, err
	}
	a := &muxAPI{ln: ln, server: httpstate.New(nil, ln), routes: map[[sha256.Size]byte]http.Handler{}}
	a.server.SetLogger(func(format string, args ...any) {
		log.Warn("stateapi server error", "detail", fmt.Sprintf(format, args...))
	})
	// With no token configured this rejects every request, after the same
	// host check and with the same error bodies as a store's own guard.
	reject := httpstate.BearerAuth("", loopbackHost(ln.Addr()))(http.NotFoundHandler())
	a.server.Wrap(func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a.route(r, reject).ServeHTTP(w, r)
		})
	})
	go func() {
		if err := a.server.Start(); err != nil {
			log.Warn("stateapi server stopped", "error", err)
		}
	}()
	return a, nil
}

// route picks the store whose token the request carries. The table is keyed
// by digest, so lookup time says nothing about a token, and the store's own
// middleware still verifies it.
func (a *muxAPI) route(r *http.Request, fallback http.Handler) http.Handler {
	key := sha256.Sum256([]byte(httpstate.RequestToken(r)))
	a.mu.RLock()
	defer a.mu.RUnlock()
	if h, ok := a.routes[key]; ok {
		return h
	}
	return fallback
}

// register adds one store's guarded handler and returns its removal.
func (a *muxAPI) register(token string, h http.Handler) func() {
	key := sha256.Sum256([]byte(token))
	a.mu.Lock()
	defer a.mu.Unlock()
	a.routes[key] = h
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.routes, key)
	}
}

func (a *muxAPI) shutdown(log *slog.Logger) {
	if a == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.server.Shutdown(ctx); err != nil {
		log.Warn("stateapi shutdown incomplete", "error", err)
	}
}
