package gate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/symphony"
)

// Review metadata keys. Findings are the latest failed review's structured
// output as JSON; verdict and summary record every completed review on the
// task so a passing review leaves a readable record after the issue closes.
const (
	// MetaReviewFindings is the metadata key carrying the latest failed
	// review's structured findings as JSON. It is stamped alongside the cycle
	// counter so the needs-human escalation's findings are readable through
	// the tracker and the state API after the review session has ended.
	MetaReviewFindings = "lambe_review_findings"
	// MetaReviewVerdict is the metadata key carrying the latest review's
	// structured verdict: "pass" or "fail".
	MetaReviewVerdict = "lambe_review_verdict"
	// MetaReviewSummary is the metadata key carrying the latest review's
	// one-line summary.
	MetaReviewSummary = "lambe_review_summary"
)

// ReviewAttempt is the per-attempt input to one review-gate evaluation. The
// review gate config supplies the reviewer, read-only posture, contract files
// and cycle cap; the attempt supplies the workspace, builder identity and
// builder completion claim the reviewer judges.
type ReviewAttempt struct {
	// IssueID is the task identifier whose review-cycle count is persisted.
	IssueID string
	// Workspace is the task checkout. Contract files are read from its HEAD
	// and the reviewer runs there.
	Workspace string
	// Builder is the builder harness/model identity the reviewer must differ
	// from. When empty, the gate config's Builder is used.
	Builder string
	// BuilderModel optionally supplies the builder model separately.
	BuilderModel string
	// Output is the builder's completion claim, included for reviewer context.
	Output string
	// ExtraInstructions are appended to the review prompt when set.
	ExtraInstructions string
	// Command overrides the configured reviewer command, for tests or a
	// per-attempt adapter. It receives the review prompt on stdin.
	Command []string
	// Env entries are appended to the review process environment.
	Env []string
	// Timeout bounds the review session; zero uses DefaultReviewTimeout.
	Timeout time.Duration
	// Exec optionally overrides reviewer execution, for tests.
	Exec ReviewExecFunc
}

// ReviewCycleOutcome is the outcome of one review-gate evaluation.
type ReviewCycleOutcome struct {
	// Result is the parsed structured reviewer result.
	Result ReviewResult
	// Cycle is the consecutive failed-cycle count after this evaluation; zero
	// when the review passed.
	Cycle int
	// Escalated reports that this failed cycle reached max_cycles and parked
	// the issue in needs-human.
	Escalated bool
	// Reason is the escalation reason when Escalated is true.
	Reason string
}

// Passed reports whether the review session returned a clean pass verdict.
func (o ReviewCycleOutcome) Passed() bool { return o.Result.Passed() }

// ReviewGate evaluates one review completion gate: it runs a fresh,
// read-only, cross-model reviewer over HEAD-pinned contracts, persists the
// failed-cycle count and findings through the existing KV metadata, and parks
// the issue in needs-human through the existing hub writeback when the
// consecutive failed cycles reach max_cycles. A passing review resets the
// cycle count so the next build-review loop starts fresh.
type ReviewGate struct {
	// Config is the parsed review gate definition.
	Config Config
	// Runner executes the reviewer; its zero value uses the local process
	// runner.
	Runner ReviewRunner
	// KV persists cycle counters and structured findings metadata. It is
	// required so an interrupted daemon cannot erase the anti-spin count.
	KV KV
	// Hub performs the needs-human writeback when the cycle cap is reached.
	// It is required only for an escalation.
	Hub Hub
}

