package symphony

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

func limited(wake time.Time) func(TurnRequest) TurnResult {
	return func(req TurnRequest) TurnResult {
		return TurnResult{Exit: TurnDeferred, WakeAt: wake, Output: "quota", ThreadID: "th-" + req.Harness.Name, ThreadHarness: req.Harness.Name}
	}
}

type deferCall struct {
	until  time.Time
	reason string
}

func chainFixture(t *testing.T, chain []string, steps ...func(TurnRequest) TurnResult) (*fixture, *[]deferCall) {
	t.Helper()
	f := newFixture(t, "Work {{ issue }}.", steps...)
	var defers []deferCall
	f.loop.Tracker = &deferTracker{Tracker: f.tr, calls: &defers}
	f.loop.PrepareWorkflow = func(_ string, wf Workflow) (Workflow, error) {
		run := &RunSettings{}
		for _, name := range chain {
			run.Harnesses = append(run.Harnesses, HarnessChoice{Name: name})
		}
		wf.Run = run
		return wf, nil
	}
	return f, &defers
}

type deferTracker struct {
	tracker.Tracker
	calls *[]deferCall
}

func (d *deferTracker) Defer(_ context.Context, _ string, until time.Time, reason string) error {
	*d.calls = append(*d.calls, deferCall{until, reason})
	return nil
}

func ticks(t *testing.T, f *fixture, n int) []TurnRequest {
	t.Helper()
	for range n {
		if err := f.loop.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	return f.runner.recorded()
}

func harnesses(reqs []TurnRequest) string {
	var names []string
	for _, req := range reqs {
		names = append(names, req.Harness.Name)
	}
	return strings.Join(names, " ")
}

func TestFailoverTriesHarnessesInOrderWithinOneAttempt(t *testing.T) {
	t.Parallel()
	later := time.Now().Add(time.Hour)
	f, defers := chainFixture(t, []string{"agy", "claude", "pi"}, limited(later), limited(later), settle)
	reqs := ticks(t, f, 5)
	if got := harnesses(reqs); got != "agy claude pi" {
		t.Fatalf("harness order = %q", got)
	}
	for _, req := range reqs {
		if req.Attempt != 1 || req.Turn != 1 || !strings.Contains(req.Prompt, "Work fix the build") {
			t.Errorf("%s: attempt %d turn %d prompt %q, want the full prompt inside attempt 1", req.Harness.Name, req.Attempt, req.Turn, req.Prompt)
		}
	}
	if len(*defers) != 0 {
		t.Errorf("deferred while a fallback was available: %+v", *defers)
	}
}

func TestExhaustedChainDefersUntilTheFirstReset(t *testing.T) {
	t.Parallel()
	now := time.Now()
	first := now.Add(time.Hour)
	f, defers := chainFixture(t, []string{"agy", "claude", "pi"}, limited(now.Add(3*time.Hour)), limited(first), limited(now.Add(2*time.Hour)))
	reqs := ticks(t, f, 3)
	if got := harnesses(reqs); got != "agy claude pi" {
		t.Fatalf("harness order = %q, want each tried exactly once", got)
	}
	if len(*defers) != 1 || !(*defers)[0].until.Equal(first) {
		t.Fatalf("defers = %+v, want one until the earliest reset %s", *defers, first)
	}
	for _, name := range []string{"agy limited until", "claude limited until", "pi limited until"} {
		if !strings.Contains((*defers)[0].reason, name) {
			t.Errorf("defer reason %q does not mention %q", (*defers)[0].reason, name)
		}
	}
}

func TestSingleHarnessKeepsPlainDeferral(t *testing.T) {
	t.Parallel()
	wake := time.Now().Add(time.Hour)
	f, defers := chainFixture(t, []string{"agy"}, limited(wake))
	ticks(t, f, 1)
	if len(*defers) != 1 || !(*defers)[0].until.Equal(wake) || (*defers)[0].reason != "runner deferred turn: quota" {
		t.Fatalf("defers = %+v", *defers)
	}
}

func TestFailoverStateSurvivesACheckpoint(t *testing.T) {
	t.Parallel()
	later := time.Now().Add(time.Hour)
	f, _ := chainFixture(t, []string{"agy", "claude", "pi"}, limited(later), func(TurnRequest) TurnResult { return TurnResult{Exit: TurnSuccess} })
	f.loop.CheckpointDir = t.TempDir()
	ticks(t, f, 1)
	saved, err := f.loop.readCheckpoint(f.loop.checkpointPath("i-1"))
	if err != nil {
		t.Fatal(err)
	}
	s := checkpointSession(saved)
	if s.failover.Active.Name != "claude" || !s.failover.Limited["agy"].Equal(later) || len(s.wf.harnessChain()) != 3 {
		t.Fatalf("restored failover = %+v chain %v", s.failover, s.wf.harnessChain())
	}
	if h := s.failover.History; len(h) != 1 || h[0].From != "agy" || h[0].To != "claude" || h[0].Reason != "quota" {
		t.Fatalf("history = %+v", h)
	}
}

func TestSelectHarness(t *testing.T) {
	t.Parallel()
	now := time.Now()
	agy, claude, pi := HarnessChoice{Name: "agy"}, HarnessChoice{Name: "claude"}, HarnessChoice{Name: "pi"}
	chain := []HarnessChoice{agy, claude, pi}
	missing := func(names ...string) func(HarnessChoice) error {
		return func(c HarnessChoice) error {
			if slices.Contains(names, c.Name) {
				return errors.New("not installed")
			}
			return nil
		}
	}
	at := func(hours int) time.Time { return now.Add(time.Duration(hours) * time.Hour) }
	for name, tc := range map[string]struct {
		f       failover
		missing []string
		want    HarnessChoice
		changed bool
	}{
		"first run":                          {failover{}, nil, agy, false},
		"mid-round keeps the fallback":       {failover{Active: claude}, nil, claude, false},
		"primary returns after its reset":    {failover{Active: claude, Reselect: true, Limited: map[string]time.Time{"agy": at(-1)}}, nil, agy, true},
		"still limited primary stays out":    {failover{Active: claude, Reselect: true, Limited: map[string]time.Time{"agy": at(1)}}, nil, claude, false},
		"uninstalled fallback is passed":     {failover{Active: agy, Reselect: true, Limited: map[string]time.Time{"agy": at(1)}}, []string{"claude"}, pi, true},
		"all limited picks the soonest back": {failover{Active: agy, Reselect: true, Limited: map[string]time.Time{"agy": at(3), "claude": at(2), "pi": at(1)}}, nil, pi, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if changed := tc.f.selectHarness(chain, now, missing(tc.missing...)); changed != tc.changed || tc.f.Active != tc.want {
				t.Errorf("selected %v (changed %v), want %v (%v)", tc.f.Active, changed, tc.want, tc.changed)
			}
		})
	}
}

