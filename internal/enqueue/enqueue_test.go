package enqueue

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// fakeTracker is a minimal tracker.Tracker returning a fixed issue set from
// Dispatchable. Only Dispatchable is exercised by enqueue; the rest are
// stubs satisfying the interface.
type fakeTracker struct {
	issues []tracker.Issue
	err    error
	// lastQuery records the most recent Dispatchable query.
	lastQuery tracker.DispatchQuery
}

func (f *fakeTracker) Capabilities(context.Context) (tracker.Capabilities, error) {
	return tracker.Capabilities{}, nil
}

func (f *fakeTracker) Dispatchable(_ context.Context, q tracker.DispatchQuery) ([]tracker.Issue, error) {
	f.lastQuery = q
	if f.err != nil {
		return nil, f.err
	}
	if len(q.IDs) == 0 {
		return f.issues, nil
	}
	var out []tracker.Issue
	for _, issue := range f.issues {
		for _, id := range q.IDs {
			if issue.ID == id {
				out = append(out, issue)
			}
		}
	}
	return out, nil
}

func (f *fakeTracker) Claim(context.Context, string) (tracker.Issue, error) {
	return tracker.Issue{}, errors.New("not implemented")
}

func (f *fakeTracker) Release(context.Context, string) error { return nil }

func (f *fakeTracker) Heartbeat(context.Context, string) error { return nil }

func (f *fakeTracker) Reclaim(context.Context, time.Duration, []string) error { return nil }

func (f *fakeTracker) Defer(context.Context, string, time.Time, string) error { return nil }

func (f *fakeTracker) Events(context.Context, int64) ([]tracker.Event, error) {
	return nil, nil
}

func (f *fakeTracker) EnsureIssue(context.Context, string, tracker.IssueSpec) (tracker.Issue, error) {
	return tracker.Issue{}, errors.New("not implemented")
}

func (f *fakeTracker) PutAttempt(context.Context, tracker.Attempt) error { return nil }

func (f *fakeTracker) Attempts(context.Context, string) ([]tracker.Attempt, error) {
	return nil, nil
}

func openIssue(id string, labels ...string) tracker.Issue {
	return tracker.Issue{ID: id, Status: tracker.StatusOpen, Labels: labels}
}

func testConfig(t *testing.T, gateDir string) *config.Config {
	t.Helper()
	return &config.Config{
		Trackers: []config.Tracker{{Name: "main", Type: "repo", Path: t.TempDir()}},
		Workflows: []config.NamedWorkflow{
			{Name: "default", Label: "lambe:default", GateDir: gateDir},
			{Name: "pilot", Label: "lambe:pilot", GateDir: gateDir},
		},
	}
}

