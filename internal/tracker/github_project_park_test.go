package tracker_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// A board without a Needs Human option parks in Blocked, and one with neither
// refuses before writing anything.
func TestGitHubParkStatus(t *testing.T) {
	t.Parallel()
	items := []fakeGHItem{{Repo: fakeLambeRepo, Number: 206, Title: "Tracker", Body: "Build it.", Status: "Todo"}}
	ctx := t.Context()

	path := fakeGHStateFile(t, fakeGHState{Items: slices.Clone(items)})
	p := newFakeGitHubProject(t, writeFakeGHWrapper(t, path), "lambe@test")
	if err := p.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if status, err := p.ParkStatus(); err != nil || status != "Blocked" {
		t.Fatalf("ParkStatus = %q, %v; want Blocked", status, err)
	}

	options := slices.DeleteFunc(defaultFakeOptions(), func(o fakeGHOption) bool { return o.Name == "Blocked" })
	path = fakeGHStateFile(t, fakeGHState{Items: slices.Clone(items), Options: options})
	p = newFakeGitHubProject(t, writeFakeGHWrapper(t, path), "lambe@test")
	if err := p.Park(ctx, fakeIssue206, "stop", "r1"); !errors.Is(err, tracker.ErrNoParkStatus) {
		t.Fatalf("Park = %v, want ErrNoParkStatus", err)
	}
	if got := readFakeState(t, path).Items[0]; got.Body != "Build it." || len(got.Labels) != 0 || got.Status != "Todo" || len(got.Comments) != 0 {
		t.Fatalf("refused park wrote: %+v", got)
	}
}
