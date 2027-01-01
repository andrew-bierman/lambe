package tracker_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

const (
	fakeLambeRepo = "andrew-bierman/lambe"
	fakeRexRepo   = "andrew-bierman/rex-broadcast"
	fakeIssue206  = "andrew-bierman/lambe#206"
)

func newFakeGitHubProject(t *testing.T, wrapper, actor string) *tracker.GitHubProject {
	t.Helper()
	p, err := tracker.NewGitHubProject(tracker.GitHubProjectConfig{
		Binary:        wrapper,
		Owner:         "andrew-bierman",
		ProjectNumber: 5,
		Repo:          fakeLambeRepo,
		Actor:         actor,
	})
	if err != nil {
		t.Fatalf("NewGitHubProject: %v", err)
	}
	return p
}

func readFakeState(t *testing.T, path string) fakeGHState {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- fake gh state file is a test fixture under TMPDIR.
	if err != nil {
		t.Fatalf("read fake gh state: %v", err)
	}
	var state fakeGHState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("decode fake gh state: %v", err)
	}
	return state
}

func fakeItemByID(t *testing.T, state fakeGHState, repo string, number int) fakeGHItem {
	t.Helper()
	for _, item := range state.Items {
		if item.Repo == repo && item.Number == number {
			return item
		}
	}
	t.Fatalf("fake item %s#%d not found", repo, number)
	return fakeGHItem{}
}

func dispIDs(issues []tracker.Issue) []string {
	ids := make([]string, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	return ids
}

func TestGitHubProjectDispatchReadAndFallback(t *testing.T) {
	t.Parallel()
	statePath := fakeGHStateFile(t, fakeGHState{Items: []fakeGHItem{
		{Repo: fakeLambeRepo, Number: 206, Title: "Tracker", Body: "Build the GitHub tracker.\n", Labels: []string{"backend"}, Status: "Todo", Priority: "P1"},
		{Repo: fakeLambeRepo, Number: 207, Title: "Backlog item", Body: "later", Labels: []string{"backend"}, Status: "Backlog"},
		{Repo: fakeRexRepo, Number: 11, Title: "Other repo", Body: "cross-repo", Labels: []string{"backend"}, Status: "Todo"},
		{Repo: fakeLambeRepo, Number: 209, Title: "Done item", Body: "done", Status: "Done", State: "CLOSED"},
		{Repo: fakeLambeRepo, Number: 210, Title: "Attempt record", Body: "attempt", Labels: []string{"lambe-attempt"}, Status: "Todo"},
		{Repo: fakeLambeRepo, Number: 211, Title: "Frontend", Body: "ui", Labels: []string{"frontend"}, Status: "Todo"},
	}})
	wrapper := writeFakeGHWrapper(t, statePath)
	p := newFakeGitHubProject(t, wrapper, "lambe@test")
	ctx := t.Context()

	if err := p.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	before := len(readFakeState(t, statePath).Calls)
	if got, err := p.Dispatchable(ctx, tracker.DispatchQuery{}); err != nil || got != nil {
		t.Fatalf("empty query = %+v, %v; want no read", got, err)
	}
	if after := len(readFakeState(t, statePath).Calls); after != before {
		t.Errorf("empty query called gh: %d -> %d", before, after)
	}

	ready, err := p.Dispatchable(ctx, tracker.DispatchQuery{
		Statuses: []tracker.Status{tracker.StatusReady},
		Labels:   []string{"backend"},
	})
	if err != nil {
		t.Fatalf("Dispatchable ready: %v", err)
	}
	if got := dispIDs(ready); len(got) != 2 || got[0] != fakeIssue206 || got[1] != fakeRexRepo+"#11" {
		t.Fatalf("ready backend ids = %v", got)
	}
	issue := ready[0]
	if issue.Status != tracker.StatusOpen || !issue.Dispatchable || issue.Priority != 1 || issue.Description != "Build the GitHub tracker.\n" {
		t.Errorf("issue = %+v", issue)
	}
	if issue.Metadata["labels"] != "backend" || issue.URL != "https://github.com/andrew-bierman/lambe/issues/206" {
		t.Errorf("issue metadata/url = %q / %q", issue.Metadata["labels"], issue.URL)
	}
	var native struct {
		Repository string
		Number     int
	}
	if err := json.Unmarshal(issue.NativeRef["repository"], &native.Repository); err != nil {
		t.Fatalf("native repository: %v", err)
	}
	if err := json.Unmarshal(issue.NativeRef["number"], &native.Number); err != nil {
		t.Fatalf("native number: %v", err)
	}
	if native.Repository != fakeLambeRepo || native.Number != 206 {
		t.Errorf("native ref = %+v", native)
	}

	closed, err := p.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusClosed}})
	if err != nil || len(closed) != 1 || closed[0].ID != fakeLambeRepo+"#209" {
		t.Fatalf("closed = %v, %v", dispIDs(closed), err)
	}

	rows, err := p.Readiness(ctx, []string{"backend"}, nil)
	if err != nil || len(rows) != 2 || rows[0].ID != fakeIssue206 {
		t.Fatalf("readiness = %+v, %v", rows, err)
	}
	rows, err = p.Readiness(ctx, nil, []string{"frontend"})
	if err != nil || len(rows) != 1 || rows[0].ID != fakeLambeRepo+"#211" {
		t.Fatalf("readiness any = %+v, %v", rows, err)
	}

	byState, err := p.FetchIssuesByStates(ctx, []string{"Todo"})
	if err != nil {
		t.Fatalf("FetchIssuesByStates Todo: %v", err)
	}
	if got := len(byState); got != 3 {
		t.Fatalf("Todo issues = %d (%v), want #206, #211 and cross-repo #11", got, byState)
	}
	done, err := p.FetchIssuesByStates(ctx, []string{"Done"})
	if err != nil || len(done) != 1 || done[0].ID != fakeLambeRepo+"#209" {
		t.Fatalf("FetchIssuesByStates Done = %v, %v", done, err)
	}
	byID, err := p.FetchIssuesByIDs(ctx, []string{fakeRexRepo + "#11"})
	if err != nil || len(byID) != 1 || byID[0].Title != "Other repo" {
		t.Fatalf("FetchIssuesByIDs = %+v, %v", byID, err)
	}
	if byID[0].Description == nil || *byID[0].Description != "cross-repo" {
		t.Errorf("byID description = %v", byID[0].Description)
	}

	// GraphQL failure falls back to gh project item-list/field-list.
	fallbackState := fakeGHState{FailGraphQL: true, Items: []fakeGHItem{
		{Repo: fakeLambeRepo, Number: 206, Title: "Fallback", Body: "still works", Labels: []string{"backend"}, Status: "Todo"},
	}}
	fallbackPath := fakeGHStateFile(t, fallbackState)
	fallbackWrapper := writeFakeGHWrapper(t, fallbackPath)
	fb := newFakeGitHubProject(t, fallbackWrapper, "lambe@test")
	fbReady, err := fb.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}})
	if err != nil {
		t.Fatalf("fallback Dispatchable: %v", err)
	}
	if len(fbReady) != 1 || fbReady[0].ID != fakeIssue206 {
		t.Fatalf("fallback ready = %v", dispIDs(fbReady))
	}
	if _, err := fb.Claim(ctx, fakeIssue206); err != nil {
		t.Fatalf("fallback Claim: %v", err)
	}
	fallbackFinal := readFakeState(t, fallbackPath)
	if got := fakeItemByID(t, fallbackFinal, fakeLambeRepo, 206).Status; got != "In progress" {
		t.Errorf("fallback status = %q, want In progress", got)
	}
	if !strings.Contains(strings.Join(fallbackFinal.Calls, "\n"), "project item-list") {
		t.Errorf("fallback did not call item-list: %v", fallbackFinal.Calls)
	}
}