// Evaluate runs one review cycle for attempt. Configuration, self-review,
// contract-loading and structured-output failures are returned as errors and
// do not consume a review cycle: the gate cannot know the reviewer decided
// against the work. A structured fail increments the persisted cycle count;
// reaching max_cycles (default DefaultReviewMaxCycles) parks the issue in
// needs-human with the actionable findings recorded as both metadata and the
// escalation's gate output.
func (g *ReviewGate) Evaluate(ctx context.Context, attempt ReviewAttempt) (ReviewCycleOutcome, error) {
	if g.Config.Kind != KindReview && g.Config.Kind != KindInvalid {
		return ReviewCycleOutcome{}, fmt.Errorf("review gate: config kind is %s, want review", g.Config.Kind)
	}
	issue := strings.TrimSpace(attempt.IssueID)
	if issue == "" {
		return ReviewCycleOutcome{}, errors.New("review gate: issue id is required")
	}
	if g.KV == nil {
		return ReviewCycleOutcome{}, errors.New("review gate: cycle counter KV is required")
	}

	builderName, builderModel := g.Config.Builder.Name, g.Config.Builder.Model
	if name := strings.TrimSpace(attempt.Builder); name != "" {
		// A builder name from the attempt is a complete identity: do not
		// inherit a model from the formula's builder, which may describe a
		// different harness or hide an unprovable self-review.
		builderName, builderModel = name, strings.TrimSpace(attempt.BuilderModel)
	} else if model := strings.TrimSpace(attempt.BuilderModel); model != "" {
		builderModel = model
	}

	command := append([]string(nil), attempt.Command...)
	if len(command) == 0 && strings.TrimSpace(g.Config.Command) != "" {
		parsed, perr := splitReviewCommand(g.Config.Command)
		if perr != nil {
			return ReviewCycleOutcome{}, fmt.Errorf("review gate: command: %w", perr)
		}
		command = parsed
	}

	var exec ReviewExecFunc
	if attempt.Exec != nil {
		exec = attempt.Exec
	}
	res, err := g.Runner.Run(ctx, ReviewRequest{
		Workspace:         attempt.Workspace,
		IssueID:           issue,
		Reviewer:          g.Config.Reviewer.Name,
		Model:             g.Config.Reviewer.Model,
		Builder:           builderName,
		BuilderModel:      builderModel,
		Edits:             g.Config.Edits,
		ContractFiles:     g.Config.ReviewContractFiles(),
		Command:           command,
		Output:            attempt.Output,
		ExtraInstructions: attempt.ExtraInstructions,
		Env:               attempt.Env,
		Timeout:           attempt.Timeout,
		Exec:              exec,
	})
	if err != nil {
		return ReviewCycleOutcome{}, err
	}

	esc := &Escalator{KV: g.KV}
	if res.Passed() {
		if err := esc.ResetReviewCycles(ctx, issue); err != nil {
			return ReviewCycleOutcome{}, fmt.Errorf("review gate: reset cycle counter %s: %w", issue, err)
		}
		if err := g.KV.Put(ctx, issue, MetaReviewFindings, ""); err != nil {
			return ReviewCycleOutcome{}, fmt.Errorf("review gate: clear findings %s: %w", issue, err)
		}
		if err := g.storeReviewRecord(ctx, issue, res); err != nil {
			return ReviewCycleOutcome{}, err
		}
		return ReviewCycleOutcome{Result: res}, nil
	}

	findingsText := res.FindingsText()
	if err := g.KV.Put(ctx, issue, MetaReviewFindings, EncodeReviewFindings(res.Findings)); err != nil {
		return ReviewCycleOutcome{}, fmt.Errorf("review gate: store findings %s: %w", issue, err)
	}
	if err := g.storeReviewRecord(ctx, issue, res); err != nil {
		return ReviewCycleOutcome{}, err
	}
	cycle, err := esc.RecordReviewCycle(ctx, issue)
	if err != nil {
		return ReviewCycleOutcome{}, fmt.Errorf("review gate: record cycle %s: %w", issue, err)
	}
	outcome := ReviewCycleOutcome{Result: res, Cycle: cycle}
	maxCycles := g.Config.ReviewMaxCycles()
	if cycle < maxCycles {
		return outcome, nil
	}
	if g.Hub == nil {
		return ReviewCycleOutcome{}, fmt.Errorf("review gate: cycle cap %d reached for %s but hub is nil", maxCycles, issue)
	}
	reason := fmt.Sprintf("review failed %d consecutive cycles (max_cycles=%d)", cycle, maxCycles)
	if err := g.Hub.NeedsHuman(ctx, issue, reason, findingsText); err != nil {
		return ReviewCycleOutcome{}, fmt.Errorf("review gate: escalate %s: %w", issue, err)
	}
	outcome.Escalated = true
	outcome.Reason = reason
	return outcome, nil
}

// storeReviewRecord writes the review verdict and summary to the task's
// metadata so both passing and failing reviews leave a durable record.
func (g *ReviewGate) storeReviewRecord(ctx context.Context, issue string, res ReviewResult) error {
	if err := g.KV.Put(ctx, issue, MetaReviewVerdict, string(res.Verdict)); err != nil {
		return fmt.Errorf("review gate: store verdict %s: %w", issue, err)
	}
	if err := g.KV.Put(ctx, issue, MetaReviewSummary, strings.TrimSpace(res.Summary)); err != nil {
		return fmt.Errorf("review gate: store summary %s: %w", issue, err)
	}
	return nil
}

