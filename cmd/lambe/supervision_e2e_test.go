package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// These tests drive the real lambe binary against an isolated Beads database,
// state directory, and config, with the in-tree fake ACP agent as the harness.
// Nothing here touches a production daemon: HOME, the state directory, the
// workspace root, and the tracker are all temporary.

var (
	buildOnce sync.Once
	lambeBin  string
	agentBin  string
	piBin     string
	cliBin    string
	buildErr  error
)

// buildBinaries compiles lambe and the fake agents once per test run.
func buildBinaries(t *testing.T) {
	t.Helper()
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "lambe-e2e-bin")
		if err != nil {
			buildErr = err
			return
		}
		lambeBin = filepath.Join(dir, "lambe")
		agentBin = filepath.Join(dir, "fakeagent")
		piBin = filepath.Join(dir, "fakepi")
		cliBin = filepath.Join(dir, "fakecli")
		for out, pkg := range map[string]string{
			lambeBin: "./cmd/lambe",
			agentBin: "./internal/harness/acp/fakeagent",
			piBin:    "./internal/harness/pi/fakepi",
			cliBin:   "./internal/harness/clistream/fakecli",
		} {
			cmd := exec.Command("go", "build", "-o", out, pkg) // #nosec G204 -- fixed in-tree packages
			cmd.Dir = "../.."
			if b, err := cmd.CombinedOutput(); err != nil {
				buildErr = fmt.Errorf("build %s: %w: %s", pkg, err, b)
				return
			}
		}
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
}

// supervisionRig is one isolated lambe deployment.
type supervisionRig struct {
	t       *testing.T
	root    string
	repo    string
	cfg     string
	env     []string
	local   *tracker.Local
	issueID string
}

// rigOptions describes one lambe deployment under test.
type rigOptions struct {
	// harness is "acp" (the default) or "pi", each backed by its in-tree fake.
	harness string
	// harnessConfig, when set, supplies the harness section instead.
	harnessConfig func() string
	// gate is the shell completion gate.
	gate string
	// workflow is the WORKFLOW.md content; empty uses a one-line prompt.
	workflow string
	// supervisor replaces the default supervisor settings (YAML lines).
	supervisor string
	// machine names the host; empty keeps the hostname.
	machine string
	// repo is an existing tracker checkout; empty creates an embedded one with
	// a single issue.
	repo string
	// env is appended to the daemon's environment.
	env []string
}

const defaultSupervisor = `  tick_seconds: 1
  silence_timeout: 1s
  turn_timeout: 1m
  heartbeat_interval: 30s
`

// newSupervisionRig builds the temp tracker, config, workflow, and gate for the
// ACP harness. The fake agent's behavior comes from extraEnv (LAMBE_FAKE_*).
func newSupervisionRig(t *testing.T, gate string, extraEnv ...string) *supervisionRig {
	t.Helper()
	return newRig(t, rigOptions{gate: gate, env: extraEnv})
}

// newHarnessRig is newSupervisionRig with the harness section of the config
// supplied by the test. It is a function because the fake agents' paths are
// known only once they are built.
func newHarnessRig(t *testing.T, harnessConfig func() string, gate string, extraEnv ...string) *supervisionRig {
	t.Helper()
	return newRig(t, rigOptions{harnessConfig: harnessConfig, gate: gate, env: extraEnv})
}

