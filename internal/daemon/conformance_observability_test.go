// SPDX-License-Identifier: GPL-3.0-or-later

package daemon

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

// TestConformance17_6TokenAggregation drives usage reports through the runner
// and reads the aggregate back from the state source, as the API does.
func TestConformance17_6TokenAggregation(t *testing.T) {
	t.Parallel()
	type report struct {
		issue, thread        string
		input, output, total int64
	}
	type totals struct{ input, output, total int64 }
	for _, tc := range []struct {
		name    string
		harness string
		reports []report
		want    totals
	}{
		{"repeated cumulative updates count once", "codex-app-server", []report{
			{"a", "t1", 100, 20, 120}, {"a", "t1", 100, 20, 120}, {"a", "t1", 250, 50, 300},
		}, totals{250, 50, 300}},
		{"interleaved conversations add up", "codex-app-server", []report{
			{"a", "t1", 100, 20, 120}, {"b", "t2", 10, 5, 15}, {"a", "t1", 150, 30, 180}, {"b", "t2", 40, 10, 50},
		}, totals{190, 40, 230}},
		{"a resumed conversation continues its count", "codex-app-server", []report{
			{"a", "t1", 100, 20, 120}, {"b", "t1", 130, 30, 160},
		}, totals{130, 30, 160}},
		{"a restarted counter keeps what was spent", "codex-app-server", []report{
			{"a", "t1", 100, 20, 120}, {"a", "t1", 30, 10, 40}, {"a", "t1", 60, 20, 80},
		}, totals{160, 40, 200}},
		{"agy counts per process", "agy", []report{
			{"a", "t1", 100, 20, 120}, {"b", "t1", 130, 30, 160},
		}, totals{230, 50, 280}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			next := 0
			r, _ := newTestRunner(t, func(d *fakeDriver, _ string) harness.Outcome {
				u := tc.reports[next]
				d.emit(harness.TokenUsageEvent{Stats: harness.SessionStats{SessionID: u.thread, InputTokens: u.input, OutputTokens: u.output, TotalTokens: u.total}})
				d.emit(harness.MessageCompletedEvent{Role: "assistant", Text: "done"})
				return harness.Outcome{Kind: harness.OutcomeSettled}
			})
			r.name, r.cfg = tc.harness, &config.Config{Harness: tc.harness}
			factory := r.factory
			r.factory = func(req symphony.TurnRequest) (harness.Driver, error) {
				drv, err := factory(req)
				drv.(*fakeDriver).sessionID = tc.reports[next].thread
				return drv, err
			}
			registry := NewRunRegistry(nil, nil)
			r.live = newLiveView(filepath.Join(t.TempDir(), "live.json"), nil)
			r.live.registry = registry
			for next = range tc.reports {
				if _, err := r.RunTurn(t.Context(), turnReq(tc.reports[next].issue)); err != nil {
					t.Fatal(err)
				}
			}
			got := NewStateSource(registry, nil, nil).Snapshot().Totals
			if got == nil || (totals{got.InputTokens, got.OutputTokens, got.TotalTokens}) != tc.want {
				t.Fatalf("totals = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestConformance13_5RuntimeAndRateLimits checks that runtime includes the
// open turn, survives its end, and that the newest rate-limit payload wins.
func TestConformance13_5RuntimeAndRateLimits(t *testing.T) {
	t.Parallel()
	registry := NewRunRegistry(nil, nil)
	src := NewStateSource(registry, nil, nil)
	if snap := src.Snapshot(); snap.RateLimits != nil || snap.Totals == nil || *snap.Totals != (httpstate.UsageTotals{}) {
		t.Fatalf("totals before any agent = %+v, limits = %+v", snap.Totals, snap.RateLimits)
	}
	var during httpstate.Snapshot
	resets := time.Unix(1_900_000_000, 0).UTC()
	r, _ := newTestRunner(t, func(d *fakeDriver, _ string) harness.Outcome {
		for _, used := range []int{40, 55} {
			d.emit(harness.RateLimitsEvent{Snapshot: harness.RateLimitSnapshot{ID: "codex", Primary: &harness.RateLimitWindow{UsedPercent: used, Duration: time.Hour, ResetsAt: resets}}})
		}
		during = src.Snapshot()
		return harness.Outcome{Kind: harness.OutcomeSettled}
	})
	r.live = newLiveView(filepath.Join(t.TempDir(), "live.json"), nil)
	r.live.registry = registry
	if _, err := r.RunTurn(t.Context(), turnReq("a")); err != nil {
		t.Fatal(err)
	}
	after := src.Snapshot()
	if during.Totals.Running <= 0 {
		t.Error("runtime omits the turn in progress")
	}
	if after.Totals.Running < during.Totals.Running {
		t.Errorf("runtime fell from %v to %v when the turn ended", during.Totals.Running, after.Totals.Running)
	}
	if again := src.Snapshot(); again.Totals.Running != after.Totals.Running {
		t.Errorf("runtime grows with no turn open: %v then %v", after.Totals.Running, again.Totals.Running)
	}
	want := httpstate.RateLimitWindow{UsedPercent: 55, Duration: time.Hour, ResetsAt: resets}
	if l := after.RateLimits; l == nil || l.ID != "codex" || l.Primary == nil || *l.Primary != want || l.Secondary != nil {
		t.Errorf("rate limits = %+v, want the latest payload %+v", l, want)
	}
}

// TestConformance13_7IssueLookupByIdentifier covers GET
// /api/v1/<issue_identifier> for a tracker whose display identifiers differ
// from its opaque ids and are not necessarily unique.
func TestConformance13_7IssueLookupByIdentifier(t *testing.T) {
	t.Parallel()
	registry := NewRunRegistry(nil, nil)
	view := newLiveView(filepath.Join(t.TempDir(), "live.json"), nil)
	view.registry = registry
	for _, p := range []symphony.Progress{
		{IssueID: "id-1", Identifier: "MT-1", Phase: "running"},
		{IssueID: "id-2", Identifier: "MT-1", Phase: "stopped: closed externally"},
		{IssueID: "id-3", Identifier: "MT-3", Phase: "stopped: closed externally"},
		{IssueID: "id-4", Identifier: "MT-3", Phase: "stopped: closed externally"},
		{IssueID: "plain", Phase: "running"},
		{IssueID: "MT-5", Phase: "stopped: closed externally"},
		{IssueID: "id-5", Identifier: "MT-5", Phase: "running"},
	} {
		view.progress(p)
	}
	src := NewStateSource(registry, nil, nil)
	for _, tc := range []struct{ name, ask, want string }{
		{"opaque id", "id-2", "id-2"},
		{"shared identifier prefers the live run", "MT-1", "id-1"},
		{"shared identifier falls back to the latest run", "MT-3", "id-4"},
		{"an exact id beats another run's identifier", "MT-5", "MT-5"},
		{"no identifier", "plain", "plain"},
		{"unknown", "MT-9", ""},
		{"empty never matches a run without an identifier", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := src.Issue(tc.ask)
			if ok != (tc.want != "") || got.ID != tc.want {
				t.Errorf("Issue(%q) = %q, %t; want %q", tc.ask, got.ID, ok, tc.want)
			}
		})
	}
}
