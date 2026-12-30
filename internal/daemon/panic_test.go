package daemon

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// panickingTracker panics when it beats the issue "bad" or reclaims.
type panickingTracker struct {
	*fakeTracker
	reclaims chan struct{}
}

func (p *panickingTracker) Heartbeat(ctx context.Context, id string) error {
	if id == "bad" {
		panic("heartbeat bug")
	}
	return p.fakeTracker.Heartbeat(ctx, id)
}

func (p *panickingTracker) Reclaim(ctx context.Context, _ time.Duration, _ []string) error {
	select {
	case p.reclaims <- struct{}{}:
	case <-ctx.Done():
	}
	panic("reclaim bug")
}

func TestPanickingHeartbeatKeepsOtherLeases(t *testing.T) {
	t.Parallel()
	tr := &panickingTracker{fakeTracker: newFakeTracker()}
	for _, id := range []string{"bad", "good"} {
		tr.issues[id] = tracker.Issue{ID: id, Status: "in_progress", Assignee: "lambe@test"}
	}
	for range 2 {
		beatRound(t.Context(), tr, "lambe@test", nil, nil, slog.New(slog.DiscardHandler), time.Minute)
	}
	if beats := tr.heartbeatLog(); !slices.Equal(beats, []string{"good", "good"}) {
		t.Errorf("heartbeats = %v, want the other claim beaten each round", beats)
	}
}

func TestReclaimLoopSurvivesPanics(t *testing.T) {
	t.Parallel()
	tr := &panickingTracker{fakeTracker: newFakeTracker(), reclaims: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ReclaimLoop(ctx, tr, time.Millisecond, time.Minute, slog.New(slog.DiscardHandler))
	}()
	for range 2 {
		select {
		case <-tr.reclaims:
		case <-time.After(5 * time.Second):
			t.Fatal("reclaim stopped after a panic")
		}
	}
	cancel()
	<-done
}
