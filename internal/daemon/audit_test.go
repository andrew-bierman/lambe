package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/mcp"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// slowMachine bounds waits for something that should happen promptly. The
// rigs' idle_poll is an hour, so a lost wake-up still exceeds it.
const slowMachine = time.Minute

// runMux runs an already assembled Mux, for tests that need to reach into it,
// and stops it when the test ends.
func runMux(t *testing.T, m *Mux, rig *muxRig) <-chan error {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done, stopped := make(chan error, 1), make(chan struct{})
	go func() {
		done <- m.Run(ctx)
		close(stopped)
	}()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("daemon log:\n%.6000s", rig.logs.String())
		}
		cancel()
		select {
		case <-stopped:
		case <-time.After(20 * time.Second):
			t.Error("mux did not stop")
		}
	})
	return done
}

// writeConfig writes rig's configuration as a file, so a reload can read it.
func (r *muxRig) writeConfig(t *testing.T, path, extra string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(r.configYAML(extra)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (r *muxRig) configYAML(extra string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "workflow_path: %q\nmultiplex: {enable: true, idle_poll: 1h}\nsupervisor: {tick_seconds: 1}\n%strackers:\n", r.cfg.WorkflowPath, extra)
	for _, tr := range r.cfg.Trackers {
		fmt.Fprintf(&b, "  - {name: %s, type: %s, path: %q}\n", tr.Name, tr.Type, tr.Path)
	}
	return b.String()
}

// pushHook is a Syncer that calls onPush in the middle of a store's scan,
// after the tick and before the scan ends.
type pushHook struct {
	NopSyncer
	onPush func()
}

func (p pushHook) Push(context.Context) error {
	p.onPush()
	return nil
}

// A worker slot that becomes free while the store waiting for it is still
// finishing its scan must start another scan, not wait out idle_poll.
func TestMuxSlotFreedDuringScanIsNotLost(t *testing.T) {
	rig := newMuxRig(t, 2, func(c *config.Config) { c.Multiplex.MaxWorkers = 1 })
	const hog, waiter = "s000", "s001"

	var m *Mux
	starved, woken := make(chan struct{}), make(chan struct{})
	var wokeOnce, holdOnce sync.Once
	wire := rig.opts.WireStore
	rig.opts.WireStore = func(one *config.Config) func(*Assembly) error {
		inner := wire(one)
		return func(asm *Assembly) error {
			if err := inner(asm); err != nil {
				return err
			}
			if one.Store == hog {
				runner := asm.Runner
				asm.Runner = daemonTurnFunc(func(ctx context.Context, req symphony.TurnRequest) (symphony.TurnResult, error) {
					select { // keep the only slot until the waiter has asked for it
					case <-starved:
					case <-ctx.Done():
					}
					return runner.RunTurn(ctx, req)
				})
			} else {
				asm.Sync = pushHook{onPush: func() {
					m.budget.mu.Lock()
					waiting := slices.ContainsFunc(m.budget.waiting, func(s *muxStore) bool { return s.name == waiter })
					m.budget.mu.Unlock()
					if waiting {
						holdOnce.Do(func() {
							close(starved)
							<-woken // the scan ends only after the slot is free
						})
					}
				}}
			}
			return nil
		}
	}
	m, err := NewMux(rig.opts)
	if err != nil {
		t.Fatal(err)
	}
	m.budget.wake = func(s *muxStore) {
		s.reschedule()
		if s.name == waiter {
			wokeOnce.Do(func() { close(woken) })
		}
	}
	runMux(t, m, rig)
	rig.waitStates(t, idle)

	rig.stores[hog].add("app-1")
	eventually(t, slowMachine, func() bool { return rig.stores[hog].issue("app-1").Assignee != "" })
	rig.stores[waiter].add("app-1")
	select {
	case <-woken:
	case <-time.After(slowMachine):
		t.Fatal("the waiting store was never offered the freed slot")
	}
	eventually(t, slowMachine, func() bool { return rig.stores[waiter].issue("app-1").Status == tracker.StatusClosed })
}

// laneTracker applies the dispatch read's label filter, which the shared fake
// ignores.
type laneTracker struct{ *muxTracker }

func (l laneTracker) Dispatchable(ctx context.Context, q tracker.DispatchQuery) ([]tracker.Issue, error) {
	issues, err := l.muxTracker.Dispatchable(ctx, q)
	return slices.DeleteFunc(issues, func(i tracker.Issue) bool {
		return slices.ContainsFunc(q.Labels, func(label string) bool { return !slices.Contains(i.Labels, label) })
	}), err
}

func (l laneTracker) addLabeled(id, label string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.issues[id] = tracker.Issue{ID: id, Title: id, Status: tracker.StatusReady, Labels: []string{label}}
	l.wrote()
}

// A reload changes the work lane of a store that is running and of one that
// is still opening, whose daemon was assembled from the old configuration.
func TestMuxReloadReachesRunningAndOpeningStores(t *testing.T) {
	rig := newMuxRig(t, 2, func(c *config.Config) { c.Labels = []string{"old"} })
	rig.opts.ConfigPath = filepath.Join(t.TempDir(), "lambe.yaml")
	wire := rig.opts.WireStore
	lanes := map[string]laneTracker{}
	for name, s := range rig.stores {
		lanes[name] = laneTracker{s}
	}
	rig.opts.WireStore = func(one *config.Config) func(*Assembly) error {
		inner := wire(one)
		return func(asm *Assembly) error {
			err := inner(asm)
			asm.Trackers = []tracker.Tracker{lanes[one.Store]}
			return err
		}
	}
	opening, release := make(chan struct{}), make(chan struct{})
	rig.opts.Preflight = func(one *config.Config) error {
		if one.Store == "s001" {
			close(opening)
			<-release
		}
		return nil
	}
	m, err := NewMux(rig.opts)
	if err != nil {
		t.Fatal(err)
	}
	runMux(t, m, rig)
	open := sync.OnceFunc(func() { close(release) })
	t.Cleanup(open) // before runMux's cleanup, which waits for the store
	<-opening
	lanes["s000"].addLabeled("app-1", "old")
	eventually(t, slowMachine, func() bool { return rig.stores["s000"].issue("app-1").Status == tracker.StatusClosed })

	rig.writeConfig(t, rig.opts.ConfigPath, "labels: [new]\n")
	m.reload()
	if got := m.cfg.Load().Labels; !slices.Equal(got, []string{"new"}) {
		t.Fatalf("reload rejected: labels = %v\n%s", got, rig.logs.String())
	}
	open()
	for name, lane := range lanes {
		lane.addLabeled("app-2", "new")
		deadline := time.Now().Add(slowMachine)
		for rig.stores[name].issue("app-2").Status != tracker.StatusClosed && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if rig.stores[name].issue("app-2").Status != tracker.StatusClosed {
			t.Errorf("store %s still serves the lane from before the reload", name)
		}
	}
}

// A terminating signal that arrives behind queued reloads must stop a
// multiplexed daemon. The first reload is held open by reading a FIFO, so the
// signals pile up the way they do behind a slow one.
//
// Signals are process-wide, so this test stays serial.
func TestMuxTerminatingSignalSurvivesPendingReloads(t *testing.T) {
	rig := newMuxRig(t, 2, nil)
	path := filepath.Join(t.TempDir(), "lambe.yaml")
	rig.opts.ConfigPath = path
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := NewMux(rig.opts)
	if err != nil {
		t.Fatal(err)
	}
	done := runMux(t, m, rig)
	rig.waitStates(t, idle)
	send := func(sig syscall.Signal) {
		t.Helper()
		if err := syscall.Kill(os.Getpid(), sig); err != nil {
			t.Fatal(err)
		}
	}
	send(syscall.SIGHUP)
	fifo, err := os.OpenFile(path, os.O_WRONLY, 0) // #nosec G304 -- temp dir; returns once the reload reads it
	if err != nil {
		t.Fatal(err)
	}
	send(syscall.SIGHUP)
	// Signals sent together are delivered in no promised order; let the reload
	// request be queued first.
	time.Sleep(200 * time.Millisecond)
	send(syscall.SIGTERM)
	time.Sleep(200 * time.Millisecond)

	// Later reloads read a regular file.
	regular := path + ".new"
	rig.writeConfig(t, regular, "")
	if err := os.Rename(regular, path); err != nil {
		t.Fatal(err)
	}
	if _, err := fifo.WriteString(rig.configYAML("")); err != nil {
		t.Fatal(err)
	}
	_ = fifo.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v", err)
		}
	case <-time.After(slowMachine):
		t.Fatal("SIGTERM was lost behind pending reloads")
	}
}

