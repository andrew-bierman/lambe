package gate_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

const reviewFailJSON = `{"verdict":"fail","summary":"fix the race before merging","findings":[{"severity":"high","file":"internal/foo.go","line":42,"message":"shared map is read without the lock","suggestion":"guard reads with mu"}]}`

const reviewPassJSON = `{"verdict":"pass","summary":"looks good"}`

// reviewGitEnv strips inherited repository-selection variables so fixture
// repositories are never redirected into the operator's or harness's checkout.
func reviewGitEnv() []string {
	blocked := map[string]bool{
		"GIT_DIR": true, "GIT_WORK_TREE": true, "GIT_INDEX_FILE": true,
		"GIT_COMMON_DIR": true, "GIT_OBJECT_DIRECTORY": true,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": true, "GIT_PREFIX": true,
	}
	out := make([]string, 0, len(os.Environ()))
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !blocked[key] {
			out = append(out, entry)
		}
	}
	return out
}

func reviewTestGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...) // #nosec G204 -- fixed test git commands
	cmd.Env = reviewGitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func reviewEscalationRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	reviewTestGit(t, dir, "init", "-q")
	for name, content := range map[string]string{
		"REVIEW.md":   "REVIEW CONTRACT: check correctness and tests.\n",
		"WORKFLOW.md": "WORKFLOW CONTRACT: build then review before done.\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reviewTestGit(t, dir, "add", "-A")
	reviewTestGit(t, dir, "-c", "user.name=Lambe Test", "-c", "user.email=lambe-test@example.com", "commit", "-q", "-m", "fixture: contracts")
	return dir
}

func reviewGateConfig() gate.Config {
	return gate.Config{
		Kind:     gate.KindReview,
		Reviewer: symphony.HarnessChoice{Name: "codex", Model: "gpt-5"},
		Builder:  symphony.HarnessChoice{Name: "claude", Model: "opus"},
	}
}

func reviewingExec(t *testing.T, responses []string) (gate.ReviewExecFunc, *[]gate.ReviewExecResult) {
	t.Helper()
	var calls []gate.ReviewExecResult
	fn := func(ctx context.Context, dir string, env []string, stdin string, argv []string) gate.ReviewExecResult {
		if err := ctx.Err(); err != nil {
			return gate.ReviewExecResult{Err: err}
		}
		if strings.TrimSpace(stdin) == "" {
			t.Error("review prompt on stdin is empty")
		}
		if !strings.Contains(stdin, "REVIEW CONTRACT: check correctness and tests.") {
			t.Errorf("review prompt missing HEAD-pinned REVIEW.md content: %q", stdin)
		}
		if !strings.Contains(stdin, "WORKFLOW CONTRACT: build then review before done.") {
			t.Errorf("review prompt missing HEAD-pinned WORKFLOW.md content: %q", stdin)
		}
		for _, want := range []string{"LAMBE_REVIEW_EDITS=0", "LAMBE_REVIEW_READ_ONLY=1"} {
			if !slices.Contains(env, want) {
				t.Errorf("review env missing %s: %v", want, env)
			}
		}
		idx := len(calls)
		calls = append(calls, gate.ReviewExecResult{Stdout: responses[min(idx, len(responses)-1)]})
		return calls[len(calls)-1]
	}
	return fn, &calls
}