// A gate can park or block the issue on the board while lambe still owns it.
func TestGitHubProjectReleaseKeepsAParkedIssue(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status, want string
		labels       []string
	}{
		{status: "Needs human", want: "Blocked"}, // this board parks in Blocked
		{status: "Blocked", want: "Blocked"},
		{status: "In progress", want: "Blocked", labels: []string{"lambe:needs-human"}},
	} {
		statePath := fakeGHStateFile(t, fakeGHState{Items: []fakeGHItem{
			{
				Repo: fakeLambeRepo, Number: 206, Title: "Tracker", Status: tc.status, Labels: tc.labels,
				Body: "Build it.\n\n<!-- lambe:metadata -->\n{\"lambe_owner\":\"lambe@host-a\"}\n<!-- /lambe:metadata -->\n",
			},
		}})
		p := newFakeGitHubProject(t, writeFakeGHWrapper(t, statePath), "lambe@host-a")
		if err := p.Release(t.Context(), fakeIssue206); err != nil {
			t.Fatalf("Release: %v", err)
		}
		if item := fakeItemByID(t, readFakeState(t, statePath), fakeLambeRepo, 206); item.Status != tc.want || strings.Contains(item.Body, "host-a") {
			t.Errorf("released item = %+v, want status %q and no owner", item, tc.want)
		}
	}
}

func TestGitHubProjectClaimLeaseReleaseDefer(t *testing.T) {
	t.Parallel()
	statePath := fakeGHStateFile(t, fakeGHState{Items: []fakeGHItem{
		{Repo: fakeLambeRepo, Number: 206, Title: "Tracker", Body: "Build it.\n", Labels: []string{"backend"}, Status: "Todo"},
	}})
	wrapper := writeFakeGHWrapper(t, statePath)
	p := newFakeGitHubProject(t, wrapper, "lambe@host-a")
	other := newFakeGitHubProject(t, wrapper, "lambe@host-b")
	ctx := t.Context()

	claimed, err := p.Claim(ctx, fakeIssue206)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if claimed.Status != tracker.StatusInProgress || claimed.Assignee != "lambe@host-a" || claimed.Dispatchable {
		t.Errorf("claimed issue = %+v", claimed)
	}
	state := readFakeState(t, statePath)
	item := fakeItemByID(t, state, fakeLambeRepo, 206)
	if item.Status != "In progress" {
		t.Errorf("status = %q, want actual board option In progress", item.Status)
	}
	if !strings.Contains(strings.Join(item.Labels, ","), "lambe:claimed") || !strings.Contains(strings.Join(item.Labels, ","), "lambe:in-progress") {
		t.Errorf("labels = %v", item.Labels)
	}
	if len(item.Comments) == 0 || !strings.Contains(item.Comments[0], "started work") {
		t.Errorf("claim comments = %v", item.Comments)
	}
	if _, err := other.Claim(ctx, fakeIssue206); !errors.Is(err, tracker.ErrLostRace) {
		t.Errorf("second Claim = %v, want ErrLostRace", err)
	}
	if err := other.Heartbeat(ctx, fakeIssue206); !errors.Is(err, tracker.ErrNotOwner) {
		t.Errorf("other Heartbeat = %v, want ErrNotOwner", err)
	}
	if err := other.Release(ctx, fakeIssue206); !errors.Is(err, tracker.ErrNotOwner) {
		t.Errorf("other Release = %v, want ErrNotOwner", err)
	}
	if err := other.Defer(ctx, fakeIssue206, time.Now().Add(time.Hour), "budget"); !errors.Is(err, tracker.ErrNotOwner) {
		t.Errorf("other Defer = %v, want ErrNotOwner", err)
	}
	if ready, err := p.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}}); err != nil || len(ready) != 0 {
		t.Fatalf("claimed issue still dispatchable: %v, %v", dispIDs(ready), err)
	}

	if err := p.Heartbeat(ctx, fakeIssue206); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	beat, err := p.Get(ctx, fakeIssue206, "lambe_heartbeat_at")
	if err != nil || beat == "" {
		t.Fatalf("heartbeat metadata = %q, %v", beat, err)
	}
	if err := other.Reclaim(ctx, -time.Hour, []string{fakeIssue206}); err != nil {
		t.Fatalf("Reclaim: %v", err)
	}
	state = readFakeState(t, statePath)
	item = fakeItemByID(t, state, fakeLambeRepo, 206)
	if item.Status != "Todo" || strings.Contains(strings.Join(item.Labels, ","), "lambe:claimed") {
		t.Errorf("reclaimed item = %+v", item)
	}

	reclaimed, err := other.Claim(ctx, fakeIssue206)
	if err != nil || reclaimed.Assignee != "lambe@host-b" {
		t.Fatalf("re-claim = %+v, %v", reclaimed, err)
	}
	if err := other.PutAttempt(ctx, tracker.Attempt{SessionID: fakeIssue206, Number: 1, PGID: 42, ProcessIdentity: "pid:42"}); err != nil {
		t.Fatalf("PutAttempt: %v", err)
	}
	wake := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	if err := other.Defer(ctx, fakeIssue206, wake, "budget"); err != nil {
		t.Fatalf("Defer: %v", err)
	}
	state = readFakeState(t, statePath)
	item = fakeItemByID(t, state, fakeLambeRepo, 206)
	if item.Status != "Todo" || !strings.Contains(strings.Join(item.Labels, ","), "lambe:deferred") || strings.Contains(strings.Join(item.Labels, ","), "lambe:claimed") {
		t.Errorf("deferred item labels/status = %v / %q", item.Labels, item.Status)
	}
	if ready, err := p.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}}); err != nil || len(ready) != 0 {
		t.Fatalf("future-deferred issue dispatchable: %v, %v", dispIDs(ready), err)
	}
	deferred, err := p.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusDeferred}})
	if err != nil || len(deferred) != 1 || deferred[0].ID != fakeIssue206 {
		t.Fatalf("deferred query = %v, %v", dispIDs(deferred), err)
	}
	attempts, err := p.Attempts(ctx, fakeIssue206)
	if err != nil || len(attempts) != 1 || attempts[0].PGID != 42 || attempts[0].WakeAt.IsZero() {
		t.Fatalf("attempts after defer = %+v, %v", attempts, err)
	}

	// Once the wake time passes, the item is dispatchable again and a fresh
	// claim clears the deferred marker and attempt wake timers.
	if err := other.Defer(ctx, fakeIssue206, time.Now().Add(-time.Minute), "expired"); err != nil {
		// The item is unowned after the first Defer; only the recorded owner
		// can defer, so claim it via a past wake is tested with a fresh item.
		if !errors.Is(err, tracker.ErrNotOwner) {
			t.Fatalf("second Defer: %v", err)
		}
	}
	// Simulate the wake time having elapsed by writing the wake metadata in
	// the past through the same Put seam gate uses for KV metadata.
	pastWake := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	if err := p.Put(ctx, fakeIssue206, "lambe_wake_at", pastWake); err != nil {
		t.Fatalf("Put past wake: %v", err)
	}
	woken, err := p.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}})
	if err != nil || len(woken) != 1 || woken[0].ID != fakeIssue206 {
		t.Fatalf("woken ready = %v, %v", dispIDs(woken), err)
	}
	again, err := p.Claim(ctx, fakeIssue206)
	if err != nil || again.Assignee != "lambe@host-a" {
		t.Fatalf("claim after wake = %+v, %v", again, err)
	}
	state = readFakeState(t, statePath)
	item = fakeItemByID(t, state, fakeLambeRepo, 206)
	labels := strings.Join(item.Labels, ",")
	if strings.Contains(labels, "lambe:deferred") || strings.Contains(labels, "lambe:needs-human") {
		t.Errorf("labels after wake claim = %v", item.Labels)
	}
	if attempts, err := p.Attempts(ctx, fakeIssue206); err != nil || len(attempts) != 1 || !attempts[0].WakeAt.IsZero() {
		t.Errorf("attempt wakes after claim = %+v, %v", attempts, err)
	}
	if err := p.Release(ctx, fakeIssue206); err != nil {
		t.Fatalf("Release: %v", err)
	}
	state = readFakeState(t, statePath)
	item = fakeItemByID(t, state, fakeLambeRepo, 206)
	if item.Status != "Todo" || strings.Contains(strings.Join(item.Labels, ","), "lambe:claimed") {
		t.Errorf("released item = %+v", item)
	}
	if _, err := other.Claim(ctx, fakeIssue206); err != nil {
		t.Fatalf("claim after release: %v", err)
	}
}

