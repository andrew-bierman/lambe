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