func TestReviewGateEscalatesAfterDefaultMaxCycles(t *testing.T) {
	repo := reviewEscalationRepo(t)
	hub, kv := newFakeHub(), newMemKV()
	execFn, calls := reviewingExec(t, []string{reviewFailJSON})
	g := &gate.ReviewGate{Config: reviewGateConfig(), KV: kv, Hub: hub}

	ctx := context.Background()
	for cycle := 1; cycle <= 3; cycle++ {
		outcome, err := g.Evaluate(ctx, gate.ReviewAttempt{
			IssueID:   "bd-review-1",
			Workspace: repo,
			Output:    "builder claims done",
			Exec:      execFn,
		})
		if err != nil {
			t.Fatalf("cycle %d: %v", cycle, err)
		}
		if outcome.Passed() {
			t.Fatalf("cycle %d unexpectedly passed", cycle)
		}
		if outcome.Cycle != cycle {
			t.Errorf("cycle %d: outcome.Cycle = %d", cycle, outcome.Cycle)
		}
		if cycle < 3 {
			if outcome.Escalated {
				t.Errorf("cycle %d escalated before max_cycles", cycle)
			}
			if len(hub.needHuman) != 0 {
				t.Fatalf("cycle %d wrote needs-human early: %+v", cycle, hub.needHuman)
			}
			continue
		}
		if !outcome.Escalated {
			t.Fatal("cycle 3 must escalate at the default max_cycles=3")
		}
		if !strings.Contains(outcome.Reason, "3 consecutive cycles") || !strings.Contains(outcome.Reason, "max_cycles=3") {
			t.Errorf("escalation reason = %q", outcome.Reason)
		}
	}

	if len(hub.needHuman) != 1 {
		t.Fatalf("needs-human calls = %+v, want 1", hub.needHuman)
	}
	nh := hub.needHuman[0]
	if nh.issue != "bd-review-1" {
		t.Errorf("needs-human issue = %q", nh.issue)
	}
	if !strings.Contains(nh.reason, "review failed 3 consecutive cycles") {
		t.Errorf("needs-human reason = %q", nh.reason)
	}
	for _, want := range []string{"[high] internal/foo.go:42", "shared map is read without the lock", "guard reads with mu"} {
		if !strings.Contains(nh.lastOutput, want) {
			t.Errorf("needs-human lastOutput missing %q: %q", want, nh.lastOutput)
		}
	}
	if got := len(*calls); got != 3 {
		t.Errorf("reviewer invocations = %d, want 3", got)
	}
	if raw, err := kv.Get(ctx, "bd-review-1", gate.MetaReviewCycles); err != nil || raw != "3" {
		t.Fatalf("MetaReviewCycles = %q (err %v), want 3", raw, err)
	}
	rawFindings, err := kv.Get(ctx, "bd-review-1", gate.MetaReviewFindings)
	if err != nil {
		t.Fatal(err)
	}
	findings := gate.ParseReviewFindings(rawFindings)
	if len(findings) != 1 {
		t.Fatalf("stored findings = %+v (raw %q), want 1", findings, rawFindings)
	}
	got := findings[0]
	if got.Severity != "high" || got.File != "internal/foo.go" || got.Line != 42 ||
		got.Message != "shared map is read without the lock" || got.Suggestion != "guard reads with mu" {
		t.Errorf("stored finding = %+v", got)
	}
}

func TestReviewGateCustomMaxCyclesAndPassReset(t *testing.T) {
	repo := reviewEscalationRepo(t)
	hub, kv := newFakeHub(), newMemKV()
	responses := []string{reviewFailJSON, reviewFailJSON, reviewPassJSON}
	execFn, calls := reviewingExec(t, responses)
	cfg := reviewGateConfig()
	cfg.MaxCycles = 2
	g := &gate.ReviewGate{Config: cfg, KV: kv, Hub: hub}
	ctx := context.Background()

	for cycle := 1; cycle <= 2; cycle++ {
		outcome, err := g.Evaluate(ctx, gate.ReviewAttempt{IssueID: "bd-review-2", Workspace: repo, Exec: execFn})
		if err != nil {
			t.Fatalf("cycle %d: %v", cycle, err)
		}
		if outcome.Cycle != cycle {
			t.Errorf("cycle %d: outcome.Cycle = %d", cycle, outcome.Cycle)
		}
		if (cycle == 2) != outcome.Escalated {
			t.Errorf("cycle %d: escalated = %v", cycle, outcome.Escalated)
		}
	}
	if len(hub.needHuman) != 1 || !strings.Contains(hub.needHuman[0].reason, "max_cycles=2") {
		t.Fatalf("needs-human = %+v, want one max_cycles=2 escalation", hub.needHuman)
	}

	// A later passing review clears both the failed-cycle counter and stale findings.
	outcome, err := g.Evaluate(ctx, gate.ReviewAttempt{IssueID: "bd-review-2", Workspace: repo, Exec: execFn})
	if err != nil {
		t.Fatal(err)
	}
	if !outcome.Passed() || outcome.Cycle != 0 || outcome.Escalated {
		t.Errorf("pass outcome = %+v", outcome)
	}
	if raw, _ := kv.Get(ctx, "bd-review-2", gate.MetaReviewCycles); raw != "0" {
		t.Errorf("MetaReviewCycles after pass = %q, want 0", raw)
	}
	if raw, _ := kv.Get(ctx, "bd-review-2", gate.MetaReviewFindings); raw != "" {
		t.Errorf("MetaReviewFindings after pass = %q, want empty", raw)
	}
	if len(*calls) != 3 {
		t.Errorf("reviewer invocations = %d, want 3", len(*calls))
	}
	if len(hub.needHuman) != 1 {
		t.Errorf("pass must not add needs-human: %+v", hub.needHuman)
	}
}

