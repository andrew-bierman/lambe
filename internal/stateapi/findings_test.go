package stateapi

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/httpstate"
)

func TestNeedsHumanFindingsVisibility(t *testing.T) {
	f := newFixtureServer(t)
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	snap := httpstate.Snapshot{
		NeedsHuman: []httpstate.NeedsHuman{
			{
				Issue:  "smoke-review-1",
				Reason: "review failed 3 consecutive cycles (max_cycles=3)",
				Detail: "[high] internal/foo.go:42: race",
				Since:  now.Add(-time.Minute),
				Findings: []httpstate.ReviewFinding{{
					Severity:   "high",
					File:       "internal/foo.go",
					Line:       42,
					Message:    "shared map is read without the lock",
					Suggestion: "guard reads with mu",
				}},
			},
			{
				Issue:  "smoke-review-2",
				Reason: "attempt cap 8 reached with the gate still red",
				Detail: "unrelated gate failure",
				Since:  now,
			},
		},
	}
	resp := httpstate.NewSnapshotResponse(snap, httpstate.Daemon{PID: 4242, Version: "v-test"}, now)
	f.setPayload("/api/v1/state", writeJSON(t, resp))
	c := newTestClient(t, f)
	ctx := context.Background()

	gotSnap, err := c.State(ctx)
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if len(gotSnap.NeedsHuman) != 2 {
		t.Fatalf("needs_human = %+v, want 2", gotSnap.NeedsHuman)
	}
	if len(gotSnap.NeedsHuman[0].Findings) != 1 {
		t.Fatalf("snapshot findings = %+v, want 1", gotSnap.NeedsHuman[0].Findings)
	}
	if len(gotSnap.NeedsHuman[1].Findings) != 0 {
		t.Errorf("non-review escalation carries findings: %+v", gotSnap.NeedsHuman[1].Findings)
	}

	findings, err := c.NeedsHumanFindings(ctx, "smoke-review-1")
	if err != nil {
		t.Fatalf("NeedsHumanFindings: %v", err)
	}
	if len(findings) != 1 {
		t.Fatalf("findings = %+v, want 1", findings)
	}
	got := findings[0]
	if got.Severity != "high" || got.File != "internal/foo.go" || got.Line != 42 ||
		got.Message != "shared map is read without the lock" || got.Suggestion != "guard reads with mu" {
		t.Errorf("finding = %+v", got)
	}

	empty, err := c.NeedsHumanFindings(ctx, "smoke-review-2")
	if err != nil {
		t.Fatalf("NeedsHumanFindings non-review: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("non-review findings = %+v, want empty", empty)
	}

	if _, err := c.NeedsHumanFindings(ctx, "smoke-missing"); !errors.Is(err, ErrNotNeedsHuman) {
		t.Errorf("missing issue error = %v, want ErrNotNeedsHuman", err)
	}
}