func TestGitHubProjectMetadataPRAndGateWriteback(t *testing.T) {
	t.Parallel()
	statePath := fakeGHStateFile(t, fakeGHState{Items: []fakeGHItem{
		{Repo: fakeLambeRepo, Number: 206, Title: "Tracker", Body: "Visible description.\n", Labels: []string{"backend"}, Status: "Todo"},
	}})
	wrapper := writeFakeGHWrapper(t, statePath)
	p := newFakeGitHubProject(t, wrapper, "lambe@host-a")
	ctx := t.Context()
	if _, err := p.Claim(ctx, fakeIssue206); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if err := p.Put(ctx, fakeIssue206, "custom_key", "custom value"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if got, err := p.Get(ctx, fakeIssue206, "custom_key"); err != nil || got != "custom value" {
		t.Fatalf("Get custom = %q, %v", got, err)
	}
	state := readFakeState(t, statePath)
	item := fakeItemByID(t, state, fakeLambeRepo, 206)
	if !strings.Contains(item.Body, "Visible description.") || !strings.Contains(item.Body, "<!-- lambe:metadata -->") {
		t.Errorf("body = %q", item.Body)
	}
	if err := p.Put(ctx, fakeIssue206, "custom_key", ""); err != nil {
		t.Fatalf("clear Put: %v", err)
	}
	if got, err := p.Get(ctx, fakeIssue206, "custom_key"); err != nil || got != "" {
		t.Fatalf("cleared Get = %q, %v", got, err)
	}

	findings := `[{"severity":"high","message":"missing test"}]`
	if err := p.Put(ctx, fakeIssue206, "lambe_review_findings", findings); err != nil {
		t.Fatalf("Put findings: %v", err)
	}
	state = readFakeState(t, statePath)
	item = fakeItemByID(t, state, fakeLambeRepo, 206)
	if !strings.Contains(strings.Join(item.Labels, ","), "lambe:gate-findings") {
		t.Errorf("findings label missing: %v", item.Labels)
	}
	if !strings.Contains(strings.Join(item.Comments, "\n"), "missing test") {
		t.Errorf("findings comment missing: %v", item.Comments)
	}
	// Writing identical findings again must not duplicate the comment.
	commentsBefore := len(item.Comments)
	if err := p.Put(ctx, fakeIssue206, "lambe_review_findings", findings); err != nil {
		t.Fatalf("rewrite findings: %v", err)
	}
	if got := len(fakeItemByID(t, readFakeState(t, statePath), fakeLambeRepo, 206).Comments); got != commentsBefore {
		t.Errorf("duplicate findings comment: %d -> %d", commentsBefore, got)
	}
	if err := p.Put(ctx, fakeIssue206, "lambe_review_findings", ""); err != nil {
		t.Fatalf("clear findings: %v", err)
	}
	state = readFakeState(t, statePath)
	if strings.Contains(strings.Join(fakeItemByID(t, state, fakeLambeRepo, 206).Labels, ","), "lambe:gate-findings") {
		t.Errorf("stale gate findings label after clear")
	}

	prBody := "Opened PR https://github.com/andrew-bierman/lambe/pull/301 for review."
	if err := p.Comment(ctx, fakeIssue206, prBody); err != nil {
		t.Fatalf("Comment PR: %v", err)
	}
	state = readFakeState(t, statePath)
	item = fakeItemByID(t, state, fakeLambeRepo, 206)
	if item.Status != "In review" {
		t.Errorf("PR comment status = %q, want In review", item.Status)
	}
	if labels := strings.Join(item.Labels, ","); !strings.Contains(labels, "lambe:pr-link") || !strings.Contains(labels, "lambe:in-review") {
		t.Errorf("PR comment labels = %v", item.Labels)
	}
	if got, err := p.Get(ctx, fakeIssue206, "pr_url"); err != nil || got != "https://github.com/andrew-bierman/lambe/pull/301" {
		t.Errorf("pr_url = %q, %v", got, err)
	}
	if status, err := p.IssueStatus(ctx, fakeIssue206); err != nil || status != tracker.StatusInProgress {
		t.Errorf("in-review IssueStatus = %q, %v, want in_progress", status, err)
	}

	if err := p.NeedsHuman(ctx, fakeIssue206, "review cycle cap reached", "gate output text"); err != nil {
		t.Fatalf("NeedsHuman: %v", err)
	}
	state = readFakeState(t, statePath)
	item = fakeItemByID(t, state, fakeLambeRepo, 206)
	if item.Status != "Blocked" {
		t.Errorf("needs-human status = %q, want Blocked fallback on project #5", item.Status)
	}
	labels := strings.Join(item.Labels, ",")
	if !strings.Contains(labels, "lambe:needs-human") || !strings.Contains(labels, "lambe:gate-findings") {
		t.Errorf("needs-human labels = %v", item.Labels)
	}
	if got, err := p.Get(ctx, fakeIssue206, "lambe_needs_human_reason"); err != nil || got != "review cycle cap reached" {
		t.Errorf("needs-human reason = %q, %v", got, err)
	}
	if got, err := p.Get(ctx, fakeIssue206, "lambe_last_gate_output"); err != nil || got != "gate output text" {
		t.Errorf("gate output = %q, %v", got, err)
	}
	if status, err := p.IssueStatus(ctx, fakeIssue206); err != nil || status != tracker.StatusNeedsHuman {
		t.Errorf("needs-human IssueStatus = %q, %v", status, err)
	}
	if ready, err := p.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}}); err != nil || len(ready) != 0 {
		t.Errorf("needs-human issue dispatchable: %v, %v", dispIDs(ready), err)
	}
	if got, err := p.Get(ctx, fakeIssue206, "lambe_owner"); err != nil || got != "" {
		t.Errorf("owner after NeedsHuman = %q, %v; want cleared", got, err)
	}
	if err := p.AddWorkflowLabelWithReceipt(ctx, fakeIssue206, "extra", "needs-human-receipt"); !errors.Is(err, tracker.ErrLostRace) {
		t.Errorf("AddWorkflowLabelWithReceipt on needs-human = %v, want ErrLostRace", err)
	}
	if err := p.Tombstone(ctx, fakeIssue206); err != nil {
		t.Fatalf("Tombstone: %v", err)
	}
	if got, err := p.IsTombstoned(ctx, fakeIssue206); err != nil || !got {
		t.Errorf("IsTombstoned = %v, %v", got, err)
	}
	if strings.Contains(strings.Join(fakeItemByID(t, readFakeState(t, statePath), fakeLambeRepo, 206).Labels, ","), "lambe:tombstoned") == false {
		t.Errorf("tombstone label missing")
	}

	if err := p.Close(ctx, fakeIssue206, "", "gate passed; closing"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	state = readFakeState(t, statePath)
	item = fakeItemByID(t, state, fakeLambeRepo, 206)
	if item.Status != "Done" || item.State != "CLOSED" {
		t.Errorf("closed item = status %q state %q", item.Status, item.State)
	}
	if !strings.Contains(strings.Join(item.Comments, "\n"), "gate passed; closing") {
		t.Errorf("close reason comment missing: %v", item.Comments)
	}
	labels = strings.Join(item.Labels, ",")
	if !strings.Contains(labels, "lambe:done") || strings.Contains(labels, "lambe:claimed") {
		t.Errorf("closed labels = %v", item.Labels)
	}
	if status, err := p.IssueStatus(ctx, fakeIssue206); err != nil || status != tracker.StatusClosed {
		t.Errorf("closed IssueStatus = %q, %v", status, err)
	}
	if err := p.Close(ctx, fakeIssue206, "lambe@host-a", "again"); !errors.Is(err, tracker.ErrLostRace) {
		t.Errorf("second Close = %v, want ErrLostRace", err)
	}
}

