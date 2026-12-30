package tracker

import (
	"errors"
	"testing"
)

func TestLocalParkAndUnpark(t *testing.T) {
	t.Parallel()
	l := newLocal(t, "lambe@a")
	ctx := t.Context()
	issue, err := l.EnsureIssue(ctx, "park", IssueSpec{Title: "work", Priority: 2, Metadata: map[string]string{metaGateErrors: "3"}})
	if err != nil {
		t.Fatal(err)
	}
	id := issue.ID
	if _, err := l.Claim(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := l.Park(ctx, id, "wrong branch", "r1"); err != nil {
		t.Fatal(err)
	}
	// Neither the release of a stopped session nor a late deferral may undo it.
	if err := l.Release(ctx, id); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("release after park = %v, want ErrNotOwner", err)
	}
	if err := l.Defer(ctx, id, timeNow().Add(1e12), "limit"); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("defer after park = %v, want ErrNotOwner", err)
	}
	parked, err := l.show(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	// Without the needs-human custom status the park falls back to blocked.
	if !Unparkable(parked) || !ParkedByLambe(parked) {
		t.Fatalf("parked = %+v", parked)
	}
	if err := l.Park(ctx, id, "wrong branch", "r1"); err != nil {
		t.Fatalf("repeated park: %v", err)
	}
	if err := l.Unpark(ctx, id, "r2"); err != nil {
		t.Fatal(err)
	}
	open, err := l.show(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if open.Status != StatusOpen || open.Assignee != "" || open.Metadata[metaNeedsHumanReason] != "" || open.Metadata[metaGateErrors] != "" {
		t.Fatalf("unparked = %+v", open)
	}
	if err := l.Unpark(ctx, id, "r3"); !errors.Is(err, ErrLostRace) {
		t.Fatalf("unpark of an open issue = %v", err)
	}
}
