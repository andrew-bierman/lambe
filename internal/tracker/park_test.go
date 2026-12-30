package tracker_test

import (
	"errors"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

func TestGitHubProjectParkAndUnpark(t *testing.T) {
	t.Parallel()
	state := fakeGHStateFile(t, fakeGHState{Items: []fakeGHItem{
		{Repo: fakeLambeRepo, Number: 1, Title: "work", Status: "Todo", Labels: []string{"lambe:repo"}},
	}})
	p := newFakeGitHubProject(t, writeFakeGHWrapper(t, state), "lambe@a")
	ctx, id := t.Context(), fakeLambeRepo+"#1"
	status := func() tracker.Status {
		t.Helper()
		got, err := p.IssueStatus(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if _, err := p.Claim(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := p.Park(ctx, id, "wrong branch", "r1"); err != nil {
		t.Fatal(err)
	}
	// The loop gives up a parked session by releasing it; that must not reopen.
	if err := p.Release(ctx, id); !errors.Is(err, tracker.ErrNotOwner) {
		t.Fatalf("release after park = %v, want ErrNotOwner", err)
	}
	if got := status(); got != tracker.StatusNeedsHuman {
		t.Fatalf("status = %s", got)
	}
	if ok, err := p.HasActionReceipt(ctx, id, "r1"); err != nil || !ok {
		t.Fatalf("receipt = %v, %v", ok, err)
	}
	if err := p.Park(ctx, id, "wrong branch", "r1"); err != nil {
		t.Fatalf("repeated park: %v", err)
	}
	if err := p.Park(ctx, id, "again", "r2"); !errors.Is(err, tracker.ErrLostRace) {
		t.Fatalf("park of a parked issue = %v", err)
	}
	if err := p.Unpark(ctx, id, "r3"); err != nil {
		t.Fatal(err)
	}
	if got := status(); got != tracker.StatusOpen {
		t.Fatalf("status after unpark = %s", got)
	}
	if _, err := p.Claim(ctx, id); err != nil {
		t.Fatalf("claim after unpark: %v", err)
	}
	// A resend after the issue was claimed again changes nothing.
	if err := p.Unpark(ctx, id, "r3"); err != nil || status() != tracker.StatusInProgress {
		t.Fatalf("resent unpark = %v, status %s", err, status())
	}
	// Nor after that run was deferred, which leaves no owner behind.
	if err := p.Defer(ctx, id, time.Now().Add(time.Hour), "limit"); err != nil {
		t.Fatal(err)
	}
	if err := p.Unpark(ctx, id, "r3"); err != nil || status() != tracker.StatusDeferred {
		t.Fatalf("resent unpark after a defer = %v, status %s", err, status())
	}
}