func TestGitHubProjectAttemptsEnsureCreateAndReceipts(t *testing.T) {
	t.Parallel()
	statePath := fakeGHStateFile(t, fakeGHState{Items: []fakeGHItem{
		{Repo: fakeLambeRepo, Number: 206, Title: "Tracker", Body: "Build it.\n", Labels: []string{"backend"}, Status: "Todo"},
	}})
	wrapper := writeFakeGHWrapper(t, statePath)
	p := newFakeGitHubProject(t, wrapper, "lambe@host-a")
	ctx := t.Context()

	if err := p.PutAttempt(ctx, tracker.Attempt{SessionID: "session-abc", Number: 1, PGID: 100, ProcessIdentity: "pid:100"}); err != nil {
		t.Fatalf("PutAttempt new session: %v", err)
	}
	if err := p.PutAttempt(ctx, tracker.Attempt{SessionID: "session-abc", Number: 2, PGID: 101, ProcessIdentity: "pid:101"}); err != nil {
		t.Fatalf("PutAttempt second: %v", err)
	}
	attempts, err := p.Attempts(ctx, "session-abc")
	if err != nil || len(attempts) != 2 || attempts[1].Number != 2 || attempts[1].PGID != 101 {
		t.Fatalf("Attempts = %+v, %v", attempts, err)
	}
	all, err := p.ListAttempts(ctx)
	if err != nil {
		t.Fatalf("ListAttempts: %v", err)
	}
	found := false
	for _, a := range all {
		if a.SessionID == "session-abc" && a.Number == 1 && a.PGID == 100 {
			found = true
		}
	}
	if !found {
		t.Errorf("ListAttempts missing session-abc: %+v", all)
	}
	rows, err := p.ListByMetadata(ctx, tracker.MetaKind, tracker.KindAttempt)
	if err != nil {
		t.Fatalf("ListByMetadata: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("attempt metadata rows = %+v", rows)
	}
	for _, row := range rows {
		if row.Metadata[tracker.MetaKind] != tracker.KindAttempt || row.Metadata["lambe_session"] != "session-abc" {
			t.Errorf("attempt row metadata = %+v", row.Metadata)
		}
		if !strings.HasSuffix(row.ID, "#attempt-1") && !strings.HasSuffix(row.ID, "#attempt-2") {
			t.Errorf("attempt row id = %q", row.ID)
		}
	}
	if err := p.PutAttempt(ctx, tracker.Attempt{SessionID: "", Number: 1}); err == nil {
		t.Errorf("PutAttempt without session accepted")
	}
	if err := p.PutAttempt(ctx, tracker.Attempt{SessionID: "x", Number: 0}); err == nil {
		t.Errorf("PutAttempt number 0 accepted")
	}

	first, err := p.EnsureIssue(ctx, "spawn-key-1", tracker.IssueSpec{
		Title:    "Spawned child",
		Labels:   []string{"backend", "child"},
		Metadata: map[string]string{"lambe_spawn_depth": "1"},
	})
	if err != nil {
		t.Fatalf("EnsureIssue: %v", err)
	}
	again, err := p.EnsureIssue(ctx, "spawn-key-1", tracker.IssueSpec{Title: "Duplicate"})
	if err != nil {
		t.Fatalf("EnsureIssue again: %v", err)
	}
	if first.ID != again.ID || first.ID == fakeIssue206 {
		t.Errorf("EnsureIssue ids = %q / %q", first.ID, again.ID)
	}
	state := readFakeState(t, statePath)
	if len(state.Items) != 3 {
		t.Errorf("EnsureIssue created duplicate: %d items", len(state.Items))
	}
	if got, err := p.Get(ctx, first.ID, "lambe_ensure_key"); err != nil || got != "spawn-key-1" {
		t.Errorf("ensure key = %q, %v", got, err)
	}
	if got, err := p.Get(ctx, first.ID, "lambe_spawn_depth"); err != nil || got != "1" {
		t.Errorf("spawn depth = %q, %v", got, err)
	}
	ready, err := p.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}, Labels: []string{"backend"}})
	if err != nil {
		t.Fatalf("Dispatchable after EnsureIssue: %v", err)
	}
	ids := strings.Join(dispIDs(ready), ",")
	if !strings.Contains(ids, first.ID) || !strings.Contains(ids, fakeIssue206) {
		t.Errorf("ready after ensure = %v", dispIDs(ready))
	}

	created, err := p.CreateTask(ctx, "Operator task", []string{"backend"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if created.Title != "Operator task" || created.Status != tracker.StatusOpen || created.Dispatchable != true {
		t.Errorf("created task = %+v", created)
	}
	state = readFakeState(t, statePath)
	var createdItem *fakeGHItem
	for i := range state.Items {
		if state.Items[i].Repo == fakeLambeRepo && state.Items[i].Title == "Operator task" {
			createdItem = &state.Items[i]
			break
		}
	}
	if createdItem == nil || createdItem.Status != "Todo" {
		t.Errorf("created fake item = %+v", createdItem)
	}

	if err := p.PutAttempt(ctx, tracker.Attempt{SessionID: fakeIssue206, Number: 1, PGID: 55, ProcessIdentity: "pid:55"}); err != nil {
		t.Fatalf("PutAttempt on claimed-less task issue: %v", err)
	}
	// A claim-free issue accepts enqueue labels; once claimed, the enqueue
	// guard loses the race and the receipt is not recorded.
	if err := p.AddWorkflowLabelWithReceipt(ctx, fakeIssue206, "backend", "receipt-1"); err != nil {
		t.Fatalf("AddWorkflowLabelWithReceipt: %v", err)
	}
	if ok, err := p.HasEnqueueReceipt(ctx, fakeIssue206, "receipt-1"); err != nil || !ok {
		t.Fatalf("HasEnqueueReceipt = %v, %v", ok, err)
	}
	state = readFakeState(t, statePath)
	writesBefore := fakeWriteCalls(state.Calls)
	if err := p.AddWorkflowLabelWithReceipt(ctx, fakeIssue206, "backend", "receipt-1"); err != nil {
		t.Fatalf("repeat receipt: %v", err)
	}
	if got := fakeWriteCalls(readFakeState(t, statePath).Calls); got != writesBefore {
		t.Errorf("repeat receipt wrote again: %d -> %d writes", writesBefore, got)
	}
	if _, err := p.Claim(ctx, fakeIssue206); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if err := p.AddWorkflowLabelWithReceipt(ctx, fakeIssue206, "extra", "receipt-2"); !errors.Is(err, tracker.ErrLostRace) {
		t.Errorf("enqueue after claim = %v, want ErrLostRace", err)
	}
	if ok, err := p.HasEnqueueReceipt(ctx, fakeIssue206, "receipt-2"); err != nil || ok {
		t.Errorf("receipt-2 recorded after lost race: %v, %v", ok, err)
	}
	if err := p.AddWorkflowLabel(ctx, fakeIssue206, "extra"); !errors.Is(err, tracker.ErrLostRace) {
		t.Errorf("AddWorkflowLabel after claim = %v, want ErrLostRace", err)
	}
	if err := p.MaterializeFormula(ctx, "f", "x"); !errors.Is(err, tracker.ErrUnsupported) {
		t.Errorf("MaterializeFormula = %v, want ErrUnsupported", err)
	}
	if _, err := p.Events(ctx, 0); !errors.Is(err, tracker.ErrUnsupported) {
		t.Errorf("Events = %v, want ErrUnsupported", err)
	}
}

func TestGitHubProjectCloseCommentFailureAndErrors(t *testing.T) {
	t.Parallel()
	statePath := fakeGHStateFile(t, fakeGHState{
		FailComment: true,
		Items: []fakeGHItem{
			{Repo: fakeLambeRepo, Number: 206, Title: "Tracker", Body: "Build it.\n", Labels: []string{"backend"}, Status: "Todo"},
			{Repo: fakeLambeRepo, Number: 207, Title: "Done", Body: "done", Status: "Done", State: "CLOSED"},
		},
	})
	wrapper := writeFakeGHWrapper(t, statePath)
	p := newFakeGitHubProject(t, wrapper, "lambe@host-a")
	ctx := t.Context()
	// Claim's comment failure is deliberately non-fatal; the claim itself
	// must still land.
	if _, err := p.Claim(ctx, fakeIssue206); err != nil {
		t.Fatalf("Claim with comment failure: %v", err)
	}
	if err := p.Close(ctx, fakeIssue206, "lambe@host-a", "gate passed"); !errors.Is(err, tracker.ErrCloseComment) {
		t.Fatalf("Close comment failure = %v, want ErrCloseComment", err)
	}
	item := fakeItemByID(t, readFakeState(t, statePath), fakeLambeRepo, 206)
	if item.Status != "Done" || item.State != "CLOSED" {
		t.Errorf("close did not land despite comment failure: %+v", item)
	}
	if err := p.Close(ctx, fakeIssue206, "wrong-actor", "reason"); !errors.Is(err, tracker.ErrLostRace) {
		t.Errorf("Close wrong assignee/closed = %v, want ErrLostRace", err)
	}
	if _, err := p.Claim(ctx, fakeLambeRepo+"#207"); !errors.Is(err, tracker.ErrLostRace) {
		t.Errorf("Claim closed = %v, want ErrLostRace", err)
	}
	if _, err := p.Claim(ctx, "not-a-number"); err == nil {
		t.Errorf("Claim missing issue accepted")
	}
	if _, err := p.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}, Metadata: map[string]string{"k": "v"}}); !errors.Is(err, tracker.ErrUnsupported) {
		t.Errorf("Dispatchable metadata filter = %v, want ErrUnsupported", err)
	}
	if err := p.Close(ctx, "missing#1", "", "x"); err == nil {
		t.Errorf("Close missing issue accepted")
	}

	if _, err := tracker.NewGitHubProject(tracker.GitHubProjectConfig{
		Binary: filepath.Join(t.TempDir(), "missing-gh"), Owner: "andrew-bierman", ProjectNumber: 5, Repo: fakeLambeRepo,
	}); err == nil {
		t.Errorf("NewGitHubProject accepted missing binary")
	}
	for _, tc := range []struct {
		name string
		cfg  tracker.GitHubProjectConfig
		want string
	}{
		{name: "owner", cfg: tracker.GitHubProjectConfig{Binary: wrapper, ProjectNumber: 5, Repo: fakeLambeRepo}, want: "owner is required"},
		{name: "project number", cfg: tracker.GitHubProjectConfig{Binary: wrapper, Owner: "andrew-bierman", Repo: fakeLambeRepo}, want: "project_number is required"},
		{name: "negative project number", cfg: tracker.GitHubProjectConfig{Binary: wrapper, Owner: "andrew-bierman", ProjectNumber: -1, Repo: fakeLambeRepo}, want: "must be positive"},
		{name: "repo", cfg: tracker.GitHubProjectConfig{Binary: wrapper, Owner: "andrew-bierman", ProjectNumber: 5}, want: "repo is required"},
	} {
		if _, err := tracker.NewGitHubProject(tc.cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: NewGitHubProject error = %v, want %q", tc.name, err, tc.want)
		}
	}
	configured, err := tracker.NewGitHubProject(tracker.GitHubProjectConfig{
		Binary: wrapper, Owner: "andrew-bierman", ProjectNumber: 5, Repo: fakeLambeRepo,
	})
	if err != nil {
		t.Fatalf("explicit config: %v", err)
	}
	cfg := configured.Config()
	if cfg.Owner != "andrew-bierman" || cfg.ProjectNumber != 5 || cfg.Repo != fakeLambeRepo || cfg.StatusTodo != "Todo" || cfg.StatusNeedsHuman != "Needs Human" || cfg.StatusDone != "Done" {
		t.Errorf("configured tracker = %+v", cfg)
	}
}

