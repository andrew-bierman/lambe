package tracker_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// pacedBoard is a fake project whose every board read appears to take cost.
type pacedBoard struct {
	*tracker.GitHubProject
	t     *testing.T
	state string
	idle  time.Duration
}

func newPacedBoard(t *testing.T, cost time.Duration) *pacedBoard {
	t.Helper()
	state := fakeGHStateFile(t, fakeGHState{Items: []fakeGHItem{
		{Repo: fakeLambeRepo, Number: 206, Title: "Ready task", Labels: []string{"backend"}, Status: "Todo"},
	}})
	b := &pacedBoard{GitHubProject: newFakeGitHubProject(t, writeFakeGHWrapper(t, state), "lambe@host-a"), t: t, state: state}
	start := time.Now()
	tracker.SetReadClock(b.GitHubProject, func() time.Time {
		return start.Add(b.idle + time.Duration(b.reads())*cost)
	})
	return b
}

func (b *pacedBoard) reads() int { return countFakeCalls(b.t, b.state, "api graphql") }

func (b *pacedBoard) edit(change func(*fakeGHState)) {
	b.t.Helper()
	state := readFakeState(b.t, b.state)
	change(&state)
	if err := saveFakeState(b.state, &state); err != nil {
		b.t.Fatal(err)
	}
}

// poll runs one regular tick's dispatch read in a scope of its own.
func (b *pacedBoard) poll() ([]tracker.Issue, error) {
	ctx, release := tracker.WithPollingSnapshotScope(b.t.Context())
	defer release()
	return b.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}})
}

func (b *pacedBoard) wantPoll(ready, reads int) {
	b.t.Helper()
	issues, err := b.poll()
	if err != nil || len(issues) != ready {
		b.t.Fatalf("poll = %v, %v; want %d ready", dispIDs(issues), err, ready)
	}
	if got := b.reads(); got != reads {
		b.t.Fatalf("board reads = %d, want %d", got, reads)
	}
}

func TestGitHubProjectPollsReuseSlowBoardRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		cost, reuse time.Duration
	}{
		{"quick read is repeated", time.Second, 0},
		{"slow read serves three times its duration", 20 * time.Second, time.Minute},
		{"reuse is capped", 5 * time.Minute, 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := newPacedBoard(t, tc.cost)
			b.wantPoll(1, 1)
			if tc.reuse > 0 {
				b.idle += tc.reuse - time.Second
				b.wantPoll(1, 1)
				b.idle += time.Second
			}
			b.wantPoll(1, 2)
		})
	}
}

func TestGitHubProjectReuseIsLimitedToPolls(t *testing.T) {
	t.Parallel()
	byID := tracker.DispatchQuery{IDs: []string{fakeIssue206}, IncludeClosed: true}
	closed := func(s *fakeGHState) { s.Items[0].State = "CLOSED" }

	t.Run("lookup by ID in a polling scope reads live", func(t *testing.T) {
		t.Parallel()
		b := newPacedBoard(t, 20*time.Second)
		b.wantPoll(1, 1)
		b.edit(closed)
		ctx, release := tracker.WithPollingSnapshotScope(t.Context())
		defer release()
		// A poll earlier in the same pass must not lend it the old board.
		if _, err := b.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}}); err != nil {
			t.Fatal(err)
		}
		issues, err := b.Dispatchable(ctx, byID)
		if err != nil || len(issues) != 1 || issues[0].Status != tracker.StatusClosed {
			t.Fatalf("lookup = %+v, %v; want the closed issue", issues, err)
		}
		if got := b.reads(); got != 2 {
			t.Fatalf("board reads = %d, want 2", got)
		}
		// Later polls see what the lookup read.
		b.wantPoll(0, 2)
	})

	t.Run("requested cycle reads live", func(t *testing.T) {
		t.Parallel()
		b := newPacedBoard(t, 20*time.Second)
		b.wantPoll(1, 1)
		b.edit(closed)
		ctx, release := tracker.WithReadSnapshotScope(t.Context())
		defer release()
		issues, err := b.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}})
		if err != nil || len(issues) != 0 {
			t.Fatalf("read = %v, %v; want no ready issue", dispIDs(issues), err)
		}
	})

	t.Run("claim reads live and ends the reuse", func(t *testing.T) {
		t.Parallel()
		b := newPacedBoard(t, 20*time.Second)
		b.wantPoll(1, 1)
		if _, err := b.Claim(t.Context(), fakeIssue206); err != nil {
			t.Fatal(err)
		}
		b.wantPoll(0, 3)
	})

	t.Run("lost claim is not offered again", func(t *testing.T) {
		t.Parallel()
		b := newPacedBoard(t, 20*time.Second)
		b.wantPoll(1, 1)
		b.edit(closed)
		if _, err := b.Claim(t.Context(), fakeIssue206); !errors.Is(err, tracker.ErrLostRace) {
			t.Fatalf("Claim = %v, want ErrLostRace", err)
		}
		b.wantPoll(0, 2)
	})
}

