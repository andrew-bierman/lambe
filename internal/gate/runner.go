package gate

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/andrew-bierman/lambe/internal/remote"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// ExitFailure reports a gate command that ran and exited non-zero. It is
// the red signal; every other execution error is gate-infra failure.
type ExitFailure struct {
	Code   int
	Output string
}

// Error implements error.
func (e *ExitFailure) Error() string {
	return fmt.Sprintf("exit %d: %s", e.Code, e.Output)
}

// ExecFunc runs argv in dir and returns combined output. A non-zero exit
// must be reported as *ExitFailure; any other error means the command
// could not run at all (missing binary, PATH broken) and is treated as
// gate-infra failure. It is a field so tests can substitute fakes.
type ExecFunc func(ctx context.Context, dir string, argv ...string) (string, error)

// RemoteExecFunc runs a shell command (sh -lc) in the workspace dir of a
// worker host, with env added to its environment and timeout enforced on the
// host, and returns combined output. A non-zero exit must be reported as
// *ExitFailure. Any other error means the command did not finish; it must
// wrap remote.ErrUnreachable when the host could not be contacted.
type RemoteExecFunc func(ctx context.Context, dir, command string, env []string, timeout time.Duration) (string, error)

// GHResult is the GitHub-side condition of a gh gate.
type GHResult int

// The GitHub gate conditions.
const (
	// GHPending means the run or PR has not reached a verdict yet.
	GHPending GHResult = iota
	// GHPass means the run succeeded or the PR merged.
	GHPass
	// GHFail means the run failed or was canceled, or the PR closed.
	GHFail
)

// GHChecker resolves a gh:run or gh:pr gate's condition. The default
// implementation shells to the gh CLI; the seam exists so bd's own gate
// machinery (bd gate check) can be wired in when a future tracker
// build advertises it, and for tests.
type GHChecker interface {
	// CheckRun reports the workflow-run condition of one immutable ref
	// (full commit SHA or run id).
	CheckRun(ctx context.Context, ref string) (GHResult, error)
	// CheckPR reports the pull-request condition of pr (number, url, or
	// branch).
	CheckPR(ctx context.Context, pr string) (GHResult, error)
	// ResolvePRHead returns the current head commit SHA of pr (number,
	// url, or branch), so a gh:run gate can judge the attempt's PR head
	// instead of a static branch ref.
	ResolvePRHead(ctx context.Context, pr string) (string, error)
}

// GhCLI implements GHChecker with the gh CLI. Queries evaluate CI status
// on the PR head, never local test output.
type GhCLI struct {
	// Bin is the gh binary path; empty means PATH lookup.
	Bin string
	// Dir is where gh runs; gh resolves the repository from it. Empty means
	// the current directory.
	Dir string
	// Exec is the execution seam; it returns gh's stdout. Nil runs gh.
	Exec ExecFunc
}