func fakeWriteCalls(calls []string) int {
	writes := 0
	for _, call := range calls {
		if strings.Contains(call, "item-edit") || strings.Contains(call, "item-add") || strings.Contains(call, "issue edit") || strings.Contains(call, "issue comment") || strings.Contains(call, "issue close") || strings.Contains(call, "issue create") {
			writes++
		}
	}
	return writes
}

func TestGitHubProjectNeedsHumanReopenAndBoundedOutput(t *testing.T) {
	t.Parallel()
	statePath := fakeGHStateFile(t, fakeGHState{Items: []fakeGHItem{
		{Repo: fakeLambeRepo, Number: 206, Title: "Reopenable", Body: "Task body.\n", Labels: []string{"backend"}, Status: "Todo"},
		{Repo: fakeLambeRepo, Number: 208, Title: "Assigned", Body: "Taken by human.\n", Labels: []string{"backend"}, Assignees: []string{"alice"}, Status: "Todo"},
	}})
	wrapper := writeFakeGHWrapper(t, statePath)
	p := newFakeGitHubProject(t, wrapper, "lambe@host-a")
	ctx := t.Context()

	// Assigned issues are not open+unassigned and must reject enqueue labels.
	if err := p.AddWorkflowLabelWithReceipt(ctx, fakeLambeRepo+"#208", "extra", "assigned-receipt"); !errors.Is(err, tracker.ErrLostRace) {
		t.Errorf("enqueue on assigned issue = %v, want ErrLostRace", err)
	}

	if _, err := p.Claim(ctx, fakeIssue206); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	hugeOutput := "line\x00" + strings.Repeat("x", 40_000)
	if err := p.NeedsHuman(ctx, fakeIssue206, "review cap", hugeOutput); err != nil {
		t.Fatalf("NeedsHuman huge output: %v", err)
	}
	gotOut, err := p.Get(ctx, fakeIssue206, "lambe_last_gate_output")
	if err != nil {
		t.Fatalf("Get last gate output: %v", err)
	}
	if strings.ContainsRune(gotOut, 0) || len(gotOut) > 16<<10 {
		t.Errorf("bounded output invalid: len=%d hasNul=%v", len(gotOut), strings.ContainsRune(gotOut, 0))
	}
	if owner, err := p.Get(ctx, fakeIssue206, "lambe_owner"); err != nil || owner != "" {
		t.Errorf("owner after NeedsHuman = %q, %v; want empty", owner, err)
	}

	// Simulate a human reopening the issue on Project #5: remove lambe:needs-human
	// label and move Status back to Todo.
	state := readFakeState(t, statePath)
	for i := range state.Items {
		if state.Items[i].Repo == fakeLambeRepo && state.Items[i].Number == 206 {
			state.Items[i].Status = "Todo"
			filtered := state.Items[i].Labels[:0]
			for _, l := range state.Items[i].Labels {
				if l != "lambe:needs-human" {
					filtered = append(filtered, l)
				}
			}
			state.Items[i].Labels = filtered
		}
	}
	if err := saveFakeState(statePath, &state); err != nil {
		t.Fatalf("saveFakeState: %v", err)
	}

	if st, err := p.IssueStatus(ctx, fakeIssue206); err != nil || st != tracker.StatusOpen {
		t.Fatalf("reopened IssueStatus = %q, %v; want open", st, err)
	}
	ready, err := p.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}})
	if err != nil || len(ready) != 1 || ready[0].ID != fakeIssue206 {
		t.Fatalf("reopened Dispatchable = %v, %v", dispIDs(ready), err)
	}
	claimed, err := p.Claim(ctx, fakeIssue206)
	if err != nil || claimed.Assignee != "lambe@host-a" {
		t.Fatalf("Claim after reopen = %+v, %v", claimed, err)
	}
	if reason, err := p.Get(ctx, fakeIssue206, "lambe_needs_human_reason"); err != nil || reason != "" {
		t.Errorf("stale needs_human_reason after reopen claim = %q, %v", reason, err)
	}
}