func TestGitHubProjectPollsPauseWhileRateLimited(t *testing.T) {
	t.Parallel()
	b := newPacedBoard(t, 0)
	b.edit(func(s *fakeGHState) { s.RateLimited = true })
	wantLimited := func(reads int) {
		t.Helper()
		if _, err := b.poll(); !errors.Is(err, tracker.ErrRateLimited) {
			t.Fatalf("poll = %v, want ErrRateLimited", err)
		}
		if got := b.reads(); got != reads {
			t.Fatalf("board reads = %d, want %d", got, reads)
		}
	}
	wantLimited(1)
	if got := countFakeCalls(t, b.state, "project"); got != 0 {
		t.Fatalf("fallback calls = %d, want none on an exhausted quota", got)
	}
	wantLimited(1)
	b.idle += time.Minute
	wantLimited(2) // refused again: the pause doubles
	b.idle += time.Minute
	wantLimited(2)

	// A read that may not wait still goes out, and its success ends the pause.
	b.edit(func(s *fakeGHState) { s.RateLimited = false })
	if err := b.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	b.wantPoll(1, 4)
}

func TestGitHubProjectLargeBoardReadsKnownItemsAlone(t *testing.T) {
	t.Parallel()
	b := newPacedBoard(t, 0)
	tracker.SetTargetedFrom(b.GitHubProject, 1)
	// Every query costs 20s, so the board read is reusable.
	start := time.Now()
	tracker.SetReadClock(b.GitHubProject, func() time.Time {
		return start.Add(time.Duration(b.reads()) * 20 * time.Second)
	})
	whole := func() (n int) {
		for _, call := range readFakeState(t, b.state).Calls {
			if strings.HasPrefix(call, "api graphql") && !strings.Contains(call, "ids[]=") {
				n++
			}
		}
		return n
	}

	b.wantPoll(1, 1)
	if _, err := b.Claim(t.Context(), fakeIssue206); err != nil {
		t.Fatal(err)
	}
	if err := b.Heartbeat(t.Context(), fakeIssue206); err != nil {
		t.Fatal(err)
	}
	issues, err := b.poll()
	if err != nil || len(issues) != 0 {
		t.Fatalf("poll = %v, %v; want the claimed issue gone", dispIDs(issues), err)
	}
	b.edit(func(s *fakeGHState) { s.Items[0].State = "CLOSED" })
	issues, err = b.Dispatchable(t.Context(), tracker.DispatchQuery{IDs: []string{fakeIssue206}, IncludeClosed: true})
	if err != nil || len(issues) != 1 || issues[0].Status != tracker.StatusClosed {
		t.Fatalf("lookup = %+v, %v; want the closed issue", issues, err)
	}
	if got := whole(); got != 1 {
		t.Fatalf("whole-board reads = %d, want 1", got)
	}
}
