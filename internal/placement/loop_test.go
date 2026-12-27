package placement_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/placement"
	"github.com/andrew-bierman/lambe/internal/remote"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// shellTransport runs scripts on this machine.
type shellTransport struct{}

func (shellTransport) Run(ctx context.Context, cmd remote.Command) (remote.Result, error) {
	//nolint:gosec // G204: the script under test.
	out, err := exec.CommandContext(ctx, "sh", append([]string{"-c", cmd.Script, "lambe"}, cmd.Args...)...).Output()
	return remote.Result{Stdout: out}, err
}

// memTracker is an in-memory tracker with the calls the loop makes.
type memTracker struct {
	tracker.Tracker
	mu       sync.Mutex
	issues   map[string]tracker.Issue
	notOwner bool
	claimErr error
	claims   int
}

func (m *memTracker) Dispatchable(_ context.Context, q tracker.DispatchQuery) ([]tracker.Issue, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []tracker.Issue
	for id, is := range m.issues {
		if slices.Contains(q.IDs, id) || len(q.IDs) == 0 && slices.Contains(q.Statuses, is.Status) {
			out = append(out, is)
		}
	}
	return out, nil
}

func (m *memTracker) Claim(_ context.Context, id string) (tracker.Issue, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.claims++
	if m.claimErr != nil {
		return tracker.Issue{}, m.claimErr
	}
	is := m.issues[id]
	is.Assignee, is.Status = "lambe", tracker.StatusInProgress
	m.issues[id] = is
	return is, nil
}

func (m *memTracker) Release(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	is := m.issues[id]
	is.Assignee = ""
	if is.Status == tracker.StatusInProgress {
		is.Status = tracker.StatusOpen
	}
	m.issues[id] = is
	return nil
}

func (m *memTracker) Heartbeat(context.Context, string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.notOwner {
		return tracker.ErrNotOwner
	}
	return nil
}

func (m *memTracker) Defer(context.Context, string, time.Time, string) error      { return nil }
func (m *memTracker) PutAttempt(context.Context, tracker.Attempt) error           { return nil }
func (m *memTracker) Attempts(context.Context, string) ([]tracker.Attempt, error) { return nil, nil }

func (m *memTracker) update(id string, change func(*tracker.Issue)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	is := m.issues[id]
	change(&is)
	m.issues[id] = is
}

func (m *memTracker) get(id string) tracker.Issue {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.issues[id]
}

// farm is the workspaces and agents of every worker host.
type farm struct {
	c         *cluster
	mu        sync.Mutex
	dirs      map[string]bool // host/key
	agents    map[string]bool // host/key with a live agent
	calls     []string
	beforeRun func(host string) error
	stopErr   error
	// onRemove, when set, runs before a workspace is removed.
	onRemove func(context.Context) error
	// hookTimeout is the last timeout a workflow asked for.
	hookTimeout time.Duration
}

type farmHost struct {
	*farm
	name string
}

func (h farmHost) call(op string) error {
	h.mu.Lock()
	h.calls = append(h.calls, h.name+" "+op)
	h.mu.Unlock()
	if h.c.isDown(h.name) {
		return fmt.Errorf("%s: %w", h.name, remote.ErrUnreachable)
	}
	return nil
}

func (h farmHost) Ensure(_ context.Context, key string, _ map[symphony.HookName]string) (*symphony.Workspace, error) {
	if err := h.call("ensure"); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	isNew := !h.dirs[h.name+"/"+key]
	h.dirs[h.name+"/"+key] = true
	return &symphony.Workspace{Key: key, Dir: "/work/" + key, IsNew: isNew}, nil
}

