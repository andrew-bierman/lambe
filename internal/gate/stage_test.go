package gate_test

import (
	"context"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// A stage gate runs real checks but never completes the issue: that belongs to
// the run's own gate.
func TestStageGateDoesNotCloseTheIssue(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		command     string
		stage       string
		attempt     int
		want        symphony.GateVerdict
		closes      int
		comment     string
		needsHuman  string
		noTombstone bool
	}{
		"green stage":        {command: "true", stage: "lint", attempt: 1, want: symphony.GateGreen, noTombstone: true},
		"green run":          {command: "true", attempt: 1, want: symphony.GateGreen, closes: 1},
		"red stage":          {command: "echo broken; exit 1", stage: "lint", attempt: 1, want: symphony.GateRed, comment: `rejected attempt 1 at stage "lint".`, noTombstone: true},
		"red run":            {command: "exit 1", attempt: 1, want: symphony.GateRed, comment: "rejected attempt 1.\n", noTombstone: true},
		"red stage at a cap": {command: "exit 1", stage: "lint", attempt: 2, want: symphony.GateRed, needsHuman: `still red at stage "lint"`, noTombstone: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hub := newFakeHub()
			r := gate.NewRunner(t.TempDir(), hub, gate.NewEscalator(newMemKV()), "lambe", discardLog())
			got, err := r.Evaluate(context.Background(), symphony.GateRequest{
				Issue: tracker.Issue{ID: "i-1"}, Attempt: tc.attempt, AttemptCap: 2, Workspace: t.TempDir(), Stage: tc.stage,
				GateSpec: []byte(`[{"Name":"g","Config":{"Kind":1,"Command":"` + tc.command + `"}}]`),
			})
			if err != nil || got.Verdict != tc.want {
				t.Fatalf("outcome = %+v, %v", got, err)
			}
			if len(hub.closes) != tc.closes || hub.tombstones["i-1"] == tc.noTombstone {
				t.Errorf("closes %+v tombstones %v", hub.closes, hub.tombstones)
			}
			if tc.comment != "" && (len(hub.comments) != 1 || !strings.Contains(hub.comments[0].body, tc.comment)) {
				t.Errorf("comments = %+v", hub.comments)
			}
			if tc.needsHuman != "" && (len(hub.needHuman) != 1 || !strings.Contains(hub.needHuman[0].reason, tc.needsHuman)) {
				t.Errorf("needs human = %+v", hub.needHuman)
			}
		})
	}
}