func countFakeCalls(t *testing.T, statePath, prefix string) int {
	t.Helper()
	n := 0
	for _, call := range readFakeState(t, statePath).Calls {
		if strings.HasPrefix(call, prefix) {
			n++
		}
	}
	return n
}

func TestGitHubProjectReadSnapshotReuseAndInvalidation(t *testing.T) {
	t.Parallel()
	statePath := fakeGHStateFile(t, fakeGHState{Items: []fakeGHItem{
		{Repo: fakeLambeRepo, Number: 206, Title: "Ready task", Body: "Body.\n", Labels: []string{"backend"}, Status: "Todo"},
		{Repo: fakeLambeRepo, Number: 207, Title: "Blocked task", Body: "Blocked.\n", Labels: []string{"backend", "lambe:needs-human"}, Status: "Needs Human"},
	}})
	wrapper := writeFakeGHWrapper(t, statePath)
	p := newFakeGitHubProject(t, wrapper, "lambe@host-a")
	baseCtx := t.Context()

	// Without WithReadSnapshot, every read hits gh directly (no cross-call staleness).
	if _, err := p.Dispatchable(baseCtx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}}); err != nil {
		t.Fatalf("uncached Dispatchable 1: %v", err)
	}
	if _, err := p.Dispatchable(baseCtx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusNeedsHuman}}); err != nil {
		t.Fatalf("uncached Dispatchable 2: %v", err)
	}
	if got := countFakeCalls(t, statePath, "api graphql"); got != 2 {
		t.Fatalf("uncached graphql calls = %d, want 2", got)
	}

	// Inside WithReadSnapshot, Init + every read-only query (including nested
	// WithReadSnapshot) share a single board read.
	snapCtx := tracker.WithReadSnapshot(baseCtx)
	nestedCtx := tracker.WithReadSnapshot(snapCtx)
	if nestedCtx != snapCtx {
		t.Fatal("nested WithReadSnapshot did not reuse outer snapshot context")
	}
	if err := p.Init(snapCtx); err != nil {
		t.Fatalf("Init(snapCtx): %v", err)
	}
	if _, err := p.ListAttempts(nestedCtx); err != nil {
		t.Fatalf("ListAttempts: %v", err)
	}
	ready, err := p.Dispatchable(snapCtx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}})
	if err != nil || len(ready) != 1 || ready[0].ID != fakeIssue206 {
		t.Fatalf("Dispatchable ready = %v, %v", dispIDs(ready), err)
	}
	if parked, err := p.Dispatchable(nestedCtx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusNeedsHuman}}); err != nil || len(parked) != 1 {
		t.Fatalf("Dispatchable needs_human = %v, %v", dispIDs(parked), err)
	}
	if rows, err := p.Readiness(snapCtx, []string{"backend"}, nil); err != nil || len(rows) != 1 {
		t.Fatalf("Readiness = %+v, %v", rows, err)
	}
	if _, err := p.Attempts(snapCtx, fakeIssue206); err != nil {
		t.Fatalf("Attempts: %v", err)
	}
	if st, err := p.IssueStatus(snapCtx, fakeIssue206); err != nil || st != tracker.StatusOpen {
		t.Fatalf("IssueStatus = %q, %v; want open", st, err)
	}
	if _, err := p.Get(snapCtx, fakeIssue206, "lambe_owner"); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if tomb, err := p.IsTombstoned(snapCtx, fakeIssue206); err != nil || tomb {
		t.Fatalf("IsTombstoned = %v, %v", tomb, err)
	}
	if ok, err := p.HasEnqueueReceipt(snapCtx, fakeIssue206, "r1"); err != nil || ok {
		t.Fatalf("HasEnqueueReceipt = %v, %v", ok, err)
	}
	if got := countFakeCalls(t, statePath, "api graphql"); got != 3 {
		t.Fatalf("graphql calls after 10 snapshot reads = %d, want 3 (2 uncached + 1 snapshot)", got)
	}

	// A separate snapshot context populated before a write must ALSO be
	// invalidated when a write occurs on any context.
	otherSnapCtx := tracker.WithReadSnapshot(baseCtx)
	if _, err := p.Dispatchable(otherSnapCtx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}}); err != nil {
		t.Fatalf("otherSnapCtx warm: %v", err)
	}
	callsBeforeClaim := countFakeCalls(t, statePath, "api graphql")
	if _, err := p.Claim(snapCtx, fakeIssue206); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	// Claim must bypass the snapshot and read fresh before mutating.
	if got := countFakeCalls(t, statePath, "api graphql"); got != callsBeforeClaim+1 {
		t.Fatalf("Claim graphql calls = %d, want %d (fresh read required for CAS)", got, callsBeforeClaim+1)
	}
	// Both snapCtx and otherSnapCtx must immediately observe the claimed state.
	if st, err := p.IssueStatus(snapCtx, fakeIssue206); err != nil || st != tracker.StatusInProgress {
		t.Fatalf("snapCtx IssueStatus after Claim = %q, %v; want in_progress", st, err)
	}
	if st, err := p.IssueStatus(otherSnapCtx, fakeIssue206); err != nil || st != tracker.StatusInProgress {
		t.Fatalf("otherSnapCtx IssueStatus after Claim = %q, %v; want in_progress", st, err)
	}

	// Concurrent reads and writes sharing a snapshot context must stay race-free.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = p.Dispatchable(snapCtx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusInProgress}})
			_, _ = p.ListAttempts(snapCtx)
		}()
	}
	if err := p.Heartbeat(snapCtx, fakeIssue206); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	wg.Wait()

	// Fallback item-list path also reuses a single read inside WithReadSnapshot.
	fbPath := fakeGHStateFile(t, fakeGHState{FailGraphQL: true, Items: []fakeGHItem{
		{Repo: fakeLambeRepo, Number: 206, Title: "Fallback", Body: "ok", Labels: []string{"backend"}, Status: "Todo"},
	}})
	fb := newFakeGitHubProject(t, writeFakeGHWrapper(t, fbPath), "lambe@host-a")
	fbCtx := tracker.WithReadSnapshot(baseCtx)
	if _, err := fb.ListAttempts(fbCtx); err != nil {
		t.Fatalf("fb ListAttempts: %v", err)
	}
	if _, err := fb.Dispatchable(fbCtx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}}); err != nil {
		t.Fatalf("fb Dispatchable: %v", err)
	}
	if _, err := fb.Readiness(fbCtx, []string{"backend"}, nil); err != nil {
		t.Fatalf("fb Readiness: %v", err)
	}
	if got := countFakeCalls(t, fbPath, "project item-list"); got != 1 {
		t.Fatalf("fallback item-list calls under WithReadSnapshot = %d, want 1", got)
	}
}

