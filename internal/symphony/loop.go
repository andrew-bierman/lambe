package symphony

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/gofrs/flock"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/logging"
	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/remote"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// ErrRestartFromFullPrompt requests a full task prompt without consuming an attempt.
var ErrRestartFromFullPrompt = errors.New("saved conversation unavailable; restart with full task prompt")

// ErrHarnessStart marks a turn whose agent could not be started, so nothing
// was sent to it. The harness is at fault and not the task: it is missing,
// signed out or broken. Another harness can still do the work.
var ErrHarnessStart = errors.New("agent could not be started")

// ErrPromptNotTaken marks a turn whose agent started but failed before it
// accepted the prompt, so it did no work. The saved conversation may be at
// fault, so unlike ErrHarnessStart it says nothing about other tasks.
var ErrPromptNotTaken = errors.New("agent did not take the prompt")

// AgentRunner runs one agent turn in a workspace. Implementations own the
// agent process; the loop only sequences turns, prompts, and gates.
type AgentRunner interface {
	// RunTurn sends one prompt. A non-empty ThreadID continues the same
	// live thread; runners that support threading return their thread id.
	RunTurn(ctx context.Context, req TurnRequest) (TurnResult, error)
}

// SessionCloser is the optional runner teardown seam: runners that hold
// per-session resources (agent processes) implement it so the loop can
// release them when supervision of a session pauses (deferred turn, gate
// retry) or ends (terminal transition). The next turn for the issue
// reconstructs its resources from the session's durable state.
type SessionCloser interface {
	// CloseSession releases every resource the runner holds for the
	// session. It must be a no-op for a session with no live resources
	// and must not block unboundedly.
	CloseSession(ctx context.Context, sessionID string)
}

// CompletionFinalizer finishes durable bookkeeping after a gate closed an issue
// just before the supervisor stopped. It must be safe to call repeatedly.
type CompletionFinalizer interface {
	FinalizeCompletion(ctx context.Context, issueID string) error
}

// AgentHarnessResolver is an optional AgentRunner seam for runners that
// resolve an issue's harness outside the workflow failover chain, such as a
// daemon's configured default harness. The loop uses it to populate
// GateRequest.Builder when no failover choice is active.
type AgentHarnessResolver interface {
	// DefaultHarness reports the harness the runner would use for issue when
	// the turn request names none.
	DefaultHarness(issue tracker.Issue) HarnessChoice
}

// TurnRequest is one turn of an attempt.
type TurnRequest struct {
	// RecordThread saves the backend conversation and originating harness before prompting.
	RecordThread func(string, string) error `json:"-"`
	// RecordAgent, when set, saves the agent's process group before prompting,
	// so recovery can stop it. Stages set it because several agents of one
	// attempt can be alive, and the attempt record holds only one.
	RecordAgent func(pgid int) error `json:"-"`
	// SessionID keys the runner's session: the issue id, or StageSessionID.
	SessionID string
	// Stage names the workflow stage this turn belongs to; empty is a
	// single-stage run. Issue.ID is always the issue's own id.
	Stage         string
	ThreadID      string
	ThreadHarness string
	Issue         tracker.Issue
	Attempt       int
	Turn          int
	Prompt        string
	// Host names the worker host that holds Workspace; empty is this host.
	Host      string
	Workspace string
	Revision  Revision
	// Harness is the chain entry to run; empty uses the runner's default.
	Harness HarnessChoice
	// Run holds the pinned per-run settings; nil inherits everything.
	Run *RunSettings
	// AgentMark, when set, must reach the agent process as proc.AgentRunEnv.
	// It is private: never log it.
	AgentMark string `json:"-"`
}

// TurnExit classifies how a turn ended.
type TurnExit int

// Turn exit classifications.
const (
	TurnSuccess TurnExit = iota
	TurnFailure
	TurnTimeout
	TurnCanceled
	// TurnDeferred ends the attempt without consuming it: the runner
	// detected a condition (for example a suspected provider limit) whose
	// remedy is to park the issue until WakeAt and let the dispatch front
	// wake it, rather than burn retry attempts.
	TurnDeferred
)

// TurnResult reports the outcome of one turn. Settled carries the runner's
// completion signal (the agent declares the work finished); only settled
// turns are gated.
type TurnResult struct {
	ThreadHarness string
	ThreadID      string
	Exit          TurnExit
	Output        string
	Settled       bool
	// WakeAt is the earliest re-dispatch time for TurnDeferred turns;
	// zero substitutes DefaultDeferHorizon.
	WakeAt time.Time
}

// GateEvaluator judges a settled turn. Green is the only path to done.
type GateEvaluator interface {
	Evaluate(ctx context.Context, req GateRequest) (GateOutcome, error)
}

// StageChecker is an optional GateEvaluator seam: it runs a stage's when
// command in the workspace and reports whether the stage should run. An error
// means the command decided neither; at the attempt cap the checker has then
// also moved the issue to needs-human.
type StageChecker interface {
	CheckStage(ctx context.Context, req GateRequest, command string) (bool, error)
}

// GateRequest is the gate input for one settled turn.
type GateRequest struct {
	Issue   tracker.Issue
	Attempt int
	// Host names the worker host that holds Workspace; empty is this host.
	Host      string
	Workspace string
	Revision  Revision
	GateSpec  json.RawMessage
	Output    string
	// Builder is the harness/model that produced Output. Review gates use it
	// to prove cross-model separation when the gate config omits builder.
	Builder HarnessChoice
	// Stage names the workflow stage being judged. A green stage only lets the
	// graph continue: the evaluator must not complete the issue. Empty judges
	// the whole run.
	Stage string
	// LastTry reports that the caller gives the run up if the gate cannot be
	// decided this time. The evaluator must then hand the issue to a human:
	// nothing else would, and the released issue would be claimed afresh.
	LastTry bool
	// CheckTimeout and AttemptCap override the evaluator's own when positive.
	CheckTimeout time.Duration
	AttemptCap   int
}

// GateVerdict is the three-valued gate outcome.
type GateVerdict int

// Gate verdicts: green completes, red retries with the gate output as
// guidance and consumes the attempt, error retries the gate without
// consuming the attempt.
const (
	GateGreen GateVerdict = iota
	GateRed
	GateErr
)

// gateEscalationThreshold bounds consecutive gate-error retries for one
// session. A permanent condition (no gate configured, unreadable gate
// config) must park for a human instead of retrying forever; the count
// matches the escalator's own five-consecutive-occurrence threshold.
const gateEscalationThreshold = 5

// GateOutcome is one gate decision.
type GateOutcome struct {
	Verdict GateVerdict
	Output  string
}

// Formula is one responsibility definition read from a *.formula.toml file
// in the tracker's .beads/formulas/ directory.
type Formula struct {
	// Name is the formula file stem.
	Name string
	// Path is the formula file's absolute path.
	Path string
	// Command is the trigger: a shell command whose non-zero exit means
	// the trigger fired (for example a CI-status check).
	Command string
}

// formulaTOML mirrors the trigger table of a formula file.
type formulaTOML struct {
	Trigger struct {
		Command string `toml:"command"`
	} `toml:"trigger"`
}

// LoadFormulas reads every *.formula.toml under dir. An empty or missing
// directory yields no formulas.
func LoadFormulas(dir string) ([]Formula, error) {
	entries, err := os.ReadDir(dir) // #nosec G304 -- path is operator configuration
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read formulas: %w", err)
	}
	var formulas []Formula
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".formula.toml") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		var spec formulaTOML
		meta, err := toml.DecodeFile(path, &spec)
		if err != nil { // #nosec G304 -- path built from the configured formulas directory
			return nil, fmt.Errorf("decode formula %s: %w", path, err)
		}
		if !meta.IsDefined("trigger") {
			continue
		}
		if spec.Trigger.Command == "" {
			return nil, fmt.Errorf("formula %s: trigger.command is required", path)
		}
		formulas = append(formulas, Formula{
			Name:    strings.TrimSuffix(e.Name(), ".formula.toml"),
			Path:    path,
			Command: spec.Trigger.Command,
		})
	}
	return formulas, nil
}

// TriggerFired evaluates a formula trigger: the command runs under sh -lc
// with the formula's directory as cwd, and a non-zero exit means fired.
// Exit codes 126 and 127 are infrastructure failures (the command cannot
// be executed or found — a broken PATH, a missing gh), not a fired
// trigger: they return an error so the caller logs the trigger
// unavailable instead of materializing work on every tick.
func TriggerFired(ctx context.Context, f Formula) (bool, error) {
	if err := proc.WaitCommand(ctx, filepath.Dir(f.Path), "sh", "-lc", f.Command); err != nil {
		if ctx.Err() != nil {
			return false, fmt.Errorf("trigger %s unavailable: %w", f.Name, ctx.Err())
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			switch exitErr.ExitCode() {
			case 126, 127:
				return false, fmt.Errorf("trigger %s exited %d (command not executable or not found): %w", f.Name, exitErr.ExitCode(), err)
			}
			return true, nil
		}
		return false, fmt.Errorf("run trigger for %s: %w", f.Name, err)
	}
	return false, nil
}

// FormulaMaterializer materializes a formula's finite issues into the
// tracker so they enter the same two-read
// dispatch as any other work. Implementations own durable deduplication and re-arming.
type FormulaMaterializer interface {
	Materialize(ctx context.Context, f Formula) error
}