func (h farmHost) Remove(ctx context.Context, key string, _ map[symphony.HookName]string) error {
	if err := h.call("remove"); err != nil {
		return err
	}
	if h.onRemove != nil {
		if err := h.onRemove(ctx); err != nil {
			return err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.dirs, h.name+"/"+key)
	return nil
}

func (h farmHost) RunBeforeRun(context.Context, string, map[symphony.HookName]string) error {
	if err := h.call("before_run"); err != nil {
		return err
	}
	if h.beforeRun != nil {
		return h.beforeRun(h.name)
	}
	return nil
}

func (h farmHost) RunAfterRun(context.Context, string, map[symphony.HookName]string) {
	_ = h.call("after_run")
}

func (h farmHost) StopAgent(_ context.Context, key string) error {
	if err := h.call("stop"); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopErr != nil {
		return h.stopErr
	}
	delete(h.agents, h.name+"/"+key)
	return nil
}

func (h farmHost) WithHookTimeout(timeout time.Duration) symphony.Workspaces {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hookTimeout = timeout
	return h
}

func (f *farm) count(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == call {
			n++
		}
	}
	return n
}

type turn struct {
	symphony.TurnRequest
	started bool // as persisted when the prompt was sent
}

// rig is a loop over a real Pool with scripted hosts, turns, and gates.
type rig struct {
	t      *testing.T
	c      *cluster
	farm   *farm
	tr     *memTracker
	pool   *placement.Pool
	loop   *symphony.Loop
	loader *symphony.Loader
	dir    string
	opts   placement.Options

	mu       sync.Mutex
	turns    []turn
	gates    []symphony.GateRequest
	progress []symphony.Progress
	onTurn   func(context.Context, symphony.TurnRequest) (symphony.TurnResult, error)
	onGate   func(symphony.GateRequest) (symphony.GateOutcome, error)
}

func (r *rig) RunTurn(ctx context.Context, req symphony.TurnRequest) (symphony.TurnResult, error) {
	saved := r.checkpoint(req.Issue.ID)
	r.mu.Lock()
	r.turns = append(r.turns, turn{req, saved.Started})
	r.mu.Unlock()
	if req.Host != symphony.LocalHost {
		r.farm.mu.Lock()
		for agent := range r.farm.agents {
			if host, key, _ := strings.Cut(agent, "/"); key == req.Issue.ID && host != req.Host && !r.c.isDown(host) {
				r.t.Errorf("agent for %s started on %s while one still runs on %s", key, req.Host, host)
			}
		}
		r.farm.agents[req.Host+"/"+req.Issue.ID] = true
		r.farm.mu.Unlock()
	}
	return r.onTurn(ctx, req)
}

func (r *rig) Evaluate(_ context.Context, req symphony.GateRequest) (symphony.GateOutcome, error) {
	r.mu.Lock()
	r.gates = append(r.gates, req)
	r.mu.Unlock()
	return r.onGate(req)
}

type savedRun struct {
	Phase, Host, Thread string
	Attempt, Turn       int
	Placed, Started     bool
}

func (r *rig) checkpoint(id string) savedRun {
	var saved savedRun
	data, err := os.ReadFile(filepath.Join(r.dir, "sessions", id+".json")) // #nosec G304 -- test directory
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if err != nil && !os.IsNotExist(err) {
		r.t.Errorf("read checkpoint: %v", err)
	}
	return saved
}

func settled(context.Context, symphony.TurnRequest) (symphony.TurnResult, error) {
	return symphony.TurnResult{Settled: true, ThreadID: "thread"}, nil
}

func unsettled(context.Context, symphony.TurnRequest) (symphony.TurnResult, error) {
	return symphony.TurnResult{ThreadID: "thread"}, nil
}

func green(symphony.GateRequest) (symphony.GateOutcome, error) {
	return symphony.GateOutcome{Verdict: symphony.GateGreen}, nil
}

