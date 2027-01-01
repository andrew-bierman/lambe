package symphony

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/proc"
)

// stageState is the progress of one stage within a run.
type stageState string

const (
	stagePending   stageState = ""
	stageRunning   stageState = "running"
	stageGating    stageState = "gating" // settled; its gates have not decided yet
	stageCompleted stageState = "completed"
	stageFailed    stageState = "failed"
	stageSkipped   stageState = "skipped" // an upstream stage failed
)

// whenAnswer is the decision of a stage's when command.
type whenAnswer string

const (
	whenRun  whenAnswer = "run"
	whenSkip whenAnswer = "skip" // completed without an agent
)

// stageRun is the durable progress of one stage. It mirrors the fields a
// session keeps for a single-stage run.
type stageRun struct {
	State         stageState `json:"state,omitempty"`
	Turn          int        `json:"turn,omitempty"`
	Thread        string     `json:"thread,omitempty"`
	ThreadHarness string     `json:"thread_harness,omitempty"`
	// Output is the agent's final message, bounded by maxStageOutput.
	Output     string   `json:"output,omitempty"`
	LastGate   string   `json:"last_gate,omitempty"`
	GateErrors int      `json:"gate_errors,omitempty"`
	Failover   failover `json:"failover,omitzero"`
	// When is what the stage's when command decided in this attempt.
	When whenAnswer `json:"when,omitempty"`
	// PGID and ProcessIdentity identify the stage's last agent, for recovery.
	PGID            int    `json:"pgid,omitempty"`
	ProcessIdentity string `json:"process_identity,omitempty"`
}

// clone copies the failover state, which selection modifies in place.
func (f failover) clone() failover {
	f.Tried, f.Limited, f.History = slices.Clone(f.Tried), maps.Clone(f.Limited), slices.Clone(f.History)
	return f
}

// restartStages makes every stage run again in the next attempt. Each keeps
// its conversation, as a single-stage run does.
func restartStages(stages map[string]stageRun) map[string]stageRun {
	restarted := make(map[string]stageRun, len(stages))
	for id, run := range stages {
		run.State, run.Turn, run.Output, run.LastGate, run.GateErrors, run.When = stagePending, 0, "", "", 0, ""
		run.Failover = run.Failover.clone()
		run.Failover.Reselect = true
		restarted[id] = run
	}
	return restarted
}

// resumeStages prepares saved progress for another pass. Completed stages and
// settled output waiting for a gate are kept. An interrupted turn is replayed;
// a failed or skipped stage starts over.
func resumeStages(stages map[string]stageRun, nextAttempt bool) map[string]stageRun {
	resumed := make(map[string]stageRun, len(stages))
	for id, run := range stages {
		switch run.State {
		case stageCompleted, stageGating:
		case stageRunning:
			run.Turn = max(0, run.Turn-1)
			run.State = stagePending
		case stagePending:
			// Already rewound by a pass that ended before the stage ran again.
		case stageFailed, stageSkipped:
			run.Turn, run.GateErrors, run.State, run.When = 0, 0, stagePending, ""
		}
		if nextAttempt && run.State == stagePending {
			run.Turn = 0
			run.Failover = run.Failover.clone()
			run.Failover.Reselect = true
		}
		resumed[id] = run
	}
	return resumed
}

// activeStages lists the stages in progress, in declaration order.
func activeStages(s *session) string {
	var ids []string
	for _, stage := range s.wf.Stages {
		if state := s.stages[stage.ID].State; state == stageRunning || state == stageGating {
			ids = append(ids, stage.ID)
		}
	}
	return strings.Join(ids, ", ")
}

// stageExit says how a stage left the pass.
type stageExit int

const (
	stageExitDone      stageExit = iota
	stageExitFailed              // consumes the attempt
	stageExitPaused              // resumes within the attempt
	stageExitDeferred            // waits for a provider limit
	stageExitEscalated           // its gate cannot be evaluated; a human is needed
	stageExitParked              // the provider refused it for good; parked for a human
)