// ghRunJSON mirrors gh run view --json output.
type ghRunJSON struct {
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

// ghPrJSON mirrors gh pr view --json output.
type ghPrJSON struct {
	State string `json:"state"`
}

// ghPrHeadJSON mirrors gh pr view --json headRefOid output.
type ghPrHeadJSON struct {
	HeadRefOid string `json:"headRefOid"`
}

func (g *GhCLI) exec(ctx context.Context, argv ...string) (string, error) {
	fn := g.Exec
	if fn == nil {
		fn = ghExec
	}
	return fn(ctx, g.Dir, argv...)
}

// CheckRun implements GHChecker. A numeric ref is one run, read with gh run
// view; a commit SHA is judged by every run on that commit. A completed run
// with conclusion success passes; failure, cancellation, or a startup failure
// is red; anything else is pending. Execution errors (missing gh, unreachable
// API) are infra failures.
func (g *GhCLI) CheckRun(ctx context.Context, ref string) (GHResult, error) {
	if !isAllDigits(ref) {
		return g.checkCommit(ctx, ref)
	}
	out, err := g.exec(ctx, g.ghBin(), "run", "view", ref, "--json", "status,conclusion")
	if err != nil {
		return GHPending, fmt.Errorf("gh run view %s: %w", ref, err)
	}
	var run ghRunJSON
	if err := unmarshalStrict(out, &run); err != nil {
		return GHPending, fmt.Errorf("decode gh run %s: %w", ref, err)
	}
	return run.result(), nil
}

// maxCommitRuns is how many runs of one commit are read. A full page may hide
// more, so it never certifies green.
const maxCommitRuns = 100

// checkCommit judges a commit by its workflow runs, because gh run view takes
// only run ids. Any failed run is red. Otherwise every run must have finished,
// with at least one success; skipped and neutral runs do not count either way,
// and a commit without runs is still pending.
func (g *GhCLI) checkCommit(ctx context.Context, sha string) (GHResult, error) {
	out, err := g.exec(ctx, g.ghBin(), "run", "list", "--commit", sha, "--limit", strconv.Itoa(maxCommitRuns), "--json", "status,conclusion")
	if err != nil {
		return GHPending, fmt.Errorf("gh run list %s: %w", sha, err)
	}
	var runs []ghRunJSON
	if err := unmarshalStrict(out, &runs); err != nil {
		return GHPending, fmt.Errorf("decode gh runs for %s: %w", sha, err)
	}
	passed, pending := false, len(runs) >= maxCommitRuns
	for _, run := range runs {
		if run.Status == "completed" && (run.Conclusion == "skipped" || run.Conclusion == "neutral") {
			continue
		}
		switch run.result() {
		case GHFail:
			return GHFail, nil
		case GHPass:
			passed = true
		default:
			pending = true
		}
	}
	if passed && !pending {
		return GHPass, nil
	}
	return GHPending, nil
}

// result maps one workflow run to its gate condition.
func (run ghRunJSON) result() GHResult {
	if run.Status != "completed" {
		return GHPending
	}
	switch run.Conclusion {
	case "success":
		return GHPass
	case "failure", "cancelled", "canceled", "timed_out", "startup_failure":
		return GHFail
	default:
		return GHPending
	}
}

// CheckPR implements GHChecker: gh pr view <pr> --json state. MERGED passes,
// CLOSED is red, OPEN is pending. Execution errors are infra failures.
func (g *GhCLI) CheckPR(ctx context.Context, pr string) (GHResult, error) {
	out, err := g.exec(ctx, g.ghBin(), "pr", "view", pr, "--json", "state")
	if err != nil {
		return GHPending, fmt.Errorf("gh pr view %s: %w", pr, err)
	}
	var pull ghPrJSON
	if err := unmarshalStrict(out, &pull); err != nil {
		return GHPending, fmt.Errorf("decode gh pr %s: %w", pr, err)
	}
	switch pull.State {
	case "MERGED":
		return GHPass, nil
	case "CLOSED":
		return GHFail, nil
	default:
		return GHPending, nil
	}
}

// ghBin resolves the gh binary name.
func (g *GhCLI) ghBin() string {
	if g.Bin != "" {
		return g.Bin
	}
	return "gh"
}

// ResolvePRHead implements GHChecker: gh pr view <pr> --json headRefOid.
// The returned SHA is what a gh:run gate judges, so CI status is read at
// the attempt's PR head rather than a static branch ref. Execution and
// decode errors are infra failures.
func (g *GhCLI) ResolvePRHead(ctx context.Context, pr string) (string, error) {
	out, err := g.exec(ctx, g.ghBin(), "pr", "view", pr, "--json", "headRefOid")
	if err != nil {
		return "", fmt.Errorf("gh pr view %s: %w", pr, err)
	}
	var head ghPrHeadJSON
	if err := unmarshalStrict(out, &head); err != nil {
		return "", fmt.Errorf("decode gh pr %s head: %w", pr, err)
	}
	if head.HeadRefOid == "" {
		return "", fmt.Errorf("gh pr view %s: no headRefOid in output", pr)
	}
	return head.HeadRefOid, nil
}

// Runner is the gate evaluator behind symphony's GateEvaluator seam. On
// every settled turn it judges the attempt against the gate revision
// pinned at claim time and performs the hub writeback for the verdict:
// green closes (CAS-guarded) and tombstones; red writes the rejection
// back as a hub comment so the next attempt's reconstructed context
// explains it; error returns GateErr without parking the issue — the
// caller owns re-evaluation timing — escalating to needs-human when the
// consecutive-error or consecutive-deferral counter exceeds its
// threshold.
type Runner struct {
	// Dir is the formulas directory holding *.formula.toml files.
	Dir string
	// Hub performs every tracker writeback.
	Hub Hub
	// Esc counts attempts and escalation counters.
	Esc *Escalator
	// Actor is the claim identity used to CAS-guard closes.
	Actor string
	// Gh resolves gh gate conditions; nil uses the gh CLI.
	Gh GHChecker
	// Exec runs shell gate commands; nil uses OsExec.
	Exec ExecFunc
	// Remote returns the executor for shell gates whose workspace is on the
	// named worker host. When it is nil, such gates fail as infrastructure
	// errors; they never run locally. The gh gates query GitHub without
	// using the workspace, so they always run on this host.
	Remote func(host string) (RemoteExecFunc, error)
	// CheckTimeout bounds each external gate check, separately from tracker writeback.
	// Non-positive values use the tracker command timeout.
	CheckTimeout time.Duration
	// Review executes review gate sessions; its zero value uses the local
	// process runner.
	Review ReviewRunner
	// ReviewBuilder optionally supplies the attempt's builder harness/model
	// for self-review rejection when GateRequest.Builder is empty; it is a
	// fallback for callers that cannot populate the request directly.
	ReviewBuilder func(symphony.GateRequest) symphony.HarnessChoice
	// Log is the diagnostics sink.
	Log *slog.Logger

	mu   sync.Mutex
	pins map[symphony.Revision][]Spec
}

// NewRunner assembles a Runner.
func NewRunner(dir string, hub Hub, esc *Escalator, actor string, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	if esc == nil {
		esc = NewEscalator(nil)
	}
	return &Runner{
		Dir:   dir,
		Hub:   hub,
		Esc:   esc,
		Actor: actor,
		Exec:  OsExec,
		Log:   log,
		pins:  map[symphony.Revision][]Spec{},
	}
}

// Pin snapshots the current formulas directory under rev. The snapshot is
// the gate revision an attempt is judged by when the symphony loop passes
// the same revision in its gate request.
func (r *Runner) Pin(rev symphony.Revision) error {
	specs, err := LoadDir(r.Dir)
	if err != nil {
		return fmt.Errorf("pin gate revision %s: %w", rev, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pins == nil {
		r.pins = map[symphony.Revision][]Spec{}
	}
	r.pins[rev] = specs
	return nil
}

// ensurePin makes claim-time pinning engage through the request path: the
// first evaluation carrying rev snapshots the formulas directory under
// it, and later evaluations with the same rev are judged by that
// snapshot even if the operator edits the formulas mid-attempt. An empty
// revision always reads the live directory.
func (r *Runner) ensurePin(rev symphony.Revision) ([]Spec, error) {
	if rev == "" {
		return LoadDir(r.Dir)
	}
	r.mu.Lock()
	pinned, ok := r.pins[rev]
	r.mu.Unlock()
	if ok {
		return pinned, nil
	}
	specs, err := LoadDir(r.Dir)
	if err != nil {
		return nil, fmt.Errorf("pin gate revision %s: %w", rev, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pins == nil {
		r.pins = map[symphony.Revision][]Spec{}
	}
	if existing, exists := r.pins[rev]; exists {
		return existing, nil
	}
	r.pins[rev] = specs
	return specs, nil
}

// ShouldDispatch reports whether an issue may enter the dispatch front.
// A tombstoned issue (closed green and cleaned up) must not be
// re-dispatched even if its record was later purged.
func (r *Runner) ShouldDispatch(ctx context.Context, issue string) (bool, error) {
	ok, err := r.Hub.IsTombstoned(ctx, issue)
	if err != nil {
		return false, fmt.Errorf("tombstone check %s: %w", issue, err)
	}
	return !ok, nil
}

// Evaluate implements symphony.GateEvaluator. The returned outcome's
// verdict is the three-valued gate decision; infra failures are themselves
// the error verdict. The error return is nil except when the workspace's
// worker host is unreachable: it then wraps remote.ErrUnreachable, and the
// failure is not counted toward escalation, because it says nothing about
// the gate. On GateErr the runner performs no writeback that parks or re-routes the
// issue: the caller owns re-evaluation timing (the loop retries the
// gate), so a defer here would collide with the caller's own retry
// scheduling and reconcile.
//
// A request with a Stage judges one step of a multi-stage run. Red and error
// verdicts are written back as for a whole run, but green leaves the issue open.
// The issue's escalation counters are not used for its errors, because parallel
// stages would reset and advance each other's streaks: the caller counts them
// per stage and sets LastTry.
func (r *Runner) Evaluate(ctx context.Context, req symphony.GateRequest) (symphony.GateOutcome, error) {
	var specs []Spec
	var err error
	// A checkpoint round-trips an absent snapshot as JSON null, which is not a
	// snapshot: fall through to the live formulas directory.
	if snapshot := bytes.TrimSpace(req.GateSpec); len(snapshot) > 0 && string(snapshot) != "null" {
		err = json.Unmarshal(req.GateSpec, &specs)
	} else {
		specs, err = r.ensurePin(req.Revision)
	}
	if err != nil {
		return r.settleErr(ctx, req, "gate config unreadable: "+err.Error(), true)
	}
	if len(specs) == 0 {
		// Without a gate the claim of completion is unverifiable: never
		// auto-green, park the issue instead.
		return r.settleErr(ctx, req, "no gate formulas configured in "+r.Dir, true)
	}

	verdict := symphony.GateGreen
	var output, errOutput string
	var infra, anyRed, reviewEscalated bool
	for _, spec := range specs {
		v, out, isInfra, parked, err := r.evaluateSpec(ctx, spec, req)
		if errors.Is(err, remote.ErrUnreachable) {
			return symphony.GateOutcome{Verdict: symphony.GateErr, Output: out}, fmt.Errorf("gate on host %s: %w", req.Host, err)
		}
		if v == symphony.GateErr {
			// An error dominates: a partially observed gate set cannot
			// certify green, and a red under infra failure would consume
			// an attempt unfairly.
			if errOutput == "" {
				errOutput = out
			}
			verdict = symphony.GateErr
			infra = infra || isInfra
			continue
		}
		if v == symphony.GateRed {
			anyRed = true
			reviewEscalated = reviewEscalated || parked
			if output == "" {
				output = out
			}
		}
	}
	if verdict == symphony.GateErr {
		return r.settleErr(ctx, req, errOutput, infra)
	}
	if anyRed {
		return r.settleRed(ctx, req, output, reviewEscalated)
	}
	if req.Stage != "" {
		return symphony.GateOutcome{Verdict: symphony.GateGreen, Output: output}, nil
	}
	return r.settleGreen(ctx, req, output)
}

// logReviewGate emits one diagnostic line after a reviewer returned a
// result, with the gate's name, reviewer, model, result and duration.
func (r *Runner) logReviewGate(req symphony.GateRequest, spec Spec, result ReviewResult, duration time.Duration) {
	logger := r.Log
	if logger == nil {
		logger = slog.Default()
	}
	name := spec.Name
	if name == "" {
		name = spec.Config.Kind.String()
	}
	reviewer := ParseReviewIdentity(spec.Config.Reviewer.Name, spec.Config.Reviewer.Model)
	attrs := []any{
		"issue", req.Issue.ID,
		"gate", name,
		"reviewer", reviewer.String(),
		"result", string(result.Verdict),
		"duration", duration.String(),
	}
	if reviewer.Model != "" {
		attrs = append(attrs, "model", reviewer.Model)
	}
	logger.Info("review gate checked", attrs...)
}

// evaluateSpec runs one gate spec and returns its verdict, output, whether
// a GateErr verdict was an infra failure (as opposed to a pending external
// condition), and whether a red verdict already parked the issue in
// needs-human (the review cycle cap). The error is the shell command's, when
// it could not be judged.
func (r *Runner) evaluateSpec(ctx context.Context, spec Spec, req symphony.GateRequest) (symphony.GateVerdict, string, bool, bool, error) {
	cfg := spec.Config
	reviewBound := cmp.Or(max(req.CheckTimeout, 0), max(r.CheckTimeout, 0))
	bound := reviewBound
	if bound <= 0 {
		bound = tracker.DefaultCommandTimeout
	}
	if cfg.Kind == KindReview {
		return r.evaluateReviewGate(ctx, spec, req, reviewBound)
	}
	if cfg.Kind == KindShell {
		out, err := r.runShell(ctx, cfg.Command, req, bound)
		if err == nil {
			return symphony.GateGreen, trimSpace(out), false, false, nil
		}
		var exit *ExitFailure
		if errors.As(err, &exit) {
			return symphony.GateRed, boundOutput(trimSpace(exit.Output)), false, false, nil
		}
		return symphony.GateErr, err.Error(), true, false, err
	}
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	verdict, out, infra := r.evaluateGH(ctx, req.Workspace, cfg)
	return verdict, out, infra, false, nil
}

// CheckStage implements symphony.StageChecker: exit 0 runs the stage, exit 1
// skips it, and any other result is an error. No gate runs after an error, so
// the attempt cap is applied here.
func (r *Runner) CheckStage(ctx context.Context, req symphony.GateRequest, command string) (bool, error) {
	bound := cmp.Or(max(req.CheckTimeout, 0), max(r.CheckTimeout, 0), tracker.DefaultCommandTimeout)
	_, err := r.runShell(ctx, command, req, bound)
	var exit *ExitFailure
	if errors.As(err, &exit) && exit.Code == 1 {
		return false, nil
	}
	if err != nil && ctx.Err() == nil && !errors.Is(err, remote.ErrUnreachable) {
		if attemptCap, reached := r.attemptCap(req); reached && !r.movedByGate(ctx, req.Issue.ID) {
			r.needsHumanAtCap(ctx, req, fmt.Sprintf("attempt cap %d reached and the when command still fails%s", attemptCap, atStage(req)), err.Error())
		}
	}
	return err == nil, err
}

// attemptCap returns the cap that applies to the run, and whether this attempt
// reaches it.
func (r *Runner) attemptCap(req symphony.GateRequest) (int, bool) {
	if req.AttemptCap > 0 {
		return req.AttemptCap, req.Attempt >= req.AttemptCap
	}
	return r.Esc.AttemptCap, r.Esc.CapReached(req.Attempt)
}

func (r *Runner) needsHumanAtCap(ctx context.Context, req symphony.GateRequest, reason, output string) {
	id := req.Issue.ID
	r.Log.Error("attempt cap reached, escalating to needs-human", "issue", id, "attempt", req.Attempt)
	if err := r.Hub.NeedsHuman(ctx, id, reason, output); err != nil {
		r.Log.Error("needs-human transition failed", "issue", id, "error", err)
	}
}

// runShell runs a shell gate where the workspace is.
func (r *Runner) runShell(ctx context.Context, command string, req symphony.GateRequest, timeout time.Duration) (string, error) {
	if req.Host != symphony.LocalHost {
		if r.Remote == nil {
			return "", fmt.Errorf("no executor for worker host %s", req.Host)
		}
		run, err := r.Remote(req.Host)
		if err != nil {
			return "", err
		}
		// The host enforces the timeout; a local deadline would cut off its report.
		return run(ctx, req.Workspace, command, []string{"LAMBE_ISSUE_ID=" + req.Issue.ID}, timeout)
	}
	fn := r.Exec
	if fn == nil {
		fn = OsExec
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Pass the issue ID as data, then restore the gate's empty positional arguments.
	return fn(ctx, req.Workspace, "sh", "-lc", `export LAMBE_ISSUE_ID="$1"; shift; `+command, "sh", req.Issue.ID)
}

// evaluateGH judges a gh gate; its results are as for evaluateSpec.
func (r *Runner) evaluateGH(ctx context.Context, workspace string, cfg Config) (symphony.GateVerdict, string, bool) {
	switch cfg.Kind {
	case KindGhRun:
		checker := r.ghChecker(workspace)
		ref := cfg.Ref
		if cfg.PR != "" {
			// Judge the attempt's PR head, never a static branch ref.
			head, herr := checker.ResolvePRHead(ctx, cfg.PR)
			if herr != nil {
				return symphony.GateErr, "gh:run pr " + cfg.PR + ": " + herr.Error(), true
			}
			ref = head
		}
		res, err := checker.CheckRun(ctx, ref)
		return ghVerdict(res, err, "gh:run "+ref)
	case KindGhPr:
		res, err := r.ghChecker(workspace).CheckPR(ctx, cfg.PR)
		return ghVerdict(res, err, "gh:pr "+cfg.PR)
	default:
		return symphony.GateErr, "unknown gate kind", true
	}
}

// ghVerdict maps a GitHub condition to the three-valued outcome. Checker
// errors are infra failures; GHPending defers without an infra count.
func ghVerdict(res GHResult, err error, what string) (symphony.GateVerdict, string, bool) {
	switch {
	case err != nil:
		return symphony.GateErr, what + ": " + err.Error(), true
	case res == GHPass:
		return symphony.GateGreen, what + ": green", false
	case res == GHFail:
		return symphony.GateRed, what + ": failed", false
	default:
		return symphony.GateErr, what + ": still pending", false
	}
}

// ghChecker resolves the gh checker with its default: the gh CLI in the
// attempt's checkout. A service manager starts the daemon outside any
// repository, where gh cannot resolve a PR number, branch, or run. A
// workspace that is not a checkout keeps the daemon's directory.
func (r *Runner) ghChecker(workspace string) GHChecker {
	if r.Gh == nil {
		if _, err := os.Stat(filepath.Join(workspace, ".git")); workspace == "" || err != nil {
			workspace = ""
		}
		return &GhCLI{Dir: workspace}
	}
	return r.Gh
}

// settleGreen closes the issue behind the actor's claim, tombstones it,
// and resets escalation counters. A close race means someone else already
// closed it: the runner re-reads the issue status — already closed means
// the race winner finished the same terminal transition, so the
// completion stands (returned green, without a tombstone: the close
// winner owns it); anything else (someone re-opened it or holds it
// in_progress) surfaces GateErr so the caller re-reconciles instead of
// treating the issue as terminal here.
func (r *Runner) settleGreen(ctx context.Context, req symphony.GateRequest, output string) (symphony.GateOutcome, error) {
	id := req.Issue.ID
	err := r.Hub.Close(ctx, id, r.Actor, "gate green")
	if errors.Is(err, ErrCloseComment) && ctx.Err() == nil {
		// The issue is closed. Reporting a gate error would re-run the gate
		// and could escalate, reopening finished work as needs-human.
		r.Log.Warn("gate green close reason not recorded", "issue", id, "error", err)
		err = nil
	}
	if err != nil {
		if errors.Is(err, ErrCloseRace) {
			status, serr := r.Hub.IssueStatus(ctx, id)
			switch {
			case serr != nil:
				r.Log.Warn("gate green close lost race; status re-read failed", "issue", id, "error", serr)
			case status == StatusClosed:
				r.Log.Info("gate green close lost race; issue already terminal, completion stands", "issue", id)
				return symphony.GateOutcome{Verdict: symphony.GateGreen, Output: output}, nil
			default:
				r.Log.Info("gate green close lost race; issue not terminal, deferring to reconcile", "issue", id, "status", status)
			}
			return symphony.GateOutcome{Verdict: symphony.GateErr, Output: "close lost race: another actor already closed the issue"}, nil
		}
		r.Log.Error("gate green close failed, reporting gate error", "issue", id, "error", err)
		return r.settleErr(ctx, req, "close failed: "+err.Error(), true)
	}
	if err := r.Hub.Tombstone(ctx, id); err != nil {
		r.Log.Warn("tombstone write failed", "issue", id, "error", err)
	}
	if err := r.Esc.ResetCounters(ctx, id); err != nil {
		r.Log.Warn("counter reset failed", "issue", id, "error", err)
	}
	return symphony.GateOutcome{Verdict: symphony.GateGreen, Output: output}, nil
}

// settleRed writes the rejection back to the issue as a hub comment so
// the next attempt's reconstructed context explains it, and escalates to
// needs-human at the attempt cap. The red verdict itself consumes the
// attempt budget in the caller.
func (r *Runner) settleRed(ctx context.Context, req symphony.GateRequest, output string, reviewEscalated bool) (symphony.GateOutcome, error) {
	id := req.Issue.ID
	if err := r.Esc.ResetCounters(ctx, id); err != nil {
		r.Log.Warn("counter reset failed", "issue", id, "error", err)
	}
	if attemptCap, reached := r.attemptCap(req); reached && !reviewEscalated && !r.movedByGate(ctx, id) {
		r.needsHumanAtCap(ctx, req, fmt.Sprintf("attempt cap %d reached with the gate still red%s", attemptCap, atStage(req)), output)
		return symphony.GateOutcome{Verdict: symphony.GateRed, Output: output}, nil
	}
	body := fmt.Sprintf("lambe gate rejected attempt %d%s.\nGate output:\n%s", req.Attempt, atStage(req), boundOutput(output))
	if err := r.Hub.Comment(ctx, id, body); err != nil {
		r.Log.Error("rejection comment failed", "issue", id, "error", err)
	}
	return symphony.GateOutcome{Verdict: symphony.GateRed, Output: output}, nil
}

// movedByGate reports whether the gate command itself took the issue out of
// in_progress, for example to needs-human with its own reason. That decision
// stands, so the attempt cap must not write over it.
func (r *Runner) movedByGate(ctx context.Context, id string) bool {
	status, err := r.Hub.IssueStatus(ctx, id)
	if err != nil {
		r.Log.Warn("status read before escalation failed", "issue", id, "error", err)
		return false
	}
	return status != "" && status != tracker.StatusInProgress
}

// atStage names the stage of a stage gate in text for people.
func atStage(req symphony.GateRequest) string {
	if req.Stage == "" {
		return ""
	}
	return fmt.Sprintf(" at stage %q", req.Stage)
}

// settleErr records the undecided-gate outcome without consuming the
// attempt budget, counting infra failures and pending-condition deferrals
// separately; either counter past its threshold escalates to
// needs-human so deferral is never an infinite silent loop. So does the
// caller's last try, whatever the counters say: a streak that mixes both kinds
// ends the run before either counter is full. It performs
// no parking writeback: GateErr is returned bare and the caller owns
// re-evaluation timing, so the gate must not defer the issue out from
// under the caller's retry schedule.
func (r *Runner) settleErr(ctx context.Context, req symphony.GateRequest, output string, infra bool) (symphony.GateOutcome, error) {
	id := req.Issue.ID
	var escalated bool
	var err error
	switch {
	case req.Stage != "":
	case infra:
		escalated, err = r.Esc.RecordGateError(ctx, id)
	default:
		escalated, err = r.Esc.RecordDeferral(ctx, id)
	}
	if err != nil {
		r.Log.Warn("escalation counter update failed", "issue", id, "error", err)
	}
	// An interrupted evaluation is repeated later and says nothing about the gate.
	escalated = escalated || (req.LastTry && ctx.Err() == nil)
	if escalated {
		reason := "consecutive gate errors exceeded the escalation threshold"
		if !infra {
			reason = "consecutive gate deferrals exceeded the escalation threshold"
		}
		reason += atStage(req)
		r.Log.Error("gate escalation threshold reached", "issue", id, "infra", infra)
		if nhErr := r.Hub.NeedsHuman(ctx, id, reason, output); nhErr != nil {
			r.Log.Error("needs-human transition failed", "issue", id, "error", nhErr)
		}
		return symphony.GateOutcome{Verdict: symphony.GateErr, Output: output}, nil
	}
	return symphony.GateOutcome{Verdict: symphony.GateErr, Output: output}, nil
}

// compile-time seam checks.
var (
	_ symphony.GateEvaluator = (*Runner)(nil)
	_ symphony.StageChecker  = (*Runner)(nil)
)

// FinalizeCompletion repairs bookkeeping after an owned issue was durably
// closed before the supervisor could finish its green transition.
func (r *Runner) FinalizeCompletion(ctx context.Context, issueID string) error {
	if err := r.Hub.Tombstone(ctx, issueID); err != nil {
		return err
	}
	return r.Esc.ResetCounters(ctx, issueID)
}