// newRig builds one deployment; see rigOptions.
func newRig(t *testing.T, opts rigOptions) *supervisionRig {
	t.Helper()
	if os.Getenv("LAMBE_TEST_BD") != "1" {
		t.Skip("set LAMBE_TEST_BD=1 for real tracker integration")
	}
	root := t.TempDir()
	requireHermetic(t, root)
	buildBinaries(t)
	repo := opts.repo
	if repo == "" {
		repo = filepath.Join(root, "repo")
	}
	for _, d := range []string{repo, filepath.Join(root, "state"), filepath.Join(root, "ws"), filepath.Join(root, "fake"), filepath.Join(root, "home")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	env := append(os.Environ(),
		"HOME="+filepath.Join(root, "home"),
		"XDG_CONFIG_HOME="+filepath.Join(root, "home"),
		"LAMBE_STATE_DIR="+filepath.Join(root, "state"),
		"LAMBE_WORKSPACE_ROOT="+filepath.Join(root, "ws"),
		"LAMBE_FAKE_DIR="+filepath.Join(root, "fake"),
	)
	env = append(env, opts.env...)
	if opts.repo == "" {
		cmd := exec.Command("bd", "init", "--prefix", "sup", "--non-interactive")
		cmd.Dir, cmd.Env = repo, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("bd init: %v: %s", err, out)
		}
	}
	requireTracker(t, repo, env)
	formulas := filepath.Join(repo, ".beads", "formulas")
	if err := os.MkdirAll(formulas, 0o750); err != nil {
		t.Fatal(err)
	}
	r := &supervisionRig{t: t, root: root, repo: repo, cfg: filepath.Join(root, "lambe.yaml"), env: env}
	r.write(filepath.Join(formulas, "done.formula.toml"), "[gate]\ntype = \"shell\"\ncommand = "+strconv.Quote(opts.gate)+"\n")
	workflow := opts.workflow
	if workflow == "" {
		workflow = "---\n---\nWork {{ issue }}"
	}
	r.write(filepath.Join(repo, "WORKFLOW.md"), workflow)
	harness := fmt.Sprintf("harness: acp\nacp:\n  command: [%q, e2e]\n", agentBin)
	if opts.harness == "pi" {
		harness = fmt.Sprintf("harness: fakepi\nharnesses:\n  - name: fakepi\n    driver: pi\n    command: [%q]\n", piBin)
	}
	if opts.harnessConfig != nil {
		harness = opts.harnessConfig()
	}
	if opts.machine != "" {
		harness += fmt.Sprintf("machine: %q\n", opts.machine)
	}
	supervisor := opts.supervisor
	if supervisor == "" {
		supervisor = defaultSupervisor
	}
	r.write(r.cfg, harness+fmt.Sprintf(`workflow_path: %q
trackers:
  - name: local
    type: repo
    path: %q
supervisor:
`, filepath.Join(repo, "WORKFLOW.md"), repo)+supervisor)

	local, err := tracker.NewLocal("", repo, "lambe@e2e")
	if err != nil {
		t.Fatal(err)
	}
	r.local = local
	if opts.repo == "" {
		r.issueID = r.addIssue("sup-work", "produce done.txt")
	}
	return r
}

// requireHermetic fails before bd ever runs when bd could resolve a tracker
// outside root: bd walks up from its working directory, and BEADS_DIR or
// BEADS_DB overrides that walk.
func requireHermetic(t *testing.T, root string) {
	t.Helper()
	for _, name := range []string{"BEADS_DIR", "BEADS_DB"} {
		if v := os.Getenv(name); v != "" {
			t.Fatalf("%s=%s would redirect this test to another tracker; unset it", name, v)
		}
	}
	dir, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	for ; ; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".beads")); err == nil {
			t.Fatalf("a real tracker exists at %s, above the test directory; point TMPDIR somewhere else", dir)
		}
		if dir == filepath.Dir(dir) {
			return
		}
	}
}