// A fallback whose old limit lapsed but which cannot be launched must not cut
// the wait short for the harnesses that are really limited.
func TestLapsedLimitDoesNotSetTheWakeTime(t *testing.T) {
	t.Parallel()
	now := time.Now()
	f := failover{Limited: map[string]time.Time{"agy": now.Add(2 * time.Hour), "gone": now.Add(-time.Hour)}}
	if wake := f.exhausted([]HarnessChoice{{Name: "agy"}, {Name: "gone"}}, now); !wake.Equal(now.Add(2 * time.Hour)) {
		t.Fatalf("wake in %s, want the only live limit in 2h", wake.Sub(now))
	}
}

func TestLapsedLimitsStillPauseBetweenRounds(t *testing.T) {
	t.Parallel()
	now := time.Now()
	f := failover{Active: HarnessChoice{Name: "agy"}, Limited: map[string]time.Time{"agy": now.Add(-time.Second)}}
	if wake := f.exhausted([]HarnessChoice{{Name: "agy"}, {Name: "pi"}}, now); wake.Before(now.Add(minFailoverPause)) {
		t.Fatalf("wake = %s, want a pause so instantly expiring limits cannot spin", wake)
	}
}

// refusingTracker loses the race for its first claims.
type refusingTracker struct {
	tracker.Tracker
	refuse int
}

func (r *refusingTracker) Claim(ctx context.Context, id string) (tracker.Issue, error) {
	if r.refuse > 0 {
		r.refuse--
		return tracker.Issue{}, tracker.ErrLostRace
	}
	return r.Tracker.Claim(ctx, id)
}

func TestFailedClaimDoesNotPinItsSettings(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "Work {{ issue }}.", settle)
	f.loop.CheckpointDir = t.TempDir()
	f.loop.Tracker = &refusingTracker{Tracker: f.tr, refuse: 1}
	harness := "old"
	f.loop.PrepareWorkflow = func(_ string, wf Workflow) (Workflow, error) {
		wf.Run = &RunSettings{Harnesses: []HarnessChoice{{Name: harness}}}
		return wf, nil
	}
	if reqs := ticks(t, f, 1); len(reqs) != 0 {
		t.Fatalf("ran without a claim: %+v", reqs)
	}
	harness = "new"
	if got := harnesses(ticks(t, f, 1)); got != "new" {
		t.Fatalf("harness = %q, want the settings in force at the successful claim", got)
	}
}

func TestGateCommandsKeepTheirVariables(t *testing.T) {
	t.Parallel()
	wf, err := ParseWorkflow([]byte("---\ngates: {checks: [{type: shell, command: 'test -n \"$LAMBE_ISSUE_ID\"'}]}\n---\nx"), func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	gates, _ := wf.Extensions["gates"].(map[string]any)
	checks, _ := gates["checks"].([]any)
	check, _ := checks[0].(map[string]any)
	if check["command"] != `test -n "$LAMBE_ISSUE_ID"` {
		t.Fatalf("gate command = %v", check["command"])
	}
}
