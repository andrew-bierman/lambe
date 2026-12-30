// SPDX-License-Identifier: GPL-3.0-or-later

package tracker

import (
	"context"
	"encoding/json"
	"testing"
)

func TestBeadsFastPathHelpers(t *testing.T) {
	t.Parallel()

	// metadataString covers string fast path, integral floats, big floats, bool, nil.
	if got := metadataString("plain"); got != "plain" {
		t.Fatalf("metadataString(string) = %q, want plain", got)
	}
	if got := metadataString(float64(2900324)); got != "2900324" {
		t.Fatalf("metadataString(int float) = %q, want 2900324", got)
	}
	if got := metadataString(true); got != "true" {
		t.Fatalf("metadataString(bool) = %q, want true", got)
	}
	if got := metadataString(nil); got != "" {
		t.Fatalf("metadataString(nil) = %q, want empty", got)
	}

	// normalizeBeadLabel covers clean ASCII fast path and whitespace/case/UTF-8 slow paths.
	for _, tc := range []struct {
		in, want string
	}{
		{"", ""},
		{"lambe/machine:nucbox", "lambe/machine:nucbox"},
		{"  Urgent-P1 \t", "urgent-p1"},
		{"BUG", "bug"},
		{"\u00a0Café\u00a0", "café"},
	} {
		if got := normalizeBeadLabel(tc.in); got != tc.want {
			t.Fatalf("normalizeBeadLabel(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// parseBdVersion and bdVersionField.
	for _, tc := range []struct {
		in         string
		maj, minor int
		ok         bool
	}{
		{"bd version 1.4.2 (7ef2fd05e)", 1, 4, true},
		{"  bd\tversion\t2.0  ", 2, 0, true},
		{"bd version", 0, 0, false},
		{"bd version 1", 0, 0, false},
		{"no-version-here", 0, 0, false},
	} {
		maj, minor, ok := parseBdVersion(tc.in)
		if maj != tc.maj || minor != tc.minor || ok != tc.ok {
			t.Fatalf("parseBdVersion(%q) = (%d, %d, %v), want (%d, %d, %v)", tc.in, maj, minor, ok, tc.maj, tc.minor, tc.ok)
		}
	}

	// lostClaim case-insensitive matching without false positives.
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"Error: issue hq-1 ALREADY CLAIMED BY worker-2", true},
		{"Not Claimable: issue is closed", true},
		{"NOT OWNER of hq-9", true},
		{"issue hq-claim-9: please release lock", false},
		{"", false},
	} {
		if got := lostClaim(tc.in); got != tc.want {
			t.Fatalf("lostClaim(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}

	// joinStatuses covers 0, 1, and multi-status formatting.
	if got := joinStatuses(nil); got != "" {
		t.Fatalf("joinStatuses(nil) = %q, want empty", got)
	}
	if got := joinStatuses([]Status{StatusInProgress}); got != "in_progress" {
		t.Fatalf("joinStatuses(1) = %q, want in_progress", got)
	}
	if got := joinStatuses([]Status{StatusOpen, StatusDeferred, StatusBlocked}); got != "open,deferred,blocked" {
		t.Fatalf("joinStatuses(3) = %q, want open,deferred,blocked", got)
	}

	// decodeOneIssue accepts leading/trailing whitespace and rejects empty payloads.
	if _, err := decodeOneIssue(json.RawMessage("   \n\t ")); err == nil {
		t.Fatal("decodeOneIssue(whitespace) succeeded, want error")
	}
	got, err := decodeOneIssue(json.RawMessage(" \n [{\"id\":\"hq-1\",\"status\":\"open\",\"labels\":[\"Bug\",\"clean\"]}] "))
	if err != nil || got.ID != "hq-1" || got.Status != StatusOpen || len(got.Labels) != 2 || got.Labels[0] != "bug" || got.Labels[1] != "clean" {
		t.Fatalf("decodeOneIssue(array) = %+v, err=%v", got, err)
	}
}

type beadsEventStubTransport struct {
	Transport
	raw []byte
}

func (s beadsEventStubTransport) Events(context.Context, int64) (Result, error) {
	return Result{Raw: s.raw}, nil
}

func TestBeadsEventsDirectLineScan(t *testing.T) {
	t.Parallel()
	raw := []byte("human note before\n  {\"seq\":1,\"ts\":\"2026-06-01T12:00:00Z\",\"op\":\"create\",\"issue_id\":\"hq-1\",\"actor\":\"a\"}\r\n\n{\"seq\":2,\"ts\":\"2026-06-01T12:01:00Z\",\"op\":\"close\",\"issue_id\":\"hq-1\",\"actor\":\"b\"}")
	b := NewBeads(beadsEventStubTransport{raw: raw}, "a")
	evs, err := b.Events(context.Background(), 0)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	if len(evs) != 2 || evs[0].Seq != 1 || evs[1].Seq != 2 || evs[1].Op != "close" {
		t.Fatalf("Events = %+v, want 2 events", evs)
	}
}