// Two configurations that supervise one store, by different paths or beside
// different trackers, are the same responsibility: the second daemon must not start beside the first.
func TestRunRefusesAliasOfAServedStore(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store, link, other := filepath.Join(root, "real"), filepath.Join(root, "link"), filepath.Join(root, "other")
	if err := os.Mkdir(store, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{link, other} {
		if err := os.Symlink(store, alias); err != nil {
			t.Fatal(err)
		}
	}
	only := func(path string) *config.Config { return stateAPIConfig(path, false) }
	// Without multiplexing, only the first tracker is supervised.
	beside := func(path string) *config.Config {
		cfg := only(path)
		cfg.Trackers = append(cfg.Trackers, config.Tracker{Name: "ignored", Type: "repo", Path: root})
		return cfg
	}
	for _, tc := range []struct {
		name          string
		first, second *config.Config
	}{
		{"alias second", only(store), only(link)},
		{"alias first", only(link), only(store)},
		{"two aliases", only(link), only(other)},
		{"listed beside another tracker", only(store), beside(store)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			logs := &syncBuffer{}
			cancel, firstDone := startTestDaemon(t, testDaemonOptions(stateDir, tc.first, logs))
			waitForLog(t, logs, daemonRunningMsg)

			stopSecond, secondDone := startTestDaemon(t, testDaemonOptions(stateDir, tc.second, nil))
			select {
			case err := <-secondDone:
				if !errors.Is(err, ErrLockHeld) {
					t.Errorf("second daemon = %v, want ErrLockHeld", err)
				}
			case <-time.After(3 * time.Second):
				t.Error("a second daemon is running on the same store")
				stopSecond()
				_ = waitRun(t, secondDone)
			}
			cancel()
			if err := waitRun(t, firstDone); err != nil {
				t.Fatal(err)
			}
			// Both names are free again.
			for _, cfg := range []*config.Config{tc.first, tc.second} {
				stop, done := startTestDaemon(t, testDaemonOptions(stateDir, cfg, nil))
				waitForLock(t, stateDir, cfg)
				stop()
				if err := waitRun(t, done); err != nil {
					t.Fatalf("daemon on %s after release: %v", cfg.Trackers[0].Path, err)
				}
			}
		})
	}
}