// requireTracker fails unless bd, run in repo, resolves to repo's own tracker.
func requireTracker(t *testing.T, repo string, env []string) {
	t.Helper()
	cmd := exec.Command("bd", "where", "--json")
	cmd.Dir, cmd.Env = repo, env
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("bd where in %s: %v: %s", repo, err, out)
	}
	var where struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(out, &where); err != nil {
		t.Fatalf("bd where output %q: %v", out, err)
	}
	want, err := filepath.EvalSymlinks(filepath.Join(repo, ".beads"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := filepath.EvalSymlinks(where.Path); err != nil || got != want {
		t.Fatalf("bd resolved tracker %q (err=%v), want %q", where.Path, err, want)
	}
}

func (r *supervisionRig) write(path, body string) {
	r.t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// addIssue creates one ready issue and returns its id.
func (r *supervisionRig) addIssue(key, title string) string {
	r.t.Helper()
	return r.ensureIssue(key, tracker.IssueSpec{Title: title, Priority: 2})
}

// ensureIssue creates an issue and returns its id. A running daemon polls the
// same embedded store, so on a busy machine bd can time out waiting for its
// turn. The key makes the create idempotent, so only a timeout is retried.
func (r *supervisionRig) ensureIssue(key string, spec tracker.IssueSpec) string {
	r.t.Helper()
	for attempt := 1; ; attempt++ {
		issue, err := r.local.EnsureIssue(r.t.Context(), key, spec)
		if err == nil {
			return issue.ID
		}
		if attempt == 3 || !errors.Is(err, context.DeadlineExceeded) {
			r.t.Fatal(err)
		}
		r.t.Logf("attempt %d timed out: %v", attempt, err)
	}
}

// start launches one daemon life with extra flags and returns its command.
func (r *supervisionRig) start(life string, flags ...string) *exec.Cmd {
	r.t.Helper()
	logFile, err := os.Create(filepath.Join(r.root, life+".log")) // #nosec G304 -- temp dir
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = logFile.Close() })
	cmd := exec.Command(lambeBin, append([]string{"run", "-config", r.cfg}, flags...)...) // #nosec G204 -- binary built by this test
	cmd.Dir, cmd.Env = r.root, r.env
	cmd.Stdout, cmd.Stderr = logFile, logFile
	proc.PrepareGroup(cmd)
	if err := cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() {
		_ = proc.Kill(cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	return cmd
}

// spawns reads the fake agent's per-prompt records: pid and start time.
func (r *supervisionRig) spawns() (pids []int, at []time.Time) {
	f, err := os.Open(filepath.Join(r.root, "fake", "spawns.log")) // #nosec G304 -- temp dir
	if err != nil {
		return nil, nil
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var pid int
		var ns int64
		if n, _ := fmt.Sscanf(sc.Text(), "%d %d", &pid, &ns); n == 2 {
			pids = append(pids, pid)
			at = append(at, time.Unix(0, ns))
		}
	}
	return pids, at
}

func (r *supervisionRig) waitSpawns(n int, within time.Duration) {
	r.t.Helper()
	r.waitFor(within, 100*time.Millisecond, fmt.Sprintf("%d agent prompts", n), func() bool { p, _ := r.spawns(); return len(p) >= n })
}

func (r *supervisionRig) waitClosed(within time.Duration) {
	r.t.Helper()
	r.waitIssuesClosed(within, r.issueID)
}

func (r *supervisionRig) waitIssuesClosed(within time.Duration, ids ...string) {
	r.t.Helper()
	// Poll the tracker slowly: bd takes an exclusive embedded-database lock,
	// and a tight poll starves the daemon under test.
	r.waitFor(within, 3*time.Second, fmt.Sprintf("%v closed through the gate", ids), func() bool {
		got, err := r.local.Dispatchable(context.Background(), tracker.DispatchQuery{IDs: ids, Statuses: []tracker.Status{tracker.StatusClosed}})
		return err == nil && len(got) == len(ids)
	})
}

func (r *supervisionRig) waitFor(within, every time.Duration, what string, ok func() bool) {
	r.t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(every)
	}
	logs, _ := filepath.Glob(filepath.Join(r.root, "*.log"))
	var dump bytes.Buffer
	for _, l := range logs {
		b, _ := os.ReadFile(l) // #nosec G304 -- temp dir
		fmt.Fprintf(&dump, "--- %s\n%s\n", filepath.Base(l), b)
	}
	r.t.Fatalf("timed out after %s waiting for %s\n%s", within, what, dump.String())
}

func (r *supervisionRig) closedCount() int {
	got, _ := r.local.Dispatchable(context.Background(), tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusClosed}})
	n := 0
	for _, i := range got {
		if i.ID == r.issueID {
			n++
		}
	}
	return n
}

func (r *supervisionRig) logText() string {
	var all strings.Builder
	logs, _ := filepath.Glob(filepath.Join(r.root, "*.log"))
	for _, l := range logs {
		b, _ := os.ReadFile(l) // #nosec G304 -- temp dir
		all.Write(b)
	}
	return all.String()
}

func pidAlive(pid int) bool { return proc.ProcessAlive(pid) }

func stopDaemon(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	_ = cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done: //nolint:errcheck // exit status after SIGTERM is not under test
	case <-time.After(35 * time.Second):
		t.Fatal("daemon ignored SIGTERM")
	}
}

// A tool call that is quiet for three silence windows is alive, not stalled:
// the run is not killed and the issue closes through its shell gate.
func TestE2EQuietLongToolCallCompletesThroughGate(t *testing.T) {
	t.Parallel()
	rig := newSupervisionRig(t, "test -f done.txt", "LAMBE_FAKE_QUIET=3500ms")
	daemonCmd := rig.start("only")
	rig.waitClosed(300 * time.Second)
	stopDaemon(t, daemonCmd)
	if pids, _ := rig.spawns(); len(pids) != 1 {
		t.Fatalf("quiet tool call was killed and re-dispatched: %d prompts", len(pids))
	}
	if strings.Contains(rig.logText(), "watchdog") {
		t.Fatalf("watchdog fired on a healthy quiet tool:\n%s", rig.logText())
	}
}

// A silent agent with no tool in flight is killed and the issue is retried
// after the failure backoff; the retry then completes through the gate.
func TestE2EStalledRunKilledAndRetriedWithBackoff(t *testing.T) {
	t.Parallel()
	rig := newSupervisionRig(t, "test -f done.txt", "LAMBE_FAKE_STALL_FIRST=1", "LAMBE_FAKE_QUIET=0s")
	daemonCmd := rig.start("only")
	rig.waitClosed(300 * time.Second)
	stopDaemon(t, daemonCmd)
	pids, at := rig.spawns()
	if len(pids) != 2 {
		t.Fatalf("want one stalled run and one retry, got %d prompts", len(pids))
	}
	if pidAlive(pids[0]) {
		t.Fatalf("stalled agent %d survived the kill ladder", pids[0])
	}
	if gap := at[1].Sub(at[0]); gap < symphony.FailureRetryBase {
		t.Fatalf("retry after %s, want at least the %s failure backoff", gap, symphony.FailureRetryBase)
	}
	attempts, err := rig.local.Attempts(t.Context(), rig.issueID)
	if err != nil || len(attempts) < 2 {
		t.Fatalf("history must keep both attempts: %+v err=%v", attempts, err)
	}
}

