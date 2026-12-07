package tracker_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

func TestSymphonyCommandAdapterReads(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	script := `#!/bin/sh
printf '%s\n' invoked >> marker
[ "$1" = project-a ] || exit 20
IFS= read -r request
one='{"id":"board-item-7","identifier":"PROJ-7","title":"Test read","state":"ToDo","dispatchable":false,"labels":[" Fix ","FIX",42],"native_ref":{"ticket_id":"ticket-x"},"branch_name":"sch/read","assignee_id":"person-3","updated_at":"invalid","description":123,"blocked_by":[{"identifier":"PROJ-3"},false]}'
two='{"id":"board-item-10","identifier":"PROJ-10","title":"Second page","state":"todo","dispatchable":true,"priority":2,"created_at":"2026-01-13T01:02:03Z"}'
closed='{"id":"done-item","identifier":"PROJ-1","title":"Completed","state":"Done","dispatchable":false}'
case "$request" in
'{"version":1,"method":"fetch_issues_by_states","actor":"","params":{"state_names":["todo"]}}')
  printf '{"version":1,"result":[%s,{"id":"bad"},%s]}\n' "$one" "$two" ;;
'{"version":1,"method":"fetch_issues_by_states","actor":"","params":{"state_names":["done"]}}')
  printf '{"version":1,"result":[%s]}\n' "$closed" ;;
'{"version":1,"method":"fetch_issues_by_ids","actor":"","params":{"issue_ids":["board-item-7","invisible"]}}')
  printf '{"version":1,"result":[%s]}\n' "$one" ;;
'{"version":1,"method":"fetch_issues_by_ids","actor":"","params":{"issue_ids":["board-item-7","malformed"]}}')
  printf '{"version":1,"result":[%s,{"id":"malformed","identifier":"BROKEN-1","title":"Missing eligibility","state":"todo"}]}\n' "$one" ;;
'{"version":1,"method":"fetch_issues_by_states","actor":"","params":{"state_names":["different"]}}')
  printf '{"version":1,"result":[%s]}\n' "$one" ;;
'{"version":1,"method":"fetch_issues_by_states","actor":"","params":{"state_names":["duplicate"]}}')
  row='{"id":"item","identifier":"X-1","title":"Repeat","state":"duplicate","dispatchable":true}'
  printf '{"version":1,"result":[%s,%s]}\n' "$row" "$row" ;;
'{"version":1,"method":"fetch_issues_by_states","actor":"","params":{"state_names":["alias"]}}')
  echo '{"version":1,"result":[{"id":"item-1","identifier":"X-1","title":"One","state":"alias","dispatchable":true},{"id":"item-2","identifier":"X-1","title":"Two","state":"alias","dispatchable":true}]}' ;;
'{"version":1,"method":"fetch_issues_by_states","actor":"","params":{"state_names":["partial"]}}')
  echo '{"version":1,"error":{"code":"tracker_pagination","message":"page two unavailable"}}' ;;
'{"version":1,"method":"fetch_issues_by_states","actor":"","params":{"state_names":["limited"]}}')
  echo '{"version":1,"error":{"code":"tracker_rate_limited","message":"retry later"}}' ;;
*) exit 21 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "adapter"), []byte(script), 0o700); err != nil { // #nosec G306 -- private, directly invoked test fixture
		t.Fatal(err)
	}
	var reader tracker.SymphonyReader
	reader, err := tracker.NewSymphonyCommand([]string{"./adapter", "project-a"}, dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if got, err := reader.FetchIssuesByStates(ctx, nil); got == nil || len(got) != 0 || err != nil {
		t.Fatalf("empty state read = %+v, %v", got, err)
	}
	if got, err := reader.FetchIssuesByIDs(ctx, nil); got == nil || len(got) != 0 || err != nil {
		t.Fatalf("empty ID read = %+v, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "marker")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty reads launched provider: %v", err)
	}

	issues, err := reader.FetchIssuesByStates(ctx, []string{"todo"})
	if err != nil || len(issues) != 2 || issues[0].ID != "board-item-7" || issues[1].ID != "board-item-10" {
		t.Fatalf("ordered state read = %+v, %v", issues, err)
	}
	issue := issues[0]
	if issue.Identifier != "PROJ-7" || issue.State != "ToDo" || issue.Dispatchable || issue.Priority != nil ||
		issue.Description != nil || issue.UpdatedAt != nil || !slices.Equal(issue.Labels, []string{"fix"}) ||
		len(issue.BlockedBy) != 1 || string(issue.NativeRef["ticket_id"]) != `"ticket-x"` {
		t.Errorf("normalized issue = %+v", issue)
	}
	if legacy := issue.Issue(); legacy.BranchName != "sch/read" || legacy.AssigneeID != "person-3" ||
		legacy.Status != "" || legacy.Assignee != "" || legacy.ID != issue.ID {
		t.Errorf("issue bridge = %+v", legacy)
	}
	if issues[1].Priority == nil || *issues[1].Priority != 2 || issues[1].CreatedAt == nil ||
		issues[1].Labels == nil || issues[1].BlockedBy == nil {
		t.Errorf("optional issue fields = %+v", issues[1])
	}
	if got, err := reader.FetchIssuesByStates(ctx, []string{"done"}); err != nil || len(got) != 1 || got[0].State != "Done" {
		t.Errorf("terminal state read = %+v, %v", got, err)
	}
	if got, err := reader.FetchIssuesByIDs(ctx, []string{"board-item-7", "invisible", "board-item-7"}); err != nil ||
		len(got) != 1 || got[0].Identifier != "PROJ-7" {
		t.Errorf("deduplicated ID refresh = %+v, %v", got, err)
	}
	var adapterErr *tracker.AdapterError
	if got, err := reader.FetchIssuesByIDs(ctx, []string{"board-item-7", "malformed"}); got != nil ||
		!errors.As(err, &adapterErr) || adapterErr.Category != "tracker_response" {
		t.Errorf("malformed ID refresh = %+v, %v, want all-or-error tracker_response", got, err)
	}
	for _, tc := range []struct{ state, category string }{
		{"different", "tracker_response"},
		{"duplicate", "tracker_pagination"},
		{"alias", "tracker_response"},
		{"partial", "tracker_pagination"},
		{"limited", "tracker_rate_limited"},
		{"exec-failure", "tracker_request"},
	} {
		got, err := reader.FetchIssuesByStates(ctx, []string{tc.state})
		if got != nil || !errors.As(err, &adapterErr) || adapterErr.Category != tc.category {
			t.Errorf("state %s = %+v, %v, want all-or-error %s", tc.state, got, err, tc.category)
		}
	}
}