func TestReviewGateRejectsSelfReviewWithoutConsumingCycle(t *testing.T) {
	repo := reviewEscalationRepo(t)
	hub, kv := newFakeHub(), newMemKV()
	execFn, calls := reviewingExec(t, []string{reviewFailJSON})
	cfg := reviewGateConfig()
	cfg.Reviewer = cfg.Builder // same harness and model
	g := &gate.ReviewGate{Config: cfg, KV: kv, Hub: hub}

	_, err := g.Evaluate(context.Background(), gate.ReviewAttempt{
		IssueID:   "bd-review-3",
		Workspace: repo,
		Exec:      execFn,
	})
	if !errors.Is(err, gate.ErrReviewSelfReview) {
		t.Fatalf("error = %v, want ErrReviewSelfReview", err)
	}
	if len(*calls) != 0 {
		t.Errorf("reviewer ran %d times on self-review rejection", len(*calls))
	}
	if raw, _ := kv.Get(context.Background(), "bd-review-3", gate.MetaReviewCycles); raw != "" && raw != "0" {
		t.Errorf("MetaReviewCycles = %q, want untouched/0", raw)
	}
	if len(hub.needHuman) != 0 {
		t.Errorf("needs-human = %+v, want none", hub.needHuman)
	}
}

func TestReviewGateUsesConfiguredReviewerCommand(t *testing.T) {
	repo := reviewEscalationRepo(t)
	hub, kv := newFakeHub(), newMemKV()
	cfg := reviewGateConfig()
	cfg.Command = `my-reviewer --flag "arg with spaces" 'single quoted'`
	var gotArgv []string
	execFn := func(ctx context.Context, _ string, _ []string, _ string, argv []string) gate.ReviewExecResult {
		gotArgv = append([]string(nil), argv...)
		return gate.ReviewExecResult{Stdout: reviewPassJSON}
	}
	g := &gate.ReviewGate{Config: cfg, KV: kv, Hub: hub}
	outcome, err := g.Evaluate(context.Background(), gate.ReviewAttempt{
		IssueID: "bd-review-cmd", Workspace: repo, Exec: execFn,
	})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if !outcome.Passed() {
		t.Fatalf("outcome = %+v, want pass", outcome)
	}
	want := []string{"my-reviewer", "--flag", "arg with spaces", "single quoted"}
	if !slices.Equal(gotArgv, want) {
		t.Errorf("argv = %q, want %q", gotArgv, want)
	}
}