func TestGitHubProjectReadSnapshotScopeReleaseAndWithoutSnapshot(t *testing.T) {
	t.Parallel()
	statePath := fakeGHStateFile(t, fakeGHState{Items: []fakeGHItem{
		{Repo: fakeLambeRepo, Number: 206, Title: "Ready task", Body: "Body.\n", Labels: []string{"backend"}, Status: "Todo"},
	}})
	wrapper := writeFakeGHWrapper(t, statePath)
	p := newFakeGitHubProject(t, wrapper, "lambe@host-a")
	baseCtx := t.Context()

	outerCtx, releaseOuter := tracker.WithReadSnapshotScope(baseCtx)
	innerCtx, releaseInner := tracker.WithReadSnapshotScope(outerCtx)
	if innerCtx != outerCtx {
		t.Fatal("nested WithReadSnapshotScope did not reuse active outer scope")
	}

	if _, err := p.Dispatchable(outerCtx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}}); err != nil {
		t.Fatalf("outer warm: %v", err)
	}
	// Releasing a nested scope is a no-op; the outer scope remains active.
	releaseInner()
	if _, err := p.ListAttempts(outerCtx); err != nil {
		t.Fatalf("outer after inner release: %v", err)
	}
	if got := countFakeCalls(t, statePath, "api graphql"); got != 1 {
		t.Fatalf("graphql calls after inner release = %d, want 1", got)
	}

	// WithoutReadSnapshot detaches background work from the enclosing snapshot
	// without clearing the outer snapshot for the caller.
	detachedCtx := tracker.WithoutReadSnapshot(outerCtx)
	if _, err := p.Dispatchable(detachedCtx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}}); err != nil {
		t.Fatalf("detached Dispatchable: %v", err)
	}
	if got := countFakeCalls(t, statePath, "api graphql"); got != 2 {
		t.Fatalf("detached read did not bypass snapshot: calls = %d, want 2", got)
	}
	if _, err := p.ListAttempts(outerCtx); err != nil {
		t.Fatalf("outer after detached read: %v", err)
	}
	if got := countFakeCalls(t, statePath, "api graphql"); got != 2 {
		t.Fatalf("outer snapshot broken by detached read: calls = %d, want 2", got)
	}

	// Releasing the outer scope drops cached items and prevents repopulation.
	releaseOuter()
	if _, err := p.Dispatchable(outerCtx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}}); err != nil {
		t.Fatalf("read after outer release 1: %v", err)
	}
	if _, err := p.Dispatchable(outerCtx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}}); err != nil {
		t.Fatalf("read after outer release 2: %v", err)
	}
	if got := countFakeCalls(t, statePath, "api graphql"); got != 4 {
		t.Fatalf("released snapshot must not cache subsequent reads: calls = %d, want 4", got)
	}

	// Wrapping a released context starts a fresh scope.
	freshCtx, releaseFresh := tracker.WithReadSnapshotScope(outerCtx)
	defer releaseFresh()
	if _, err := p.Dispatchable(freshCtx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}}); err != nil {
		t.Fatalf("fresh scope read 1: %v", err)
	}
	if _, err := p.ListAttempts(freshCtx); err != nil {
		t.Fatalf("fresh scope read 2: %v", err)
	}
	if got := countFakeCalls(t, statePath, "api graphql"); got != 5 {
		t.Fatalf("fresh scope over released context did not reuse read: calls = %d, want 5", got)
	}
}

