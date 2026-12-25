package daemon

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/overrides"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// verdictHub reports each gate writeback as "issue verdict". Methods the test
// does not reach panic on the nil Hub.
type verdictHub struct {
	gate.Hub
	tr       *fakeTracker
	verdicts chan string
}

func (h verdictHub) Comment(_ context.Context, issue, _ string) error {
	h.verdicts <- issue + " rejected"
	return nil
}

func (h verdictHub) Close(_ context.Context, issue, _, _ string) error {
	h.tr.mu.Lock()
	closed := h.tr.issues[issue]
	closed.Status = gate.StatusClosed
	h.tr.issues[issue] = closed
	h.tr.mu.Unlock()
	h.verdicts <- issue + " closed"
	return nil
}

func (verdictHub) Tombstone(context.Context, string) error             { return nil }
func (verdictHub) Get(context.Context, string, string) (string, error) { return "", nil }
func (verdictHub) Put(context.Context, string, string, string) error   { return nil }

// With the default workflow and no gate override, an edited gate formula
// judges the next issue claimed, without a restart or a workflow change.
func TestGateFormulaEditAppliesToTheNextClaim(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	cfg := overrideConfig(repo)
	cfg.Supervisor.TickSeconds, cfg.Supervisor.HeartbeatInterval = 1, time.Hour
	writeText(t, cfg.WorkflowPath, "Work {{ issue }}")
	formula := filepath.Join(cfg.Trackers[0].FormulasDir(), "tests.formula.toml")
	writeText(t, formula, "[gate]\ntype = \"shell\"\ncommand = \"exit 1\"\n")
	set, err := overrides.Load(overrides.Options{UserPath: filepath.Join(repo, overrides.UserFileName)})
	if err != nil {
		t.Fatal(err)
	}

	tr := newFakeTracker()
	add := func(id string) {
		tr.mu.Lock()
		defer tr.mu.Unlock()
		tr.issues[id] = tracker.Issue{ID: id, Title: id, Status: "ready"}
	}
	add("first")
	hub := verdictHub{tr: tr, verdicts: make(chan string, 16)}
	runner := newHarnessRunner("pi", cfg)
	runner.factory = func(symphony.TurnRequest) (harness.Driver, error) {
		drv := newFakeDriver()
		drv.runFn = func(*fakeDriver, string) harness.Outcome { return harness.Outcome{Kind: harness.OutcomeSettled} }
		return drv, nil
	}
	cancel, done := startTestDaemon(t, Options{
		Config: cfg, StateDir: filepath.Join(repo, "state"), Machine: "test", WorkflowPath: cfg.WorkflowPath, Overrides: set,
		Wire: func(a *Assembly) error {
			a.Trackers, a.Runner = []tracker.Tracker{tr}, runner
			a.Gates = gate.NewRunner(cfg.Trackers[0].FormulasDir(), hub, gate.NewEscalator(hub), "test", slog.New(slog.DiscardHandler))
			return nil
		},
	})
	verdict := func(issue string) string {
		t.Helper()
		timeout := time.After(30 * time.Second)
		for {
			select {
			case got := <-hub.verdicts:
				if got == issue+" rejected" || got == issue+" closed" {
					return got
				}
			case <-timeout:
				t.Fatalf("no verdict for %s", issue)
			}
		}
	}
	if got := verdict("first"); got != "first rejected" {
		t.Fatalf("verdict = %q, want first rejected", got)
	}
	writeText(t, formula, "[gate]\ntype = \"shell\"\ncommand = \"exit 0\"\n")
	add("second")
	if got := verdict("second"); got != "second closed" {
		t.Errorf("verdict = %q, want second closed by the edited gate", got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("daemon shutdown: %v", err)
	}
}