func TestReviewGateThroughRunnerEscalatesToNeedsHuman(t *testing.T) {
	repo := reviewEscalationRepo(t)
	hub, kv := newFakeHub(), newMemKV()
	execFn, calls := reviewingExec(t, []string{reviewFailJSON})
	r := newTestRunner(t, t.TempDir(), hub, kv, nil, nil)
	r.Review = gate.ReviewRunner{Exec: execFn}

	cfg := reviewGateConfig()
	cfg.Builder = symphony.HarnessChoice{}
	cfg.MaxCycles = 3
	r.ReviewBuilder = func(symphony.GateRequest) symphony.HarnessChoice {
		return symphony.HarnessChoice{Name: "claude", Model: "opus"}
	}
	specData, err := json.Marshal([]gate.Spec{{
		Name: "review", Path: "/formulas/review.formula.toml", Revision: "rev-1", Config: cfg,
	}})
	if err != nil {
		t.Fatal(err)
	}
	req := symphony.GateRequest{
		Issue:     testIssue(),
		Attempt:   1,
		Workspace: repo,
		Output:    "builder claims done",
		GateSpec:  specData,
	}

	ctx := context.Background()
	for cycle := 1; cycle <= 3; cycle++ {
		req.Attempt = cycle
		outcome, err := r.Evaluate(ctx, req)
		if err != nil {
			t.Fatalf("attempt %d: %v", cycle, err)
		}
		if outcome.Verdict != symphony.GateRed {
			t.Fatalf("attempt %d verdict = %d, want red", cycle, outcome.Verdict)
		}
		if cycle < 3 && len(hub.needHuman) != 0 {
			t.Fatalf("attempt %d escalated before max_cycles: %+v", cycle, hub.needHuman)
		}
	}
	if len(hub.needHuman) != 1 {
		t.Fatalf("needs-human = %+v, want 1", hub.needHuman)
	}
	if !strings.Contains(hub.needHuman[0].reason, "review failed 3 consecutive cycles") {
		t.Errorf("needs-human reason = %q", hub.needHuman[0].reason)
	}
	for _, want := range []string{"internal/foo.go:42", "shared map is read without the lock"} {
		if !strings.Contains(hub.needHuman[0].lastOutput, want) {
			t.Errorf("needs-human output missing %q: %q", want, hub.needHuman[0].lastOutput)
		}
	}
	if len(*calls) != 3 {
		t.Errorf("reviewer invocations = %d, want 3", len(*calls))
	}
	if raw, _ := kv.Get(ctx, testIssue().ID, gate.MetaReviewCycles); raw != "3" {
		t.Errorf("MetaReviewCycles = %q, want 3", raw)
	}
	if raw, _ := kv.Get(ctx, testIssue().ID, gate.MetaReviewFindings); len(gate.ParseReviewFindings(raw)) != 1 {
		t.Errorf("MetaReviewFindings = %q, want one parseable finding", raw)
	}
	if len(hub.comments) != 3 {
		t.Errorf("rejection comments = %d, want 3", len(hub.comments))
	}
	if len(hub.comments) > 0 && !strings.Contains(hub.comments[len(hub.comments)-1].body, "shared map is read without the lock") {
		t.Errorf("last rejection comment lacks findings: %q", hub.comments[len(hub.comments)-1].body)
	}
}

