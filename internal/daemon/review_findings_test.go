package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

func TestBuildReportParsesReviewFindings(t *testing.T) {
	t.Parallel()
	tr := newFakeTracker()
	updated := time.Now().Add(-10 * time.Minute).UTC().Truncate(time.Second)
	stored := []gate.Finding{{
		Severity:   "high",
		File:       "internal/foo.go",
		Line:       42,
		Message:    "shared map is read without the lock",
		Suggestion: "guard reads with mu",
	}}
	tr.issues["review-parked"] = tracker.Issue{
		ID:        "review-parked",
		Status:    gate.StatusNeedsHuman,
		UpdatedAt: updated,
		Metadata: map[string]string{
			gate.MetaNeedsHumanReason: "review failed 3 consecutive cycles (max_cycles=3)",
			gate.MetaLastGateOutput:   "[high] internal/foo.go:42: shared map is read without the lock",
			gate.MetaReviewFindings:   gate.EncodeReviewFindings(stored),
		},
	}
	tr.issues["other-parked"] = tracker.Issue{
		ID:        "other-parked",
		Status:    gate.StatusNeedsHuman,
		UpdatedAt: updated,
		Metadata:  map[string]string{gate.MetaNeedsHumanReason: "attempt cap 8 reached"},
	}

	rep, err := BuildReport(context.Background(), tr, nil, nil)
	if err != nil {
		t.Fatalf("build report: %v", err)
	}
	byID := map[string]NeedsHumanItem{}
	for _, item := range rep.NeedsHuman {
		byID[item.Issue] = item
	}
	review, ok := byID["review-parked"]
	if !ok {
		t.Fatalf("review item missing: %+v", rep.NeedsHuman)
	}
	if len(review.Findings) != 1 {
		t.Fatalf("review findings = %+v, want 1", review.Findings)
	}
	if review.Findings[0] != stored[0] {
		t.Errorf("review finding = %+v, want %+v", review.Findings[0], stored[0])
	}
	other, ok := byID["other-parked"]
	if !ok {
		t.Fatalf("other item missing: %+v", rep.NeedsHuman)
	}
	if len(other.Findings) != 0 {
		t.Errorf("non-review findings = %+v, want none", other.Findings)
	}
}

func TestStateSnapshotServesReviewFindings(t *testing.T) {
	t.Parallel()
	since := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	finding := gate.Finding{
		Severity:   "high",
		File:       "internal/foo.go",
		Line:       42,
		Message:    "shared map is read without the lock",
		Suggestion: "guard reads with mu",
	}
	cache := &ReportCache{}
	cache.Store(Report{NeedsHuman: []NeedsHumanItem{{
		Issue:          "review-parked",
		Reason:         "review failed 3 consecutive cycles (max_cycles=3)",
		LastGateOutput: "[high] internal/foo.go:42: shared map is read without the lock",
		Findings:       []gate.Finding{finding},
		Since:          since,
	}}})
	snap := NewStateSource(NewRunRegistry(nil, nil), cache, nil).Snapshot()
	if len(snap.NeedsHuman) != 1 {
		t.Fatalf("needs human = %+v, want 1", snap.NeedsHuman)
	}
	got := snap.NeedsHuman[0]
	want := httpstate.ReviewFinding{
		Severity:   "high",
		File:       "internal/foo.go",
		Line:       42,
		Message:    "shared map is read without the lock",
		Suggestion: "guard reads with mu",
	}
	if len(got.Findings) != 1 || got.Findings[0] != want {
		t.Errorf("snapshot findings = %+v, want %+v", got.Findings, want)
	}
}