// newRig has one ready issue "i" that needs linux: box first, then nuc.
func newRig(t *testing.T) *rig {
	t.Helper()
	c := newCluster()
	r := &rig{
		t: t, c: c, dir: t.TempDir(), opts: c.options(), onTurn: settled, onGate: green,
		farm: &farm{c: c, dirs: map[string]bool{}, agents: map[string]bool{}},
		tr: &memTracker{issues: map[string]tracker.Issue{
			"i": {ID: "i", Title: "port it", Status: tracker.StatusReady, Labels: []string{"lambe/requires:linux"}},
		}},
	}
	wf := filepath.Join(r.dir, "WORKFLOW.md")
	if err := os.WriteFile(wf, []byte("---\n---\nwork {{ issue }}"), 0o600); err != nil {
		t.Fatal(err)
	}
	loader, err := symphony.NewLoader(wf, func(string) (string, bool) { return "", false }, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	r.loader = loader
	r.opts.Hosts[1].MaxConcurrent = 1 // one slot on box makes a leak visible
	r.opts.Workspaces = func(host string) (symphony.Workspaces, error) { return farmHost{r.farm, host}, nil }
	r.boot()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := r.loop.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return r
}

// boot builds a fresh pool and loop over the same durable state, as a daemon
// start does.
func (r *rig) boot() {
	r.t.Helper()
	log := slog.New(slog.NewTextHandler(r.c, nil))
	r.pool = placement.NewPool(r.opts)
	r.pool.Refresh(r.t.Context())
	r.loop = symphony.NewLoop(r.tr, r.loader, r, r, symphony.NewWorkspaceManager(filepath.Join(r.dir, "local"), log), log)
	r.loop.Hosts = r.pool
	r.loop.CheckpointDir = filepath.Join(r.dir, "sessions")
	r.loop.FailureDelay = func(int) time.Duration { return 0 }
	r.loop.ContinuationDelay = 0
	r.loop.Observe = func(p symphony.Progress) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.progress = append(r.progress, p)
	}
	if err := r.loop.Restore(r.t.Context(), "lambe"); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) tick() {
	r.t.Helper()
	if err := r.loop.Tick(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
	if err := r.loop.Wait(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
}

// outage takes a host down and lets the pool notice.
func (r *rig) outage(host string, d time.Duration) {
	r.c.setDown(host, true)
	r.pool.Refresh(r.t.Context())
	r.c.advance(d)
}

func (r *rig) restore(host string) {
	r.c.setDown(host, false)
	r.pool.Refresh(r.t.Context())
}

func (r *rig) wantTurns(want ...string) {
	r.t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	var got []string
	for _, turn := range r.turns {
		got = append(got, fmt.Sprintf("%s#%d.%d", turn.Host, turn.Attempt, turn.Turn))
		if !turn.started {
			r.t.Errorf("prompt %s sent before started was persisted", got[len(got)-1])
		}
	}
	if !slices.Equal(got, want) {
		r.t.Fatalf("turns (host#attempt.turn) = %v, want %v", got, want)
	}
}

// wantSlotFree proves no reservation leaked on box, which has one slot.
func (r *rig) wantSlotFree() {
	r.t.Helper()
	r.restore("box")
	if _, err := r.pool.Reserve(symphony.HostRequest{Issue: issue("probe-slot", "lambe/machine:box")}); err != nil {
		r.t.Fatalf("slot leaked: %v", err)
	}
	r.pool.Release("probe-slot")
}

func TestRemoteRunToGreen(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.tick()
	r.wantTurns("box#1.1")
	if r.turns[0].Workspace != "/work/i" || r.gates[0].Host != "box" || r.gates[0].Workspace != "/work/i" {
		t.Fatalf("turn or gate was not addressed to the host: %+v %+v", r.turns[0].TurnRequest, r.gates[0])
	}
	if !slices.ContainsFunc(r.progress, func(p symphony.Progress) bool { return p.Host == "box" && p.Phase == "running" }) {
		t.Fatalf("progress never named the host: %+v", r.progress)
	}
	if len(r.farm.dirs) != 0 || len(r.farm.agents) != 0 || r.tr.get("i").Assignee != "" {
		t.Fatalf("terminal cleanup incomplete: %+v", r.farm)
	}
	if _, err := os.Stat(filepath.Join(r.dir, "local", "i")); !os.IsNotExist(err) {
		t.Fatal("a remote run created a local workspace")
	}
	r.wantSlotFree()
}

func TestWorkflowHookTimeoutReachesTheHost(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	wf := filepath.Join(r.dir, "WORKFLOW.md")
	if err := os.WriteFile(wf, []byte("---\nhooks:\n  timeout_ms: 7000\n---\nwork {{ issue }}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.loader.Reload(); err != nil {
		t.Fatal(err)
	}
	r.tick()
	if r.farm.hookTimeout != 7*time.Second {
		t.Fatalf("remote hook timeout = %s, want 7s", r.farm.hookTimeout)
	}
}

func TestRunStaysOnItsHostAcrossTurnsAndRetries(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.onTurn = unsettled
	r.tick()
	stops := r.farm.count("box stop")
	// nuc is now the less busy and preferred host; the run must not care.
	r.tr.update("i", func(is *tracker.Issue) { is.Labels = append(is.Labels, "lambe/prefers:nuc") })
	r.tick()
	if got := r.farm.count("box stop"); got != stops {
		t.Fatal("a continuation stopped its own live agent")
	}
	r.onTurn = func(context.Context, symphony.TurnRequest) (symphony.TurnResult, error) {
		return symphony.TurnResult{Exit: symphony.TurnFailure}, nil
	}
	r.tick()
	r.tick()
	if got := r.farm.count("box stop"); got <= stops {
		t.Fatal("a new attempt did not stop the previous agent")
	}
	r.wantTurns("box#1.1", "box#1.2", "box#1.3", "box#2.1")
	r.wantSlotFree()
}

func TestUnstartedRunFailsOverInTheSameAttempt(t *testing.T) {
	t.Parallel()
	for name, breakHost := range map[string]func(*rig){
		"while stopping or creating": func(r *rig) { r.c.setDown("box", true) },
		"in before_run": func(r *rig) {
			r.farm.beforeRun = func(host string) error {
				if host == "box" {
					return remote.ErrUnreachable
				}
				return nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			breakHost(r)
			r.tick()
			r.wantTurns("nuc#1.1")
			if r.c.logged("run moved to another host") != 1 {
				t.Fatal("failover was invisible")
			}
			r.wantSlotFree()
		})
	}
}

func TestUnstartedRunWaitsWithoutConsumingAttempts(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.c.setDown("box", true)
	r.c.setDown("nuc", true)
	for range 4 {
		r.tick()
	}
	r.wantTurns()
	if r.tr.claims != 1 {
		t.Fatalf("claims = %d, want 1", r.tr.claims)
	}
	r.restore("nuc")
	r.tick()
	r.wantTurns("nuc#1.1")
	r.wantSlotFree()
}

func TestStartedRunWaitsOutAnOutage(t *testing.T) {
	t.Parallel()
	for _, probed := range []bool{true, false} {
		t.Run(fmt.Sprintf("probed=%v", probed), func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.onTurn = unsettled
			r.tick()
			if probed {
				r.outage("box", grace-time.Second)
			} else {
				r.c.setDown("box", true) // discovered while preparing
			}
			r.tick()
			r.tick()
			r.wantTurns("box#1.1")
			r.restore("box")
			r.tick()
			r.wantTurns("box#1.1", "box#1.2")
			if r.turns[1].ThreadID != "thread" {
				t.Fatal("the conversation was lost on the same host")
			}
			r.wantSlotFree()
		})
	}
}

func TestStartedRunMovesAsANewAttempt(t *testing.T) {
	t.Parallel()
	red := func(symphony.GateRequest) (symphony.GateOutcome, error) {
		return symphony.GateOutcome{Verdict: symphony.GateRed, Output: "lint broke"}, nil
	}
	tests := []struct {
		name string
		turn func(context.Context, symphony.TurnRequest) (symphony.TurnResult, error)
		gate func(symphony.GateRequest) (symphony.GateOutcome, error)
		note string
	}{
		{name: "continuation", turn: unsettled},
		{name: "failure retry counts once", turn: settled, gate: red, note: "lint broke"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.onTurn, r.onGate = tt.turn, tt.gate
			r.tick()
			r.c.setDown("box", true)
			r.tick() // finds the outage while preparing, which must not count
			r.c.advance(grace)
			r.tick()
			r.wantTurns("box#1.1", "nuc#2.1")
			moved := r.turns[1]
			if moved.ThreadID != "" || !strings.Contains(moved.Prompt, "port it") || !strings.Contains(moved.Prompt, tt.note) {
				t.Fatalf("moved prompt = %+v", moved.TurnRequest)
			}
			if r.c.logged("from=box to=nuc") != 1 {
				t.Fatal("move was invisible")
			}
			if saved := r.checkpoint("i"); saved.Host != "nuc" || !saved.Placed || !saved.Started {
				t.Fatalf("checkpoint = %+v", saved)
			}
			r.wantSlotFree()
		})
	}
}

func TestRelabeledRunStopsItsAgentBeforeMoving(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.onTurn = unsettled
	r.tick()
	r.tr.update("i", func(is *tracker.Issue) { is.Labels = []string{"lambe/machine:nuc"} })
	r.farm.stopErr = errors.New("permission denied")
	r.tick()
	r.wantTurns("box#1.1") // the old agent may still be alive
	r.farm.stopErr = nil
	r.tick()
	r.wantTurns("box#1.1", "nuc#2.1")
	r.wantSlotFree()
}

func TestPinnedRunNeverMoves(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.tr.update("i", func(is *tracker.Issue) { is.Labels = []string{"lambe/machine:box"} })
	r.onTurn = unsettled
	r.tick()
	r.outage("box", 100*grace)
	r.tick()
	r.restore("box")
	r.tick()
	r.wantTurns("box#1.1", "box#1.2")
}

func TestHostLostMidTurn(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.onTurn = func(_ context.Context, req symphony.TurnRequest) (symphony.TurnResult, error) {
		if req.Host == "box" {
			r.c.setDown("box", true)
			return symphony.TurnResult{}, fmt.Errorf("stream: %w", remote.ErrUnreachable)
		}
		return symphony.TurnResult{Settled: true}, nil
	}
	r.tick()
	r.tick()
	r.wantTurns("box#1.1")
	r.c.advance(grace)
	r.tick()
	r.wantTurns("box#1.1", "nuc#2.1")
	r.wantSlotFree()
}

func TestGateIsHeldWhileItsHostIsOffline(t *testing.T) {
	t.Parallel()
	for _, past := range []bool{false, true} {
		t.Run(fmt.Sprintf("past grace=%v", past), func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.onGate = func(req symphony.GateRequest) (symphony.GateOutcome, error) {
				if r.c.isDown(req.Host) {
					return symphony.GateOutcome{Verdict: symphony.GateErr}, remote.ErrUnreachable
				}
				return symphony.GateOutcome{Verdict: symphony.GateGreen}, nil
			}
			r.onTurn = func(ctx context.Context, req symphony.TurnRequest) (symphony.TurnResult, error) {
				r.c.setDown("box", true)
				return settled(ctx, req)
			}
			r.tick()
			// More rounds than the gate escalation threshold.
			for range 8 {
				r.tick()
			}
			if len(r.gates) != 1 || r.tr.get("i").Assignee != "lambe" {
				t.Fatalf("gate ran %d times while offline; issue %+v", len(r.gates), r.tr.get("i"))
			}
			if past {
				r.c.advance(grace)
				r.tick()
				r.wantTurns("box#1.1", "nuc#2.1")
			} else {
				r.restore("box")
				r.tick()
				r.wantTurns("box#1.1")
			}
			if len(r.gates) != 2 || r.checkpoint("i").Phase != "" {
				t.Fatalf("gate did not finish the run: %d evaluations", len(r.gates))
			}
			r.wantSlotFree()
		})
	}
}

