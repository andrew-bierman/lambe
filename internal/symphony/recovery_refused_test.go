// SPDX-License-Identifier: GPL-3.0-or-later

package symphony

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

type refusedRunner struct {
	*fakeRunner
	discarded []string
}

func (r *refusedRunner) RunTurn(ctx context.Context, req TurnRequest) (TurnResult, error) {
	res, _ := r.fakeRunner.RunTurn(ctx, req)
	return res, errors.New("pi turn failed: 403: Model 'm' is not allowed for virtual key 'pi'")
}

func (r *refusedRunner) DiscardSession(_ context.Context, id string) {
	r.discarded = append(r.discarded, id)
}

type parkingTracker struct {
	*fakeTracker
	reason string
}

func (p *parkingTracker) Park(_ context.Context, id, reason, _ string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reason = reason
	issue := p.issues[id]
	issue.Status, issue.State = "needs-human", "needs-human"
	p.issues[id] = issue
	return nil
}

func (p *parkingTracker) Unpark(context.Context, string, string) error { return nil }

func (p *parkingTracker) HasActionReceipt(context.Context, string, string) (bool, error) {
	return false, nil
}

// Release matches bd, which only unclaims running or open work.
func (p *parkingTracker) Release(ctx context.Context, id string) error {
	p.mu.Lock()
	parked := p.issues[id].Status == "needs-human"
	p.mu.Unlock()
	if parked {
		return tracker.ErrNotOwner
	}
	return p.fakeTracker.Release(ctx, id)
}

var _ tracker.Parker = (*parkingTracker)(nil)

// wrappedTracker hides Park the way the daemon's filtering wrapper does.
type wrappedTracker struct{ tracker.Tracker }

func (w wrappedTracker) Unwrap() tracker.Tracker { return w.Tracker }

func TestRefusedTurnParksInsteadOfRetrying(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "work {{ issue }}")
	runner := &refusedRunner{fakeRunner: newFakeRunner()}
	parker := &parkingTracker{fakeTracker: f.tr}
	f.loop.Runner, f.loop.Tracker = runner, wrappedTracker{parker}
	for range 3 {
		if err := f.loop.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if runner.count() != 1 {
		t.Fatalf("turns = %d, want 1", runner.count())
	}
	if parker.reason == "" {
		t.Fatal("issue was not parked with the provider's message")
	}
	if len(runner.discarded) != 1 || runner.discarded[0] != "i-1" {
		t.Fatalf("discarded sessions = %v", runner.discarded)
	}
}

func TestRefusedStageParksInsteadOfRetrying(t *testing.T) {
	t.Parallel()
	const refusal = "pi turn failed: 403: Model 'm' is not allowed for virtual key 'pi'"
	for name, tc := range map[string]struct {
		stages  []Stage
		refused string
		order   string
	}{
		"first stage": {
			stages:  []Stage{{ID: "plan"}},
			refused: "plan",
			order:   "plan",
		},
		"downstream stage": {
			stages:  []Stage{{ID: "plan"}, {ID: "build", DependsOn: []string{"plan"}}},
			refused: "build",
			order:   "plan build",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, runner := stageFixture(t, tc.stages...)
			parker := &parkingTracker{fakeTracker: f.tr}
			f.loop.Tracker = wrappedTracker{parker}
			runner.answers[tc.refused] = func(context.Context, TurnRequest) (TurnResult, error) {
				return TurnResult{Exit: TurnFailure}, errors.New(refusal)
			}
			tick(t, f, 3)
			if got := runner.order(); got != tc.order {
				t.Fatalf("prompted stages = %q, want %q", got, tc.order)
			}
			if !strings.Contains(parker.reason, refusal) {
				t.Fatalf("park reason = %q, want the provider's message", parker.reason)
			}
			if want := []string{StageSessionID("i-1", tc.refused)}; !slices.Equal(runner.discardedIDs(), want) {
				t.Fatalf("discarded conversations = %v, want %v", runner.discardedIDs(), want)
			}
			if issue, _ := f.tr.get("i-1"); issue.Status != "needs-human" {
				t.Errorf("issue status = %q, want needs-human", issue.Status)
			}
			if _, err := os.Stat(f.loop.checkpointPath("i-1")); !os.IsNotExist(err) {
				t.Errorf("parked run kept a checkpoint: %v", err)
			}
		})
	}
}

func TestUnresolvedPourRecoversItself(t *testing.T) {
	t.Parallel()
	pouredAt := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	later := time.Now().UTC().Format(time.RFC3339)
	for name, tc := range map[string]struct{ list, want string }{
		"nothing poured": {"[]", "new-root"},
		"left a root":    {`[{"id":"left-root","title":"repeat","created_at":"` + later + `"}]`, "left-root"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			script := filepath.Join(dir, "bd")
			body := "#!/bin/sh\ncase \"$1\" in\n list) echo '" + tc.list + "';;\n show) echo '[{\"status\":\"open\"}]';;\n mol) echo 'Root issue: new-root';;\nesac\n"
			if err := os.WriteFile(script, []byte(body), 0o700); err != nil { // #nosec G306 -- private executable test fixture
				t.Fatal(err)
			}
			m := &BeadsMaterializer{Bin: script, Dir: dir, Log: slog.Default()}
			if err := m.saveLedger(map[string]materializedEntry{"repeat": {Pending: true, PouredAt: pouredAt}}); err != nil {
				t.Fatal(err)
			}
			if err := m.Materialize(t.Context(), Formula{Name: "repeat"}); err != nil {
				t.Fatal(err)
			}
			entries, err := m.loadLedger()
			if err != nil || entries["repeat"].Pending || entries["repeat"].RootID != tc.want {
				t.Fatalf("ledger = %+v, %v", entries, err)
			}
		})
	}
}
