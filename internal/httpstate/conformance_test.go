// SPDX-License-Identifier: GPL-3.0-or-later

package httpstate

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

// TestConformance13_7SnapshotUsage pins the spec's names for the aggregate
// token, runtime and rate-limit fields, and their absence when unknown.
func TestConformance13_7SnapshotUsage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		snap Snapshot
		want map[string]any
	}{
		{"unknown stays absent", Snapshot{}, map[string]any{}},
		{
			"totals and limits",
			Snapshot{
				Totals: &UsageTotals{InputTokens: 5000, OutputTokens: 2400, TotalTokens: 7400, Running: 1834200 * time.Millisecond},
				RateLimits: &RateLimits{
					ID: "codex", ReachedType: "rate_limit_reached",
					Primary: &RateLimitWindow{UsedPercent: 100, Duration: 5 * time.Hour, ResetsAt: time.Unix(1_900_000_000, 0)},
				},
			},
			map[string]any{
				"codex_totals": map[string]any{"input_tokens": 5000.0, "output_tokens": 2400.0, "total_tokens": 7400.0, "seconds_running": 1834.2},
				"rate_limits": map[string]any{
					"id": "codex", "reached_type": "rate_limit_reached",
					"primary": map[string]any{"used_percent": 100.0, "window_seconds": 18000.0, "resets_at": "2030-03-17T17:46:40Z"},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			handlerFor(&fakeSource{snapshot: tc.snap}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/state", nil))
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			got := map[string]any{}
			for _, key := range []string{"codex_totals", "rate_limits"} {
				if v, ok := body[key]; ok {
					got[key] = v
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("usage fields = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestConformance13_7IssueIdentifier checks that a lookup by display
// identifier reports the issue it resolved to, for an identifier that needs
// escaping in the path.
func TestConformance13_7IssueIdentifier(t *testing.T) {
	t.Parallel()
	src := &fakeSource{issueID: "TEAM/7", issueOK: true, issue: IssueState{ID: "item-7", Identifier: "TEAM/7", State: "running"}}
	rec := httptest.NewRecorder()
	handlerFor(src).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/TEAM%2F7", nil))
	var got IssueResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || got.Issue != "item-7" || got.Identifier != "TEAM/7" {
		t.Fatalf("GET by identifier = %d %+v", rec.Code, got)
	}
}
