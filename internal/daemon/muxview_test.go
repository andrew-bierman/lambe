package daemon

import (
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

func TestMuxViewIncrementalCombineReusesUnchangedStores(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	makeStore := func(name string, runs, history []LiveRun) *muxStore {
		live := newLiveView(filepath.Join(dir, name+".json"), nil)
		live.mu.Lock()
		live.snapshot.Runs = runs
		live.snapshot.History = history
		live.mu.Unlock()
		return &muxStore{
			name:     name,
			lockName: name + ".lock",
			cfg:      &config.Config{Store: name, Trackers: []config.Tracker{{Name: name, Path: filepath.Join(dir, name)}}},
			live:     live,
		}
	}

	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	s1 := makeStore("alpha",
		[]LiveRun{
			{Progress: symphony.Progress{IssueID: "1", Phase: "running"}, UpdatedAt: t0},
			{Progress: symphony.Progress{IssueID: "2", Phase: "stopped: gate green"}, UpdatedAt: t0.Add(-time.Minute)},
		},
		[]LiveRun{
			{Progress: symphony.Progress{IssueID: "0", Phase: "stopped: gate green"}, UpdatedAt: t0.Add(-2 * time.Minute)},
		},
	)
	s2 := makeStore("beta",
		[]LiveRun{
			{Progress: symphony.Progress{IssueID: "9", Phase: "gating"}, UpdatedAt: t0.Add(-10 * time.Second)},
		},
		nil,
	)

	v := newMuxView(filepath.Join(dir, "combined.json"), []*muxStore{s1, s2}, slog.New(slog.DiscardHandler))
	v.changed(s1)
	v.changed(s2)

	snap1 := v.combine(t0)
	if len(snap1.Runs) != 3 || len(snap1.History) != 1 || len(snap1.Stores) != 2 {
		t.Fatalf("initial combine: runs=%d history=%d stores=%d", len(snap1.Runs), len(snap1.History), len(snap1.Stores))
	}
	if snap1.Runs[0].IssueID != "alpha/1" || snap1.Runs[1].IssueID != "beta/9" || snap1.Runs[2].IssueID != "alpha/2" {
		t.Fatalf("unexpected initial run order: %+v", snap1.Runs)
	}
	if snap1.Stores[0].Active != 1 || snap1.Stores[1].Active != 1 {
		t.Fatalf("active counts = %d/%d, want 1/1", snap1.Stores[0].Active, snap1.Stores[1].Active)
	}

	// Heartbeat tick with no dirty stores must keep merged runs intact while
	// advancing UpdatedAt and TickAt.
	t1 := t0.Add(5 * time.Second)
	v.tick(t1)
	snap2 := v.combine(t1)
	if !snap2.UpdatedAt.Equal(t1) || !snap2.TickAt.Equal(t1) {
		t.Fatalf("heartbeat timestamps not updated: updated=%v tick=%v", snap2.UpdatedAt, snap2.TickAt)
	}
	if len(snap2.Runs) != 3 || snap2.Runs[0].IssueID != "alpha/1" || snap2.Runs[1].IssueID != "beta/9" {
		t.Fatalf("heartbeat combine altered runs: %+v", snap2.Runs)
	}

	// Marking only beta dirty updates beta's runs while keeping alpha's cached runs.
	s2.live.mu.Lock()
	s2.live.snapshot.Runs = []LiveRun{
		{Progress: symphony.Progress{IssueID: "9", Phase: "stopped: gate green"}, UpdatedAt: t1},
	}
	s2.live.mu.Unlock()
	v.changed(s2)

	t2 := t1.Add(5 * time.Second)
	snap3 := v.combine(t2)
	if len(snap3.Runs) != 3 {
		t.Fatalf("runs after beta update = %d, want 3", len(snap3.Runs))
	}
	// Active run alpha/1 first, then finished runs sorted newest first (beta/9 then alpha/2).
	if snap3.Runs[0].IssueID != "alpha/1" || snap3.Runs[1].IssueID != "beta/9" || snap3.Runs[2].IssueID != "alpha/2" {
		t.Fatalf("unexpected run order after dirty update: %+v", snap3.Runs)
	}
	if snap3.Stores[0].Active != 1 || snap3.Stores[1].Active != 0 {
		t.Fatalf("active counts after beta finished = %d/%d, want 1/0", snap3.Stores[0].Active, snap3.Stores[1].Active)
	}
}
