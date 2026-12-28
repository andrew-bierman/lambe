package tracker_test

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

func TestCommandAdapter(t *testing.T) {
	t.Parallel()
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
	tracker.WriteExecutable(t, executable, script) // not os.WriteFile: a parallel fork would make exec fail with ETXTBSY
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

// commandAdapter writes a fake adapter that answers capabilities and hands
// every other request line to the given shell case arms.
func commandAdapter(t *testing.T, arms string) *tracker.Command {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\nIFS= read -r request\ncase \"$request\" in\n" +
		`*'"method":"capabilities"'*) echo '{"version":1,"result":{}}' ;;` + "\n" + arms + "\nesac\n"
	tracker.WriteExecutable(t, filepath.Join(dir, "adapter"), script) // not os.WriteFile: a parallel fork would make exec fail with ETXTBSY
	c, err := tracker.NewCommand([]string{"./adapter"}, dir, "lambe@test")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	return c
}

// TestCommandAdapterNullResultWithError pins that "result": null beside an
// error keeps the error's meaning. Serializers without omit-empty send that
// shape, and losing not_owner keeps an agent running on a task it lost.
func TestCommandAdapterNullResultWithError(t *testing.T) {
	t.Parallel()
	c := commandAdapter(t, `
*'"id":"lost"'*) echo '{"version":1,"result":null,"error":{"code":"lost_race","message":"taken"}}' ;;
*'"id":"stolen"'*) echo '{"version":1,"result":null,"error":{"code":"not_owner","message":"reassigned"}}' ;;
*'"id":"frozen"'*) echo '{"version":1,"result":null,"error":{"code":"frozen","message":"store frozen"}}' ;;
*'"id":"both"'*) echo '{"version":1,"result":{},"error":{"code":"not_owner","message":"reassigned"}}' ;;`)
	tests := []struct {
		name string
		call func() error
		want error
	}{
		{"claim lost race", func() error { _, err := c.Claim(t.Context(), "lost"); return err }, tracker.ErrLostRace},
		{"heartbeat not owner", func() error { return c.Heartbeat(t.Context(), "stolen") }, tracker.ErrNotOwner},
		{"release frozen", func() error { return c.Release(t.Context(), "frozen") }, tracker.ErrFrozen},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.call(); !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
		})
	}
	var adapterErr *tracker.AdapterError
	if err := c.Heartbeat(t.Context(), "both"); !errors.As(err, &adapterErr) || adapterErr.Category != "tracker_response" {
		t.Fatalf("result and error together = %v, want a tracker_response rejection", err)
	}
}

// TestCommandAttemptsRejectsOtherSessions pins that attempt rows for a
// session nobody asked for never reach the caller, which would otherwise
// terminate the process group recorded on them.
func TestCommandAttemptsRejectsOtherSessions(t *testing.T) {
	t.Parallel()
	c := commandAdapter(t, `
*'"session_id":"work-1"'*) echo '{"version":1,"result":[{"SessionID":"work-1","Number":2,"PGID":11}]}' ;;
*'"session_id":"work-2"'*) echo '{"version":1,"result":[{"SessionID":"other","Number":9,"PGID":4242}]}' ;;`)
	got, err := c.Attempts(t.Context(), "work-1")
	if err != nil || len(got) != 1 || got[0].Number != 2 {
		t.Fatalf("own session attempts = %+v, %v", got, err)
	}
	var adapterErr *tracker.AdapterError
	if got, err := c.Attempts(t.Context(), "work-2"); !errors.As(err, &adapterErr) || adapterErr.Category != "tracker_response" || got != nil {
		t.Fatalf("foreign session attempts = %+v, %v, want a tracker_response rejection", got, err)
	}
}

// TestCommandAdapterOversizedResponseNamesTheLimit pins the diagnosis: the
// adapter dies of a broken pipe once Lambe stops reading, and that exit
// status alone tells the operator nothing about the size limit.
func TestCommandAdapterOversizedResponseNamesTheLimit(t *testing.T) {
	t.Parallel()
	c := commandAdapter(t, `
*'"method":"list_attempts"'*) printf '{"version":1,"result":["'; head -c 17000000 /dev/zero ;;`)
	got, err := c.ListAttempts(t.Context())
	var adapterErr *tracker.AdapterError
	if got != nil || !errors.As(err, &adapterErr) || !strings.Contains(err.Error(), "exceeds 16 MiB") {
		t.Fatalf("oversized response = %+v, %v, want an error naming the 16 MiB limit", got, err)
	}
}

// TestCommandAdapterFixtureSurvivesConcurrentForks pins that writing the fake
// adapter never races a fork elsewhere in the process: a child that inherits
// the write descriptor makes exec of the fresh script fail with ETXTBSY.
func TestCommandAdapterFixtureSurvivesConcurrentForks(t *testing.T) {
	t.Parallel()
	stop := make(chan struct{})
	var forks sync.WaitGroup
	for range 4 {
		forks.Add(1)
		go func() {
			defer forks.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = exec.Command("true").Run()
				}
			}
		}()
	}
	defer func() { close(stop); forks.Wait() }()
	for range 150 {
		commandAdapter(t, "")
	}
}
