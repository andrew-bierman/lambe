package daemon

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

type testSymphonyReader struct {
	byState func(context.Context, []string) ([]tracker.SymphonyIssue, error)
	byID    func(context.Context, []string) ([]tracker.SymphonyIssue, error)
}

func (r testSymphonyReader) FetchIssuesByStates(ctx context.Context, states []string) ([]tracker.SymphonyIssue, error) {
	return r.byState(ctx, states)
}

func (r testSymphonyReader) FetchIssuesByIDs(ctx context.Context, ids []string) ([]tracker.SymphonyIssue, error) {
	return r.byID(ctx, ids)
}

func TestSymphonyTrackerForwardsReadsAndKeepsBookkeepingLocal(t *testing.T) {
	t.Parallel()
	const id = "opaque-1"
	const actor = "lambe-local"
	visible := tracker.SymphonyIssue{
		ID: id, Identifier: "TASK-9", Title: "Example", State: "In Review", Dispatchable: true,
	}
	reader := testSymphonyReader{
		byState: func(_ context.Context, states []string) ([]tracker.SymphonyIssue, error) {
			if !slices.Equal(states, []string{"In Review"}) {
				t.Fatalf("native state read = %v", states)
			}
			return []tracker.SymphonyIssue{visible}, nil
		},
		byID: func(_ context.Context, ids []string) ([]tracker.SymphonyIssue, error) {
			if !slices.Equal(ids, []string{id}) {
				t.Fatalf("native ID read = %v", ids)
			}
			return []tracker.SymphonyIssue{visible}, nil
		},
	}
	store := NewSymphonyTracker(reader, actor)
	ctx := t.Context()
	stateQuery := tracker.DispatchQuery{Statuses: []tracker.Status{"In Review"}, Unlimited: true}
	if rows, err := store.Dispatchable(ctx, tracker.DispatchQuery{}); len(rows) != 0 || err != nil {
		t.Fatalf("empty query = %+v, %v", rows, err)
	}
	if issue, err := store.Claim(ctx, id); err != nil || issue.Assignee != actor ||
		issue.Status != tracker.StatusInProgress || issue.State != "In Review" || !issue.Dispatchable {
		t.Fatalf("claim = %+v, %v", issue, err)
	}
	if err := store.Heartbeat(ctx, id); err != nil {
		t.Fatal(err)
	}
	visible.Dispatchable = false
	idQuery := tracker.DispatchQuery{IDs: []string{id}, IncludeClosed: true, Unlimited: true}
	if rows, err := store.Dispatchable(ctx, idQuery); err != nil || len(rows) != 1 ||
		rows[0].Dispatchable || rows[0].Assignee != actor || rows[0].State != "In Review" {
		t.Fatalf("full ID refresh = %+v, %v", rows, err)
	}
	visible.Dispatchable = true
	for _, a := range []tracker.Attempt{
		{SessionID: id, Number: 2},
		{SessionID: id, Number: 1},
		{SessionID: id, Number: 2, PGID: 5, ProcessIdentity: "ident-5"},
		{SessionID: id, Number: 2},
	} {
		if err := store.PutAttempt(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := store.Attempts(ctx, id); err != nil || len(got) != 2 || got[0].Number != 1 ||
		got[1].Number != 2 || got[1].PGID != 5 || got[1].ProcessIdentity != "ident-5" {
		t.Fatalf("local attempts = %+v, %v", got, err)
	}
	if err := store.Defer(ctx, id, time.Now().Add(time.Hour), "pause"); err != nil {
		t.Fatal(err)
	}
	if rows, err := store.Dispatchable(ctx, stateQuery); err != nil || len(rows) != 0 {
		t.Fatalf("deferred issue leaked into state read: %+v, %v", rows, err)
	}
	if rows, err := store.Dispatchable(ctx, idQuery); err != nil || len(rows) != 1 ||
		!rows[0].Dispatchable || rows[0].Assignee != "" || rows[0].State != "In Review" {
		t.Fatalf("deferred local issue hid provider snapshot: %+v, %v", rows, err)
	}
	if _, err := store.Claim(ctx, id); !errors.Is(err, tracker.ErrLostRace) {
		t.Fatalf("claim during local defer = %v, want ErrLostRace", err)
	}
	if err := store.Heartbeat(ctx, id); !errors.Is(err, tracker.ErrNotOwner) {
		t.Fatalf("heartbeat of released claim = %v", err)
	}
}

func TestSymphonyTrackerClaimIsExclusiveAndDoesNotWriteProvider(t *testing.T) {
	t.Parallel()
	const id = "opaque-1"
	reader := testSymphonyReader{
		byID: func(context.Context, []string) ([]tracker.SymphonyIssue, error) {
			return []tracker.SymphonyIssue{{ID: id, Identifier: "TASK-1", Title: "Example", State: "Todo", Dispatchable: true}}, nil
		},
	}
	store := NewSymphonyTracker(reader, "lambe-local")
	const contenders = 12
	outcomes := make(chan error, contenders)
	var pending sync.WaitGroup
	ctx := t.Context()
	for range contenders {
		pending.Go(func() {
			_, err := store.Claim(ctx, id)
			outcomes <- err
		})
	}
	pending.Wait()
	close(outcomes)
	accepted := 0
	for err := range outcomes {
		if err == nil {
			accepted++
		} else if !errors.Is(err, tracker.ErrLostRace) {
			t.Errorf("claim failed with %v", err)
		}
	}
	if accepted != 1 {
		t.Fatalf("%d claims succeeded, want one", accepted)
	}
	if err := store.Release(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Claim(ctx, id); err != nil {
		t.Fatalf("claim after release: %v", err)
	}
	if err := store.Defer(ctx, id, time.Now().Add(-time.Hour), "already due"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Claim(ctx, id); err != nil {
		t.Fatalf("claim after defer becomes due: %v", err)
	}
}
