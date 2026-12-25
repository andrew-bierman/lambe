package tracker_test

import (
	"errors"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

func brSQLite(t *testing.T) (*tracker.Command, string) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	script, err := filepath.Abs("../../adapters/br-sqlite/lambe-br-sqlite")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	c, err := tracker.NewCommand([]string{script}, dir, "lambe@test")
	if err != nil {
		t.Fatal(err)
	}
	return c, filepath.Join(dir, ".beads", "beads.db")
}

// TestBrSQLiteKeepsTheAgentOfAResumedAttempt follows the loop, which records
// an attempt again, without a process group, each time a worker resumes it.
// Losing the group would let crash recovery leave a live agent running beside
// its replacement.
func TestBrSQLiteKeepsTheAgentOfAResumedAttempt(t *testing.T) {
	t.Parallel()
	c, _ := brSQLite(t)
	want := tracker.Attempt{SessionID: "s", Number: 1, PGID: 4242, ProcessIdentity: "linux:boot:1"}
	for _, a := range []tracker.Attempt{{SessionID: "s", Number: 1}, want, {SessionID: "s", Number: 1}} {
		if err := c.PutAttempt(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	got, err := c.Attempts(t.Context(), "s")
	if err != nil || len(got) != 1 || got[0] != want {
		t.Fatalf("attempts = %+v, %v, want %+v", got, err, want)
	}
	want.PGID, want.ProcessIdentity = 5353, "linux:boot:2"
	if err := c.PutAttempt(t.Context(), want); err != nil {
		t.Fatal(err)
	}
	if got, err := c.Attempts(t.Context(), "s"); err != nil || got[0] != want {
		t.Fatalf("attempts after a new agent = %+v, %v, want %+v", got, err, want)
	}
}

// TestBrSQLiteReopenedEscalationIsDispatched follows the documented way out of
// needs-human: fix the cause and reopen the issue, here as br would.
func TestBrSQLiteReopenedEscalationIsDispatched(t *testing.T) {
	t.Parallel()
	c, db := brSQLite(t)
	issue, err := c.CreateTask(t.Context(), "escalated", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Claim(t.Context(), issue.ID); err != nil {
		t.Fatal(err)
	}
	if err := c.NeedsHuman(t.Context(), issue.ID, "attempt cap", "FAIL"); err != nil {
		t.Fatal(err)
	}
	const reopen = `import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as c: c.execute("UPDATE issues SET status='open' WHERE id=?", sys.argv[2:])`
	if out, err := exec.CommandContext(t.Context(), "python3", "-c", reopen, db, issue.ID).CombinedOutput(); err != nil { // #nosec G204 -- fixed script, temp database
		t.Fatalf("reopen: %v\n%s", err, out)
	}
	ready, err := c.Dispatchable(t.Context(), tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}})
	if err != nil || len(ready) != 1 {
		t.Fatalf("ready = %+v, %v, want the reopened issue", ready, err)
	}
	if _, err := c.Claim(t.Context(), issue.ID); err != nil {
		t.Fatalf("claim: %v", err)
	}
}

// TestBrSQLiteNeedsHumanLeavesOthersIssuesAlone covers a gate that finishes
// after Lambe lost the issue to a peer or to a person closing it.
func TestBrSQLiteNeedsHumanLeavesOthersIssuesAlone(t *testing.T) {
	t.Parallel()
	stale, db := brSQLite(t)
	script, err := filepath.Abs("../../adapters/br-sqlite/lambe-br-sqlite")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := tracker.NewCommand([]string{script, "--db", db}, t.TempDir(), "lambe@peer")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []tracker.Status{tracker.StatusInProgress, tracker.StatusClosed} {
		issue, err := peer.CreateTask(t.Context(), "lost", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := peer.Claim(t.Context(), issue.ID); err != nil {
			t.Fatal(err)
		}
		if want == tracker.StatusClosed {
			if err := peer.Close(t.Context(), issue.ID, "lambe@peer", "done"); err != nil {
				t.Fatal(err)
			}
		}
		if err := stale.NeedsHuman(t.Context(), issue.ID, "attempt cap", "FAIL"); !errors.Is(err, tracker.ErrNotOwner) {
			t.Errorf("escalating a peer's %s issue = %v, want ErrNotOwner", want, err)
		}
		if got, err := peer.IssueStatus(t.Context(), issue.ID); err != nil || got != want {
			t.Errorf("status = %s, %v, want %s", got, err, want)
		}
	}
}