type stageResult struct {
	id     string
	exit   stageExit
	reason string
	until  time.Time // stageExitDeferred only
	// lost reports that the worker host could not be contacted.
	lost bool
}

// stagePass executes the stage graph for one run of a worker. The scheduler
// runs on the worker's goroutine and each stage on its own; mu guards the
// session's stages and every checkpoint written meanwhile.
type stagePass struct {
	w         *worker
	s         *session
	workspace string
	log       *slog.Logger
	order     []string
	stages    map[string]Stage
	mu        sync.Mutex
	// parkMu and parked keep parallel refusals from parking the issue twice.
	parkMu sync.Mutex
	parked bool
}

// runStages runs the workflow's stage graph inside the current attempt. When
// every stage has completed, the run's own gates judge the result, exactly as
// they judge a settled single-stage run.
func (w *worker) runStages(ctx, daemonCtx context.Context, s *session, nextAttempt bool, spaces Workspaces, ws *Workspace, log *slog.Logger) {
	order, err := StageOrder(s.wf.Stages)
	if err != nil {
		spaces.RunAfterRun(daemonCtx, ws.Dir, s.wf.Hooks)
		w.fail(s, err.Error())
		return
	}
	p := &stagePass{w: w, s: s, workspace: ws.Dir, log: log, order: order, stages: map[string]Stage{}}
	for _, stage := range s.wf.Stages {
		p.stages[stage.ID] = stage
	}
	s.stages = resumeStages(s.stages, nextAttempt)

	ended := p.run(ctx)
	w.interrupted = ctx.Err() != nil
	if !slices.ContainsFunc(ended, func(res stageResult) bool { return res.lost }) {
		spaces.RunAfterRun(daemonCtx, ws.Dir, s.wf.Hooks)
	}

	byExit := map[stageExit][]stageResult{}
	for _, res := range ended {
		byExit[res.exit] = append(byExit[res.exit], res)
	}
	switch {
	case len(byExit[stageExitParked]) > 0:
		// A failed park falls back to stageExitFailed, so reaching here means
		// the issue is parked: the coordinator releases the claim and keeps
		// the workspace, and nothing is retried.
		w.interrupted = false
	case len(byExit[stageExitFailed]) > 0:
		// The failure is settled even if the rest of the pass was cut short.
		w.interrupted = false
		w.fail(s, p.failure(byExit[stageExitFailed]))
	case w.interrupted:
		// Before an escalation: that needs a live context to release the claim.
		w.postpone(s, RetryContinuation)
	case len(byExit[stageExitEscalated]) > 0:
		w.settling.Store(true)
		w.terminal(ctx, s, "gate escalation")
	case len(byExit[stageExitDeferred]) > 0:
		first := slices.MinFunc(byExit[stageExitDeferred], func(a, b stageResult) int { return a.until.Compare(b.until) })
		w.deferRun(ctx, s, first.until, fmt.Sprintf("stage %q: %s", first.id, first.reason), log)
	case !p.completed(p.order):
		w.postpone(s, RetryContinuation)
	default:
		w.evaluateGate(ctx, s, p.finalOutput(), log)
	}
}

// run starts stages as their dependencies complete and returns the ones that
// did not. After the first of those it starts nothing more, but lets running
// stages finish so that their work is kept.
func (p *stagePass) run(ctx context.Context) []stageResult {
	results := make(chan stageResult)
	running := map[string]bool{}
	budget := p.w.loop.Budget
	extra := 0 // budget slots held beyond the worker's own
	var ended []stageResult
	for {
		for _, id := range p.order {
			if len(ended) > 0 || ctx.Err() != nil {
				break
			}
			if running[id] || p.completed([]string{id}) || !p.completed(p.stages[id].DependsOn) || !p.canJoin(id, running) {
				continue
			}
			if len(running) > extra && budget != nil {
				if !budget.TryAcquire() {
					break // a slot frees up at the latest when a stage ends
				}
				extra++
			}
			running[id] = true
			go func() {
				res := p.exec(ctx, id)
				res.id = id
				results <- res
			}()
		}
		if len(running) == 0 {
			return ended
		}
		res := <-results
		delete(running, res.id)
		if extra > max(0, len(running)-1) {
			extra--
			budget.Release()
		}
		if res.exit != stageExitDone {
			ended = append(ended, res)
		}
	}
}