func TestGitHubProjectBatchesBodyAndLabelsIntoOneIssueEdit(t *testing.T) {
	t.Parallel()
	statePath := fakeGHStateFile(t, fakeGHState{Items: []fakeGHItem{
		{Repo: fakeLambeRepo, Number: 206, Title: "Batch edit", Body: "Description.\n", Labels: []string{"backend"}, Status: "Todo"},
	}})
	wrapper := writeFakeGHWrapper(t, statePath)
	p := newFakeGitHubProject(t, wrapper, "lambe@host-a")
	ctx := t.Context()

	before := countFakeCalls(t, statePath, "issue edit")
	if _, err := p.Claim(ctx, fakeIssue206); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if got := countFakeCalls(t, statePath, "issue edit") - before; got != 1 {
		t.Fatalf("Claim issue edit calls = %d, want 1 combined body+label edit", got)
	}

	before = countFakeCalls(t, statePath, "issue edit")
	if err := p.Defer(ctx, fakeIssue206, time.Now().Add(time.Hour), "rate limit"); err != nil {
		t.Fatalf("Defer: %v", err)
	}
	if got := countFakeCalls(t, statePath, "issue edit") - before; got != 1 {
		t.Fatalf("Defer issue edit calls = %d, want 1 combined body+label edit", got)
	}

	before = countFakeCalls(t, statePath, "issue edit")
	if err := p.NeedsHuman(ctx, fakeIssue206, "stuck", "gate output"); err != nil {
		t.Fatalf("NeedsHuman: %v", err)
	}
	if got := countFakeCalls(t, statePath, "issue edit") - before; got != 1 {
		t.Fatalf("NeedsHuman issue edit calls = %d, want 1 combined body+label edit", got)
	}

	before = countFakeCalls(t, statePath, "issue edit")
	if err := p.Close(ctx, fakeIssue206, "", "done"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := countFakeCalls(t, statePath, "issue edit") - before; got != 1 {
		t.Fatalf("Close issue edit calls = %d, want 1 combined body+label edit", got)
	}
}

func TestGitHubProjectSnapshotIndexResolvesPrimaryAndSessionKeys(t *testing.T) {
	t.Parallel()
	statePath := fakeGHStateFile(t, fakeGHState{Items: []fakeGHItem{
		{
			NodeID: "PVTI_node_206",
			Repo:   fakeLambeRepo,
			Number: 206,
			Title:  "Indexed task",
			Body:   "Body.\n\n<!-- lambe:metadata -->\n{\"lambe_ensure_key\":\"ensure-206\",\"lambe_attempt_session\":\"sess-206\",\"custom\":\"ok\"}\n<!-- /lambe:metadata -->\n",
			Labels: []string{"backend"},
			Status: "Todo",
		},
	}})
	wrapper := writeFakeGHWrapper(t, statePath)
	p := newFakeGitHubProject(t, wrapper, "lambe@host-a")
	ctx, release := tracker.WithReadSnapshotScope(t.Context())
	defer release()

	for _, key := range []string{fakeIssue206, "PVTI_node_206", "ensure-206", "sess-206"} {
		got, err := p.Get(ctx, key, "custom")
		if err != nil || got != "ok" {
			t.Fatalf("Get(%q, custom) = %q, %v; want ok", key, got, err)
		}
	}
	if got := countFakeCalls(t, statePath, "api graphql"); got != 1 {
		t.Fatalf("graphql calls across 4 indexed lookups = %d, want 1", got)
	}
}

func TestGitHubProjectReadOnlyRefusesWrites(t *testing.T) {
	t.Parallel()
	statePath := fakeGHStateFile(t, fakeGHState{Items: []fakeGHItem{
		{Repo: fakeLambeRepo, Number: 206, Title: "Read only", Body: "Task body.\n", Labels: []string{"backend"}, Status: "Todo"},
	}})
	p, err := tracker.NewGitHubProject(tracker.GitHubProjectConfig{
		Binary: writeFakeGHWrapper(t, statePath), Owner: "andrew-bierman", ProjectNumber: 5, Repo: fakeLambeRepo,
		Actor: "lambe@test", ReadOnly: true,
	})
	if err != nil {
		t.Fatalf("NewGitHubProject: %v", err)
	}
	ctx := t.Context()
	if err := p.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	ready, err := p.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}})
	if err != nil || len(ready) != 1 {
		t.Fatalf("Dispatchable = %v, %v", dispIDs(ready), err)
	}
	checks := []error{
		func() error { _, err := p.Claim(ctx, fakeIssue206); return err }(),
		func() error { return p.Park(ctx, fakeIssue206, "stop", "ro-park") }(),
		func() error { return p.Comment(ctx, fakeIssue206, "hello") }(),
		func() error { _, err := p.CreateTask(ctx, "new", nil); return err }(),
		func() error { return p.AddWorkflowLabelWithReceipt(ctx, fakeIssue206, "workflow", "ro-enqueue") }(),
	}
	for i, err := range checks {
		if !errors.Is(err, tracker.ErrReadOnly) {
			t.Errorf("write %d = %v, want ErrReadOnly", i, err)
		}
	}
	if writes := fakeWriteCalls(readFakeState(t, statePath).Calls); writes != 0 {
		t.Fatalf("read-only tracker made %d write call(s)", writes)
	}
}

func TestGitHubProjectExposesStatusOptions(t *testing.T) {
	t.Parallel()
	statePath := fakeGHStateFile(t, fakeGHState{Items: []fakeGHItem{
		{Repo: fakeLambeRepo, Number: 206, Title: "Task", Status: "Todo"},
	}})
	p := newFakeGitHubProject(t, writeFakeGHWrapper(t, statePath), "lambe@test")
	if err := p.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(p.StatusOptions(), ",")
	if !strings.Contains(got, "Todo") || !strings.Contains(got, "In progress") || !strings.Contains(got, "Done") {
		t.Fatalf("StatusOptions = %q", got)
	}
}

// TestGitHubProjectStatusCounts pins the board size breakdown: status-less
// items are counted under GitHub's "No Status" label rather than the
// configured todo name, closed items are included, and attempt records are
// skipped.
func TestGitHubProjectStatusCounts(t *testing.T) {
	t.Parallel()
	statePath := fakeGHStateFile(t, fakeGHState{Items: []fakeGHItem{
		{Repo: fakeLambeRepo, Number: 206, Title: "Todo task", Status: "Todo"},
		{Repo: fakeLambeRepo, Number: 207, Title: "In progress task", Status: "In progress"},
		{Repo: fakeLambeRepo, Number: 208, Title: "Closed without status", State: "CLOSED"},
		{Repo: fakeLambeRepo, Number: 209, Title: "Open without status", State: "OPEN"},
		{Repo: fakeLambeRepo, Number: 210, Title: "Attempt record", Labels: []string{"lambe-attempt"}, Status: "Blocked"},
	}})
	p := newFakeGitHubProject(t, writeFakeGHWrapper(t, statePath), "lambe@test")
	got, err := p.StatusCounts(t.Context())
	if err != nil {
		t.Fatalf("StatusCounts: %v", err)
	}
	want := map[string]int{"Todo": 1, "In progress": 1, "No Status": 2}
	if len(got) != len(want) {
		t.Fatalf("StatusCounts = %+v, want %+v", got, want)
	}
	for name, n := range want {
		if got[name] != n {
			t.Errorf("StatusCounts[%q] = %d, want %d (all: %+v)", name, got[name], n, got)
		}
	}
}