func TestUnreachableGateNeverEscalates(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.onGate = func(symphony.GateRequest) (symphony.GateOutcome, error) {
		return symphony.GateOutcome{Verdict: symphony.GateErr}, remote.ErrUnreachable
	}
	for range 8 {
		r.tick()
		r.pool.Refresh(t.Context()) // the health check keeps succeeding
	}
	if len(r.gates) != 8 || r.tr.get("i").Assignee != "lambe" {
		t.Fatalf("%d evaluations, issue %+v", len(r.gates), r.tr.get("i"))
	}
	r.wantTurns("box#1.1")
}

func TestRestartResumesOnTheSameHost(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.onTurn = unsettled
	r.tick()
	stops := r.farm.count("box stop")
	r.tr.update("i", func(is *tracker.Issue) { is.Labels = append(is.Labels, "lambe/prefers:nuc") })
	r.boot()
	if r.farm.count("box stop") <= stops || len(r.farm.agents) != 0 {
		t.Fatal("recovery did not stop the old agent")
	}
	r.tick()
	r.wantTurns("box#1.1", "box#1.2")
}

func TestRestartWhileHostIsOffline(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.onTurn = unsettled
	r.tick()
	r.c.setDown("box", true)
	r.boot()
	r.tick()
	r.wantTurns("box#1.1")
	r.c.advance(grace)
	r.tick()
	r.wantTurns("box#1.1", "nuc#2.1")
}

