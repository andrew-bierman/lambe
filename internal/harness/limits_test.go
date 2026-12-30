// SPDX-License-Identifier: GPL-3.0-or-later

package harness_test

import (
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
)

func TestClassifyLimitText(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name      string
		text      string
		wantMatch bool
		wantWake  time.Time
	}{
		{"claude rate_limit_error", "rate_limit_error: retry after 30s", true, now.Add(30 * time.Second)},
		{"openai rate_limit_exceeded", `{"error":{"code":"rate_limit_exceeded"}}`, true, time.Time{}},
		{"openai insufficient_quota", "insufficient_quota: you exceeded your current quota", true, time.Time{}},
		{"http 429 too many requests", "HTTP 429 Too Many Requests; retry-after: 2m", true, now.Add(2 * time.Minute)},
		{"google resource exhausted", "RESOURCE_EXHAUSTED: daily quota reached", true, time.Time{}},
		{"timestamp reset", "usage limit reached, resets at 2026-06-01T13:00:00Z", true, now.Add(time.Hour)},
		{"hit your limit", "You've reached your weekly usage limit", true, time.Time{}},
		{"spend cap", "Monthly SPEND CAP exceeded", true, time.Time{}},
		{"prepaid credits", "Out of AI credits; add prepaid credits", true, time.Time{}},
		{"overloaded error", "API returned overloaded_error", true, time.Time{}},
		{"model capacity", "Model is at capacity; try again in 1h 15m", true, now.Add(75 * time.Minute)},
		{"unix pipe reset", "Usage limit reached|1780318800", true, time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)},
		{"unicode fold request limit", "too many reque\u017fts", true, time.Time{}},
		{"local disk quota ignored", "write /workspace/out: disk quota exceeded", false, time.Time{}},
		{"normal error ignored", "command exited with status 1", false, time.Time{}},
		{"empty text ignored", "", false, time.Time{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := harness.ClassifyLimitText(tt.text, now)
			if (got != nil) != tt.wantMatch {
				t.Fatalf("ClassifyLimitText(%q) = %+v, wantMatch=%v", tt.text, got, tt.wantMatch)
			}
			if got != nil && !got.WakeAt.Equal(tt.wantWake) {
				t.Fatalf("WakeAt = %v, want %v", got.WakeAt, tt.wantWake)
			}
		})
	}
}