// canJoin reports whether a ready stage may start beside the running ones.
// Stages share a workspace, so only stages marked parallel overlap. A worker
// host tracks one agent per workspace, so stages there never do.
func (p *stagePass) canJoin(id string, running map[string]bool) bool {
	if len(running) == 0 {
		return true
	}
	if !p.stages[id].Parallel || p.s.host != LocalHost || len(running) >= p.s.wf.MaxConcurrentAgents {
		return false
	}
	for other := range running {
		if !p.stages[other].Parallel {
			return false
		}
	}
	return true
}

func (p *stagePass) get(id string) stageRun {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.s.stages[id]
}

// update changes one stage's progress and saves the run.
func (p *stagePass) update(id string, change func(*stageRun)) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	run := p.s.stages[id]
	change(&run)
	p.s.stages[id] = run
	return p.w.loop.saveCheckpoint(p.s, checkpointRunning, nil)
}

func (p *stagePass) completed(ids []string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !slices.ContainsFunc(ids, func(id string) bool { return p.s.stages[id].State != stageCompleted })
}

// outputs returns the completed stages among ids in topological order.
func (p *stagePass) outputs(include func(id string) bool) []completedStage {
	p.mu.Lock()
	defer p.mu.Unlock()
	var done []completedStage
	for _, id := range p.order {
		if include(id) {
			done = append(done, completedStage{id: id, output: p.s.stages[id].Output})
		}
	}
	return done
}

// finalOutput is what the run's gates see: the output of the stages nothing
// else depends on. A stage its when command skipped has none, so the stages
// before it count instead.
func (p *stagePass) finalOutput() string {
	upstream := map[string]bool{}
	for _, stage := range p.stages {
		for _, dep := range stage.DependsOn {
			upstream[dep] = true
		}
	}
	last := map[string]bool{}
	var add func(id string)
	add = func(id string) {
		if p.get(id).When != whenSkip {
			last[id] = true
			return
		}
		for _, dep := range p.stages[id].DependsOn {
			add(dep)
		}
	}
	for _, id := range p.order {
		if !upstream[id] {
			add(id)
		}
	}
	final := p.outputs(func(id string) bool { return last[id] })
	if len(final) == 1 {
		return final[0].output
	}
	parts := make([]string, 0, len(final))
	for _, stage := range final {
		parts = append(parts, "Stage "+stage.id+":\n"+stage.output)
	}
	return strings.Join(parts, "\n\n")
}

