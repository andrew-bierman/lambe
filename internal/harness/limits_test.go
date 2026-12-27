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
		{"local disk quota ignored", "write /workspace/out: disk quota exceeded", false, time.Time{}},
		{"normal error ignored", "command exited with status 1", false, time.Time{}},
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