func TestRestartWithoutTheHost(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		noPool bool
		want   string
	}{
		{"removed from the configuration", false, "nuc#2.1"},
		{"no pool at all", true, "#2.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.onTurn = unsettled
			r.tick()
			r.opts.Hosts = r.opts.Hosts[2:]
			r.boot()
			if tt.noPool {
				r.loop.Hosts = nil
			}
			r.c.setDown("box", true) // nothing may contact it
			r.tick()
			r.wantTurns("box#1.1", tt.want)
		})
	}
}

func TestTerminalCleanupSurvivesAnUnreachableHost(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.onTurn = unsettled
	r.tick()
	r.c.setDown("box", true)
	r.tr.update("i", func(is *tracker.Issue) { is.Status = tracker.StatusClosed })
	r.tick()
	if r.tr.get("i").Assignee != "" || r.checkpoint("i").Phase != "" {
		t.Fatal("an unreachable host held up the release")
	}
	if r.c.logged("workspace left behind on worker host") != 1 || r.c.logged("workspace=/work/i") == 0 {
		t.Fatal("the leftover workspace was not reported")
	}
	r.wantSlotFree()
}

func TestShutdownDoesNotInterruptRemoteCleanup(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	entered, resume := make(chan struct{}), make(chan struct{})
	r.farm.onRemove = func(ctx context.Context) error {
		close(entered)
		<-resume
		return ctx.Err()
	}
	if err := r.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	<-entered
	closed := make(chan error, 1)
	go func() { closed <- r.loop.Close(t.Context()) }()
	time.Sleep(50 * time.Millisecond) // Close has canceled the worker
	close(resume)
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if len(r.farm.dirs) != 0 || r.c.logged("workspace left behind on worker host") != 0 {
		t.Fatalf("workspaces left on the host: %v", r.farm.dirs)
	}
}