// BeadsMaterializer materializes through the bd CLI in the tracker
// directory. A durable ledger (.beads/lambe-materialized.json) records the
// poured root issue id per formula: bd mol pour is not deduped by bd itself
// (each invocation materializes a fresh issue set — issue #6), so the
// materializer skips a pour while the recorded root mol is still open and
// re-allowed once it closes. Re-arming is rate-limited by RefireInterval:
// a root that just closed (for example a close-race limbo the next tick
// misreads) must not rapid-fire fresh pours while upstream is still
// broken. Protos are ephemeral by default; both cook and pour support
// --dry-run, which callers can enable for a rehearsal pass.
type BeadsMaterializer struct {
	Bin    string
	Dir    string
	DryRun bool
	Log    *slog.Logger
	// RefireInterval is the minimum time between pours of the same
	// formula after its recorded root closes. Non-positive values use
	// DefaultRefireInterval.
	RefireInterval time.Duration
}

// DefaultRefireInterval is the default pour re-arm delay: three ticks of
// the default 10-second loop cadence, long enough for reconcile to
// settle a close-race limbo before the same formula pours again.
const DefaultRefireInterval = 30 * time.Second

// materializationLockWait bounds how long a tick waits for the
// materialization lock before giving up and letting the next tick retry.
const materializationLockWait = 2 * time.Second

// materializedEntry is one ledger record: the poured root mol and when.
type materializedEntry struct {
	Pending  bool   `json:"pending,omitempty"`
	RootID   string `json:"root_id"`
	PouredAt string `json:"poured_at"`
}

func (m *BeadsMaterializer) ledgerPath() string {
	return filepath.Join(m.Dir, ".beads", "lambe-materialized.json")
}

func (m *BeadsMaterializer) loadLedger() (map[string]materializedEntry, error) {
	out := map[string]materializedEntry{}
	raw, err := os.ReadFile(m.ledgerPath()) // #nosec G304 -- operator configured tracker state
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errors.New("materialization ledger is null")
	}
	return out, nil
}

