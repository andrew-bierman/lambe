package gate_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

func TestPassingReviewRecordsVerdictSummaryAndLog(t *testing.T) {
	repo := reviewEscalationRepo(t)
	hub, kv := newFakeHub(), newMemKV()
	execFn, _ := reviewingExec(t, []string{reviewPassJSON})
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	r := gate.NewRunner(t.TempDir(), hub, gate.NewEscalator(kv), "lambe@test", logger)
	r.Review = gate.ReviewRunner{Exec: execFn}

	cfg := reviewGateConfig()
	specData, err := json.Marshal([]gate.Spec{{
		Name: "review", Path: "/formulas/review.formula.toml", Revision: "rev-1", Config: cfg,
	}})
	if err != nil {
		t.Fatal(err)
	}
	req := symphony.GateRequest{Issue: testIssue(), Workspace: repo, GateSpec: specData, Attempt: 1}
	ctx := context.Background()
	outcome, err := r.Evaluate(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Verdict != symphony.GateGreen {
		t.Fatalf("verdict = %d, want green (output %q)", outcome.Verdict, outcome.Output)
	}

	if raw, err := kv.Get(ctx, testIssue().ID, gate.MetaReviewVerdict); err != nil || raw != "pass" {
		t.Errorf("MetaReviewVerdict = %q (err %v), want pass", raw, err)
	}
	if raw, err := kv.Get(ctx, testIssue().ID, gate.MetaReviewSummary); err != nil || raw != "looks good" {
		t.Errorf("MetaReviewSummary = %q (err %v), want looks good", raw, err)
	}
	if raw, _ := kv.Get(ctx, testIssue().ID, gate.MetaReviewFindings); raw != "" {
		t.Errorf("MetaReviewFindings after pass = %q, want empty", raw)
	}
	if raw, _ := kv.Get(ctx, testIssue().ID, gate.MetaReviewCycles); raw != "0" {
		t.Errorf("MetaReviewCycles after pass = %q, want 0", raw)
	}

	var entry map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if line == "" {
			continue
		}
		var candidate map[string]any
		if err := json.Unmarshal([]byte(line), &candidate); err != nil {
			t.Fatalf("log line is not JSON: %v: %s", err, line)
		}
		if candidate["msg"] == "review gate checked" {
			entry = candidate
		}
	}
	if entry == nil {
		t.Fatalf("no review gate log line in %q", logs.String())
	}
	if got := entry["gate"]; got != "review" {
		t.Errorf("log gate = %v, want review", got)
	}
	if got := entry["reviewer"]; got != "codex/gpt-5" {
		t.Errorf("log reviewer = %v, want codex/gpt-5", got)
	}
	if got := entry["model"]; got != "gpt-5" {
		t.Errorf("log model = %v, want gpt-5", got)
	}
	if got := entry["result"]; got != "pass" {
		t.Errorf("log result = %v, want pass", got)
	}
	for _, key := range []string{"name", "verdict", "kind"} {
		if _, ok := entry[key]; ok {
			t.Errorf("log has unexpected duplicate key %q: %v", key, entry)
		}
	}
	duration, ok := entry["duration"].(string)
	if !ok {
		t.Fatalf("log duration = %#v, want duration string", entry["duration"])
	}
	if parsed, err := time.ParseDuration(duration); err != nil || parsed <= 0 {
		t.Errorf("log duration = %q, want positive duration (err %v)", duration, err)
	}
}

func TestFailingReviewRecordsVerdictSummary(t *testing.T) {
	repo := reviewEscalationRepo(t)
	hub, kv := newFakeHub(), newMemKV()
	execFn, _ := reviewingExec(t, []string{reviewFailJSON})
	g := &gate.ReviewGate{Config: reviewGateConfig(), KV: kv, Hub: hub}

	ctx := context.Background()
	outcome, err := g.Evaluate(ctx, gate.ReviewAttempt{
		IssueID:   "bd-review-record-fail",
		Workspace: repo,
		Exec:      execFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Passed() {
		t.Fatal("review unexpectedly passed")
	}
	if raw, err := kv.Get(ctx, "bd-review-record-fail", gate.MetaReviewVerdict); err != nil || raw != "fail" {
		t.Errorf("MetaReviewVerdict = %q (err %v), want fail", raw, err)
	}
	if raw, err := kv.Get(ctx, "bd-review-record-fail", gate.MetaReviewSummary); err != nil || raw != "fix the race before merging" {
		t.Errorf("MetaReviewSummary = %q (err %v), want fix the race before merging", raw, err)
	}
}

func TestReviewGateDoesNotLogWhenReviewerDidNotRun(t *testing.T) {
	cases := []struct {
		name            string
		host            string
		missingContract bool
		selfReview      bool
	}{
		{name: "remote host", host: "worker-1"},
		{name: "self-review", selfReview: true},
		{name: "missing contract", missingContract: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := reviewEscalationRepo(t)
			if tc.missingContract {
				repo = t.TempDir()
			}
			cfg := reviewGateConfig()
			if tc.selfReview {
				cfg.Reviewer = cfg.Builder
			}
			hub, kv := newFakeHub(), newMemKV()
			execFn, calls := reviewingExec(t, []string{reviewPassJSON})
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			r := gate.NewRunner(t.TempDir(), hub, gate.NewEscalator(kv), "lambe@test", logger)
			r.Review = gate.ReviewRunner{Exec: execFn}
			specData, err := json.Marshal([]gate.Spec{{
				Name: "review", Path: "/formulas/review.formula.toml", Revision: "rev-1", Config: cfg,
			}})
			if err != nil {
				t.Fatal(err)
			}
			req := symphony.GateRequest{
				Issue: testIssue(), Workspace: repo, GateSpec: specData, Host: tc.host, Attempt: 1,
			}
			outcome, err := r.Evaluate(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if outcome.Verdict != symphony.GateErr {
				t.Fatalf("verdict = %d, want GateErr (output %q)", outcome.Verdict, outcome.Output)
			}
			if len(*calls) != 0 {
				t.Errorf("reviewer ran %d times", len(*calls))
			}
			if strings.Contains(logs.String(), "review gate checked") {
				t.Errorf("logged a completed review when none ran: %s", logs.String())
			}
			if strings.Contains(logs.String(), `"reviewer"`) || strings.Contains(logs.String(), `"model"`) {
				t.Errorf("log names a reviewer that did not run: %s", logs.String())
			}
		})
	}
}