// The loop itself cleans up after a run whose issue was closed elsewhere.
func TestShutdownDoesNotInterruptCleanupOfAClosedIssue(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	entered := make(chan struct{})
	r.onTurn = func(ctx context.Context, _ symphony.TurnRequest) (symphony.TurnResult, error) {
		close(entered)
		<-ctx.Done()
		return symphony.TurnResult{Exit: symphony.TurnCanceled}, ctx.Err()
	}
	if err := r.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	<-entered
	r.tr.update("i", func(is *tracker.Issue) { is.Status = tracker.StatusClosed })
	ctx, shutdown := context.WithCancel(t.Context())
	defer shutdown()
	r.farm.onRemove = func(ctx context.Context) error {
		shutdown()
		return ctx.Err()
	}
	deadline := time.Now().Add(10 * time.Second)
	for ctx.Err() == nil && time.Now().Before(deadline) {
		_ = r.loop.Tick(ctx) // the last tick reports the shutdown
		time.Sleep(5 * time.Millisecond)
	}
	if len(r.farm.dirs) != 0 || r.c.logged("workspace left behind on worker host") != 0 {
		t.Fatalf("workspaces left on the host: %v", r.farm.dirs)
	}
}

// A gate that closed the issue but was cut off before reporting leaves the
// cleanup to the next daemon.
func TestRestartCleansUpAfterAnInterruptedGate(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	entered := make(chan struct{})
	resume := make(chan struct{})
	r.onGate = func(symphony.GateRequest) (symphony.GateOutcome, error) {
		r.tr.update("i", func(is *tracker.Issue) { is.Status = tracker.StatusClosed })
		close(entered)
		<-resume
		return symphony.GateOutcome{Verdict: symphony.GateErr}, context.Canceled
	}
	if err := r.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	<-entered
	closed := make(chan error, 1)
	go func() { closed <- r.loop.Close(t.Context()) }()
	time.Sleep(50 * time.Millisecond) // Close has canceled the worker
	close(resume)
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if len(r.farm.dirs) != 1 {
		t.Fatalf("workspaces after the interrupted gate: %v", r.farm.dirs)
	}
	r.boot()
	r.tick()
	if len(r.farm.dirs) != 0 || r.checkpoint("i").Phase != "" || r.tr.get("i").Status != tracker.StatusClosed {
		t.Fatalf("after restart: workspaces %v, checkpoint %+v", r.farm.dirs, r.checkpoint("i"))
	}
}

func TestSlotReleasedOnEveryPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		run  func(*rig)
	}{
		{"claim lost to another daemon", func(r *rig) {
			r.tr.claimErr = tracker.ErrLostRace
			r.tick()
		}},
		{"claim error", func(r *rig) {
			r.tr.claimErr = errors.New("tracker down")
			r.tick()
		}},
		{"checkpoint not writable", func(r *rig) {
			if err := os.WriteFile(filepath.Join(r.dir, "file"), nil, 0o600); err != nil {
				r.t.Fatal(err)
			}
			r.loop.CheckpointDir = filepath.Join(r.dir, "file", "sessions")
			r.tick()
		}},
		{"claim lost while running", func(r *rig) { r.interrupt(func() { r.tr.mu.Lock(); r.tr.notOwner = true; r.tr.mu.Unlock() }) }},
		{"paused while running", func(r *rig) {
			r.interrupt(func() { r.tr.update("i", func(is *tracker.Issue) { is.Status = tracker.StatusBlocked }) })
		}},
		{"closed while running", func(r *rig) {
			r.interrupt(func() { r.tr.update("i", func(is *tracker.Issue) { is.Status = tracker.StatusClosed }) })
		}},
		{"shutdown", func(r *rig) {
			r.interrupt(nil)
		}},
		{"deferred", func(r *rig) {
			r.onTurn = func(context.Context, symphony.TurnRequest) (symphony.TurnResult, error) {
				return symphony.TurnResult{Exit: symphony.TurnDeferred}, nil
			}
			r.tick()
		}},
		{"hook failure", func(r *rig) {
			r.farm.beforeRun = func(string) error { return errors.New("exit 1") }
			r.tick()
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			tt.run(r)
			r.wantSlotFree()
			if len(r.farm.agents) != 0 {
				t.Fatalf("agents left running: %v", r.farm.agents)
			}
		})
	}
}

