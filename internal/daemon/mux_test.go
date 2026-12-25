package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// muxTracker is one store's fake task store. Every read counts, and every
// write changes the store's Dolt manifest the way bd does.
type muxTracker struct {
	*fakeTracker
	actor    string
	manifest string
	reads    atomic.Int64
	writes   atomic.Int64
	broken   atomic.Bool
}

func (m *muxTracker) wrote() {
	n := m.writes.Add(1)
	_ = os.WriteFile(m.manifest, fmt.Appendf(nil, "root-%d", n), 0o600)
}

func (m *muxTracker) Dispatchable(ctx context.Context, q tracker.DispatchQuery) ([]tracker.Issue, error) {
	m.reads.Add(1)
	if m.broken.Load() {
		return nil, tracker.ErrFrozen
	}
	return m.fakeTracker.Dispatchable(ctx, q)
}

func (m *muxTracker) Claim(_ context.Context, id string) (tracker.Issue, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	issue := m.issues[id]
	if issue.Assignee != "" {
		return issue, tracker.ErrLostRace
	}
	issue.Assignee, issue.Status = m.actor, tracker.StatusInProgress
	m.issues[id] = issue
	m.wrote()
	return issue, nil
}

// Release clears the claim. Unlike the embedded fake it leaves a closed issue
// closed.
func (m *muxTracker) Release(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	issue := m.issues[id]
	issue.Assignee = ""
	if issue.Status == tracker.StatusInProgress {
		issue.Status = tracker.StatusReady
	}
	m.issues[id] = issue
	m.wrote()
	return nil
}

func (m *muxTracker) add(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.issues[id] = tracker.Issue{ID: id, Title: id, Status: tracker.StatusReady}
	m.wrote()
}

func (m *muxTracker) issue(id string) tracker.Issue {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.issues[id]
}

// Evaluate closes the issue, as a green gate does.
func (m *muxTracker) Evaluate(_ context.Context, req symphony.GateRequest) (symphony.GateOutcome, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	issue := m.issues[req.Issue.ID]
	issue.Status = tracker.StatusClosed
	m.issues[req.Issue.ID] = issue
	m.wrote()
	return symphony.GateOutcome{Verdict: symphony.GateGreen}, nil
}

// muxRunner holds every turn for a moment and records concurrency.
type muxRunner struct {
	hold          time.Duration
	mu            sync.Mutex
	running, peak int
	workspaces    map[string]bool
}

func (r *muxRunner) RunTurn(ctx context.Context, req symphony.TurnRequest) (symphony.TurnResult, error) {
	r.mu.Lock()
	r.running++
	r.peak = max(r.peak, r.running)
	r.workspaces[req.Workspace] = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.running--
		r.mu.Unlock()
	}()
	select {
	case <-time.After(r.hold):
		return symphony.TurnResult{Exit: symphony.TurnSuccess, Settled: true, Output: "done"}, nil
	case <-ctx.Done():
		return symphony.TurnResult{Exit: symphony.TurnCanceled}, ctx.Err()
	}
}

// muxRig is a multiplexed daemon over n fake stores.
type muxRig struct {
	cfg      *config.Config
	stateDir string
	stores   map[string]*muxTracker
	runner   *muxRunner
	opts     MuxOptions
	logs     *syncBuffer
}