// A daemon killed mid-run, by SIGTERM or SIGKILL, comes back to the same
// work: the old agent is gone before the next prompt, attempt history is
// kept, and the issue is dispatched once more rather than twice.
func TestE2EDaemonRestartPreservesHistoryWithoutDuplicateDispatch(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		t.Run(sig.String(), func(t *testing.T) {
			t.Parallel()
			rig := newSupervisionRig(t, "test -f done.txt", "LAMBE_FAKE_QUIET=8s", "LAMBE_FAKE_SURVIVE=1")
			first := rig.start("first")
			rig.waitSpawns(1, 300*time.Second)
			pids, _ := rig.spawns()
			if sig == syscall.SIGKILL {
				_ = first.Process.Kill()
				_ = first.Wait()
				// Lambe sets no parent-death signal: an orphaned agent outlives its
				// daemon and the next life must reap it. The fake agent ignores
				// SIGPIPE so this holds on macOS and Linux alike.
				time.Sleep(300 * time.Millisecond) // an agent that dies of the broken pipe does so within milliseconds
				if !pidAlive(pids[0]) {
					t.Fatalf("agent %d died with the daemon; orphan reaping is untested", pids[0])
				}
			} else {
				stopDaemon(t, first)
			}
			before, err := rig.local.Attempts(t.Context(), rig.issueID)
			if err != nil || len(before) == 0 {
				t.Fatalf("no attempt history survived the %s: %+v err=%v", sig, before, err)
			}
			second := rig.start("second")
			rig.waitSpawns(2, 300*time.Second)
			if pidAlive(pids[0]) {
				t.Fatalf("recovery prompted while the old agent %d was still alive", pids[0])
			}
			rig.waitClosed(300 * time.Second)
			stopDaemon(t, second)
			if all, _ := rig.spawns(); len(all) != 2 {
				t.Fatalf("duplicate dispatch: %d prompts, want 2 (one per daemon life)", len(all))
			}
			after, err := rig.local.Attempts(t.Context(), rig.issueID)
			if err != nil || len(after) < len(before) || after[0].Number != before[0].Number {
				t.Fatalf("history rewritten by restart: before=%+v after=%+v err=%v", before, after, err)
			}
			if rig.closedCount() != 1 {
				t.Fatal("issue not closed exactly once")
			}
			status := exec.Command(lambeBin, "status", "-config", rig.cfg) // #nosec G204 -- test binary
			status.Dir, status.Env = rig.root, rig.env
			out, err := status.CombinedOutput()
			if err != nil {
				t.Fatalf("lambe status after restart: %v: %s", err, out)
			}
		})
	}
}

// A completed agent turn is insufficient until an independent check passes.
// Hold the gate red until we have observed the claim in the real tracker.
func TestE2ERejectedGateKeepsClaimUntilRetryPasses(t *testing.T) {
	t.Parallel()
	rig := newSupervisionRig(t, `test -f done.txt && { test -f "$LAMBE_FAKE_DIR/approved" || { echo awaiting-approval; exit 1; }; }`, "LAMBE_FAKE_QUIET=0s")
	cmd := rig.start("gate")
	rig.waitFor(300*time.Second, time.Second, "persisted gate rejection", func() bool {
		files, err := filepath.Glob(filepath.Join(rig.root, "state", "gates", "*.jsonl"))
		if err != nil || len(files) != 1 {
			return false
		}
		records, err := daemon.ReadGateRejections(files[0], time.Time{})
		return err == nil && len(records) > 0 && records[0].Issue == rig.issueID &&
			strings.Contains(records[0].Output, "awaiting-approval")
	})
	claims, err := rig.local.Dispatchable(t.Context(), tracker.DispatchQuery{
		IDs: []string{rig.issueID}, Statuses: []tracker.Status{tracker.StatusInProgress},
	})
	if err != nil || len(claims) != 1 || claims[0].Assignee == "" {
		t.Fatalf("expected a claimed task after rejection, got %+v, err=%v", claims, err)
	}
	if err := os.WriteFile(filepath.Join(rig.root, "fake", "approved"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rig.waitClosed(300 * time.Second)
	stopDaemon(t, cmd)
	if pids, _ := rig.spawns(); len(pids) < 2 {
		t.Fatalf("task closed without retrying the rejected attempt: %d prompts", len(pids))
	}
}
