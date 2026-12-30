package symphony

import (
	"path/filepath"
	"testing"
	"time"
)

// Five consecutive gate errors hand a task to a human, so events must not
// make them follow each other faster than the ticks.
func TestAdvanceLeavesGateErrorsToTheTick(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "work", settle)
	f.gate.outcomes = []GateOutcome{{Verdict: GateErr, Output: "checks pending"}, {Verdict: GateGreen}}
	ticks(t, f, 1)
	for range 5 {
		if err := f.loop.Advance(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := f.loop.Wait(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(f.gate.calls); n != 1 {
		t.Fatalf("gate evaluated %d times by events, want the retry to wait", n)
	}
	if a := f.loop.Activity(); !a.AdvanceAt.IsZero() || a.NextAt.IsZero() {
		t.Errorf("activity = %+v, want a retry for the next tick and none for events", a)
	}
	ticks(t, f, 1)
	if n := len(f.gate.calls); n != 2 {
		t.Fatalf("gate evaluated %d times, want the tick to retry it", n)
	}
}

func TestAdvanceContinuesARunAndSkipsFormulas(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "work", continueTurn, settle)
	f.gate.outcomes = []GateOutcome{{Verdict: GateGreen}}
	formulas := &fakeMaterializer{}
	f.loop.Materializer = formulas
	ticks(t, f, 1)
	f.loop.Formulas = []Formula{{Name: "ci", Path: filepath.Join(f.dir, "ci.formula.toml"), Command: "exit 1"}}
	if a := f.loop.Activity(); a.AdvanceAt.IsZero() || a.AdvanceAt.After(time.Now()) {
		t.Fatalf("activity = %+v, want the continuation due", a)
	}
	if err := f.loop.Advance(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := f.loop.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.runner.count() != 2 || len(f.gate.calls) != 1 {
		t.Fatalf("turns = %d, gates = %d; want the run finished", f.runner.count(), len(f.gate.calls))
	}
	if got := formulas.materialized(); len(got) != 0 {
		t.Errorf("event evaluated formulas %v", got)
	}
}