func newMuxRig(t *testing.T, n int, edit func(*config.Config)) *muxRig {
	t.Helper()
	root := t.TempDir()
	workflow := filepath.Join(root, "WORKFLOW.md")
	if err := os.WriteFile(workflow, []byte("---\n---\nwork {{ issue }}"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := stateAPIConfig("", false)
	cfg.Supervisor.TickSeconds = 1
	cfg.Trackers = nil
	cfg.Multiplex = config.Multiplex{Enable: true, MaxWorkers: 4, IdlePoll: time.Hour}
	cfg.UseWorkflow(workflow)
	rig := &muxRig{
		cfg: cfg, stateDir: filepath.Join(root, "state"), stores: map[string]*muxTracker{}, logs: &syncBuffer{},
		runner: &muxRunner{hold: 20 * time.Millisecond, workspaces: map[string]bool{}},
	}
	for i := range n {
		name := fmt.Sprintf("s%03d", i)
		path := filepath.Join(root, name)
		noms := filepath.Join(path, ".beads", "embeddeddolt", "db", ".dolt", "noms")
		if err := os.MkdirAll(noms, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, ".beads", "metadata.json"), []byte(`{"dolt_mode":"embedded"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		store := &muxTracker{fakeTracker: newFakeTracker(), manifest: filepath.Join(noms, "manifest")}
		store.wrote()
		rig.stores[name] = store
		cfg.Trackers = append(cfg.Trackers, config.Tracker{Name: name, Type: "repo", Path: path})
	}
	if edit != nil {
		edit(cfg)
	}
	rig.opts = MuxOptions{
		Options: Options{Config: cfg, StateDir: rig.stateDir, Machine: "box", Log: slogJSON(rig.logs)},
		WireStore: func(one *config.Config) func(*Assembly) error {
			return func(asm *Assembly) error {
				store := rig.stores[one.Store]
				store.actor = one.Actor
				asm.Trackers = []tracker.Tracker{store}
				asm.Runner, asm.Gates = rig.runner, store
				return nil
			}
		},
	}
	return rig
}

func (r *muxRig) start(t *testing.T) <-chan error {
	t.Helper()
	m, err := NewMux(r.opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done, stopped := make(chan error, 1), make(chan struct{})
	go func() {
		done <- m.Run(ctx)
		close(stopped)
	}()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("daemon log:\n%.6000s", r.logs.String())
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

func (r *muxRig) reads() (total int64) {
	for _, s := range r.stores {
		total += s.reads.Load()
	}
	return total
}

func (r *muxRig) snapshot() LiveSnapshot {
	snap, _, _ := ReadLive(LivePath(r.stateDir, r.cfg))
	return snap
}

// waitStates waits until the combined snapshot shows want for every store.
func (r *muxRig) waitStates(t *testing.T, want func(LiveStore) bool) LiveSnapshot {
	t.Helper()
	var snap LiveSnapshot
	eventually(t, 20*time.Second, func() bool {
		snap = r.snapshot()
		return len(snap.Stores) == len(r.stores) && !slices.ContainsFunc(snap.Stores, func(s LiveStore) bool { return !want(s) })
	})
	return snap
}

func idle(s LiveStore) bool { return s.State == StoreIdle }

func eventually(t *testing.T, bound time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(bound)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestMuxScalesToManyIdleStores is the scale contract: a hundred-odd quiet
// stores cost no tracker calls, a write to one wakes only that one, and a
// burst across all of them stays inside the single worker cap.
func TestMuxScalesToManyIdleStores(t *testing.T) {
	const stores = 120
	rig := newMuxRig(t, stores, nil)
	rig.start(t)
	rig.waitStates(t, idle)

	before := rig.reads()
	time.Sleep(2500 * time.Millisecond) // more than two ticks
	if got := rig.reads() - before; got != 0 {
		t.Fatalf("%d idle stores made %d tracker reads in two ticks, want 0", stores, got)
	}

	rig.stores["s042"].add("app-1")
	eventually(t, 5*time.Second, func() bool { return rig.stores["s042"].issue("app-1").Status == tracker.StatusClosed })
	for name, s := range rig.stores {
		if name != "s042" && s.writes.Load() != 1 {
			t.Errorf("store %s was written while only s042 had work", name)
		}
	}

	// Every store now uses the same issue id.
	for _, s := range rig.stores {
		s.add("app-2")
	}
	eventually(t, 30*time.Second, func() bool {
		for _, s := range rig.stores {
			if s.issue("app-2").Status != tracker.StatusClosed {
				return false
			}
		}
		return true
	})
	rig.runner.mu.Lock()
	peak, workspaces := rig.runner.peak, len(rig.runner.workspaces)
	rig.runner.mu.Unlock()
	if peak > rig.cfg.Multiplex.MaxWorkers {
		t.Errorf("peak workers = %d, cap %d", peak, rig.cfg.Multiplex.MaxWorkers)
	}
	if workspaces != stores+1 {
		t.Errorf("distinct workspaces = %d, want %d: stores sharing an issue id must not share a workspace", workspaces, stores+1)
	}
	snap := rig.waitStates(t, idle)
	if len(snap.Runs)+len(snap.History) > 2*maxLiveHistory {
		t.Errorf("combined snapshot holds %d runs", len(snap.Runs)+len(snap.History))
	}
	if !slices.ContainsFunc(snap.Runs, func(r LiveRun) bool { return strings.HasSuffix(r.IssueID, "/app-2") }) {
		t.Error("combined snapshot must name runs as store/issue")
	}
}

func TestMuxIsolatesFailingStores(t *testing.T) {
	rig := newMuxRig(t, 4, nil)
	rig.stores["s001"].broken.Store(true)
	var refuse atomic.Bool
	refuse.Store(true)
	rig.opts.Preflight = func(one *config.Config) error {
		if one.Store == "s002" && refuse.Load() {
			return errors.New("no gate")
		}
		return nil
	}
	// Another daemon already serves s003.
	held, err := AcquireStateLock(filepath.Join(rig.stateDir, InstanceLockName(rig.cfg.Stores(os.Hostname)[3])))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Release() }()
	rig.stores["s000"].add("app-1")
	rig.start(t)

	eventually(t, 10*time.Second, func() bool { return rig.stores["s000"].issue("app-1").Status == tracker.StatusClosed })
	want := map[string]StoreState{"s000": StoreIdle, "s001": StoreFailing, "s002": StoreDown, "s003": StoreDown}
	snap := rig.waitStates(t, func(s LiveStore) bool { return s.State == want[s.Name] })
	if got := snap.Stores[2].Error; !strings.Contains(got, "no gate") {
		t.Errorf("down store error = %q", got)
	}
	if got := snap.Stores[3].Error; !strings.Contains(got, ErrLockHeld.Error()) {
		t.Errorf("held store error = %q", got)
	}

	// Each recovers without a restart.
	rig.stores["s001"].broken.Store(false)
	refuse.Store(false)
	_ = held.Release()
	rig.waitStates(t, idle)
}

func TestMuxRunFailsWhenNothingOpens(t *testing.T) {
	rig := newMuxRig(t, 2, nil)
	rig.opts.Preflight = func(*config.Config) error { return errors.New("unusable") }
	select {
	case err := <-rig.start(t):
		if err == nil || !strings.Contains(err.Error(), "unusable") {
			t.Fatalf("Run = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run kept going with no usable store")
	}
}

func TestMuxRefusesASecondInstance(t *testing.T) {
	rig := newMuxRig(t, 2, nil)
	rig.start(t)
	rig.waitStates(t, idle)
	second, err := NewMux(rig.opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Run(t.Context()); !errors.Is(err, ErrLockHeld) {
		t.Fatalf("second Run = %v, want ErrLockHeld", err)
	}
}

func TestMuxClaimsUnderPerStoreActors(t *testing.T) {
	rig := newMuxRig(t, 2, func(c *config.Config) { c.Actor = "me" })
	rig.runner.hold = time.Hour // keep the claims
	for _, s := range rig.stores {
		s.add("app-1")
	}
	rig.start(t)
	for name, s := range rig.stores {
		eventually(t, 10*time.Second, func() bool { return s.issue("app-1").Assignee == "me/"+name })
	}
	rig.waitStates(t, func(s LiveStore) bool { return s.State == StoreActive && s.Active == 1 })
}

func TestMuxServesEveryStoreFromOneListener(t *testing.T) {
	rig := newMuxRig(t, 3, func(c *config.Config) { c.StateAPI.Enable = true })
	rig.start(t)
	rig.waitStates(t, idle)

	addrs, tokens := map[string]bool{}, map[string]bool{}
	for _, one := range rig.cfg.Stores(os.Hostname) {
		desc := waitForDescriptor(t, StateAPIPath(rig.stateDir, one), 5*time.Second)
		addrs[desc.Addr], tokens[desc.BearerToken] = true, true
		res, err := stateAPIRequest(t, http.MethodGet, "http://"+desc.Addr+"/api/v1/state", desc.BearerToken, "")
		if err != nil {
			t.Fatal(err)
		}
		var body httpstate.SnapshotResponse
		err = json.NewDecoder(res.Body).Decode(&body)
		_ = res.Body.Close()
		if err != nil || body.Daemon.Actor != one.Actor {
			t.Errorf("token for %s reached actor %q (%v)", one.Store, body.Daemon.Actor, err)
		}
		// A refresh request scans a store that had no reason to be scanned.
		store := rig.stores[one.Store]
		before := store.reads.Load()
		res, err = stateAPIRequest(t, http.MethodPost, "http://"+desc.Addr+"/api/v1/refresh", desc.BearerToken, "")
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		eventually(t, 5*time.Second, func() bool { return store.reads.Load() > before })
	}
	if len(addrs) != 1 || len(tokens) != 3 {
		t.Errorf("listeners = %d, tokens = %d; want 1 and 3", len(addrs), len(tokens))
	}
	for addr := range addrs {
		for _, tc := range []struct {
			token, host string
			want        int
		}{{"", "", http.StatusUnauthorized}, {"wrong", "", http.StatusUnauthorized}, {"wrong", "evil.example", http.StatusForbidden}} {
			res, err := stateAPIRequest(t, http.MethodGet, "http://"+addr+"/api/v1/state", tc.token, tc.host)
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			if res.StatusCode != tc.want {
				t.Errorf("token %q host %q: status %d, want %d", tc.token, tc.host, res.StatusCode, tc.want)
			}
		}
	}
}

func TestWorkerBudgetServesStoresInTurn(t *testing.T) {
	t.Parallel()
	var woken []*muxStore
	b := &workerBudget{max: 1, wake: func(s *muxStore) { woken = append(woken, s) }}
	hog, second, third := storeBudget{b, &muxStore{name: "hog"}}, storeBudget{b, &muxStore{name: "second"}}, storeBudget{b, &muxStore{name: "third"}}
	if !hog.TryAcquire() || second.TryAcquire() || third.TryAcquire() {
		t.Fatal("cap of one must admit only the first store")
	}
	hog.Release()
	if !slices.Equal(woken, []*muxStore{second.store}) {
		t.Fatalf("woken = %v, want only the first in line", woken)
	}
	if hog.TryAcquire() || third.TryAcquire() {
		t.Fatal("a freed slot belongs to the first store in line")
	}
	// second turns out to have nothing to run; third is next.
	second.leave()
	if woken[len(woken)-1] != third.store {
		t.Fatal("leaving the line must wake the next store")
	}
	if !third.TryAcquire() {
		t.Fatal("third is first in line")
	}
	third.Release()
	if !hog.TryAcquire() {
		t.Fatal("hog kept its place at the end of the line")
	}
}

func TestNextScan(t *testing.T) {
	t.Parallel()
	now := time.Now()
	const tick, idlePoll = 10 * time.Second, 5 * time.Minute
	for _, tc := range []struct {
		name           string
		last           tickOutcome
		polled         bool
		backoff        time.Duration
		wait, backoff2 time.Duration
	}{
		{name: "busy", last: tickOutcome{Activity: symphony.Activity{Busy: true}}, backoff: time.Minute, wait: tick},
		{name: "busy and starved still collects", last: tickOutcome{Activity: symphony.Activity{Busy: true, Starved: true}}, wait: tick},
		{name: "quiet with a change signal", wait: idlePoll},
		{name: "quiet, first poll", polled: true, wait: tick, backoff2: tick},
		{name: "quiet, later poll", polled: true, backoff: time.Minute, wait: 2 * time.Minute, backoff2: 2 * time.Minute},
		{name: "backoff cap", polled: true, backoff: 4 * time.Minute, wait: idlePoll, backoff2: idlePoll},
		{name: "failing", last: tickOutcome{err: tracker.ErrFrozen}, backoff: tick, wait: 2 * tick, backoff2: 2 * tick},
		{name: "retry due sooner", last: tickOutcome{Activity: symphony.Activity{NextAt: now.Add(time.Minute)}}, wait: time.Minute},
		{name: "overdue retry waits a tick", last: tickOutcome{Activity: symphony.Activity{NextAt: now.Add(-time.Minute)}}, wait: tick},
		{name: "starved waits for its turn", last: tickOutcome{Activity: symphony.Activity{Starved: true, NextAt: now}}, wait: idlePoll},
	} {
		due, backoff := nextScan(now, tc.last, tc.polled, tc.backoff, tick, idlePoll)
		if due.Sub(now) != tc.wait || backoff != tc.backoff2 {
			t.Errorf("%s: wait %s backoff %s, want %s and %s", tc.name, due.Sub(now), backoff, tc.wait, tc.backoff2)
		}
	}
}

func TestStoreFingerprint(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T, mode string) (config.Tracker, string) {
		t.Helper()
		dir := t.TempDir()
		noms := filepath.Join(dir, ".beads", "embeddeddolt", "db", ".dolt", "noms")
		if err := os.MkdirAll(noms, 0o750); err != nil {
			t.Fatal(err)
		}
		manifest := filepath.Join(noms, "manifest")
		for path, body := range map[string]string{manifest: "one", filepath.Join(dir, ".beads", "metadata.json"): `{"dolt_mode":"` + mode + `"}`} {
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return config.Tracker{Type: "repo", Path: dir}, manifest
	}
	tr, manifest := setup(t, "embedded")
	first, ok := storeFingerprint(tr)
	if !ok {
		t.Fatal("embedded store must have a fingerprint")
	}
	// A bd read rewrites the same content with a new modification time.
	if err := os.Chtimes(manifest, time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if again, _ := storeFingerprint(tr); again != first {
		t.Error("a read must not look like a change")
	}
	if err := os.WriteFile(manifest, []byte("two"), 0o600); err != nil {
		t.Fatal(err)
	}
	if again, _ := storeFingerprint(tr); again == first {
		t.Error("a write must change the fingerprint")
	}

	server, _ := setup(t, "server")
	redirected, _ := setup(t, "embedded")
	if err := os.WriteFile(filepath.Join(redirected.Path, ".beads", "redirect"), []byte("../other"), 0o600); err != nil {
		t.Fatal(err)
	}
	command := tr
	command.Type = "command"
	for name, polled := range map[string]config.Tracker{"server": server, "redirect": redirected, "command": command, "missing": {Type: "repo", Path: t.TempDir()}} {
		if _, ok := storeFingerprint(polled); ok {
			t.Errorf("%s store must be polled", name)
		}
	}
}