func (m *BeadsMaterializer) saveLedger(entries map[string]materializedEntry) error {
	raw, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	path := m.ledgerPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".materialized-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if _, err = file.Write(raw); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

// pouredRootOpen reports the ledger's root issue id for name and whether it
// is still live (not closed). A tracker read failure counts as live: a
// flaky read must never cause a duplicate pour, and retries converge.
func (m *BeadsMaterializer) pouredRootOpen(ctx context.Context, entry materializedEntry) (string, bool, error) {
	if entry.RootID == "" {
		return "", false, nil
	}
	transport := tracker.NewShellTransport(m.Bin, m.Dir, "")
	result, err := transport.Show(ctx, entry.RootID)
	if err != nil {
		var exit *tracker.ExitError
		if errors.As(err, &exit) {
			for _, out := range []string{exit.Stdout, exit.Stderr} {
				var failure struct {
					Error  string `json:"error"`
					Schema int    `json:"schema_version"`
				}
				if json.Unmarshal([]byte(out), &failure) == nil && failure.Schema == 1 && failure.Error == "no issues found matching the provided IDs" {
					return entry.RootID, false, nil
				}
			}
		}
		return entry.RootID, true, fmt.Errorf("read materialized root %s: %w", entry.RootID, err)
	}
	res := string(result.Data)
	var payload struct {
		Status tracker.Status `json:"status"`
	}
	if strings.HasPrefix(strings.TrimSpace(res), "[") {
		var rows []struct {
			Status tracker.Status `json:"status"`
		}
		if err := json.Unmarshal([]byte(res), &rows); err != nil {
			return entry.RootID, true, err
		}
		if len(rows) == 0 {
			return entry.RootID, false, nil
		}
		if len(rows) != 1 {
			return entry.RootID, true, fmt.Errorf("materialized root lookup returned %d rows", len(rows))
		}
		payload.Status = rows[0].Status
	} else if err := json.Unmarshal([]byte(res), &payload); err != nil {
		return entry.RootID, true, err
	}
	if payload.Status == "" {
		return entry.RootID, true, errors.New("materialized root lookup omitted status")
	}
	return entry.RootID, payload.Status != tracker.StatusClosed, nil
}

// recoverPour looks for the molecule a pending pour may have created. bd
// titles a poured root with the formula's name.
func (m *BeadsMaterializer) recoverPour(ctx context.Context, name string, pending materializedEntry) (materializedEntry, bool, error) {
	pouredAt, err := time.Parse(time.RFC3339, pending.PouredAt)
	if err != nil {
		return pending, true, err
	}
	out, err := m.run(ctx, "list", "--all", "--type", "molecule", "--limit", "0", "--json")
	if err != nil {
		return pending, true, fmt.Errorf("list molecules: %w: %s", err, out)
	}
	var rows []struct {
		ID        string    `json:"id"`
		Title     string    `json:"title"`
		CreatedAt time.Time `json:"created_at"`
	}
	// bd may print warnings before the array.
	start := strings.Index(out, "[")
	if start < 0 {
		return pending, true, fmt.Errorf("list molecules: no JSON in %q", out)
	}
	if err := json.NewDecoder(strings.NewReader(out[start:])).Decode(&rows); err != nil {
		return pending, true, fmt.Errorf("list molecules: %w", err)
	}
	for _, row := range rows {
		// Both timestamps are truncated to the second.
		if row.Title == name && !row.CreatedAt.Before(pouredAt) {
			m.Log.Info("adopted the molecule of an interrupted pour", "formula", name, "root", row.ID)
			return materializedEntry{RootID: row.ID, PouredAt: pending.PouredAt}, true, nil
		}
	}
	m.Log.Warn("unresolved pour left no molecule; pouring again", "formula", name)
	return materializedEntry{}, false, nil
}

// run executes the bd CLI in the tracker directory. The first argv element
// is the bd subcommand; the binary path is prepended here so callers pass
// logical arguments only.
func (m *BeadsMaterializer) run(ctx context.Context, argv ...string) (string, error) {
	return proc.RunCommand(ctx, m.Dir, append([]string{m.Bin}, argv...)...)
}

// refireInterval resolves the configured or default re-arm delay.
func (m *BeadsMaterializer) refireInterval() time.Duration {
	if m.RefireInterval > 0 {
		return m.RefireInterval
	}
	return DefaultRefireInterval
}

// withinRefireWindow reports whether the formula's last pour happened
// less than the re-fire interval ago, so a root that just closed cannot
// trigger an immediate re-pour.
func (m *BeadsMaterializer) withinRefireWindow(entry materializedEntry) bool {
	pouredAt, err := time.Parse(time.RFC3339, entry.PouredAt)
	if err != nil {
		return false
	}
	return time.Since(pouredAt) < m.refireInterval()
}

// Materialize implements FormulaMaterializer. The formula name doubles
// as the proto id for bd mol pour, which resolves the formula file from
// Dir/.beads/formulas and creates the step issues in one command. bd
// prints "Root issue: <id>" for the poured mol root; that id anchors the
// dedup ledger.
func (m *BeadsMaterializer) Materialize(ctx context.Context, f Formula) error {
	deadline, limited := ctx.Deadline()
	minimumPourBudget := time.Until(deadline) / 2
	enoughTime := func() bool { return !limited || time.Until(deadline) >= minimumPourBudget }
	if m.DryRun {
		// Rehearsal pass: surface the pour command without side effects.
		_, err := m.run(ctx, "mol", "pour", f.Name, "--dry-run")
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	lock, err := m.materializationLock()
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()

	entries, err := m.loadLedger()
	if err != nil {
		return fmt.Errorf("read materialization ledger: %w", err)
	}
	entry, exists := entries[f.Name]
	if exists {
		if !entry.Pending && entry.RootID == "" {
			return fmt.Errorf("invalid materialization root for %s", f.Name)
		}
		if _, err := time.Parse(time.RFC3339, entry.PouredAt); err != nil {
			return fmt.Errorf("invalid materialization timestamp for %s: %w", f.Name, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if entry.Pending {
		// A pour was interrupted or failed. The tracker says which: adopt the
		// molecule it left, or forget the intent and pour again.
		if entry, exists, err = m.recoverPour(ctx, f.Name, entry); err != nil {
			return fmt.Errorf("recover unresolved pour of %s: %w", f.Name, err)
		}
		if exists {
			entries[f.Name] = entry
		} else {
			delete(entries, f.Name)
		}
		if err := m.saveLedger(entries); err != nil {
			return err
		}
	}
	if rootID, live, err := m.pouredRootOpen(ctx, entry); err != nil {
		return err
	} else if live {
		m.Log.Info("formula already materialized; root mol still open", "formula", f.Name)
		return nil
	} else if rootID != "" && m.withinRefireWindow(entry) {
		m.Log.Info("formula root closed but the last pour is inside the refire interval; skipping this cycle", "formula", f.Name, "root", rootID)
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !enoughTime() {
		return errors.New("insufficient control time to start a pour; retrying without side effects")
	}
	entries[f.Name] = materializedEntry{Pending: true, PouredAt: time.Now().UTC().Format(time.RFC3339)}
	if err := m.saveLedger(entries); err != nil {
		return fmt.Errorf("record pour intent: %w", err)
	}
	if !enoughTime() {
		if exists {
			entries[f.Name] = entry
		} else {
			delete(entries, f.Name)
		}
		return errors.Join(errors.New("insufficient control time after recording pour intent"), m.saveLedger(entries))
	}
	out, err := m.run(ctx, "mol", "pour", f.Name)
	if err != nil {
		if errors.Is(err, proc.ErrCommandNotStarted) {
			if exists {
				entries[f.Name] = entry
			} else {
				delete(entries, f.Name)
			}
			if saveErr := m.saveLedger(entries); saveErr != nil {
				return errors.Join(err, fmt.Errorf("restore unstarted pour intent: %w", saveErr))
			}
		}
		return fmt.Errorf("bd mol pour %s: %w: %s", f.Name, err, out)
	}
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "Root issue: ")
		if !ok {
			continue
		}
		rootID := strings.Trim(strings.TrimSpace(rest), "`")
		if rootID == "" {
			continue
		}
		entries[f.Name] = materializedEntry{RootID: rootID, PouredAt: time.Now().UTC().Format(time.RFC3339)}
		if err := m.saveLedger(entries); err != nil {
			return err
		}
		m.Log.Info("formula materialized", "formula", f.Name, "root", rootID)
		return nil
	}
	return fmt.Errorf("pour returned no root issue; inspect tracker and reconcile %s", m.ledgerPath())
}

// session is one supervised issue: the pinned workflow revision, the
// attempt counter, the live thread, and the workspace key.
type session struct {
	issue         tracker.Issue
	wf            *Workflow
	attempt       int
	nativeRetry   int // zero on first dispatch; independent of Lambe attempts
	turn          int
	thread        string
	threadHarness string
	lastGate      string
	key           string
	workspace     string
	// host, placed, and started mirror HostRequest: where the workspace is,
	// whether one was ever prepared, and whether an agent was prompted in it.
	host            string
	placed, started bool
	// routing is the issue as last used to choose a host.
	routing tracker.Issue
	// agentLive reports that any agent on host belongs to this process's
	// runner session, so continuing needs no StopAgent first.
	agentLive bool
	// gateOutput holds the settled output between a gate error and its
	// gate-only re-evaluation, so the agent is never re-prompted while the
	// gate retries on the same output.
	gateOutput string
	// gateErrors counts consecutive gate-error verdicts for this session;
	// a permanent gate condition is escalated to a human instead of retrying
	// forever (issue #18).
	gateErrors int
	// startFailures counts consecutive turns whose agent could not be
	// started or did not take the prompt; see startsExhausted.
	startFailures int // guarded by Loop.startMu
	// failover is the run's position in its harness chain.
	failover failover
	// agentMark is the private marker exported to every agent of this session,
	// so recovery can recognize processes that outlived their group leader.
	agentMark string
	// stages is the progress of a multi-stage run by stage id. Values are
	// replaced, never modified in place; see stagePass.
	stages map[string]stageRun
}

type claimRelease struct {
	id       string
	previous *checkpoint
}

// Loop is the tick orchestrator: formula triggers, the two-read dispatch,
// claims, workspaces, the turn loop, gates, retries, and reconciliation.
// Tick coordinates independent workers without waiting for agent turns.
// Coordinator operations (Tick, Wait, Close) must be serialized by the caller.
type Loop struct {
	// startMu guards session.startFailures, which parallel stages update.
	startMu sync.Mutex
	// Observe receives progress from concurrent workers; it must be concurrency-safe.
	Observe func(Progress)
	// OnGateRed, when set, is told about every red gate verdict so the
	// operator surface can report rejections; it must be concurrency-safe and
	// must not block.
	OnGateRed func(issueID string, attempt int, output string)

	Tracker tracker.Tracker
	Loader  *Loader
	Runner  AgentRunner
	Gates   GateEvaluator
	Spaces  *WorkspaceManager
	// Hosts places runs on this machine or on worker hosts. Nil, and always
	// in the Symphony profile, runs everything here.
	Hosts            HostPool
	Formulas         []Formula
	Materializer     FormulaMaterializer
	DispatchStatuses []tracker.Status
	// SymphonyProfile uses provider-native Symphony routing, workspaces, and turn lifecycle.
	SymphonyProfile bool
	// ActiveStates and TerminalStates are the fallback state lists for the Symphony profile.
	ActiveStates, TerminalStates []tracker.State
	// DispatchLabels restricts the dispatch read to issues carrying every
	// listed label (opt-in work lane). An empty slice dispatches every
	// ready issue.
	DispatchLabels []string
	// WorkflowRoutes maps routing labels to named workflow loaders.
	WorkflowRoutes map[string]*Loader
	// PrepareWorkflow snapshots deployment-specific settings before the claim is persisted.
	PrepareWorkflow func(label string, workflow Workflow) (Workflow, error)
	// RetryCap overrides the workflow's failure retry backoff cap when positive.
	RetryCap time.Duration
	// ControlTimeout bounds each formula trigger and materialization.
	// Non-positive values use the tracker command timeout; agent turns
	// retain their own runner deadlines.
	ControlTimeout time.Duration
	// CheckpointDir enables private durable continuation records for this instance.
	CheckpointDir string
	// Orphans tracks recovered-but-blocked claims for the heartbeat loop and
	// status. OrphanTTL, when positive, is how long a claim may stay blocked
	// before its heartbeats stop (see noteBlocked).
	Orphans   *OrphanRegistry
	OrphanTTL time.Duration
	// Recovery tuning; zero values use the defaults in checkpoint.go.
	RecoveryBudget      time.Duration
	RecoveryInspect     time.Duration
	RecoveryConcurrency int
	RecoveryRecheck     time.Duration
	nextCheck           map[string]time.Time
	recoveryScan        bool
	recoveryActor       string
	recovery            map[string]checkpoint
	// remoteStopped marks paused recoveries whose remote agent is confirmed
	// gone. recoveryDown holds the hosts found unreachable in the current
	// recovery pass, so each costs one connection timeout and not one per run.
	remoteStopped, recoveryDown map[string]bool
	// FailureDelay overrides the failure backoff computation.
	FailureDelay func(attempt int) time.Duration
	// ContinuationDelay overrides the fixed continuation retry delay.
	ContinuationDelay time.Duration
	// Budget, when set, caps workers across every loop that shares it, on
	// top of this loop's own workflow limits.
	Budget WorkerBudget
	// Limits holds the provider limits that runs have hit. NewLoop gives each
	// loop its own; loops whose agents use the same accounts should share one.
	Limits *HarnessLimits
	Log    *slog.Logger

	// outages holds the harnesses that could not be started. Unlike Limits it
	// is never shared, because a project's own agent settings can be the cause.
	outages *HarnessLimits

	sessions            map[string]*session
	retries             *Queue
	active              map[string]*worker
	pendingClaimRelease *claimRelease
	starved             bool // the last tick left work for want of a Budget slot
	awaitingHost        bool // the last dispatch left work for want of a host
	// limitedUntil is when to look again at work the last dispatch left
	// because its harnesses are limited; zero when it left none.
	limitedUntil time.Time
	wakeups      chan struct{}
}

// issueLog returns a logger that identifies the issue. The Symphony profile
// adds the issue_id and issue_identifier fields spec §13.1 requires.
func (l *Loop) issueLog(issue tracker.Issue) *slog.Logger {
	log := logging.WithIssue(l.Log, issue.ID)
	if l.SymphonyProfile {
		log = log.With("issue_id", issue.ID, "issue_identifier", issue.Identifier)
	}
	return log
}

// NewLoop assembles the loop with spec defaults: dispatch reads the ready
// front and failure retries cap at five minutes unless configured otherwise.
func NewLoop(tr tracker.Tracker, loader *Loader, runner AgentRunner, gates GateEvaluator, spaces *WorkspaceManager, log *slog.Logger) *Loop {
	if log == nil {
		log = slog.Default()
	}
	return &Loop{
		Tracker:           tr,
		Loader:            loader,
		Runner:            runner,
		Gates:             gates,
		Spaces:            spaces,
		DispatchStatuses:  []tracker.Status{tracker.StatusReady},
		ContinuationDelay: ContinuationRetry,
		FailureDelay:      nil,
		Log:               log,
		sessions:          map[string]*session{},
		active:            map[string]*worker{},
		recovery:          map[string]checkpoint{},
		nextCheck:         map[string]time.Time{},
		remoteStopped:     map[string]bool{},
		Orphans:           &OrphanRegistry{},
		retries:           &Queue{},
		wakeups:           make(chan struct{}, 1),
		Limits:            &HarnessLimits{},
		outages:           &HarnessLimits{},
	}
}

// Wakeups signals that a worker has finished and can be collected.
func (l *Loop) Wakeups() <-chan struct{} { return l.wakeups }

// NextRetryAt returns the earliest queued retry deadline, if any.
func (l *Loop) NextRetryAt() (time.Time, bool) { return l.retries.nextAt() }

// failureDelay resolves the configured or default failure backoff.
func (l *Loop) failureDelay(s *session) time.Duration {
	attempt := s.attempt
	if l.SymphonyProfile {
		attempt = s.nativeRetry + 1
	}
	if l.FailureDelay != nil {
		return l.FailureDelay(attempt)
	}
	retryCap := l.RetryCap
	if retryCap <= 0 && s.wf != nil && s.wf.Run != nil {
		retryCap = s.wf.Run.MaxRetryBackoff
	}
	if retryCap <= 0 {
		wf := s.wf
		if loader, _ := l.workflowLoader(s.issue); loader != nil {
			wf = loader.Current()
		}
		if wf != nil {
			retryCap = wf.MaxRetryBackoff
		}
	}
	return FailureBackoff(attempt, retryCap)
}

// Tick advances the loop once: evaluate formula triggers and materialize
// fired responsibilities, service due retries, then two-read dispatch and
// run newly claimable issues.
func (l *Loop) Tick(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, releaseSnapshot := tracker.WithReadSnapshotScope(ctx)
	defer releaseSnapshot()
	l.starved, l.awaitingHost, l.limitedUntil = false, false, time.Time{}
	l.collect(ctx)
	l.recoverPending(ctx)
	l.reconcileWorkers(ctx)
	if l.SymphonyProfile {
		if err := l.Loader.Reload(); err != nil {
			return fmt.Errorf("workflow dispatch preflight: %w", err)
		}
	}
	l.runFormulas(ctx)
	if err := l.serviceRetries(ctx, true); err != nil {
		return err
	}
	return l.dispatch(ctx)
}

// Advance is the part of Tick that follows from an event of the loop's own: a
// worker finished, or a retry came due. It collects workers, starts due
// retries and fills free slots at once. Formula triggers, recovery, the
// reconciliation of running workers and retries marked AwaitTick keep the
// regular tick's pace, because polling them more often helps nothing.
func (l *Loop) Advance(ctx context.Context) error {
	if l.SymphonyProfile {
		return l.Tick(ctx)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, releaseSnapshot := tracker.WithReadSnapshotScope(ctx)
	defer releaseSnapshot()
	l.starved, l.awaitingHost, l.limitedUntil = false, false, time.Time{}
	l.collect(ctx)
	if err := l.serviceRetries(ctx, false); err != nil {
		return err
	}
	return l.dispatch(ctx)
}

// runFormulas evaluates every configured trigger and materializes the
// fired ones so their finite issues flow into this tick's dispatch read.
func (l *Loop) runFormulas(ctx context.Context) {
	if len(l.Formulas) == 0 {
		l.Log.Debug("no formulas configured")
		return
	}
	if l.Materializer == nil {
		l.Log.Warn("formulas configured but materializer is nil")
		return
	}
	for _, f := range l.Formulas {
		// The materializer owns durable deduplication and re-arming.
		if err := l.runFormula(ctx, f); err != nil {
			l.Log.Error("formula run failed", "formula", f.Name, "error", err)
			continue
		}
	}
}

// controlContext bounds each formula trigger and materialization to the
// loop's ControlTimeout (agent turns carry their own runner deadlines).
func (l *Loop) controlContext(ctx context.Context) (context.Context, context.CancelFunc) {
	bound := l.ControlTimeout
	if bound <= 0 {
		bound = tracker.DefaultCommandTimeout
	}
	return context.WithTimeout(ctx, bound)
}

// runFormula evaluates one fired responsibility under the loop's control
// timeout and materializes its finite issues into the dispatch front.
func (l *Loop) runFormula(ctx context.Context, f Formula) error {
	triggerCtx, cancel := l.controlContext(ctx)
	fired, err := TriggerFired(triggerCtx, f)
	cancel()
	if err != nil {
		return fmt.Errorf("formula trigger errored: %w", err)
	}
	if !fired {
		return nil
	}
	materializeCtx, cancel := l.controlContext(ctx)
	defer cancel()
	if err := l.Materializer.Materialize(materializeCtx, f); err != nil {
		return fmt.Errorf("formula materialization failed: %w", err)
	}
	return nil
}

// isTemplateID reports whether the issue id looks like a cook --persist
// template bead ("<formula-name>.<step-id>"), which bd holds read-only.
func (l *Loop) isTemplateID(id string) bool {
	for _, f := range l.Formulas {
		if strings.HasPrefix(id, f.Name+".") {
			return true
		}
	}
	return false
}

// serviceRetries reconciles due retry entries by ID: terminal issues get
// terminal cleanup and release; live ones re-enter the run path. Unless the
// tick is regular, retries marked AwaitTick stay queued.
func (l *Loop) serviceRetries(ctx context.Context, regular bool) error {
	slot := slotLease{budget: l.Budget}
	defer slot.close()
	for _, r := range l.retries.due(time.Now(), regular) {
		if l.active[r.IssueID] != nil {
			l.retries.Add(r)
			continue
		}
		s, ok := l.sessions[r.IssueID]
		if !ok {
			continue
		}
		present, err := refreshIssueStates(ctx, l.Tracker, []string{r.IssueID})
		if err != nil {
			l.issueLog(s.issue).Error("retry reconcile failed", "error", err)
			l.retries.Add(r)
			continue
		}
		issue, exists := present[r.IssueID]
		switch disposition := l.issueDisposition(issue, exists); disposition {
		case issueTerminal:
			l.terminal(ctx, s, disposition.reason())
			continue
		case issueMissing, issueInactive:
			if l.releaseSession(ctx, s, disposition.reason()) {
				delete(l.sessions, s.issue.ID)
			} else {
				l.retries.Add(r)
			}
			continue
		case issueActive:
		}
		if len(l.active) >= l.capacity() {
			l.requeueNoSlots(s, r)
			continue
		}
		wf := s.wf
		if loader, _ := l.workflowLoader(issue); loader != nil {
			wf = loader.Current()
		}
		if !l.hasStateSlot(wf, issueState(issue)) {
			l.requeueNoSlots(s, r)
			continue
		}
		if !slot.take() {
			l.starved = true
			l.requeueNoSlots(s, r)
			continue
		}
		if err := l.Tracker.Heartbeat(ctx, r.IssueID); err != nil {
			if errors.Is(err, tracker.ErrNotOwner) {
				l.issueLog(s.issue).Info("retry claim lost, standing down")
				l.closeRunnerSession(ctx, r.IssueID)
				l.releaseRemoteAgent(ctx, s, remoteStopTimeout)
				l.progress(s, phaseClaimLost, nil)
				delete(l.sessions, r.IssueID)
			} else {
				l.issueLog(s.issue).Error("retry ownership check failed", "error", err)
				l.retries.Add(r)
			}
			continue
		}
		host, err := l.reserve(s, issue)
		if err != nil {
			// Waiting for a host consumes neither the attempt nor a gate try.
			if r.Error != err.Error() {
				r.Error = err.Error()
				l.Log.Info("run waiting for a host", "issue", r.IssueID, "host", hostName(s.host), "reason", err)
			}
			l.retries.Add(r)
			continue
		}
		s.issue.State = issue.State
		s.issue.Status = issue.Status
		if l.SymphonyProfile {
			s.issue = issue
			if r.Kind == RetryFailure || s.turn == 0 {
				s.wf = wf
			}
		}
		if r.Kind == RetryGate {
			logging.WithIssue(l.Log, s.issue.ID).Info("gate retry, re-evaluating on settled output")
		}
		if r.Kind == RetryFailure && !l.SymphonyProfile && len(s.wf.Stages) == 0 {
			// The new attempt chooses a harness again. It runs even when all
			// are limited: the claim is held, and deferring it frees the slot.
			l.admitHarness(s, &s.failover, s.wf.harnessChain(), host, time.Now())
		}
		slot.handOff()
		l.start(ctx, s, r.Kind, host)
	}
	return nil
}

func (l *Loop) requeueNoSlots(s *session, retry Retry) {
	if l.SymphonyProfile {
		retry.At = time.Now().Add(l.ContinuationDelay)
		retry.Error = "no available orchestrator slots"
		if err := l.saveCheckpoint(s, checkpointRetry, &retry); err != nil {
			l.issueLog(s.issue).Warn("persist capacity retry", "error", err)
		}
	}
	l.retries.Add(retry)
}

// dispatch performs the state-list read and starts runs for every issue
// whose claim wins. Issues are sorted by priority and filtered by workflow
// required_labels and blocked-by metadata.
func (l *Loop) dispatch(ctx context.Context) error {
	if err := l.releasePendingClaim(ctx); err != nil {
		return err
	}
	issues, err := l.dispatchCandidates(ctx)
	if err != nil {
		return fmt.Errorf("dispatch read: %w", err)
	}
	if l.SymphonyProfile {
		sortDispatchPriority(issues)
	} else {
		issues = sortIssuesForDispatch(issues, nil)
	}

	slot := slotLease{budget: l.Budget}
	defer slot.close()
	for _, issue := range issues {
		if l.SymphonyProfile && (issue.ID == "" || issue.Identifier == "" || issue.Title == "" ||
			l.issueDisposition(issue, true) != issueActive) {
			continue
		}
		// Record creation and its blocked-state update are separate tracker writes.
		if issue.Metadata[tracker.MetaKind] != "" {
			continue
		}
		// Template beads from `bd cook --persist` (ids "<formula>.<step>")
		// are read-only specifications; pours create tracker-mol-* work
		// items (issue #7). Skip them before the claim attempt: bd rejects
		// the claim and the error would repeat every tick.
		if l.isTemplateID(issue.ID) {
			logging.WithIssue(l.Log, issue.ID).Debug("dispatch skip: formula template bead")
			continue
		}
		if _, busy := l.sessions[issue.ID]; busy {
			continue
		}
		if len(l.active) >= l.capacity() {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, recovering := l.recovery[issue.ID]; recovering {
			continue
		}
		wf, routeLabel := l.dispatchWorkflow(issue)
		if wf == nil {
			continue
		}
		state := issueState(issue)
		if !l.hasStateSlot(wf, state) {
			continue
		}
		// A claim advances normalized state to in_progress. Providers with
		// separate native states can return an updated state from the claim.
		if !l.SymphonyProfile && state == normalizeState(string(issue.Status)) && !l.hasStateSlot(wf, string(tracker.StatusInProgress)) {
			continue
		}
		s := &session{issue: issue, wf: wf, key: l.workspaceKey(issue)}
		kind := RetryFailure
		var previous *checkpoint
		if l.CheckpointDir != "" {
			saved, readErr := l.readCheckpoint(l.checkpointPath(issue.ID))
			if readErr == nil {
				if saved.Issue.ID != issue.ID {
					l.Log.Error("checkpoint identity mismatch; skipping claim", "issue", issue.ID)
					continue
				}
				previous = &saved
				_, pinnedRoute := l.workflowLoader(saved.Issue)
				if routeLabel != "" && pinnedRoute != routeLabel && (saved.Attempt > 0 || saved.Thread != "") {
					l.Log.Warn("task route differs from its pinned attempt; skipping claim", "issue", issue.ID, "route", routeLabel, "pinned_route", pinnedRoute)
					continue
				}
				if routeLabel == "" || pinnedRoute == routeLabel {
					resumed := checkpointSession(saved)
					retry := resumePoint(saved, resumed)
					if retry.At.After(time.Now()) {
						continue
					}
					// Before the first attempt there is no run to pin: a claim
					// that never started takes the current workflow.
					if saved.Attempt > 0 {
						s, kind = resumed, retry.Kind
					}
				}
			} else if !os.IsNotExist(readErr) {
				l.Log.Error("cannot read continuation; refusing fresh attempt", "issue", issue.ID, "error", readErr)
				continue
			}
		}
		if !slot.take() {
			l.starved = true
			break
		}
		if s.wf == wf && l.PrepareWorkflow != nil {
			prepared, err := l.PrepareWorkflow(routeLabel, *wf)
			if err != nil {
				l.issueLog(issue).Error("cannot prepare workflow; skipping claim", "error", err)
				continue
			}
			s.wf = &prepared
		}
		if err := l.claimAndStart(ctx, issue, s, wf, kind, routeLabel, previous, &slot); err != nil {
			return err
		}
	}
	return nil
}

// claimAndStart reserves a host for one dispatchable issue, claims it, and
// starts its worker. The reservation is dropped unless the worker starts. An
// error aborts the dispatch pass; an issue that merely cannot start does not.
func (l *Loop) claimAndStart(ctx context.Context, issue tracker.Issue, s *session, wf *Workflow, kind RetryKind, routeLabel string, previous *checkpoint, slot *slotLease) error {
	host, err := l.reserve(s, issue)
	if err != nil {
		l.awaitingHost = true
		l.Log.Debug("dispatch skip: no host", "issue", issue.ID, "reason", err)
		return nil
	}
	returnProbe := func() {}
	defer func() {
		if l.active[issue.ID] == nil {
			l.releaseHost(issue.ID)
			returnProbe()
		}
	}()
	var held bool
	if held, returnProbe = l.holdForLimits(s, kind, host); held {
		return nil
	}
	// Not reported as progress: the issue may still go to another supervisor.
	if err := l.persistCheckpoint(s, checkpointClaiming, &Retry{IssueID: issue.ID, Kind: kind, At: time.Now()}); err != nil {
		l.Log.Error("cannot persist prospective claim", "issue", issue.ID, "error", err)
		return nil
	}
	claimed, err := l.Tracker.Claim(ctx, issue.ID)
	if err != nil {
		if errors.Is(err, tracker.ErrLostRace) || errors.Is(err, tracker.ErrFrozen) {
			return nil
		}
		// One poisoned issue must not starve the rest of the
		// dispatch front: log it and move on. Only a failure of
		// the Dispatchable read itself aborts the tick.
		logging.WithIssue(l.Log, issue.ID).Error("claim failed, continuing with remaining issues", "category", "dispatch", "error", err)
		if l.CheckpointDir != "" && l.recoveryActor != "" {
			// The claim may have been recorded before the error (a
			// timeout, for example), and a claimed issue never returns
			// to the dispatch read. Recovery settles who owns it.
			l.recovery[issue.ID] = sessionCheckpoint(s, checkpointClaiming, &Retry{IssueID: issue.ID, Kind: kind, At: time.Now()})
		}
		return nil
	}
	if routeLabel != "" {
		current, label := l.dispatchWorkflow(claimed)
		if current == nil || label != routeLabel {
			l.Log.Info("task route changed during claim; returning claim", "issue", claimed.ID, "route", routeLabel, "current_route", label)
			l.pendingClaimRelease = &claimRelease{id: claimed.ID, previous: previous}
			if err := l.releasePendingClaim(ctx); err != nil {
				return err
			}
			return nil
		}
	}
	s.issue = claimed
	if l.CheckpointDir != "" {
		if err := l.stopAgents(ctx, claimed.ID, s.agentMark, s.stages); err != nil {
			retry := &Retry{IssueID: claimed.ID, Kind: kind, At: time.Now()}
			l.progress(s, string(checkpointClaiming), retry)
			l.recovery[claimed.ID] = sessionCheckpoint(s, checkpointClaiming, retry)
			l.Log.Error("claim recovery blocked", "issue", claimed.ID, "error", err)
			return nil
		}
	}
	if !l.hasStateSlot(wf, issueState(claimed)) || (l.SymphonyProfile && l.issueDisposition(claimed, true) != issueActive) {
		// A provider can change native state as it claims. Return the
		// claim before taking more work if it cannot be started.
		l.pendingClaimRelease = &claimRelease{id: claimed.ID, previous: previous}
		if err := l.releasePendingClaim(ctx); err != nil {
			return err
		}
		return nil
	}
	l.sessions[claimed.ID] = s
	l.issueLog(claimed).Info("issue claimed", "revision", s.wf.Revision)
	slot.handOff()
	l.start(ctx, s, kind, host)
	return nil
}

// releaseClaim gives a claim back to the tracker. It succeeds when there is
// nothing left to give back: another actor owns the issue, or it was deleted.
func (l *Loop) releaseClaim(ctx context.Context, id string) error {
	err := l.Tracker.Release(ctx, id)
	if err == nil || errors.Is(err, tracker.ErrNotOwner) {
		return nil
	}
	// Trackers report a deleted issue as an ordinary failure, which no retry
	// would ever get past.
	if present, readErr := refreshIssueStates(ctx, l.Tracker, []string{id}); readErr == nil {
		if _, found := present[id]; !found {
			return nil
		}
	}
	return err
}

func (l *Loop) releasePendingClaim(ctx context.Context) error {
	pending := l.pendingClaimRelease
	if pending == nil {
		return nil
	}
	if err := l.releaseClaim(ctx, pending.id); err != nil {
		return fmt.Errorf("release %s after its claim became ineligible for dispatch: %w", pending.id, err)
	}
	if pending.previous == nil {
		l.removeCheckpoint(pending.id)
	} else if err := l.writeCheckpoint(*pending.previous); err != nil {
		return fmt.Errorf("restore previous checkpoint for %s after release: %w", pending.id, err)
	}
	l.pendingClaimRelease = nil
	return nil
}

func (l *Loop) dispatchCandidates(ctx context.Context) ([]tracker.Issue, error) {
	ctx, releaseSnapshot := tracker.WithReadSnapshotScope(ctx)
	defer releaseSnapshot()
	if l.SymphonyProfile {
		active, _ := l.stateLists()
		return l.Tracker.Dispatchable(ctx, tracker.DispatchQuery{Statuses: stateQuery(active), Unlimited: true})
	}
	if len(l.WorkflowRoutes) == 0 {
		return l.Tracker.Dispatchable(ctx, tracker.DispatchQuery{Statuses: l.DispatchStatuses, Labels: l.DispatchLabels})
	}
	seen := map[string]bool{}
	var candidates []tracker.Issue
	for label := range l.WorkflowRoutes {
		issues, err := l.Tracker.Dispatchable(ctx, tracker.DispatchQuery{Statuses: l.DispatchStatuses, Labels: []string{label}})
		if err != nil {
			return nil, err
		}
		for _, issue := range issues {
			if !seen[issue.ID] {
				seen[issue.ID] = true
				candidates = append(candidates, issue)
			}
		}
	}
	return candidates, nil
}

func (l *Loop) workflowLoader(issue tracker.Issue) (*Loader, string) {
	loader := l.Loader
	chosen := ""
	if len(l.WorkflowRoutes) > 0 {
		loader = nil
		for _, label := range issue.Labels {
			if route := l.WorkflowRoutes[label]; route != nil {
				if chosen != "" && chosen != label {
					l.Log.Warn("multiple workflow labels; skipping issue", "issue", issue.ID)
					return nil, ""
				}
				loader, chosen = route, label
			}
		}
	}
	return loader, chosen
}

func (l *Loop) dispatchWorkflow(issue tracker.Issue) (*Workflow, string) {
	loader, chosen := l.workflowLoader(issue)
	if loader == nil {
		return nil, ""
	}
	wf := loader.Current()
	if l.SymphonyProfile {
		// The profile already checks required labels during native classification.
		return wf, chosen
	}
	for _, label := range wf.RequiredLabels {
		if !slices.Contains(issue.Labels, label) {
			return nil, ""
		}
	}
	return wf, chosen
}

// sortIssuesForDispatch orders issues by Symphony §8.2 priority rules and
// drops issues that do not satisfy the workflow's required_labels or that
// carry unresolved blockers. Priority is sorted 1–4 first (lower is higher),
// then oldest created_at, then identifier lexicographically.
func sortIssuesForDispatch(issues []tracker.Issue, requiredLabels []string) []tracker.Issue {
	labels := make(map[string]bool, len(requiredLabels))
	for _, label := range requiredLabels {
		labels[label] = true
	}

	out := issues[:0]
	for _, issue := range issues {
		if !hasLabels(issue.Labels, labels) {
			continue
		}
		if len(issue.BlockedBy) > 0 {
			continue
		}
		out = append(out, issue)
	}
	sortDispatchPriority(out)
	return out
}

func sortDispatchPriority(issues []tracker.Issue) {
	sort.Slice(issues, func(i, j int) bool {
		pi, pj := priorityBucket(issues[i].Priority), priorityBucket(issues[j].Priority)
		if pi != pj {
			return pi < pj
		}
		if iMissing, jMissing := issues[i].CreatedAt.IsZero(), issues[j].CreatedAt.IsZero(); iMissing != jMissing {
			return !iMissing
		}
		if !issues[i].CreatedAt.Equal(issues[j].CreatedAt) {
			return issues[i].CreatedAt.Before(issues[j].CreatedAt)
		}
		return issues[i].Identifier < issues[j].Identifier
	})
}

// priorityBucket maps priority to a sort rank. Priorities 1–4 rank first in
// ascending order; everything else (including 0/unset) sorts after.
func priorityBucket(p int) int {
	if p >= 1 && p <= 4 {
		return p - 1
	}
	return 100
}

// hasLabels reports whether issueLabels contains every required label.
func hasLabels(issueLabels []string, required map[string]bool) bool {
	if len(required) == 0 {
		return true
	}
	seen := make(map[string]bool, len(issueLabels))
	for _, label := range issueLabels {
		seen[label] = true
	}
	for label := range required {
		if !seen[label] {
			return false
		}
	}
	return true
}

// runAttempt executes one attempt (a failure retry increments the attempt
// number; a continuation reuses it) as a bounded turn loop: prompt, turn,
// reconcile-or-gate, continuation guidance on the same thread.
func (w *worker) runAttempt(ctx, daemonCtx context.Context, s *session, nextAttempt bool) {
	l := w.loop
	log := l.issueLog(s.issue)
	kind := RetryContinuation
	if nextAttempt {
		kind = RetryFailure
	}
	attempt, turn := s.attempt, s.turn
	if nextAttempt {
		// Retire the previous process before its binding ceases to be the latest attempt.
		if s.attempt > 0 {
			l.closeRunnerSession(ctx, s.issue.ID)
			s.agentLive = false
			if l.CheckpointDir != "" {
				if err := l.stopAgents(ctx, s.issue.ID, s.agentMark, s.stages); err != nil {
					log.Error("previous attempt not safely stopped", "error", err)
					w.fail(s, "previous attempt not safely stopped: "+err.Error())
					return
				}
			}
		}
		s.attempt++
		s.turn = 0
		s.failover.Reselect = true
	}
	if s.agentMark == "" && l.CheckpointDir != "" {
		s.agentMark = rand.Text()
	}
	wf := s.wf
	if s.failover.selectHarness(wf.harnessChain(), time.Now(), l.harnessAvailable) {
		// Another harness cannot continue the previous one's conversation.
		s.turn = 0
	}
	var spaces Workspaces
	var ws *Workspace
	for {
		s.placed = true
		if err := l.saveCheckpoint(s, checkpointPreparing, &Retry{IssueID: s.issue.ID, Kind: RetryContinuation, At: time.Now()}); err != nil {
			log.Error("cannot persist attempt before hooks", "error", err)
			w.postpone(s, RetryContinuation)
			return
		}
		var err error
		if spaces, ws, err = w.prepareWorkspace(ctx, daemonCtx, s, log); err == nil {
			break
		}
		switch {
		case l.hostLost(ctx, s, err):
			l.closeRunnerSession(ctx, s.issue.ID)
			s.agentLive = false
			if w.failOver(s, log) {
				continue
			}
			// Nothing ran, so this try does not count as an attempt.
			s.attempt, s.turn = attempt, turn
			w.postpone(s, kind)
		case ctx.Err() != nil:
			w.postpone(s, RetryContinuation)
		default:
			w.fail(s, err.Error())
		}
		return
	}
	if l.SymphonyProfile {
		// A reconciled issue cancels the worker, while daemon shutdown
		// still cancels cleanup children inside the shutdown bound.
		defer spaces.RunAfterRun(daemonCtx, ws.Dir, wf.Hooks)
	}

	if err := l.Tracker.PutAttempt(ctx, tracker.Attempt{
		SessionID: s.issue.ID,
		Number:    s.attempt,
	}); err != nil {
		log.Error("record attempt failed; not prompting agent", "error", err)
		if !l.SymphonyProfile {
			spaces.RunAfterRun(daemonCtx, ws.Dir, wf.Hooks)
		}
		w.postpone(s, RetryContinuation)
		return
	}

	if len(wf.Stages) > 0 && !l.SymphonyProfile {
		w.runStages(ctx, daemonCtx, s, nextAttempt, spaces, ws, log)
		return
	}

	for s.turn < wf.MaxTurns {
		s.turn++
		if w.runTurn(ctx, daemonCtx, s, spaces, ws, log) {
			return
		}
	}

	if l.SymphonyProfile {
		l.closeRunnerSession(ctx, s.issue.ID)
		s.turn, s.attempt, s.nativeRetry = 0, 1, 1
		s.thread, s.threadHarness = "", ""
		w.schedule(s, RetryContinuation, l.ContinuationDelay)
		return
	}
	w.fail(s, "turn limit reached")
}

// prepareWorkspace readies the session's host for prompting: any agent this
// process does not hold is stopped, the workspace exists, and before_run
// passed. It logs failures; the caller schedules the retry.
func (w *worker) prepareWorkspace(ctx, daemonCtx context.Context, s *session, log *slog.Logger) (Workspaces, *Workspace, error) {
	l, wf := w.loop, s.wf
	spaces, err := l.spacesFor(s)
	if err == nil && !s.agentLive {
		err = l.stopRemoteAgent(ctx, s, remoteStopTimeout)
	}
	if err != nil {
		log.Error("worker host not ready", "host", s.host, "error", err)
		return nil, nil, err
	}
	ws, err := spaces.Ensure(ctx, s.key, wf.Hooks)
	if err != nil {
		log.Error("workspace creation failed, retrying later", "error", err)
		return nil, nil, fmt.Errorf("workspace creation failed: %w", err)
	}
	if s.host != LocalHost && s.workspace != "" && s.workspace != ws.Dir {
		log.Warn("workspace path changed on worker host", "host", s.host, "previous", s.workspace, "workspace", ws.Dir)
	}
	s.workspace = ws.Dir
	if err := spaces.RunBeforeRun(ctx, ws.Dir, wf.Hooks); err != nil {
		log.Error("before_run failed, attempt aborted", "error", err)
		if s.host == LocalHost || !errors.Is(err, remote.ErrUnreachable) {
			spaces.RunAfterRun(daemonCtx, ws.Dir, wf.Hooks)
		}
		return nil, nil, fmt.Errorf("before_run failed: %w", err)
	}
	return spaces, ws, nil
}

// runTurn executes one turn of an attempt and reports whether the attempt
// is finished (terminal transition or retry scheduled). In the Symphony
// profile an active issue continues on the live thread in the same worker.
// The after_run hook runs under daemonCtx: it must still run for a turn that
// reconciliation canceled.
func (w *worker) runTurn(ctx, daemonCtx context.Context, s *session, spaces Workspaces, ws *Workspace, log *slog.Logger) bool {
	l := w.loop
	wf := s.wf
	prompt, err := l.turnPrompt(s)
	if err != nil {
		log.Error("prompt render failed", "error", err)
		if !l.SymphonyProfile {
			spaces.RunAfterRun(daemonCtx, ws.Dir, wf.Hooks)
		}
		w.fail(s, "prompt render failed: "+err.Error())
		return true
	}
	startedBefore := s.started
	s.started = true
	if err := l.saveCheckpoint(s, checkpointRunning, nil); err != nil {
		log.Error("checkpoint failed; not prompting agent", "error", err)
		if !l.SymphonyProfile {
			spaces.RunAfterRun(daemonCtx, ws.Dir, wf.Hooks)
		}
		s.turn--
		s.started = startedBefore
		w.postpone(s, RetryContinuation)
		return true
	}
	begun, reused := time.Now(), s.agentLive
	res, err := l.Runner.RunTurn(ctx, TurnRequest{
		RecordThread: func(thread, backend string) error {
			if !reused {
				l.harnessStarted(s, s.failover.Active)
			}
			previous, previousBackend := s.thread, s.threadHarness
			s.thread, s.threadHarness = thread, backend
			if err := l.saveCheckpoint(s, checkpointRunning, nil); err != nil {
				s.thread, s.threadHarness = previous, previousBackend
				return err
			}
			return nil
		},
		SessionID:     s.issue.ID,
		ThreadID:      s.thread,
		ThreadHarness: s.threadHarness,
		Issue:         s.issue,
		Attempt:       s.attempt,
		Turn:          s.turn,
		Prompt:        prompt,
		Host:          s.host,
		Workspace:     ws.Dir,
		Revision:      wf.Revision,
		Harness:       s.failover.Active,
		Run:           wf.Run,
		AgentMark:     s.agentMark,
	})
	w.interrupted = ctx.Err() != nil
	s.agentLive = err == nil && res.Exit == TurnSuccess
	lost := l.hostLost(ctx, s, err)
	if err == nil && w.interrupted {
		err = ctx.Err()
	}
	if res.ThreadID != "" {
		s.thread, s.threadHarness = res.ThreadID, res.ThreadHarness
	}
	if !l.SymphonyProfile && !lost {
		spaces.RunAfterRun(daemonCtx, ws.Dir, wf.Hooks)
	}

	if errors.Is(err, ErrRestartFromFullPrompt) {
		l.closeRunnerSession(ctx, s.issue.ID)
		s.turn = 0
		w.interrupted = false
		w.schedule(s, RetryContinuation, l.ContinuationDelay)
		return true
	}

	if errors.Is(err, proc.ErrBindingUnavailable) {
		// The child never received a prompt; preserve the attempt and replay this turn.
		s.turn--
		s.started = startedBefore
		w.interrupted = false
		w.postpone(s, RetryContinuation)
		return true
	}

	// replay runs the task from its full prompt on the next harness, inside
	// the same attempt.
	replay := func() bool {
		l.closeRunnerSession(ctx, s.issue.ID)
		s.turn = 0
		w.schedule(s, RetryContinuation, l.ContinuationDelay)
		return true
	}
	if errors.Is(err, ErrHarnessStart) && w.startFailed(s, &s.failover, wf.harnessChain(), err) {
		return replay()
	}
	if w.startsExhausted(s, err) && w.parkRefused(ctx, s, turnFailure(res.Exit, err), log) {
		return true
	}

	if res.Exit == TurnDeferred {
		switched, until, reason := w.limitReached(s, &s.failover, wf.harnessChain(), res)
		if switched {
			return replay()
		}
		w.deferRun(ctx, s, until, reason, log)
		return true
	}

	if err != nil && harness.PermanentFailure(err.Error()) && w.parkRefused(ctx, s, turnFailure(res.Exit, err), log) {
		w.discardConversation(ctx, s.issue.ID)
		return true
	}

	if err != nil || res.Exit != TurnSuccess {
		log.Info("turn failed, scheduling failure retry", "turn", s.turn, "error", err)
		w.fail(s, turnFailure(res.Exit, err))
		return true
	}

	s.failover.Tried = nil
	l.harnessWorked(s, s.failover.Active, begun)

	if res.Settled && !l.SymphonyProfile {
		return w.evaluateGate(ctx, s, res.Output, log)
	}

	present, err := refreshIssueStates(ctx, l.Tracker, []string{s.issue.ID})
	if err != nil {
		log.Error("mid-run reconcile failed", "error", err)
		w.postpone(s, RetryContinuation)
		return true
	}
	issue, found := present[s.issue.ID]
	if outcome := l.issueDisposition(issue, found); outcome != issueActive {
		w.refreshStop = outcome
		return true
	}
	if l.SymphonyProfile {
		s.issue = issue
		return false
	}
	w.schedule(s, RetryContinuation, l.ContinuationDelay)
	return true
}

// deferRun parks the issue until a provider limit passes, keeping the attempt.
func (w *worker) deferRun(ctx context.Context, s *session, until time.Time, reason string, log *slog.Logger) {
	l := w.loop
	// The deferral itself makes the issue inactive, so a poll that sees it
	// must not cancel this write half-way.
	w.settling.Store(true)
	if err := l.Tracker.Defer(ctx, s.issue.ID, until, "runner deferred turn: "+reason); err != nil {
		log.Error("defer failed, falling back to failure retry", "error", err)
		w.fail(s, "defer failed: "+err.Error())
		return
	}
	log.Info("turn deferred, attempt preserved", "turn", s.turn, "wake_at", until.UTC().Format(time.RFC3339))
	l.closeRunnerSession(ctx, s.issue.ID)
	l.releaseRemoteAgent(ctx, s, remoteStopTimeout)
	if s.turn > 0 {
		s.turn--
	}
	if err := l.saveCheckpoint(s, checkpointDeferred, &Retry{IssueID: s.issue.ID, Kind: RetryContinuation, At: until}); err != nil {
		log.Error("persist deferred continuation", "error", err)
	}
	w.finished = true
}

// turnPrompt renders the first-turn full prompt or the between-turns
// continuation guidance. A prior attempt's gate rejection is written back
// into the next first-turn prompt so the reconstructed context explains the
// rejection.
func (l *Loop) turnPrompt(s *session) (string, error) {
	if s.turn > 1 {
		return ContinuationGuidance(s.issue, s.attempt, s.lastGate)
	}
	if l.SymphonyProfile {
		var attempt *int
		if s.nativeRetry > 0 {
			attempt = &s.nativeRetry
		}
		return RenderSymphonyPrompt(s.wf.PromptBody, s.issue, attempt)
	}
	prompt, err := RenderPrompt(s.wf.PromptBody, s.issue, s.attempt)
	if err != nil {
		return "", err
	}
	if s.lastGate != "" {
		prompt += "\n\nPrevious attempt was rejected by the gate. Gate output:\n" + s.lastGate
	}
	return prompt, nil
}

// terminal completes a run: terminal-state workspace cleanup, claim
// release, session teardown. Closing the bead itself belongs to the gate
// layer.
func (l *Loop) terminal(ctx context.Context, s *session, reason string) {
	l.cleanup(ctx, s, reason)
	l.removeCheckpoint(s.issue.ID)
	delete(l.sessions, s.issue.ID)
}

func (l *Loop) cleanup(ctx context.Context, s *session, reason string) {
	if s.host != LocalHost {
		// Callers remove the checkpoint next, so nothing would retry an
		// interrupted cleanup. Local removal does not stop for ctx either.
		var cancel context.CancelFunc
		ctx, cancel = outlive(ctx, remoteShutdownCleanup)
		defer cancel()
	}
	l.progress(s, "stopped: "+reason, nil)
	log := l.issueLog(s.issue)
	log.Info("run terminal", "reason", reason)
	l.closeRunnerSession(ctx, s.issue.ID)
	l.removeWorkspace(ctx, s, log)
	if err := l.Tracker.Release(ctx, s.issue.ID); err != nil && !errors.Is(err, tracker.ErrNotOwner) {
		log.Error("release failed", "error", err)
	}
}

// workspaceManager applies the workflow's hook timeout and reports hook
// failures through log, which identifies the issue.
func (l *Loop) workspaceManager(wf *Workflow, log *slog.Logger) WorkspaceManager {
	spaces := *l.Spaces
	spaces.Log = log
	if wf.HookTimeout > 0 {
		spaces.HookTimeout = wf.HookTimeout
	}
	return spaces
}

// releaseSession keeps the workspace for issues no longer eligible to run.
// Retain the checkpoint until the release succeeds or Lambe no longer owns it.
func (l *Loop) releaseSession(ctx context.Context, s *session, reason string) bool {
	l.closeRunnerSession(ctx, s.issue.ID)
	l.releaseRemoteAgent(ctx, s, remoteStopTimeout)
	if err := l.releaseClaim(ctx, s.issue.ID); err != nil {
		l.issueLog(s.issue).Warn("claim release failed; preserving continuation", "error", err)
		return false
	}
	if s.host != LocalHost {
		l.Log.Info("claim released; workspace kept on worker host", "issue", s.issue.ID, "host", s.host, "workspace", s.workspace)
	}
	l.progress(s, "stopped: "+reason, nil)
	l.removeCheckpoint(s.issue.ID)
	return true
}

// SessionDiscarder is an optional AgentRunner seam: it forgets a runner
// session's backend conversation so the next run starts a new one.
type SessionDiscarder interface {
	DiscardSession(ctx context.Context, sessionID string)
}

// maxStartFailures is how many times in a row an agent may fail to start
// before the run is parked: a broken workspace or install does not heal.
const maxStartFailures = 3

// startsExhausted counts a turn that failed before its agent took the prompt,
// and that no fallback harness took over, and reports whether the run should
// stop retrying. A turn that ended any other way, with err nil or not, starts
// the count again.
func (w *worker) startsExhausted(s *session, err error) bool {
	if w.interrupted {
		return false
	}
	w.loop.startMu.Lock()
	defer w.loop.startMu.Unlock()
	if !errors.Is(err, ErrHarnessStart) && !errors.Is(err, ErrPromptNotTaken) {
		s.startFailures = 0
		return false
	}
	s.startFailures++
	return s.startFailures >= maxStartFailures
}

// parkRefused hands a run the provider permanently refused to a human. It
// reports false when the issue could not be parked, so the caller retries as
// usual. Callers drop the refused conversation after it succeeds, since it can
// carry the refused model.
func (w *worker) parkRefused(ctx context.Context, s *session, reason string, log *slog.Logger) bool {
	tr := w.loop.Tracker
	// The daemon's filtering wrapper embeds Tracker, which hides Park.
	if u, wrapped := tr.(interface{ Unwrap() tracker.Tracker }); wrapped {
		tr = u.Unwrap()
	}
	parker, ok := tr.(tracker.Parker)
	if !ok {
		return false
	}
	reason = strings.ToValidUTF8(reason[:min(len(reason), maxRetryError)], "")
	if err := parker.Park(ctx, s.issue.ID, reason, ""); err != nil {
		log.Error("park refused run", "error", err)
		return false
	}
	log.Error("run cannot proceed; parked as needs-human", "error", reason)
	// The coordinator releases the claim and keeps the workspace.
	w.refreshStop = issueInactive
	return true
}

// discardConversation forgets a runner session's backend conversation so a
// later retry does not resume it.
func (w *worker) discardConversation(ctx context.Context, sessionID string) {
	if d, ok := w.loop.Runner.(SessionDiscarder); ok {
		d.DiscardSession(ctx, sessionID)
	}
}

// fail schedules the backoff retry of an attempt that ended abnormally and
// keeps the reason in its retry entry.
func (w *worker) fail(s *session, reason string) {
	reason = strings.ToValidUTF8(reason[:min(len(reason), maxRetryError)], "")
	w.enqueue(s, Retry{Kind: RetryFailure, Error: reason}, w.loop.failureDelay(s))
}

// turnFailure describes an unsuccessful turn for its retry entry.
func turnFailure(exit TurnExit, err error) string {
	switch {
	case err != nil:
		return "turn failed: " + err.Error()
	case exit == TurnTimeout:
		return "turn timed out"
	case exit == TurnCanceled:
		return "turn canceled"
	default:
		return "turn failed"
	}
}

// schedule continues a run that made progress.
func (w *worker) schedule(s *session, kind RetryKind, delay time.Duration) {
	w.enqueue(s, Retry{Kind: kind}, delay)
}

// postpone repeats a step that something outside the run prevented. It waits
// for a regular tick, which gives the obstacle time to clear and keeps
// consecutive gate errors from reaching their limit within seconds.
func (w *worker) postpone(s *session, kind RetryKind) {
	w.enqueue(s, Retry{Kind: kind, AwaitTick: true}, w.loop.ContinuationDelay)
}

// enqueue arms the retry queue for a session's issue.
func (w *worker) enqueue(s *session, retry Retry, delay time.Duration) {
	kind := retry.Kind
	if w.loop.SymphonyProfile {
		if kind == RetryFailure {
			s.nativeRetry++
		} else {
			s.nativeRetry = max(1, s.nativeRetry)
		}
	}
	retry.IssueID, retry.At = s.issue.ID, time.Now().Add(delay)
	w.retry = &retry
	phase := checkpointRetry
	if w.interrupted && kind != RetryGate {
		phase = checkpointInterrupted
	}
	if err := w.loop.saveCheckpoint(s, phase, w.retry); err != nil {
		w.loop.issueLog(s.issue).Error("persist pending retry", "error", err)
	}
}

// closeRunnerSession releases the runner's per-session resources (agent
// processes) when the runner implements the optional SessionCloser seam.
// It is a no-op for runners that hold nothing per session.
// gateBuilderFor resolves the harness/model that produced an attempt's output
// for GateRequest.Builder. A workflow's active failover choice wins; when no
// chain is pinned, the runner's configured default (if it exposes one) is the
// builder identity review gates must prove are distinct from the reviewer.
func gateBuilderFor(runner AgentRunner, issue tracker.Issue, active HarnessChoice) HarnessChoice {
	if active.Name != "" || active.Model != "" {
		return active
	}
	if resolver, ok := runner.(AgentHarnessResolver); ok {
		if choice := resolver.DefaultHarness(issue); choice.Name != "" || choice.Model != "" {
			return choice
		}
	}
	return active
}

// evaluateGate judges a settled attempt's output and routes the verdict:
// green terminates, red retries with the gate output as guidance, and a
// gate error schedules a gate-only re-evaluation on the SAME settled
// output — the agent is never re-prompted for a gate that errored, and
// the attempt is not consumed.
func (w *worker) evaluateGate(ctx context.Context, s *session, output string, log *slog.Logger) bool {
	// Closing the issue precedes tombstone writes and cleanup; a poll must let them finish.
	w.settling.Store(true)
	l := w.loop
	s.gateOutput = output
	if err := l.saveCheckpoint(s, checkpointGate, &Retry{IssueID: s.issue.ID, Kind: RetryGate, At: time.Now()}); err != nil {
		log.Error("checkpoint failed; not evaluating gate", "error", err)
		w.postpone(s, RetryGate)
		return true
	}
	req := GateRequest{
		Issue:     s.issue,
		Attempt:   s.attempt,
		Host:      s.host,
		Workspace: s.workspace,
		Revision:  s.wf.Revision,
		GateSpec:  s.wf.GateSpec,
		Output:    output,
		Builder:   gateBuilderFor(l.Runner, s.issue, s.failover.Active),
		LastTry:   s.gateErrors+1 >= gateEscalationThreshold,
	}
	if run := s.wf.Run; run != nil {
		req.CheckTimeout, req.AttemptCap = run.GateCheckTimeout, run.AttemptCap
	}
	outcome, gerr := l.Gates.Evaluate(ctx, req)
	if ctx.Err() != nil && (gerr != nil || outcome.Verdict == GateErr) {
		// The evaluation was cut short by shutdown or reconciliation, so the
		// error says nothing about the gate. Retry it later without counting
		// toward escalation: escalating here would delete the workspace on a
		// context that can no longer release the claim.
		log.Info("gate evaluation interrupted, retrying gate", "error", ctx.Err())
		s.gateOutput = output
		w.postpone(s, RetryGate)
		return true
	}
	if l.hostLost(ctx, s, gerr) {
		log.Warn("worker host unreachable during gate; holding the gate", "host", s.host, "error", gerr)
		l.closeRunnerSession(ctx, s.issue.ID)
		s.agentLive = false
		w.postpone(s, RetryGate)
		return true
	}
	if gerr != nil || outcome.Verdict == GateErr {
		// The evaluator's Go error is nil by contract on GateErr; the real
		// reason lives in outcome.Output. Log both, and count consecutive
		// errors so a permanent condition (no gate configured, unreadable
		// gate config) parks for a human instead of retrying forever.
		reason := outcome.Output
		if reason == "" && gerr != nil {
			reason = gerr.Error()
		}
		s.gateErrors++
		log.Info("gate error, retrying gate without consuming attempt",
			"error", gerr, "gate_output", reason, "consecutive", s.gateErrors)
		if s.gateErrors >= gateEscalationThreshold {
			log.Error("gate escalation threshold reached; parking for human review",
				"consecutive", s.gateErrors, "gate_output", reason)
			// The worker's terminal, not the loop's: the session map belongs
			// to the coordinator goroutine, which drops the session when it
			// collects a finished worker.
			w.terminal(ctx, s, "gate escalation")
			return true
		}
		l.closeRunnerSession(ctx, s.issue.ID)
		s.agentLive = false
		s.gateOutput = output
		w.postpone(s, RetryGate)
		return true
	}
	s.gateErrors = 0
	if outcome.Verdict == GateRed {
		log.Info("gate red, scheduling failure retry with gate output")
		s.lastGate = outcome.Output
		s.stages = restartStages(s.stages)
		if l.OnGateRed != nil {
			l.OnGateRed(s.issue.ID, s.attempt, outcome.Output)
		}
		w.fail(s, "gate rejected the attempt")
		return true
	}
	w.terminal(ctx, s, "gate green")
	return true
}

func (l *Loop) closeRunnerSession(ctx context.Context, issueID string) {
	if closer, ok := l.Runner.(SessionCloser); ok {
		closer.CloseSession(ctx, issueID)
	}
}

func (m *BeadsMaterializer) materializationLock() (*flock.Flock, error) {
	path := m.ledgerPath() + ".lock"
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// Contention is expected (a second daemon on the same tracker, or a
	// close/reopen race inside one process), so acquisition waits briefly
	// instead of failing the tick outright. Each attempt uses a fresh open
	// description: a stale fd must never wedge materialization.
	ctx, cancel := context.WithTimeout(context.Background(), materializationLockWait)
	defer cancel()
	fl := flock.New(path, flock.SetFlag(os.O_CREATE|os.O_RDWR), flock.SetPermissions(0o600))
	locked, err := fl.TryLockContext(ctx, 20*time.Millisecond)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("another process is materializing responsibilities (%s): lock held for %s", path, materializationLockWait)
		}
		return nil, err
	}
	if !locked {
		return nil, fmt.Errorf("another process is materializing responsibilities (%s): lock held for %s", path, materializationLockWait)
	}
	return fl, nil
}