// failingPush is a Syncer whose remote is down until it recovers.
type failingPush struct {
	NopSyncer
	down   bool
	pushes int
}

func (f *failingPush) Push(context.Context) error {
	f.pushes++
	if f.down {
		return errors.New("remote unavailable")
	}
	return nil
}

// Writes whose push failed must be published once the hub is back, even if
// nothing else is written.
func TestCycleRetriesAFailedPush(t *testing.T) {
	t.Parallel()
	tr := &flushCountingTracker{fakeTracker: newFakeTracker()}
	hub := &failingPush{down: true}
	d := newCycleDaemon(tr, nil)
	d.asm.Sync = hub

	tr.setBuffered(1)
	d.cycle(t.Context(), "tick", false)
	tr.setBuffered(0)
	hub.down = false
	d.cycle(t.Context(), "tick", false)
	if hub.pushes != 2 {
		t.Fatalf("pushes = %d; the failed push was not retried", hub.pushes)
	}
	d.cycle(t.Context(), "tick", false)
	if hub.pushes != 2 {
		t.Fatalf("pushes = %d; an idle tick must not push", hub.pushes)
	}
}

// Cancel reads a run that the loop is updating; under -race this fails when
// the read is not guarded.
func TestTerminateGroupRacesWithRunUpdates(t *testing.T) {
	t.Parallel()
	reg := NewRunRegistry(nil, slogDiscard())
	reg.Register("app-1", "issues", "", "", 1)
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 1000 {
			reg.SetPGID("app-1", 0)
			reg.SetState("app-1", mcp.StateRunning, "")
		}
	})
	for range 1000 {
		if err := reg.TerminateGroup("app-1", time.Second); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
}

// A store's directory name may contain glob metacharacters; its writes must
// still be noticed without polling.
func TestStoreFingerprintInBracketedDirectory(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "app [v2]")
	noms := filepath.Join(dir, ".beads", "embeddeddolt", "db", ".dolt", "noms")
	if err := os.MkdirAll(noms, 0o700); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		filepath.Join(dir, ".beads", "metadata.json"): `{"dolt_mode":"embedded"}`,
		filepath.Join(noms, "manifest"):               "one",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := storeFingerprint(config.Tracker{Type: "repo", Path: dir}); !ok {
		t.Fatal("embedded store has no change signal")
	}
}

// A reloaded tick_seconds applies from the next tick.
func TestTickIntervalIsReadLive(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	d := &Daemon{runCtx: ctx, log: slogDiscard(), asm: Assembly{Reports: &ReportCache{}}}
	cfg := stateAPIConfig("", false)
	cfg.Supervisor.TickSeconds = 1
	d.cfg.Store(cfg)
	pulls := 0
	d.asm.Sync = pullHook{onPull: func() {
		if pulls++; pulls == 1 {
			slow := *cfg
			slow.Supervisor.TickSeconds = 3600
			d.cfg.Store(&slow)
		}
	}}
	<-d.startTicks(ctx)
	if pulls != 1 {
		t.Fatalf("%d ticks after tick_seconds was raised to an hour, want 1", pulls)
	}
}

// pullHook is a Syncer that calls onPull at the start of every cycle.
type pullHook struct {
	NopSyncer
	onPull func()
}

func (p pullHook) Pull(context.Context) error {
	p.onPull()
	return nil
}
