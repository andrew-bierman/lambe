// SPDX-License-Identifier: GPL-3.0-or-later

package symphony

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

type unstartableRunner struct{ *fakeRunner }

func (r *unstartableRunner) RunTurn(ctx context.Context, req TurnRequest) (TurnResult, error) {
	res, _ := r.fakeRunner.RunTurn(ctx, req)
	return res, fmt.Errorf("%w: config file is not trusted", ErrHarnessStart)
}

func TestRepeatedStartFailuresPark(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "work {{ issue }}")
	runner := &unstartableRunner{newFakeRunner()}
	parker := &parkingTracker{fakeTracker: f.tr}
	f.loop.Runner, f.loop.Tracker = runner, wrappedTracker{parker}
	for range 10 {
		if err := f.loop.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got := runner.count(); got != maxStartFailures {
		t.Fatalf("start attempts = %d, want %d", got, maxStartFailures)
	}
	if parker.reason == "" {
		t.Fatal("issue was not parked with the start error")
	}
}

// promptlessTurn is a turn whose agent starts but never takes the prompt.
func promptlessTurn(req TurnRequest) (TurnResult, error) {
	if err := req.RecordThread("thread", "pi"); err != nil {
		return TurnResult{Exit: TurnFailure}, err
	}
	return TurnResult{Exit: TurnFailure}, fmt.Errorf("%w: too large", ErrPromptNotTaken)
}

// scriptedTurns runs turns in order and repeats the last one.
type scriptedTurns struct {
	*fakeRunner
	turns []func(TurnRequest) (TurnResult, error)
}

func (r *scriptedTurns) RunTurn(ctx context.Context, req TurnRequest) (TurnResult, error) {
	n := r.count()
	_, _ = r.fakeRunner.RunTurn(ctx, req)
	return r.turns[min(n, len(r.turns)-1)](req)
}

func TestRepeatedPromptlessTurnsPark(t *testing.T) {
	t.Parallel()
	failed := func(TurnRequest) (TurnResult, error) {
		return TurnResult{Exit: TurnFailure}, errors.New("failed at work")
	}
	for name, tc := range map[string]struct {
		turns []func(TurnRequest) (TurnResult, error)
		want  int
	}{
		"in a row":              {[]func(TurnRequest) (TurnResult, error){promptlessTurn}, maxStartFailures},
		"a working turn resets": {[]func(TurnRequest) (TurnResult, error){promptlessTurn, promptlessTurn, failed, promptlessTurn}, 3 + maxStartFailures},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "work {{ issue }}")
			runner := &scriptedTurns{newFakeRunner(), tc.turns}
			parker := &parkingTracker{fakeTracker: f.tr}
			f.loop.Runner, f.loop.Tracker = runner, wrappedTracker{parker}
			tick(t, f, 10)
			if got := runner.count(); got != tc.want {
				t.Fatalf("turns = %d, want %d", got, tc.want)
			}
			if !strings.Contains(parker.reason, "too large") {
				t.Fatalf("park reason = %q, want the cause", parker.reason)
			}
		})
	}
}

func TestRepeatedPromptlessStagePark(t *testing.T) {
	t.Parallel()
	f, runner := stageFixture(t, Stage{ID: "plan"}, Stage{ID: "build", DependsOn: []string{"plan"}})
	parker := &parkingTracker{fakeTracker: f.tr}
	f.loop.Tracker = wrappedTracker{parker}
	runner.answers["build"] = func(_ context.Context, req TurnRequest) (TurnResult, error) { return promptlessTurn(req) }
	tick(t, f, 10)
	if got := runner.order(); got != "plan build build build" {
		t.Fatalf("prompted stages = %q, want three tries of build", got)
	}
	if !strings.Contains(parker.reason, "too large") {
		t.Fatalf("park reason = %q, want the cause", parker.reason)
	}
}
