package symphony

import (
	"context"
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

func TestStatusActive(t *testing.T) {
	t.Parallel()
	tests := []struct {
		status tracker.Status
		want   bool
	}{
		{status: "open", want: true},
		{status: "ready", want: true},
		{status: "in_progress", want: true},
		{status: "", want: true},
		{status: "closed", want: false},
		{status: "done", want: false},
		{status: "removed", want: false},
	}
	for _, tt := range tests {
		if got := StatusActive(tt.status); got != tt.want {
			t.Errorf("StatusActive(%q) = %v, want %v", tt.status, got, tt.want)
		}
	}
}

func TestReconcileStopsTerminalAndMissing(t *testing.T) {
	t.Parallel()
	ft := newFakeTracker(
		tracker.Issue{ID: "i-live", Status: "in_progress"},
		tracker.Issue{ID: "i-closed", Status: "closed"},
		tracker.Issue{ID: "i-gone", Status: "ready"},
	)
	delete(ft.issues, "i-gone")

	stop, err := Reconcile(context.Background(), ft, []string{"i-live", "i-closed", "i-gone"})
	if err != nil {
		t.Fatal(err)
	}
	if len(stop) != 2 || stop[0] != "i-closed" || stop[1] != "i-gone" {
		t.Errorf("stop = %v, want [i-closed i-gone]", stop)
	}

	if stop, err = Reconcile(context.Background(), ft, nil); err != nil || stop != nil {
		t.Errorf("empty reconcile = %v, %v; want nil, nil", stop, err)
	}
}

func TestEqualTrimLower(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw, lower string
		want       bool
	}{
		{raw: "  In Progress\t", lower: "in progress", want: true},
		{raw: "done", lower: "todo", want: false},
		{raw: "TODO", lower: "todo", want: true},
		{raw: "todo", lower: "todo", want: true},
		{raw: "  ", lower: "", want: true},
		{raw: "a", lower: "ab", want: false},
		{raw: "\u0130", lower: "i", want: true}, // U+0130 lowercases to plain i in Go
		{raw: "\u0130", lower: "i\u0307", want: false},
		{raw: "\u212a", lower: "k", want: true}, // Kelvin sign U+212A
		{raw: "café", lower: "café", want: true},
		{raw: "CAFÉ", lower: "café", want: true},
		{raw: "café", lower: "cafe", want: false},
	} {
		if got := EqualTrimLower(tc.raw, tc.lower); got != tc.want {
			t.Errorf("EqualTrimLower(%q, %q) = %v, want %v", tc.raw, tc.lower, got, tc.want)
		}
	}
}
