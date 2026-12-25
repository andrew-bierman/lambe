package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Local is the embedded operational tracker: it shells to bd in a working
// directory (a repo-level tracker or an in-repo .beads/), runs no server,
// and enables the events journal for its own writes so a supervisor can
// watch its records.
type Local struct {
	*Beads
	shell *ShellTransport
	bin   string
	dir   string
}

// ResolveBdBin resolves the bd binary path: a non-empty bin is taken as-is
// (caller-configured path); an empty bin means PATH lookup, and a failed
// lookup is wrapped with what was attempted.
func ResolveBdBin(bin string) (string, error) {
	if bin != "" {
		return bin, nil
	}
	found, err := exec.LookPath("bd")
	if err != nil {
		return "", fmt.Errorf("find bd binary: %w", err)
	}
	return found, nil
}

// NewLocal returns an embedded tracker over the bd binary at bin (empty
// means PATH lookup) operating on dir and writing as actor. The journal is
// enabled for every invocation this tracker makes, and so is the tracker
// location: see pinnedBeadsDir.
func NewLocal(bin, dir, actor string) (*Local, error) {
	bin, err := ResolveBdBin(bin)
	if err != nil {
		return nil, err
	}
	env := []string{"BD_EVENTS_JOURNAL=1"}
	pin, err := pinnedBeadsDir(dir)
	if err != nil {
		return nil, err
	}
	if pin != "" {
		env = append(env, "BEADS_DIR="+pin)
	}
	shell := &ShellTransport{Bin: bin, Dir: dir, Actor: actor, Env: env}
	return &Local{Beads: NewBeads(shell, actor), shell: shell, bin: bin, dir: dir}, nil
}

// pinnedBeadsDir returns the BEADS_DIR that binds bd to dir's own tracker,
// or "" to leave the location to bd. Without one, bd searches every parent
// directory, so a configured path with no database of its own (or holding
// only .beads/formulas) silently reads and writes, for example, ~/.beads.
//
// bd decides when the operator exported BEADS_DIR, and inside a git
// repository, where it stops at the repository root and resolves linked
// worktrees to the main checkout. A .beads/redirect is followed either way.
func pinnedBeadsDir(dir string) (string, error) {
	if os.Getenv("BEADS_DIR") != "" {
		return "", nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolve tracker directory: %w", err)
	}
	physical := abs
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		physical = resolved
	}
	for d := physical; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil { // #nosec G703 -- existence check above the operator-configured tracker path
			return "", nil
		}
		if d == filepath.Dir(d) {
			return filepath.Join(physical, ".beads"), nil
		}
	}
}

// CreateTask adds an open task for the supervisor to pick up on its next poll.
func (l *Local) CreateTask(ctx context.Context, title string, labels []string) (Issue, error) {
	result, err := l.shell.Create(ctx, CreateRequest{Title: title, Type: "task", Priority: 2, Labels: labels})
	if err != nil {
		return Issue{}, err
	}
	return decodeOneIssue(result.Data)
}

// AddWorkflowLabel adds a routing label without replacing existing labels.
func (l *Local) AddWorkflowLabel(ctx context.Context, id, label string) error {
	return l.addWorkflowLabel(ctx, id, label, "")
}

// AddWorkflowLabelWithReceipt updates the route and its request witness together.
func (l *Local) AddWorkflowLabelWithReceipt(ctx context.Context, id, label, receipt string) error {
	return l.addWorkflowLabel(ctx, id, label, receipt)
}

func (l *Local) addWorkflowLabel(ctx context.Context, id, label, receipt string) error {
	if id == "" || strings.HasPrefix(id, "-") {
		return fmt.Errorf("invalid task ID %q", id)
	}
	args := []string{"update", id, "--add-label", label, "--json"}
	if receipt != "" {
		args = append(args, "--if-assignee", "", "--if-status", "open", "--set-metadata", "lambe.enqueue."+receipt+"=applied")
	}
	_, err := l.shell.run(ctx, LaneWrite, args)
	if classified := classifyExit(err); classified != nil {
		return classified
	}
	return err
}

// HasEnqueueReceipt reads the tracker-side witness even after work starts.
func (l *Local) HasEnqueueReceipt(ctx context.Context, id, receipt string) (bool, error) {
	if id == "" || strings.HasPrefix(id, "-") {
		return false, fmt.Errorf("invalid task ID %q", id)
	}
	res, err := l.shell.Show(ctx, id)
	if err != nil {
		return false, err
	}
	issue, err := decodeOneIssue(res.Data)
	return issue.Metadata["lambe.enqueue."+receipt] == "applied", err
}

// Init creates the tracker's .beads/ storage if the directory has none.
// It is a no-op when storage already exists. A parent directory's tracker
// does not count as storage (see pinnedBeadsDir).
func (l *Local) Init(ctx context.Context) error {
	status, err := l.shell.run(ctx, LaneWrite, []string{"status"})
	if err == nil && len(status.Raw) > 0 {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, l.bin, "init") // #nosec G204 -- fixed argv, binary resolved by the constructor
	cmd.Dir = l.dir
	cmd.Env = mergeEnv(os.Environ(), l.shell.Env)
	cmd.WaitDelay = time.Second
	if out, err := cmd.CombinedOutput(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return fmt.Errorf("bd init in %s: %w: %s", l.dir, err, out)
	}
	return nil
}

// RunRecord is one ephemeral run trace, recorded as a wisp where the
// backend supports ephemeral issues.
type RunRecord struct {
	Title string
	Kind  string // free-form wisp kind carried in the title
	At    time.Time
}

// RecordRun writes an ephemeral run trace. Wisps are subject to TTL
// compaction, so these are observability, never state.
func (l *Local) RecordRun(ctx context.Context, rec RunRecord) (Issue, error) {
	res, err := l.shell.Create(ctx, CreateRequest{
		Title:     fmt.Sprintf("%s %s", rec.Kind, rec.Title),
		Priority:  3,
		Ephemeral: true,
		Metadata:  map[string]string{metaKind: "run", "at": rec.At.UTC().Format(time.RFC3339)},
	})
	if err != nil {
		return Issue{}, fmt.Errorf("record run: %w", err)
	}
	return decodeOneIssue(res.Data)
}

// ArmWake parks the issue until until using a defer, which the dispatch
// front lazily honors: once until passes, the next Dispatchable read wakes
// the issue back to open.
func (l *Local) ArmWake(ctx context.Context, id string, until time.Time, reason string) error {
	return l.Defer(ctx, id, until, reason)
}

// Readiness returns a bounded view of ready tasks and dependency blockers.
func (l *Local) Readiness(ctx context.Context, labels, anyLabels []string) ([]ReadinessRow, error) {
	args := []string{"ready", "--explain", "--limit", "50", "--json"}
	for _, label := range labels {
		args = append(args, "--label="+label)
	}
	for _, label := range anyLabels {
		args = append(args, "--label-any="+label)
	}
	result, err := l.shell.run(ctx, LaneRead, args)
	if err != nil {
		return nil, err
	}
	var reply struct {
		Ready, Blocked []ReadinessRow
	}
	if err := json.Unmarshal(result.Data, &reply); err != nil {
		return nil, fmt.Errorf("decode Beads readiness: %w", err)
	}
	for i := range reply.Blocked {
		reply.Blocked[i].Blocked = true
	}
	return append(reply.Ready, reply.Blocked...), nil
}

// ReadinessRow contains the task fields needed by the dashboard.
type ReadinessRow struct {
	ID, Title, Reason string
	Blocked           bool                         `json:"-"`
	Blockers          []struct{ ID, Title string } `json:"blocked_by"`
}
