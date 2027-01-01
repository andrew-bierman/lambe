// SPDX-License-Identifier: GPL-3.0-or-later

package symphony

import (
	"context"
	"fmt"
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