func TestReviewGateThroughRunnerPassResetsAfterFailures(t *testing.T) {
	repo := reviewEscalationRepo(t)
	hub, kv := newFakeHub(), newMemKV()
	execFn, _ := reviewingExec(t, []string{reviewFailJSON, reviewFailJSON, reviewPassJSON})
	r := newTestRunner(t, t.TempDir(), hub, kv, nil, nil)
	r.Review = gate.ReviewRunner{Exec: execFn}

	cfg := reviewGateConfig()
	specData, err := json.Marshal([]gate.Spec{{
		Name: "review", Path: "/formulas/review.formula.toml", Revision: "rev-1", Config: cfg,
	}})
	if err != nil {
		t.Fatal(err)
	}
	req := symphony.GateRequest{Issue: testIssue(), Workspace: repo, GateSpec: specData}
	ctx := context.Background()
	for attempt := 1; attempt <= 2; attempt++ {
		req.Attempt = attempt
		outcome, err := r.Evaluate(ctx, req)
		if err != nil || outcome.Verdict != symphony.GateRed {
			t.Fatalf("attempt %d: verdict=%d err=%v", attempt, outcome.Verdict, err)
		}
	}
	if raw, _ := kv.Get(ctx, testIssue().ID, gate.MetaReviewCycles); raw != "2" {
		t.Fatalf("MetaReviewCycles after 2 fails = %q, want 2", raw)
	}
	req.Attempt = 3
	outcome, err := r.Evaluate(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Verdict != symphony.GateGreen {
		t.Fatalf("pass verdict = %d, want green (output %q)", outcome.Verdict, outcome.Output)
	}
	if len(hub.closes) != 1 || len(hub.needHuman) != 0 {
		t.Errorf("closes=%+v needHuman=%+v", hub.closes, hub.needHuman)
	}
	if raw, _ := kv.Get(ctx, testIssue().ID, gate.MetaReviewCycles); raw != "0" {
		t.Errorf("MetaReviewCycles after pass = %q, want 0", raw)
	}
	if raw, _ := kv.Get(ctx, testIssue().ID, gate.MetaReviewFindings); raw != "" {
		t.Errorf("MetaReviewFindings after pass = %q, want empty", raw)
	}
}

func TestReviewGateThroughRunnerPrefersRequestBuilder(t *testing.T) {
	repo := reviewEscalationRepo(t)
	hub, kv := newFakeHub(), newMemKV()
	execFn, calls := reviewingExec(t, []string{reviewFailJSON})
	r := newTestRunner(t, t.TempDir(), hub, kv, nil, nil)
	r.Review = gate.ReviewRunner{Exec: execFn}

	cfg := reviewGateConfig()
	cfg.Builder = symphony.HarnessChoice{}
	cfg.MaxCycles = 3
	specData, err := json.Marshal([]gate.Spec{{
		Name: "review", Path: "/formulas/review.formula.toml", Revision: "rev-1", Config: cfg,
	}})
	if err != nil {
		t.Fatal(err)
	}
	// The fallback seam names a different builder, while the request's active
	// builder matches the reviewer. The request must win so self-review is
	// rejected before any review session starts.
	r.ReviewBuilder = func(symphony.GateRequest) symphony.HarnessChoice {
		return symphony.HarnessChoice{Name: "claude", Model: "opus"}
	}
	req := symphony.GateRequest{
		Issue:     testIssue(),
		Attempt:   1,
		Workspace: repo,
		Output:    "builder claims done",
		GateSpec:  specData,
		Builder:   cfg.Reviewer,
	}
	outcome, err := r.Evaluate(context.Background(), req)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if outcome.Verdict != symphony.GateErr || !strings.Contains(outcome.Output, "different harness/model than the builder") {
		t.Fatalf("outcome = %+v, want self-review gate error", outcome)
	}
	if len(*calls) != 0 {
		t.Errorf("reviewer ran %d times on self-review rejection", len(*calls))
	}
	if raw, _ := kv.Get(context.Background(), testIssue().ID, gate.MetaReviewCycles); raw != "" && raw != "0" {
		t.Errorf("MetaReviewCycles = %q, want untouched/0", raw)
	}
}

func TestReviewGateThroughRunnerUsesRequestBuilderWithoutConfigBuilder(t *testing.T) {
	repo := reviewEscalationRepo(t)
	hub, kv := newFakeHub(), newMemKV()
	execFn, calls := reviewingExec(t, []string{reviewFailJSON})
	r := newTestRunner(t, t.TempDir(), hub, kv, nil, nil)
	r.Review = gate.ReviewRunner{Exec: execFn}

	cfg := reviewGateConfig()
	cfg.Builder = symphony.HarnessChoice{}
	cfg.MaxCycles = 3
	specData, err := json.Marshal([]gate.Spec{{
		Name: "review", Path: "/formulas/review.formula.toml", Revision: "rev-1", Config: cfg,
	}})
	if err != nil {
		t.Fatal(err)
	}
	req := symphony.GateRequest{
		Issue:     testIssue(),
		Attempt:   1,
		Workspace: repo,
		Output:    "builder claims done",
		GateSpec:  specData,
		Builder:   symphony.HarnessChoice{Name: "claude", Model: "opus"},
	}
	ctx := context.Background()
	for cycle := 1; cycle <= 3; cycle++ {
		req.Attempt = cycle
		outcome, err := r.Evaluate(ctx, req)
		if err != nil {
			t.Fatalf("attempt %d: %v", cycle, err)
		}
		if outcome.Verdict != symphony.GateRed {
			t.Fatalf("attempt %d verdict = %d, want red (output %q)", cycle, outcome.Verdict, outcome.Output)
		}
	}
	if len(*calls) != 3 {
		t.Errorf("reviewer invocations = %d, want 3", len(*calls))
	}
	if len(hub.needHuman) != 1 || !strings.Contains(hub.needHuman[0].reason, "review failed 3 consecutive cycles") {
		t.Fatalf("needs-human = %+v, want 3-cycle escalation", hub.needHuman)
	}
	if raw, _ := kv.Get(ctx, testIssue().ID, gate.MetaReviewCycles); raw != "3" {
		t.Errorf("MetaReviewCycles = %q, want 3", raw)
	}
}

func TestReviewGateThroughRunnerDoesNotInheritConfigBuilderModel(t *testing.T) {
	repo := reviewEscalationRepo(t)
	hub, kv := newFakeHub(), newMemKV()
	execFn, calls := reviewingExec(t, []string{reviewFailJSON})
	r := newTestRunner(t, t.TempDir(), hub, kv, nil, nil)
	r.Review = gate.ReviewRunner{Exec: execFn}

	cfg := reviewGateConfig()
	cfg.Reviewer = symphony.HarnessChoice{Name: "claude", Model: "opus"}
	cfg.Builder = symphony.HarnessChoice{Name: "claude", Model: "sonnet"}
	specData, err := json.Marshal([]gate.Spec{{
		Name: "review", Path: "/formulas/review.formula.toml", Revision: "rev-1", Config: cfg,
	}})
	if err != nil {
		t.Fatal(err)
	}
	req := symphony.GateRequest{
		Issue:     testIssue(),
		Attempt:   1,
		Workspace: repo,
		Output:    "builder claims done",
		GateSpec:  specData,
		Builder:   symphony.HarnessChoice{Name: "claude"},
	}
	outcome, err := r.Evaluate(context.Background(), req)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if outcome.Verdict != symphony.GateErr || !strings.Contains(outcome.Output, "builder model is unknown (claude)") {
		t.Fatalf("outcome = %+v, want gate error for unknown runtime builder model", outcome)
	}
	if len(*calls) != 0 {
		t.Errorf("reviewer ran %d times despite unprovable cross-model identity", len(*calls))
	}
	if raw, _ := kv.Get(context.Background(), testIssue().ID, gate.MetaReviewCycles); raw != "" && raw != "0" {
		t.Errorf("MetaReviewCycles = %q, want untouched/0", raw)
	}
}

func TestReviewGateEscalationSkipsDuplicateAttemptCapNeedsHuman(t *testing.T) {
	repo := reviewEscalationRepo(t)
	hub, kv := newFakeHub(), newMemKV()
	execFn, calls := reviewingExec(t, []string{reviewFailJSON})
	r := newTestRunner(t, t.TempDir(), hub, kv, nil, nil)
	r.Review = gate.ReviewRunner{Exec: execFn}

	cfg := reviewGateConfig()
	cfg.MaxCycles = 2
	specData, err := json.Marshal([]gate.Spec{{
		Name: "review", Path: "/formulas/review.formula.toml", Revision: "rev-1", Config: cfg,
	}})
	if err != nil {
		t.Fatal(err)
	}
	req := symphony.GateRequest{
		Issue:      testIssue(),
		Attempt:    1,
		Workspace:  repo,
		Output:     "builder claims done",
		GateSpec:   specData,
		AttemptCap: 2,
	}
	ctx := context.Background()
	for cycle := 1; cycle <= 2; cycle++ {
		req.Attempt = cycle
		outcome, err := r.Evaluate(ctx, req)
		if err != nil {
			t.Fatalf("attempt %d: %v", cycle, err)
		}
		if outcome.Verdict != symphony.GateRed {
			t.Fatalf("attempt %d verdict = %d, want red", cycle, outcome.Verdict)
		}
	}
	if len(*calls) != 2 {
		t.Errorf("reviewer invocations = %d, want 2", len(*calls))
	}
	if len(hub.needHuman) != 1 {
		t.Fatalf("needs-human calls = %+v, want exactly 1", hub.needHuman)
	}
	if !strings.Contains(hub.needHuman[0].reason, "review failed 2 consecutive cycles") ||
		strings.Contains(hub.needHuman[0].reason, "attempt cap") {
		t.Errorf("needs-human reason = %q, want only the review-cycle escalation", hub.needHuman[0].reason)
	}
	if raw, _ := kv.Get(ctx, testIssue().ID, gate.MetaReviewCycles); raw != "2" {
		t.Errorf("MetaReviewCycles = %q, want 2", raw)
	}
}
