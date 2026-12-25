package tracker

import (
	"testing"
	"time"
)

// TestBDTitlesReachTheTrackerVerbatim pins that text shaped like a flag,
// quoting, or a line break stays data on its way through bd's command line.
func TestBDTitlesReachTheTrackerVerbatim(t *testing.T) {
	l := newLocal(t, "lambe@test")
	for _, title := range []string{"--claim", "-x \"q\" 's' \\ $HOME ;\né 日本 👩‍💻"} {
		created, err := l.CreateTask(t.Context(), title, nil)
		if err != nil {
			t.Fatalf("create %q: %v", title, err)
		}
		if got := showIssue(t, l, created.ID); got.Title != title || got.Status != StatusOpen {
			t.Errorf("stored %q (%s), want %q (open)", got.Title, got.Status, title)
		}
	}
}

// TestBDChildIssueAttemptsRoundTrip pins crash recovery for child issues: their
// ids contain a dot, which also marks parentage in the attempt record's id.
func TestBDChildIssueAttemptsRoundTrip(t *testing.T) {
	l := newLocal(t, "lambe@test")
	parent := mkIssue(t, l, "parent")
	res, err := l.shell.run(t.Context(), LaneWrite, []string{"create", "--title", "child", "--parent", parent, "--json"})
	if err != nil {
		t.Fatal(err)
	}
	child, err := decodeOneIssue(res.Data)
	if err != nil {
		t.Fatal(err)
	}
	want := Attempt{SessionID: child.ID, Number: 1, PGID: 2900324, ProcessIdentity: "linux:boot:42"}
	if err := l.PutAttempt(t.Context(), want); err != nil {
		t.Fatal(err)
	}
	if got, err := l.Attempts(t.Context(), child.ID); err != nil || len(got) != 1 || got[0] != want {
		t.Fatalf("attempts for %s = %+v, %v, want %+v", child.ID, got, err, want)
	}
	if got, err := l.Attempts(t.Context(), parent); err != nil || len(got) != 0 {
		t.Fatalf("attempts for the parent = %+v, %v, want none", got, err)
	}
}

// TestBDDeferIgnoresTheLocalZone pins that a wake time is an instant: neither
// the zone it is expressed in nor bd's own TZ may shift it.
func TestBDDeferIgnoresTheLocalZone(t *testing.T) {
	const tz = "America/New_York"
	t.Setenv("TZ", tz)
	zone, err := time.LoadLocation(tz)
	if err != nil {
		t.Skip(err)
	}
	l := newLocal(t, "lambe@test")
	later, past := mkIssue(t, l, "later"), mkIssue(t, l, "past")
	now := time.Now().In(zone)
	for id, until := range map[string]time.Time{later: now.Add(time.Hour), past: now.Add(-time.Minute)} {
		if err := l.Defer(t.Context(), id, until, "--limit reached"); err != nil {
			t.Fatal(err)
		}
	}
	ready, err := l.Dispatchable(t.Context(), DispatchQuery{Statuses: []Status{StatusReady}})
	if err != nil || len(ready) != 1 || ready[0].ID != past {
		t.Fatalf("ready = %+v, %v, want only %s", ready, err, past)
	}
}