// splitReviewCommand splits a configured reviewer command string into argv,
// honoring single and double quotes and backslash escapes so an executable
// path or model id with spaces survives. An unclosed quote is an error.
func splitReviewCommand(raw string) ([]string, error) {
	var (
		out     []string
		cur     strings.Builder
		started bool
		quote   rune
		escaped bool
	)
	flush := func() {
		if started {
			out = append(out, cur.String())
			cur.Reset()
			started = false
		}
	}
	for _, r := range raw {
		if escaped {
			cur.WriteRune(r)
			started = true
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			started = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
				continue
			}
			cur.WriteRune(r)
			started = true
			continue
		}
		switch r {
		case '\'', '"':
			quote = r
			started = true
		case ' ', '\t', '\n', '\r':
			flush()
		default:
			cur.WriteRune(r)
			started = true
		}
	}
	if escaped {
		return nil, errors.New("trailing backslash")
	}
	if quote != 0 {
		return nil, errors.New("unclosed quote")
	}
	flush()
	if len(out) == 0 {
		return nil, errors.New("command is empty")
	}
	return out, nil
}

// evaluateReviewGate adapts a review gate to the suite runner's per-gate
// verdict shape. Review failures are red verdicts; reviewer configuration,
// self-review, contract and structured-output errors are infrastructure
// errors so they never consume a review cycle.
func (r *Runner) evaluateReviewGate(ctx context.Context, spec Spec, req symphony.GateRequest, timeout time.Duration) (symphony.GateVerdict, string, bool, bool, error) {
	if req.Host != symphony.LocalHost {
		return symphony.GateErr, "review gates run on the worker host", true, false, nil
	}
	cfg := spec.Config
	builder := cfg.Builder
	switch {
	case strings.TrimSpace(req.Builder.Name) != "" || strings.TrimSpace(req.Builder.Model) != "":
		builder = req.Builder
	case r.ReviewBuilder != nil:
		if chosen := r.ReviewBuilder(req); strings.TrimSpace(chosen.Name) != "" || strings.TrimSpace(chosen.Model) != "" {
			builder = chosen
		}
	}
	var kv KV
	if r.Esc != nil {
		kv = r.Esc.KV
	}
	g := &ReviewGate{
		Config: cfg,
		Runner: r.Review,
		KV:     kv,
		Hub:    r.Hub,
	}
	start := time.Now()
	outcome, err := g.Evaluate(ctx, ReviewAttempt{
		IssueID:      req.Issue.ID,
		Workspace:    req.Workspace,
		Builder:      builder.Name,
		BuilderModel: builder.Model,
		Output:       req.Output,
		Timeout:      timeout,
	})
	if err != nil {
		return symphony.GateErr, "review: " + err.Error(), true, false, nil
	}
	r.logReviewGate(req, spec, outcome.Result, time.Since(start))
	if outcome.Passed() {
		out := strings.TrimSpace(outcome.Result.Summary)
		if out == "" {
			out = "review passed"
		}
		return symphony.GateGreen, out, false, false, nil
	}
	return symphony.GateRed, outcome.Result.FindingsText(), false, outcome.Escalated, nil
}

// EncodeReviewFindings renders structured findings as the JSON stored in
// MetaReviewFindings. An empty finding set still encodes as an empty JSON
// array so a reader can distinguish "no findings" from absent metadata.
func EncodeReviewFindings(findings []Finding) string {
	if len(findings) == 0 {
		return "[]"
	}
	data, err := json.Marshal(findings)
	if err != nil {
		// Finding has only string/int fields, so marshaling cannot fail; keep
		// the function total rather than panicking in the gate path.
		return "[]"
	}
	return string(data)
}

// ParseReviewFindings decodes the structured findings stored in
// MetaReviewFindings. Empty, malformed, or legacy non-JSON metadata yields
// nil rather than a fabricated finding.
func ParseReviewFindings(raw string) []Finding {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return nil
	}
	var findings []Finding
	if err := json.Unmarshal([]byte(raw), &findings); err != nil {
		return nil
	}
	return findings
}