// failure marks the stages downstream of the failed ones as skipped and
// describes the failure for the retry entry.
func (p *stagePass) failure(failed []stageResult) string {
	slices.SortFunc(failed, func(a, b stageResult) int {
		return slices.Index(p.order, a.id) - slices.Index(p.order, b.id)
	})
	var reasons, skipped []string
	for _, res := range failed {
		reasons = append(reasons, fmt.Sprintf("stage %q failed: %s", res.id, res.reason))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, id := range p.order {
		ancestors := stageAncestors(p.s.wf.Stages, id)
		if slices.ContainsFunc(failed, func(res stageResult) bool { return ancestors[res.id] }) {
			run := p.s.stages[id]
			run.State = stageSkipped
			p.s.stages[id] = run
			skipped = append(skipped, id)
		}
	}
	if len(skipped) > 0 {
		p.log.Info("stages skipped after an upstream failure", "stages", skipped)
		// First, because a long reason is cut at the end.
		return "skipped " + strings.Join(skipped, ", ") + "; " + strings.Join(reasons, "; ")
	}
	return strings.Join(reasons, "; ")
}

// exec takes one stage from its current state to an exit.
func (p *stagePass) exec(ctx context.Context, id string) stageResult {
	stage, log := p.stages[id], p.log.With("stage", id)
	if p.get(id).State != stageGating {
		if stage.When != "" && p.get(id).When != whenRun {
			wanted, res := p.wanted(ctx, stage, log)
			if !wanted {
				return res
			}
		}
		log.Info("stage started")
		res, settled := p.prompt(ctx, stage, log)
		// Nothing may change the workspace while the gates look at it, and no
		// stage agent outlives its stage.
		p.w.loop.closeRunnerSession(ctx, StageSessionID(p.s.issue.ID, id))
		if pgid := p.get(id).PGID; pgid != 0 && !proc.GroupAlive(pgid) {
			// Forget it before the kernel can reuse the number.
			if err := p.update(id, func(run *stageRun) { run.PGID, run.ProcessIdentity = 0, "" }); err != nil {
				log.Error("persist stopped stage agent", "error", err)
			}
		}
		if !settled {
			return res
		}
	}
	res := p.judge(ctx, stage, log)
	if res.exit == stageExitDone {
		log.Info("stage completed")
	}
	return res
}

// wanted asks the stage's when command whether the stage should run, once per
// attempt: the stage's own work must not change the answer. Otherwise it returns
// how the stage left the pass: a skipped stage is completed with no output, and
// a command that decides neither way fails the stage.
func (p *stagePass) wanted(ctx context.Context, stage Stage, log *slog.Logger) (bool, stageResult) {
	l, s := p.w.loop, p.s
	checker, ok := l.Gates.(StageChecker)
	if !ok {
		return false, p.fail(stage.ID, "its when command cannot be run here", log)
	}
	req := GateRequest{Issue: s.issue, Attempt: s.attempt, Host: s.host, Workspace: p.workspace, Stage: stage.ID}
	if run := s.wf.Run; run != nil {
		req.CheckTimeout, req.AttemptCap = run.GateCheckTimeout, run.AttemptCap
	}
	// As in judge: this can move the issue to a human.
	p.w.stageGates.Add(1)
	defer p.w.stageGates.Add(-1)
	run, err := checker.CheckStage(ctx, req, stage.When)
	switch {
	case err != nil && ctx.Err() != nil:
		return false, stageResult{exit: stageExitPaused}
	case l.hostLost(ctx, s, err):
		return false, stageResult{exit: stageExitPaused, lost: true}
	case err != nil:
		return false, p.fail(stage.ID, "when: "+err.Error(), log)
	case run:
		if err := p.update(stage.ID, func(run *stageRun) { run.When = whenRun }); err != nil {
			log.Error("checkpoint failed; not starting stage", "error", err)
			return false, stageResult{exit: stageExitPaused}
		}
		return true, stageResult{}
	}
	// LastGate stays, for the stage that takes the work over.
	err = p.update(stage.ID, func(run *stageRun) {
		run.State, run.Output, run.GateErrors, run.When = stageCompleted, "", 0, whenSkip
	})
	if err != nil {
		log.Error("persist skipped stage", "error", err)
	}
	log.Info("stage not needed; its when command said no")
	return false, stageResult{exit: stageExitDone}
}

// fail records a stage failure.
func (p *stagePass) fail(id, reason string, log *slog.Logger) stageResult {
	return p.failWith(id, reason, log, func(*stageRun) {})
}

// failWith is fail with one more change saved in the same checkpoint.
func (p *stagePass) failWith(id, reason string, log *slog.Logger, change func(*stageRun)) stageResult {
	log.Info("stage failed", "reason", reason)
	err := p.update(id, func(run *stageRun) {
		run.State = stageFailed
		change(run)
	})
	if err != nil {
		log.Error("persist stage failure", "error", err)
	}
	return stageResult{exit: stageExitFailed, reason: reason}
}

// chain is the stage's harness followed by the run's fallbacks, or the run's
// own chain when the stage does not name one.
func (p *stagePass) chain(stage Stage) []HarnessChoice {
	inherited := p.s.wf.harnessChain()
	if stage.Harness.Name == "" {
		return inherited
	}
	chain := []HarnessChoice{stage.Harness}
	if len(inherited) > 1 {
		for _, choice := range inherited[1:] {
			if choice != stage.Harness {
				chain = append(chain, choice)
			}
		}
	}
	return chain
}

// prompt runs turns until the stage's agent settles, which it reports as true.
// It follows runTurn: a stage left in stageRunning replays its last turn.
func (p *stagePass) prompt(ctx context.Context, stage Stage, log *slog.Logger) (stageResult, bool) {
	l, s, id := p.w.loop, p.s, stage.ID
	chain := p.chain(stage)
	paused := stageResult{exit: stageExitPaused}
	for {
		before := p.get(id)
		choice, turn := before.Failover.clone(), before.Turn
		if len(chain) > 1 && choice.selecting() {
			l.admitHarness(s, &choice, chain, s.host, time.Now())
		}
		if choice.selectHarness(chain, time.Now(), l.harnessAvailable) {
			turn = 0 // another harness cannot continue the conversation
		}
		if turn >= s.wf.MaxTurns {
			return p.fail(id, "turn limit reached", log), false
		}
		turn++
		prompt, err := p.render(stage, before, turn)
		if err != nil {
			return p.fail(id, "prompt render failed: "+err.Error(), log), false
		}
		err = p.update(id, func(run *stageRun) {
			// A clone, because choice is modified after the turn while siblings
			// serialize the saved copy.
			run.State, run.Turn, run.Failover = stageRunning, turn, choice.clone()
			s.started = true
		})
		if err != nil {
			log.Error("checkpoint failed; not prompting agent", "error", err)
			return paused, false
		}
		begun := time.Now()
		res, err := l.Runner.RunTurn(ctx, TurnRequest{
			RecordThread: func(thread, backend string) error {
				if turn == 1 { // later turns reuse the stage's agent
					l.harnessStarted(s, choice.Active)
				}
				return p.update(id, func(run *stageRun) { run.Thread, run.ThreadHarness = thread, backend })
			},
			RecordAgent: func(pgid int) error {
				identity, err := proc.ProcessIdentity(pgid)
				if err != nil {
					return fmt.Errorf("read process identity: %w", err)
				}
				return p.update(id, func(run *stageRun) { run.PGID, run.ProcessIdentity = pgid, identity })
			},
			SessionID:     StageSessionID(s.issue.ID, id),
			Stage:         id,
			ThreadID:      before.Thread,
			ThreadHarness: before.ThreadHarness,
			Issue:         s.issue,
			Attempt:       s.attempt,
			Turn:          turn,
			Prompt:        prompt,
			Host:          s.host,
			Workspace:     p.workspace,
			Revision:      s.wf.Revision,
			Harness:       choice.Active,
			Run:           s.wf.Run,
			AgentMark:     s.agentMark,
		})
		lost := l.hostLost(ctx, s, err)
		rewind := errors.Is(err, ErrRestartFromFullPrompt)
		var next stageResult
		switch {
		case ctx.Err() != nil, rewind, errors.Is(err, proc.ErrBindingUnavailable):
			// Interrupted, or the agent never received the prompt.
			next = paused
		case errors.Is(err, ErrHarnessStart) && p.w.startFailed(s, &choice, chain, err):
			rewind = true
		case errors.Is(err, ErrHarnessStart) && p.w.startsExhausted(s) && p.parkRefused(ctx, id, turnFailure(res.Exit, err), log):
			next = stageResult{exit: stageExitParked, reason: turnFailure(res.Exit, err)}
		case res.Exit == TurnDeferred:
			switched, until, reason := p.w.limitReached(s, &choice, chain, res)
			rewind = switched
			if !switched {
				next = stageResult{exit: stageExitDeferred, until: until, reason: reason}
			}
		case err != nil && harness.PermanentFailure(err.Error()):
			reason := turnFailure(res.Exit, err)
			if p.parkRefused(ctx, id, reason, log) {
				next = stageResult{exit: stageExitParked, reason: reason}
			} else {
				next = stageResult{exit: stageExitFailed, reason: reason, lost: lost}
			}
		case err != nil || res.Exit != TurnSuccess:
			next = stageResult{exit: stageExitFailed, reason: turnFailure(res.Exit, err), lost: lost}
		default:
			choice.Tried = nil
			l.harnessWorked(s, choice.Active, begun)
		}
		settled := next.exit == stageExitDone && res.Exit == TurnSuccess && res.Settled
		parked := next.exit == stageExitParked
		err = p.update(id, func(run *stageRun) {
			run.Failover = choice.clone()
			if parked {
				run.State, run.Turn, run.Thread, run.ThreadHarness = stagePending, 0, "", ""
			} else if res.ThreadID != "" {
				run.Thread, run.ThreadHarness = res.ThreadID, res.ThreadHarness
			}
			if rewind {
				run.Turn = 0
			}
			if settled {
				run.State, run.Output = stageGating, truncate(res.Output, maxStageOutput)
			}
		})
		if err != nil {
			log.Error("persist stage progress", "error", err)
		}
		switch {
		case settled:
			return stageResult{}, true
		case parked:
			return next, false
		case next.exit == stageExitFailed:
			failed := p.fail(id, next.reason, log)
			failed.lost = next.lost
			return failed, false
		case next.exit != stageExitDone:
			return next, false
		case rewind:
			l.closeRunnerSession(ctx, StageSessionID(s.issue.ID, id))
		}
	}
}

// parkRefused parks an issue whose stage the provider refused for good and
// discards that stage's conversation. Parallel stages share one park; each
// refused stage still drops its own session. It reports false when the issue
// could not be parked, so the stage fails and retries as usual.
func (p *stagePass) parkRefused(ctx context.Context, id, reason string, log *slog.Logger) bool {
	p.parkMu.Lock()
	defer p.parkMu.Unlock()
	if !p.parked {
		if !p.w.parkRefused(ctx, p.s, fmt.Sprintf("stage %q failed: %s", id, reason), log) {
			return false
		}
		p.parked = true
	}
	p.w.discardConversation(ctx, StageSessionID(p.s.issue.ID, id))
	return true
}

// render builds a stage's full prompt, or the guidance between its turns.
func (p *stagePass) render(stage Stage, run stageRun, turn int) (string, error) {
	s := p.s
	if turn > 1 {
		gate := run.LastGate
		if gate == "" {
			gate = s.lastGate
		}
		return ContinuationGuidance(s.issue, s.attempt, gate)
	}
	ancestors := stageAncestors(s.wf.Stages, stage.ID)
	prompt, err := renderStagePrompt(s.wf.PromptBody, stage, s.issue, s.attempt,
		p.outputs(func(id string) bool { return slices.Contains(stage.DependsOn, id) }),
		p.outputs(func(id string) bool { return ancestors[id] }))
	if err != nil {
		return "", err
	}
	if s.lastGate != "" {
		prompt += "\n\nPrevious attempt was rejected by the gate. Gate output:\n" + s.lastGate
	}
	for _, id := range p.skippedBefore(stage) {
		if before := p.get(id); before.LastGate != "" {
			prompt += fmt.Sprintf("\n\nStage %q did this work before and its gate rejected it. Gate output:\n%s", id, before.LastGate)
		}
	}
	if run.LastGate != "" {
		prompt += "\n\nThe previous attempt at this stage was rejected by its gate. Gate output:\n" + run.LastGate
	}
	return prompt, nil
}

// skippedBefore lists the stages skipped by their when command directly before
// stage: the alternatives whose work it may be taking over.
func (p *stagePass) skippedBefore(stage Stage) []string {
	var skipped []string
	for _, dep := range stage.DependsOn {
		if p.get(dep).When == whenSkip && !slices.Contains(skipped, dep) {
			skipped = append(append(skipped, p.skippedBefore(p.stages[dep])...), dep)
		}
	}
	return skipped
}

// judge evaluates the stage's own gates on its settled output. A gate that
// cannot be evaluated is retried without prompting the agent again.
func (p *stagePass) judge(ctx context.Context, stage Stage, log *slog.Logger) stageResult {
	l, s, id := p.w.loop, p.s, stage.ID
	paused := stageResult{exit: stageExitPaused}
	complete := func() stageResult {
		err := p.update(id, func(run *stageRun) { run.State, run.GateErrors, run.LastGate = stageCompleted, 0, "" })
		if err != nil {
			log.Error("persist completed stage", "error", err)
		}
		return stageResult{exit: stageExitDone}
	}
	if len(stage.GateSpec) == 0 {
		if len(stage.Gates) > 0 {
			return p.fail(id, "its gates were not resolved when the issue was claimed", log)
		}
		return complete()
	}
	builder := p.get(id).Failover.Active
	if builder.Name == "" && builder.Model == "" {
		builder = s.failover.Active
	}
	builder = gateBuilderFor(l.Runner, s.issue, builder)
	req := GateRequest{
		Issue: s.issue, Attempt: s.attempt, Host: s.host, Workspace: p.workspace, Revision: s.wf.Revision,
		GateSpec: stage.GateSpec, Output: p.get(id).Output, Builder: builder, Stage: id, CheckTimeout: stage.GateCheckTimeout,
	}
	if run := s.wf.Run; run != nil {
		req.AttemptCap = run.AttemptCap
		if req.CheckTimeout <= 0 {
			req.CheckTimeout = run.GateCheckTimeout
		}
	}
	for {
		req.LastTry = p.get(id).GateErrors+1 >= gateEscalationThreshold
		// The verdict can move the issue to a human; a poll must not cut
		// that write short.
		p.w.stageGates.Add(1)
		outcome, err := l.Gates.Evaluate(ctx, req)
		p.w.stageGates.Add(-1)
		undecided := err != nil || outcome.Verdict == GateErr
		switch {
		case undecided && ctx.Err() != nil:
			return paused
		case l.hostLost(ctx, s, err):
			log.Warn("worker host unreachable during stage gate; holding the gate", "host", s.host, "error", err)
			return stageResult{exit: stageExitPaused, lost: true}
		case !undecided && outcome.Verdict == GateRed:
			if l.OnGateRed != nil {
				l.OnGateRed(s.issue.ID, s.attempt, fmt.Sprintf("stage %q: %s", id, outcome.Output))
			}
			return p.failWith(id, "gate rejected the stage", log, func(run *stageRun) { run.LastGate = outcome.Output })
		case !undecided:
			return complete()
		}
		errorCount := 0
		if perr := p.update(id, func(run *stageRun) { run.GateErrors++; errorCount = run.GateErrors }); perr != nil {
			log.Error("persist stage gate error", "error", perr)
		}
		log.Info("stage gate error, retrying gate", "error", err, "gate_output", outcome.Output, "consecutive", errorCount)
		if errorCount >= gateEscalationThreshold {
			log.Error("stage gate escalation threshold reached; parking for human review", "consecutive", errorCount)
			return stageResult{exit: stageExitEscalated, reason: outcome.Output}
		}
		select {
		case <-ctx.Done():
			return paused
		case <-time.After(l.ContinuationDelay):
		}
	}
}
