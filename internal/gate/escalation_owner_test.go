package gate_test

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// TestBdNeedsHumanLeavesOthersIssuesAlone covers a gate that finishes after
// Lambe lost the issue: a peer reclaimed it, or a person closed it. The
// escalation must not park the peer's work or reopen the closed issue.
func TestBdNeedsHumanLeavesOthersIssuesAlone(t *testing.T) {
	if os.Getenv("LAMBE_TEST_BD") != "1" {
		t.Skip("set LAMBE_TEST_BD=1 to run the bd integration test")
	}
	dir := t.TempDir()
	runBd(t, dir, "init")
	hub, err := gate.NewBdHub("", dir, "lambe-integration") // the actor runBd claims as
	if err != nil {
		t.Fatal(err)
	}
	// Without the custom status the escalation parks as blocked instead.
	peers := bdCreateIssue(t, dir, "peer's, no custom status")
	runBd(t, dir, "update", peers, "--claim")
	runBd(t, dir, "update", peers, "--assignee", "lambe@peer")
	if err := hub.NeedsHuman(t.Context(), peers, "attempt cap", "FAIL"); !errors.Is(err, tracker.ErrNotOwner) {
		t.Errorf("blocked fallback on a peer's claim = %v, want ErrNotOwner", err)
	}
	if err := hub.EnsureNeedsHumanStatus(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change []string
		lost   bool
		want   tracker.Status
	}{
		{"own claim", nil, false, tracker.StatusNeedsHuman},
		{"own issue, blocked meanwhile", []string{"--status", "blocked"}, false, tracker.StatusNeedsHuman},
		{"claimed by a peer", []string{"--assignee", "lambe@peer"}, true, tracker.StatusInProgress},
		{"closed", []string{"--status", "closed"}, true, tracker.StatusClosed},
	} {
		id := bdCreateIssue(t, dir, tc.name)
		runBd(t, dir, "update", id, "--claim")
		if tc.change != nil {
			runBd(t, dir, append([]string{"update", id}, tc.change...)...)
		}
		if err := hub.NeedsHuman(t.Context(), id, "attempt cap", "FAIL"); errors.Is(err, tracker.ErrNotOwner) != tc.lost || (err != nil) != tc.lost {
			t.Errorf("%s: err = %v, want lost ownership %v", tc.name, err, tc.lost)
		}
		if got, err := hub.IssueStatus(t.Context(), id); err != nil || got != tc.want {
			t.Errorf("%s: status %s, %v, want %s", tc.name, got, err, tc.want)
		}
	}
}

func TestBdCommentMayStartWithADash(t *testing.T) {
	if os.Getenv("LAMBE_TEST_BD") != "1" {
		t.Skip("set LAMBE_TEST_BD=1 to run the bd integration test")
	}
	dir := t.TempDir()
	runBd(t, dir, "init")
	hub, err := gate.NewBdHub("", dir, "lambe-integration")
	if err != nil {
		t.Fatal(err)
	}
	id := bdCreateIssue(t, dir, "commented")
	const body = "--- FAIL: TestX"
	if err := hub.Comment(t.Context(), id, body); err != nil {
		t.Fatal(err)
	}
	if got := runBd(t, dir, "comments", id); !strings.Contains(got, body) {
		t.Fatalf("comments = %q, want %q", got, body)
	}
}