func writeFormula(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".formula.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

const validFormula = "[trigger]\ncommand = \"true\"\n\n[gate]\ntype = \"shell\"\ncommand = \"exit 0\"\n"

func TestPrepare(t *testing.T) {
	t.Parallel()

	supplied := []gate.Spec{{Name: "supplied"}}

	tests := []struct {
		name     string
		cfg      func(t *testing.T) *config.Config
		tr       *fakeTracker
		id       string
		workflow string
		gates    []gate.Spec
		wantErr  string // substring; empty means success
		wantAdd  bool
		// wantInvalid marks errors that must wrap ErrInvalid. Dispatchable
		// errors propagate unwrapped, so they set this false.
		wantInvalid bool
	}{
		{
			name:        "empty id",
			cfg:         func(t *testing.T) *config.Config { t.Helper(); return testConfig(t, t.TempDir()) },
			tr:          &fakeTracker{issues: []tracker.Issue{openIssue("bd-1")}},
			id:          "",
			workflow:    "default",
			gates:       supplied,
			wantErr:     `invalid task ID ""`,
			wantInvalid: true,
		},
		{
			name:        "dash-prefixed id",
			cfg:         func(t *testing.T) *config.Config { t.Helper(); return testConfig(t, t.TempDir()) },
			tr:          &fakeTracker{issues: []tracker.Issue{openIssue("bd-1")}},
			id:          "-bd-1",
			workflow:    "default",
			gates:       supplied,
			wantErr:     `invalid task ID "-bd-1"`,
			wantInvalid: true,
		},
		{
			name:        "no tracker configured",
			cfg:         func(_ *testing.T) *config.Config { return &config.Config{} },
			tr:          &fakeTracker{},
			id:          "bd-1",
			workflow:    "default",
			gates:       supplied,
			wantErr:     "no tracker configured",
			wantInvalid: true,
		},
		{
			name:        "unknown workflow",
			cfg:         func(t *testing.T) *config.Config { t.Helper(); return testConfig(t, t.TempDir()) },
			tr:          &fakeTracker{issues: []tracker.Issue{openIssue("bd-1")}},
			id:          "bd-1",
			workflow:    "nope",
			gates:       supplied,
			wantErr:     `no configured workflow named "nope"`,
			wantInvalid: true,
		},
		{
			name:        "dispatchable error propagates",
			cfg:         func(t *testing.T) *config.Config { t.Helper(); return testConfig(t, t.TempDir()) },
			tr:          &fakeTracker{err: errors.New("tracker down")},
			id:          "bd-1",
			workflow:    "default",
			gates:       supplied,
			wantErr:     "tracker down",
			wantInvalid: false,
		},
		{
			name:        "no issue returned",
			cfg:         func(t *testing.T) *config.Config { t.Helper(); return testConfig(t, t.TempDir()) },
			tr:          &fakeTracker{},
			id:          "bd-1",
			workflow:    "default",
			gates:       supplied,
			wantErr:     "must be open, unassigned, and unblocked",
			wantInvalid: true,
		},
		{
			name:        "two issues returned",
			cfg:         func(t *testing.T) *config.Config { t.Helper(); return testConfig(t, t.TempDir()) },
			tr:          &fakeTracker{issues: []tracker.Issue{openIssue("bd-1"), openIssue("bd-1")}},
			id:          "bd-1",
			workflow:    "default",
			gates:       supplied,
			wantErr:     "must be open, unassigned, and unblocked",
			wantInvalid: true,
		},
		{
			name:        "non-open status",
			cfg:         func(t *testing.T) *config.Config { t.Helper(); return testConfig(t, t.TempDir()) },
			tr:          &fakeTracker{issues: []tracker.Issue{{ID: "bd-1", Status: tracker.StatusInProgress}}},
			id:          "bd-1",
			workflow:    "default",
			gates:       supplied,
			wantErr:     "must be open, unassigned, and unblocked",
			wantInvalid: true,
		},
		{
			name:        "assigned issue",
			cfg:         func(t *testing.T) *config.Config { t.Helper(); return testConfig(t, t.TempDir()) },
			tr:          &fakeTracker{issues: []tracker.Issue{{ID: "bd-1", Status: tracker.StatusOpen, Assignee: "someone"}}},
			id:          "bd-1",
			workflow:    "default",
			gates:       supplied,
			wantErr:     "must be open, unassigned, and unblocked",
			wantInvalid: true,
		},
		{
			name:        "blocked issue",
			cfg:         func(t *testing.T) *config.Config { t.Helper(); return testConfig(t, t.TempDir()) },
			tr:          &fakeTracker{issues: []tracker.Issue{{ID: "bd-1", Status: tracker.StatusOpen, BlockedBy: []tracker.BlockerRef{{ID: "bd-0"}}}}},
			id:          "bd-1",
			workflow:    "default",
			gates:       supplied,
			wantErr:     "must be open, unassigned, and unblocked",
			wantInvalid: true,
		},
		{
			name:        "different workflow label",
			cfg:         func(t *testing.T) *config.Config { t.Helper(); return testConfig(t, t.TempDir()) },
			tr:          &fakeTracker{issues: []tracker.Issue{openIssue("bd-1", "lambe:pilot")}},
			id:          "bd-1",
			workflow:    "default",
			gates:       supplied,
			wantErr:     `already has a different workflow label "lambe:pilot"`,
			wantInvalid: true,
		},
		{
			name:     "valid with supplied gates",
			cfg:      func(t *testing.T) *config.Config { t.Helper(); return testConfig(t, t.TempDir()) },
			tr:       &fakeTracker{issues: []tracker.Issue{openIssue("bd-1")}},
			id:       "bd-1",
			workflow: "default",
			gates:    supplied,
			wantAdd:  true,
		},
		{
			name:     "already labeled with chosen workflow",
			cfg:      func(t *testing.T) *config.Config { t.Helper(); return testConfig(t, t.TempDir()) },
			tr:       &fakeTracker{issues: []tracker.Issue{openIssue("bd-1", "lambe:default")}},
			id:       "bd-1",
			workflow: "default",
			gates:    supplied,
			wantAdd:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plan, err := Prepare(t.Context(), tc.cfg(t), tc.tr, tc.id, tc.workflow, tc.gates)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Prepare: %v", err)
				}
				if plan.WouldAdd != tc.wantAdd {
					t.Errorf("WouldAdd = %v, want %v", plan.WouldAdd, tc.wantAdd)
				}
				if plan.Issue.ID != tc.id {
					t.Errorf("plan issue ID = %q, want %q", plan.Issue.ID, tc.id)
				}
				if plan.Workflow.Name != tc.workflow {
					t.Errorf("plan workflow = %q, want %q", plan.Workflow.Name, tc.workflow)
				}
				return
			}
			if err == nil {
				t.Fatalf("Prepare succeeded, want error containing %q", tc.wantErr)
			}
			if tc.wantInvalid && !errors.Is(err, ErrInvalid) {
				t.Errorf("error %v does not wrap ErrInvalid", err)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error %q does not contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestPrepareMoveAllowsDifferentLabel(t *testing.T) {
	t.Parallel()
	cfg := testConfig(t, t.TempDir())
	tr := &fakeTracker{issues: []tracker.Issue{openIssue("bd-1", "lambe:pilot")}}

	plan, err := PrepareMove(t.Context(), cfg, tr, "bd-1", "default", []gate.Spec{{Name: "supplied"}})
	if err != nil {
		t.Fatalf("PrepareMove: %v", err)
	}
	if !plan.WouldAdd {
		t.Error("WouldAdd = false, want true for a move onto a new label")
	}
	if plan.GateDir != cfg.Workflows[0].GateDir {
		t.Errorf("GateDir = %q, want %q", plan.GateDir, cfg.Workflows[0].GateDir)
	}
}

func TestPrepareLoadsGatesFromDir(t *testing.T) {
	t.Parallel()
	gateDir := t.TempDir()
	writeFormula(t, gateDir, "qa", validFormula)
	cfg := testConfig(t, gateDir)
	tr := &fakeTracker{issues: []tracker.Issue{openIssue("bd-1")}}

	plan, err := Prepare(t.Context(), cfg, tr, "bd-1", "default", nil)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if plan.GateDir != gateDir {
		t.Errorf("GateDir = %q, want %q", plan.GateDir, gateDir)
	}
	if !plan.WouldAdd {
		t.Error("WouldAdd = false, want true")
	}
}

func TestPrepareFallsBackToTrackerFormulasDir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	formulas := filepath.Join(root, ".beads", "formulas")
	writeFormula(t, formulas, "qa", validFormula)
	cfg := &config.Config{
		Trackers:  []config.Tracker{{Name: "main", Type: "repo", Path: root}},
		Workflows: []config.NamedWorkflow{{Name: "default", Label: "lambe:default"}},
	}
	tr := &fakeTracker{issues: []tracker.Issue{openIssue("bd-1")}}

	plan, err := Prepare(t.Context(), cfg, tr, "bd-1", "default", nil)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if plan.GateDir != formulas {
		t.Errorf("GateDir = %q, want tracker FormulasDir %q", plan.GateDir, formulas)
	}
}

func TestPrepareGateDirErrors(t *testing.T) {
	t.Parallel()

	t.Run("missing dir means no gate", func(t *testing.T) {
		t.Parallel()
		cfg := testConfig(t, filepath.Join(t.TempDir(), "absent"))
		tr := &fakeTracker{issues: []tracker.Issue{openIssue("bd-1")}}
		_, err := Prepare(t.Context(), cfg, tr, "bd-1", "default", nil)
		if err == nil || !errors.Is(err, ErrInvalid) {
			t.Fatalf("err = %v, want ErrInvalid", err)
		}
		if !strings.Contains(err.Error(), "no completion gate configured") {
			t.Errorf("err = %q, want no-completion-gate message", err)
		}
	})

	t.Run("invalid formula", func(t *testing.T) {
		t.Parallel()
		gateDir := t.TempDir()
		writeFormula(t, gateDir, "bad", "[gate]\ntype = \"bogus\"\n")
		cfg := testConfig(t, gateDir)
		tr := &fakeTracker{issues: []tracker.Issue{openIssue("bd-1")}}
		_, err := Prepare(t.Context(), cfg, tr, "bd-1", "default", nil)
		if err == nil || !errors.Is(err, ErrInvalid) {
			t.Fatalf("err = %v, want ErrInvalid", err)
		}
		if !strings.Contains(err.Error(), "completion gates invalid") {
			t.Errorf("err = %q, want completion-gates-invalid message", err)
		}
	})
}

func TestPrepareQueriesOpenByID(t *testing.T) {
	t.Parallel()
	cfg := testConfig(t, t.TempDir())
	tr := &fakeTracker{issues: []tracker.Issue{openIssue("bd-1")}}
	if _, err := Prepare(t.Context(), cfg, tr, "bd-1", "default", []gate.Spec{{Name: "x"}}); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	q := tr.lastQuery
	if len(q.IDs) != 1 || q.IDs[0] != "bd-1" {
		t.Errorf("query IDs = %v, want [bd-1]", q.IDs)
	}
	if len(q.Statuses) != 1 || q.Statuses[0] != tracker.StatusOpen {
		t.Errorf("query Statuses = %v, want [open]", q.Statuses)
	}
}

func TestConfirm(t *testing.T) {
	t.Parallel()

	plan := Plan{
		Issue:    openIssue("bd-1"),
		Workflow: config.NamedWorkflow{Name: "default", Label: "lambe:default"},
	}
	cfg := &config.Config{Workflows: []config.NamedWorkflow{
		{Name: "default", Label: "lambe:default"},
		{Name: "pilot", Label: "lambe:pilot"},
	}}

	tests := []struct {
		name    string
		tr      *fakeTracker
		wantErr string
	}{
		{
			name:    "no issue returned (already claimed)",
			tr:      &fakeTracker{},
			wantErr: "",
		},
		{
			name:    "only chosen label present",
			tr:      &fakeTracker{issues: []tracker.Issue{openIssue("bd-1", "lambe:default")}},
			wantErr: "",
		},
		{
			name:    "other workflow label present",
			tr:      &fakeTracker{issues: []tracker.Issue{openIssue("bd-1", "lambe:default", "lambe:pilot")}},
			wantErr: `was given workflow label "lambe:pilot" at the same time as "lambe:default"`,
		},
		{
			name:    "read back fails",
			tr:      &fakeTracker{err: errors.New("tracker down")},
			wantErr: "reading it back failed: tracker down",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := Confirm(t.Context(), cfg, tc.tr, plan)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Confirm: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}