// The loop gives a run up after its own count of undecided gates. Whatever the
// issue's counters say then, a human must get the issue: released without that,
// it would be claimed and run from the start again.
func TestLastTryAlwaysReachesAHuman(t *testing.T) {
	t.Parallel()
	const (
		broken = `[{"Name":"g","Config":{"Kind":99}}]`
		green  = `[{"Name":"g","Config":{"Kind":1,"Command":"true"}}]`
	)
	type try struct {
		stage, spec string
		last        bool
	}
	for name, tc := range map[string]struct {
		tries []try
		want  int
	}{
		"parallel sibling goes green in between": {
			tries: []try{{"a", broken, false}, {"b", green, false}, {"a", broken, true}},
			want:  1,
		},
		"parallel siblings do not add up": {
			tries: []try{{"a", broken, false}, {"b", broken, false}, {"a", broken, false}, {"b", broken, false}, {"a", broken, false}, {"b", broken, false}},
		},
		"whole run with a short counter": {
			tries: []try{{"", broken, true}},
			want:  1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hub := newFakeHub()
			r := gate.NewRunner(t.TempDir(), hub, gate.NewEscalator(newMemKV()), "lambe", discardLog())
			for _, one := range tc.tries {
				if _, err := r.Evaluate(t.Context(), symphony.GateRequest{
					Issue: tracker.Issue{ID: "i-1"}, Attempt: 1, Workspace: t.TempDir(), Stage: one.stage, GateSpec: []byte(one.spec), LastTry: one.last,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if len(hub.needHuman) != tc.want {
				t.Errorf("needs human = %+v, want %d", hub.needHuman, tc.want)
			}
		})
	}
	t.Run("interrupted", func(t *testing.T) {
		t.Parallel()
		hub := newFakeHub()
		r := gate.NewRunner(t.TempDir(), hub, gate.NewEscalator(newMemKV()), "lambe", discardLog())
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := r.Evaluate(ctx, symphony.GateRequest{Issue: tracker.Issue{ID: "i-1"}, Stage: "a", GateSpec: []byte(broken), LastTry: true}); err != nil {
			t.Fatal(err)
		}
		if len(hub.needHuman) != 0 {
			t.Errorf("an interrupted evaluation escalated: %+v", hub.needHuman)
		}
	})
}

func TestCheckStageReadsTheExitCode(t *testing.T) {
	t.Parallel()
	r := gate.NewRunner(t.TempDir(), newFakeHub(), gate.NewEscalator(newMemKV()), "lambe", discardLog())
	for command, want := range map[string]struct{ run, fails bool }{
		`test "$LAMBE_ISSUE_ID" = i-1`: {run: true},
		"exit 1":                       {},
		"exit 2":                       {fails: true},
		"no-such-command-here":         {fails: true},
	} {
		run, err := r.CheckStage(t.Context(), symphony.GateRequest{Issue: tracker.Issue{ID: "i-1"}, Workspace: t.TempDir()}, command)
		if run != want.run || (err != nil) != want.fails {
			t.Errorf("%q = %v, %v", command, run, err)
		}
	}
}

// No gate runs after an undecided when, so its own check applies the cap.
func TestUndecidedWhenReachesAHumanAtTheCap(t *testing.T) {
	t.Parallel()
	hub := newFakeHub()
	hub.statuses["i-1"] = tracker.StatusInProgress
	r := gate.NewRunner(t.TempDir(), hub, gate.NewEscalator(newMemKV()), "lambe", discardLog())
	r.Esc.AttemptCap = 2 // the daemon's cap; the run sets none
	for attempt, parked := range map[int]int{1: 0, 2: 1} {
		hub.needHuman = nil
		req := symphony.GateRequest{Issue: tracker.Issue{ID: "i-1"}, Attempt: attempt, Workspace: t.TempDir(), Stage: "a"}
		if _, err := r.CheckStage(t.Context(), req, "exit 1"); err != nil || len(hub.needHuman) != 0 {
			t.Errorf("attempt %d: a skip is not a failure: %v, %+v", attempt, err, hub.needHuman)
		}
		if _, err := r.CheckStage(t.Context(), req, "exit 2"); err == nil || len(hub.needHuman) != parked {
			t.Errorf("attempt %d: %v, escalations %+v", attempt, err, hub.needHuman)
		}
	}
}

// A gate that parks the task itself keeps its own reason at the attempt cap.
func TestAttemptCapKeepsTheGatesOwnPark(t *testing.T) {
	t.Parallel()
	for status, escalates := range map[tracker.Status]bool{
		tracker.StatusInProgress: true,
		tracker.StatusNeedsHuman: false,
		tracker.StatusOpen:       false,
	} {
		hub := newFakeHub()
		hub.statuses["i-1"] = status
		r := gate.NewRunner(t.TempDir(), hub, gate.NewEscalator(newMemKV()), "lambe", discardLog())
		got, err := r.Evaluate(t.Context(), symphony.GateRequest{
			Issue: tracker.Issue{ID: "i-1"}, Attempt: 2, AttemptCap: 2, Workspace: t.TempDir(),
			GateSpec: []byte(`[{"Name":"g","Config":{"Kind":1,"Command":"exit 1"}}]`),
		})
		if err != nil || got.Verdict != symphony.GateRed || (len(hub.needHuman) == 1) != escalates {
			t.Errorf("%s: outcome %+v, %v, escalations %+v", status, got, err, hub.needHuman)
		}
	}
}
