package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/mcp"
	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/surface/rex"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

func TestControlAdapterSpawnRegistersRun(t *testing.T) {
	t.Parallel()
	tr := newFakeTracker()
	reg := NewRunRegistry(nil, nil)
	ctl := &ControlAdapter{Registry: reg, Tracker: tr}

	h, err := ctl.SpawnRun(context.Background(), mcp.RunSpec{
		IssueID: "feat-1", Prompt: "do the thing\nmore context", Depth: 0,
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	if h.String() != "feat-1" {
		t.Errorf("handle = %q, want issue id", h.String())
	}
	// Fast registration: the run exists as pending, no progress waited on.
	run, ok := reg.Lookup("feat-1")
	if !ok || run.State != mcp.StatePending {
		t.Fatalf("run after spawn = %+v, ok=%v", run, ok)
	}
	// Depth authority: the daemon derives run depth = caller depth + 1.
	if run.Depth != 1 {
		t.Errorf("registered depth = %d, want daemon-derived 1", run.Depth)
	}
	if _, ok := tr.issues["feat-1"]; !ok {
		t.Error("spawn must ensure the tracker issue exists")
	}

	st, err := ctl.RunStatus(context.Background(), h)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if st.State != mcp.StatePending || st.Attempt != 1 {
		t.Errorf("status = %+v, want pending attempt 1", st)
	}
}

func TestControlAdapterRefusesOverDepthSpawn(t *testing.T) {
	t.Parallel()
	reg := NewRunRegistry(nil, nil)
	ctl := &ControlAdapter{Registry: reg, Tracker: newFakeTracker()}

	// Default max depth is 1: a caller already at depth 1 cannot spawn.
	_, err := ctl.SpawnRun(context.Background(), mcp.RunSpec{IssueID: "deep", Prompt: "p", Depth: 1})
	if err == nil {
		t.Fatal("spawn from a depth-1 context must be refused")
	}
	var depthErr *mcp.DepthError
	if !errors.As(err, &depthErr) || depthErr.CallerDepth != 1 || depthErr.MaxDepth != mcp.DefaultMaxDepth {
		t.Errorf("refusal = %v, want *mcp.DepthError{caller 1, max %d}", err, mcp.DefaultMaxDepth)
	}
	if _, ok := reg.Lookup("deep"); ok {
		t.Error("refused spawn must not register a run")
	}

	// An explicit ceiling raises the bar symmetrically.
	ctl.MaxDepth = 3
	if _, err := ctl.SpawnRun(context.Background(), mcp.RunSpec{IssueID: "ok", Prompt: "p", Depth: 2}); err != nil {
		t.Fatalf("spawn at caller depth 2 under max 3: %v", err)
	}
	if run, _ := reg.Lookup("ok"); run.Depth != 3 {
		t.Errorf("registered depth = %d, want 3", run.Depth)
	}
	if _, err := ctl.SpawnRun(context.Background(), mcp.RunSpec{IssueID: "toodeep", Prompt: "p", Depth: 3}); err == nil {
		t.Fatal("spawn from a context at the max depth must be refused")
	}
}

func TestControlAdapterUnknownRun(t *testing.T) {
	t.Parallel()
	ctl := &ControlAdapter{Registry: NewRunRegistry(nil, nil), Tracker: newFakeTracker()}
	h := mcp.NewRunHandle("nope")
	if _, err := ctl.RunStatus(context.Background(), h); err == nil {
		t.Error("RunStatus on unknown run must error")
	}
	if _, err := ctl.RunOutput(context.Background(), h); err == nil {
		t.Error("RunOutput on unknown run must error")
	}
	if _, err := ctl.CancelRun(context.Background(), h); err == nil {
		t.Error("CancelRun on unknown run must error")
	}
}

func TestControlAdapterCancelKillsLiveGroup(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns real children")
	}
	tr := newFakeTracker()
	reg := NewRunRegistry(nil, nil)
	ctl := &ControlAdapter{Registry: reg, Tracker: tr}
	h, err := ctl.SpawnRun(context.Background(), mcp.RunSpec{IssueID: "run-1", Prompt: "p"})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	child := spawnTestChild(t, "run-1")
	reg.SetPGID("run-1", child.Pgid())
	reg.MarkRunning("run-1")

	res, err := ctl.CancelRun(context.Background(), h)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if res.State != mcp.StateCanceled {
		t.Errorf("cancel state = %s, want canceled", res.State)
	}
	if proc.GroupAlive(child.Pgid()) {
		t.Fatal("cancel must kill the run's live process group")
	}
	_ = child.Wait()

	// Canceling a finished run reports the terminal state untouched.
	res, err = ctl.CancelRun(context.Background(), h)
	if err != nil {
		t.Fatalf("second cancel: %v", err)
	}
	if res.State != mcp.StateCanceled {
		t.Errorf("second cancel state = %s, want canceled (already terminal)", res.State)
	}
}

func TestControlAdapterListAndTail(t *testing.T) {
	t.Parallel()
	reg := NewRunRegistry(nil, nil)
	ctl := &ControlAdapter{Registry: reg, Tracker: newFakeTracker()}
	if _, err := ctl.SpawnRun(context.Background(), mcp.RunSpec{IssueID: "a", Prompt: "pa"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ctl.SpawnRun(context.Background(), mcp.RunSpec{IssueID: "b", Prompt: "pb"}); err != nil {
		t.Fatal(err)
	}
	reg.MarkRunning("a")
	reg.AppendTail("a", "first line\n")
	reg.AppendTail("a", strings.Repeat("x", maxRunTail+10)+"tail")

	runs, err := ctl.ListRuns(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(runs) != 2 || runs[0].IssueID != "a" || runs[0].Status.State != mcp.StateRunning {
		t.Fatalf("runs = %+v", runs)
	}

	out, err := ctl.RunOutput(context.Background(), mcp.NewRunHandle("a"))
	if err != nil {
		t.Fatalf("output: %v", err)
	}
	if len(out.Tail) != maxRunTail || !strings.HasSuffix(out.Tail, "tail") {
		t.Errorf("tail len = %d, want bounded %d ending in tail", len(out.Tail), maxRunTail)
	}
}

// fakeRexClient records session creations and lists none.
type fakeRexClient struct {
	mu       sync.Mutex
	created  []string
	failNext bool
}

func (f *fakeRexClient) CreateSession(_ context.Context, req rex.SessionRequest) (rex.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext {
		f.failNext = false
		return rex.Session{}, errors.New("rex down")
	}
	f.created = append(f.created, req.Name)
	return rex.Session{ID: "s-" + req.Name, Name: req.Name}, nil
}

func (f *fakeRexClient) ListSessions(context.Context) ([]rex.Session, error) { return nil, nil }

// createdNames returns a copy of the created session names.
func (f *fakeRexClient) createdNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.created...)
}

func TestRunRegistryFeedsRexSurface(t *testing.T) {
	t.Parallel()
	client := &fakeRexClient{}
	var out syncBuffer
	adapter := rex.NewAdapter(rex.Availability{Available: true}, client, &out)
	reg := NewRunRegistry(adapter, nil)

	reg.Register("issue-9", "issues", "fix it", "/tmp/w", 1)
	reg.MarkRunning("issue-9")

	deadline := time.Now().Add(2 * time.Second)
	for len(client.createdNames()) == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := client.createdNames(); len(got) != 1 || got[0] != "lambe-issues" {
		t.Errorf("rex sessions = %v, want one, lambe-issues", got)
	}
	deadline = time.Now().Add(2 * time.Second)
	for !strings.Contains(out.String(), "\x1b]7501;") && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if !strings.Contains(out.String(), "\x1b]7501;") {
		t.Errorf("no OSC 7501 badge emitted; output = %q", out.String())
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// The tracker prefixes the key it is given. Every later call must work with
// the id of the issue that exists, and a caller naming an existing issue must
// get a run on that issue instead of a second one.
func TestControlAdapterSpawnUsesTheRealIssue(t *testing.T) {
	if os.Getenv("LAMBE_TEST_BD") != "1" {
		t.Skip("set LAMBE_TEST_BD=1 for real tracker")
	}
	ctx, dir := t.Context(), t.TempDir()
	init := exec.Command("bd", "init", "--prefix", "q", "--non-interactive")
	init.Dir = dir
	if out, err := init.CombinedOutput(); err != nil {
		t.Fatalf("bd init: %v: %s", err, out)
	}
	tr, err := tracker.NewLocal("", dir, "lambe@test")
	if err != nil {
		t.Fatal(err)
	}
	ctl := &ControlAdapter{Registry: NewRunRegistry(nil, nil), Tracker: tr}
	for _, requested := range []string{"sp1", "q-sp1"} {
		h, err := ctl.SpawnRun(ctx, mcp.RunSpec{IssueID: requested, Prompt: "p"})
		if err != nil {
			t.Fatalf("spawn %s: %v", requested, err)
		}
		if h.String() != "q-sp1" {
			t.Errorf("spawn %s: handle = %q, want q-sp1", requested, h)
		}
		if st, err := ctl.RunStatus(ctx, mcp.NewRunHandle("q-sp1")); err != nil || st.IssueID != "q-sp1" {
			t.Errorf("status after spawning %s = %+v, %v", requested, st, err)
		}
	}
	issues, err := tr.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusOpen}, Unlimited: true})
	if err != nil || len(issues) != 1 || issues[0].ID != "q-sp1" {
		t.Errorf("open issues = %+v, %v; want only q-sp1", issues, err)
	}
	// The first line becomes the title, which bd limits.
	for id, prompt := range map[string]string{"long": strings.Repeat("a", 501), "wide": strings.Repeat("é", 501)} {
		if _, err := ctl.SpawnRun(ctx, mcp.RunSpec{IssueID: id, Prompt: prompt}); err != nil {
			t.Errorf("spawn with a %d-byte first line: %.200v", len(prompt), err)
		}
	}
}

// Nothing here can stop a run that has no process recorded: its issue is open
// and a daemon may be running it, so the cancel must fail, not claim success.
func TestControlAdapterCancelRefusesWhatItCannotStop(t *testing.T) {
	t.Parallel()
	ctl := &ControlAdapter{Registry: NewRunRegistry(nil, nil), Tracker: newFakeTracker()}
	h, err := ctl.SpawnRun(t.Context(), mcp.RunSpec{IssueID: "run-1", Prompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := ctl.CancelRun(t.Context(), h); err == nil {
		t.Errorf("cancel = %+v, want an error", res)
	}
	if st, err := ctl.RunStatus(t.Context(), h); err != nil || st.State != mcp.StatePending {
		t.Errorf("status after the refused cancel = %+v, %v; want pending", st, err)
	}
}

// prefixingTracker hides closed issues from ordinary reads and prefixes the
// keys it creates, as bd does.
type prefixingTracker struct{ *fakeTracker }

func (p prefixingTracker) Dispatchable(ctx context.Context, q tracker.DispatchQuery) ([]tracker.Issue, error) {
	issues, err := p.fakeTracker.Dispatchable(ctx, q)
	if !q.IncludeClosed {
		issues = slices.DeleteFunc(issues, func(i tracker.Issue) bool { return i.Status == tracker.StatusClosed })
	}
	return issues, err
}

func (p prefixingTracker) EnsureIssue(ctx context.Context, key string, spec tracker.IssueSpec) (tracker.Issue, error) {
	return p.fakeTracker.EnsureIssue(ctx, "q-"+key, spec)
}

// No tick ever dispatches a closed issue, so a spawn that names one, by id or
// by the key that created it, must fail rather than report a pending run or
// create a second issue.
func TestControlAdapterSpawnRefusesAClosedIssue(t *testing.T) {
	t.Parallel()
	for _, requested := range []string{"q-sp1", "sp1"} {
		tr := prefixingTracker{newFakeTracker()}
		tr.issues["q-sp1"] = tracker.Issue{ID: "q-sp1", Status: tracker.StatusClosed}
		ctl := &ControlAdapter{Registry: NewRunRegistry(nil, nil), Tracker: tr}
		h, err := ctl.SpawnRun(t.Context(), mcp.RunSpec{IssueID: requested, Prompt: "p"})
		if err == nil || !strings.Contains(err.Error(), "closed") {
			t.Errorf("spawn %s = %q, %v; want a closed-issue error", requested, h, err)
		}
		if len(tr.issues) != 1 {
			t.Errorf("spawn %s created another issue: %v", requested, tr.issues)
		}
	}
}
