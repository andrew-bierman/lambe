package tracker_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

func TestCommandAdapter(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "adapter")
	script := `#!/bin/sh
IFS= read -r request
case "$request" in
'{"version":1,"method":"capabilities","actor":"lambe@test","params":{}}')
  echo '{"version":1,"result":{}}' ;;
'{"version":1,"method":"claim","actor":"lambe@test","params":{"id":"work-1"}}')
  echo '{"version":1,"result":{"ID":"work-1","Assignee":"lambe@test","Status":"in_progress"}}' ;;
'{"version":1,"method":"claim","actor":"lambe@test","params":{"id":"work-2"}}')
  echo '{"version":1,"error":{"code":"lost_race","message":"already claimed"}}' ;;
'{"version":1,"method":"events","actor":"lambe@test","params":{"since":2}}')
  echo '{"version":1,"error":{"code":"journal_truncated","floor":3,"head":7}}' ;;
'{"version":1,"method":"readiness","actor":"lambe@test","params":{"labels":null,"any_labels":null}}')
  echo '{"version":1,"result":[{"ID":"work-2","blocked":true}]}' ;;
*'"method":"dispatchable"'*'"IDs":null'*)
  echo '{"version":1,"result":[{"ID":"work-3","Identifier":"PRJ-3","State":"In Review","Title":"Check","Labels":[" Ready ","ready",false],"Priority":"unset","Description":12,"CreatedAt":"bad","BlockedBy":[{"ID":"dep-1"},42],"native_ref":{"ticket_id":"T-CCD"},"branch_name":"work-3","assignee_id":"user-9"},{},false]}' ;;
*'"method":"dispatchable"'*'"IDs":["work-3"]'*)
  echo '{"version":1,"result":[{"ID":"work-3","Status":"open"},{}]}' ;;
*'"method":"dispatchable"'*'"IDs":["work-3","unknown-status"]'*)
  echo '{"version":1,"result":[{"ID":"work-3","Status":"open"},{"ID":"unknown-status","Status":"done-typo"}]}' ;;
*'"method":"dispatchable"'*'"IDs":["work-3","missing-status"]'*)
  echo '{"version":1,"result":[{"ID":"work-3","Status":"open"},{"ID":"missing-status"}]}' ;;
*'"method":"dispatchable"'*'"IDs":["work-3","invisible"]'*)
  echo '{"version":1,"result":[{"ID":"work-3","Status":"open"}]}' ;;
*) echo '{"version":2,"result":null}' ;;
esac
`
	if err := os.WriteFile(executable, []byte(script), 0o700); err != nil { // #nosec G306 -- private, directly invoked test fixture
		t.Fatal(err)
	}
	c, err := tracker.NewCommand([]string{"./adapter"}, dir, "lambe@test")
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := c.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := c.Claim(ctx, "work-1"); err != nil || got.Status != tracker.StatusInProgress {
		t.Fatalf("claim = %+v, %v", got, err)
	}
	if _, err := c.Claim(ctx, "work-2"); !errors.Is(err, tracker.ErrLostRace) {
		t.Errorf("claim conflict = %v, want ErrLostRace", err)
	}
	var trunc *tracker.TruncatedError
	if _, err := c.Events(ctx, 2); !errors.As(err, &trunc) || trunc.Floor != 3 || trunc.Head != 7 {
		t.Errorf("events = %v, want retained window 3..7", err)
	}
	if rows, err := c.Readiness(ctx, nil, nil); err != nil || len(rows) != 1 || !rows[0].Blocked {
		t.Errorf("readiness = %+v, %v", rows, err)
	}
	rows, err := c.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusOpen}})
	if err != nil || len(rows) != 1 {
		t.Fatalf("state fetch = %+v, %v", rows, err)
	}
	issue := rows[0]
	if issue.ID != "work-3" || issue.Identifier != "PRJ-3" || issue.State != "In Review" || issue.Title != "Check" {
		t.Errorf("required issue fields = %+v", issue)
	}
	if issue.Priority != 0 || issue.Description != "" || !issue.CreatedAt.IsZero() {
		t.Errorf("malformed optional metadata survived: %+v", issue)
	}
	if len(issue.Labels) != 1 || issue.Labels[0] != "ready" || len(issue.BlockedBy) != 1 ||
		issue.BlockedBy[0].ID != "dep-1" || string(issue.NativeRef["ticket_id"]) != `"T-CCD"` ||
		issue.BranchName != "work-3" || issue.AssigneeID != "user-9" {
		t.Errorf("normalized issue metadata = %+v", issue)
	}
	if rows, err := c.Dispatchable(ctx, tracker.DispatchQuery{IDs: []string{"work-3"}}); rows != nil || err == nil {
		t.Errorf("malformed ID refresh = %+v, %v, want all-or-error", rows, err)
	}
	for _, id := range []string{"unknown-status", "missing-status"} {
		rows, err := c.Dispatchable(ctx, tracker.DispatchQuery{IDs: []string{"work-3", id}})
		if rows != nil || err == nil || !strings.Contains(err.Error(), "known status") {
			t.Errorf("%s ID refresh = %+v, %v, want all-or-error on invalid status", id, rows, err)
		}
	}
	if rows, err := c.Dispatchable(ctx, tracker.DispatchQuery{IDs: []string{"work-3", "invisible"}}); err != nil || len(rows) != 1 {
		t.Errorf("invisible task ID refresh = %+v, %v, want just visible task", rows, err)
	}
	if err := c.Release(ctx, "work-1"); err == nil || !strings.Contains(err.Error(), "protocol version 2") {
		t.Errorf("release = %v, want version mismatch", err)
	}
}