// interrupt stops a run in the middle of a turn: by changing the tracker, or
// with a nil change by closing the loop.
func (r *rig) interrupt(change func()) {
	r.t.Helper()
	entered := make(chan struct{})
	r.onTurn = func(ctx context.Context, _ symphony.TurnRequest) (symphony.TurnResult, error) {
		close(entered)
		<-ctx.Done()
		return symphony.TurnResult{Exit: symphony.TurnCanceled}, ctx.Err()
	}
	if err := r.loop.Tick(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
	<-entered
	if change == nil {
		if err := r.loop.Close(r.t.Context()); err != nil {
			r.t.Fatal(err)
		}
		return
	}
	change()
	r.tick()
}

func TestBusyHostDoesNotBlockOtherIssues(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.tr.issues = map[string]tracker.Issue{
		"a": {ID: "a", Priority: 1, Status: tracker.StatusReady, Labels: []string{"lambe/machine:mini"}},
		"b": {ID: "b", Priority: 2, Status: tracker.StatusReady, Labels: []string{"lambe/machine:box"}},
	}
	r.outage("mini", 0)
	r.tick()
	if len(r.turns) != 1 || r.turns[0].Issue.ID != "b" || r.tr.get("a").Assignee != "" {
		t.Fatalf("turns = %+v, a = %+v", r.turns, r.tr.get("a"))
	}
	// Nothing announces a free host, so the loop asks to be scanned soon.
	if next := r.loop.Activity().NextAt; next.IsZero() || next.After(time.Now()) {
		t.Fatalf("next scan at %v while work waits for a host", next)
	}
	r.restore("mini")
	r.tick()
	if len(r.turns) != 2 || r.turns[1].Issue.ID != "a" {
		t.Fatalf("turns = %+v, want the waiting issue next", r.turns)
	}
}

func TestLocalPlacementUsesLocalWorkspaces(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.opts.Worker = config.Worker{Local: true, OfflineGrace: grace}
	r.tr.update("i", func(is *tracker.Issue) { is.Labels = nil })
	r.onTurn = unsettled
	r.tick()
	r.tr.update("i", func(is *tracker.Issue) { is.Labels = []string{"lambe/machine:box"} })
	r.tick()
	r.wantTurns("#1.1", "#1.2")
	if r.turns[0].Workspace != filepath.Join(r.dir, "local", "i") || len(r.farm.calls) != 0 {
		t.Fatalf("workspace %q, remote calls %v", r.turns[0].Workspace, r.farm.calls)
	}
}

func TestRestartStopsTheOldAgentBeforeGating(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.onGate = func(symphony.GateRequest) (symphony.GateOutcome, error) {
		return symphony.GateOutcome{Verdict: symphony.GateErr, Output: "still pending"}, nil
	}
	r.tick()
	if len(r.gates) != 1 || len(r.farm.agents) != 1 {
		t.Fatalf("setup: %d gates, agents %v", len(r.gates), r.farm.agents)
	}
	r.c.setDown("box", true)
	r.boot() // recovery cannot reach the agent
	r.tick()
	r.farm.mu.Lock()
	r.farm.stopErr = errors.New("permission denied")
	r.farm.mu.Unlock()
	r.restore("box")
	r.tick()
	if len(r.gates) != 1 {
		t.Fatal("gate judged a workspace whose old agent may still run")
	}
	r.farm.mu.Lock()
	r.farm.stopErr = nil
	r.farm.mu.Unlock()
	r.onGate = func(req symphony.GateRequest) (symphony.GateOutcome, error) {
		if len(r.farm.agents) != 0 {
			t.Error("gate ran beside the old agent")
		}
		return green(req)
	}
	r.tick()
	if len(r.gates) != 2 {
		t.Fatalf("gates = %d, want 2", len(r.gates))
	}
	r.wantTurns("box#1.1")
	r.wantSlotFree()
}

func TestPausedRunIsStoppedOnceAndResumesOnItsHost(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.onTurn = unsettled
	r.tick()
	r.tr.update("i", func(is *tracker.Issue) { is.Status = tracker.StatusBlocked })
	r.boot()
	stops := r.farm.count("box stop")
	r.tick()
	r.tick()
	if len(r.farm.agents) != 0 || r.farm.count("box stop") != stops {
		t.Fatalf("agents %v, %d extra stops", r.farm.agents, r.farm.count("box stop")-stops)
	}
	r.tr.update("i", func(is *tracker.Issue) { is.Status = tracker.StatusInProgress })
	r.tick()
	r.wantTurns("box#1.1", "box#1.2")
}
