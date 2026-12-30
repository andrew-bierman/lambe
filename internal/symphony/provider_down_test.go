package symphony

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func providerDown(req TurnRequest) TurnResult {
	return TurnResult{Exit: TurnDeferred, Outage: true, Output: "503 Service Unavailable", ThreadID: "th", ThreadHarness: req.Harness.Name}
}

// One task meets the outage; it and the others run on the fallback.
func TestProviderOutageFailsOverWithinTheAttempt(t *testing.T) {
	t.Parallel()
	f, defers := queueFixture(t, []string{"claude", "pi"}, 3, providerDown, settle, settle, settle)
	for range 3 {
		f.gate.outcomes = append(f.gate.outcomes, GateOutcome{Verdict: GateGreen})
	}
	reqs := ticks(t, f, 8)
	if got := harnesses(reqs); got != "claude pi pi pi" {
		t.Fatalf("harnesses = %q, want the outage met once", got)
	}
	for _, req := range reqs {
		if req.Attempt != 1 || req.Turn != 1 {
			t.Errorf("attempt %d turn %d, want the full prompt inside attempt 1", req.Attempt, req.Turn)
		}
	}
	if len(*defers) != 0 {
		t.Errorf("deferred while a fallback was available: %+v", *defers)
	}
}

// Without a fallback the task waits briefly and the queue is held for longer.
func TestProviderOutageWithoutFallbackHoldsTheQueue(t *testing.T) {
	t.Parallel()
	f, defers := queueFixture(t, []string{"claude"}, 4, providerDown)
	if got := harnesses(ticks(t, f, 5)); got != "claude" || unclaimed(f) != 3 {
		t.Fatalf("harnesses = %q, unclaimed = %d; want one agent and a held queue", got, unclaimed(f))
	}
	if len(*defers) != 1 || time.Until((*defers)[0].until) > outageWait(1) {
		t.Fatalf("defers = %+v, want one of at most %s", *defers, outageWait(1))
	}
	key := newLimitKey(LocalHost, nil, HarnessChoice{Name: "claude"})
	if left := time.Until(f.loop.Limits.until(key, time.Now())); left <= maxLimitProbe-time.Minute {
		t.Errorf("harness closed for %s, want about %s with probes", left, outageHorizon)
	}
}

// A request that always makes the provider fail must reach the attempt cap.
func TestRepeatedOutagesUseUpAttempts(t *testing.T) {
	t.Parallel()
	f, defers := chainFixture(t, []string{"claude"}, providerDown)
	s := &session{failover: failover{Outages: maxFreeOutages}}
	res := providerDown(TurnRequest{})
	if f.loop.defers(&s.failover, res) {
		t.Error("an outage past the bound is still free")
	}
	if !f.loop.defers(&s.failover, TurnResult{Exit: TurnDeferred}) {
		t.Error("the bound must not apply to provider limits")
	}
	s.failover.succeeded()
	if !f.loop.defers(&s.failover, res) {
		t.Error("a successful turn must reset the bound")
	}
	f.loop.SymphonyProfile = true
	if f.loop.defers(&s.failover, res) {
		t.Error("the Symphony profile must retry an outage as a failure")
	}
	if len(*defers) != 0 {
		t.Errorf("unexpected defers: %+v", *defers)
	}
}

// Past the bound the loop fails the attempt and keeps the provider's message.
func TestOutagePastTheBoundFailsTheAttempt(t *testing.T) {
	t.Parallel()
	var chain []string
	var steps []func(TurnRequest) TurnResult
	for i := range maxFreeOutages + 1 {
		chain, steps = append(chain, fmt.Sprintf("h%d", i)), append(steps, providerDown)
	}
	f, defers := chainFixture(t, chain, steps...)
	f.loop.FailureDelay = func(int) time.Duration { return time.Hour }
	if got := len(ticks(t, f, len(chain)+1)); got != len(chain) {
		t.Fatalf("turns = %d, want one per harness", got)
	}
	items := f.loop.retries.items
	if len(*defers) != 0 || len(items) != 1 || items[0].Kind != RetryFailure || !strings.Contains(items[0].Error, "503") {
		t.Fatalf("retries = %+v, defers = %+v; want one failure naming the 503", items, *defers)
	}
}

// The count survives the deferral, or the bound would never be reached.
func TestOutageCountSurvivesACheckpoint(t *testing.T) {
	t.Parallel()
	f, _ := chainFixture(t, []string{"claude"}, providerDown)
	f.loop.CheckpointDir = t.TempDir()
	ticks(t, f, 1)
	saved, err := f.loop.readCheckpoint(f.loop.checkpointPath("i-1"))
	if err != nil {
		t.Fatal(err)
	}
	if s := checkpointSession(saved); s.failover.Outages != 1 || s.attempt != 1 {
		t.Fatalf("restored outages %d attempt %d, want 1 and 1", s.failover.Outages, s.attempt)
	}
}

func TestOutageWait(t *testing.T) {
	t.Parallel()
	for n, want := range map[int]time.Duration{1: time.Minute, 2: 2 * time.Minute, 4: 8 * time.Minute, 5: 15 * time.Minute, 50: 15 * time.Minute} {
		if got := outageWait(n); got != want {
			t.Errorf("outageWait(%d) = %s, want %s", n, got, want)
		}
	}
}
