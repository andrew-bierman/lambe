package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// One daemon supervises several real stores whose issues share an ID. Work
// completes in each, a store that cannot open does not hold up the others,
// and a write to an idle store starts its work long before the idle poll.
func TestE2EManyStoresInOneDaemon(t *testing.T) {
	if os.Getenv("LAMBE_TEST_BD") != "1" {
		t.Skip("set LAMBE_TEST_BD=1 for real tracker integration")
	}
	t.Parallel()
	buildBinaries(t)
	const issueID = "sup-work"
	root := t.TempDir()
	home := filepath.Join(root, "home")
	for _, dir := range []string{"home", "fake", "state", "ws", "broken"} {
		must(t, os.MkdirAll(filepath.Join(root, dir), 0o750))
	}
	workflow := filepath.Join(root, "WORKFLOW.md")
	must(t, os.WriteFile(workflow, []byte("---\n---\nWork {{ issue }}"), 0o600))
	rig := &supervisionRig{t: t, root: root, cfg: filepath.Join(root, "lambe.yaml")}
	rig.env = append(os.Environ(),
		"HOME="+home, "XDG_CONFIG_HOME="+home, "LAMBE_CONFIG="+rig.cfg,
		"LAMBE_STATE_DIR="+filepath.Join(root, "state"), "LAMBE_WORKSPACE_ROOT="+filepath.Join(root, "ws"),
		"LAMBE_FAKE_DIR="+filepath.Join(root, "fake"), "LAMBE_FAKE_QUIET=0s",
	)

	config := fmt.Sprintf(`harness: acp
acp:
  command: [%q, e2e]
workflow_path: %q
multiplex:
  enable: true
  idle_poll: 30m
supervisor:
  tick_seconds: 1
stateapi:
  enable: true
  addr: 127.0.0.1:0
  actions: true
trackers:
`, agentBin, workflow)
	stores := map[string]*tracker.Local{}
	for _, name := range []string{"alpha", "beta", "broken", "gamma"} {
		repo := filepath.Join(root, name)
		config += fmt.Sprintf("  - {name: %s, type: repo, path: %q}\n", name, repo)
		if name == "broken" {
			continue // configured, but never initialized
		}
		local, err := tracker.NewLocal("", repo, "lambe@e2e")
		must(t, err)
		stores[name] = local
	}
	must(t, os.WriteFile(rig.cfg, []byte(config), 0o600))
	queue := func(name string) error {
		// bd adds the shared "sup-" prefix.
		issue, err := stores[name].EnsureIssue(t.Context(), "work", tracker.IssueSpec{Title: "work in " + name, Priority: 2})
		if err == nil && issue.ID != issueID {
			err = fmt.Errorf("created %s, want %s", issue.ID, issueID)
		}
		return err
	}
	// The stores are independent, so they are prepared, and later checked,
	// at the same time.
	eachStore := func(do func(name string) error) {
		t.Helper()
		errs := make(chan error, len(stores))
		for name := range stores {
			go func() {
				if err := do(name); err != nil {
					err = fmt.Errorf("%s: %w", name, err)
					errs <- err
					return
				}
				errs <- nil
			}()
		}
		for range stores {
			if err := <-errs; err != nil {
				t.Error(err)
			}
		}
		if t.Failed() {
			t.FailNow()
		}
	}
	eachStore(func(name string) error {
		repo := filepath.Join(root, name)
		formulas := filepath.Join(repo, ".beads", "formulas")
		if err := os.MkdirAll(repo, 0o750); err != nil {
			return err
		}
		init := exec.Command("bd", "init", "--prefix", "sup", "--non-interactive")
		init.Dir, init.Env = repo, append(os.Environ(), "HOME="+home)
		if out, err := init.CombinedOutput(); err != nil {
			return fmt.Errorf("bd init: %w: %s", err, out)
		}
		if err := os.MkdirAll(formulas, 0o750); err != nil {
			return err
		}
		gate := []byte("[gate]\ntype = \"shell\"\ncommand = \"test -f done.txt\"\n")
		if err := os.WriteFile(filepath.Join(formulas, "done.formula.toml"), gate, 0o600); err != nil || name == "gamma" {
			return err // gamma starts idle
		}
		return queue(name)
	})

	// lambe runs one command and returns its stdout and exit code.
	lambe := func(args ...string) (string, int) {
		cmd := exec.Command(lambeBin, args...) // #nosec G204 -- binary built by this test
		cmd.Env = rig.env
		out, err := cmd.Output()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			return err.Error(), -1
		}
		return string(out), cmd.ProcessState.ExitCode()
	}
	snapshot := func() daemon.LiveSnapshot {
		out, _ := lambe("logs", "--json")
		if out == "" {
			return daemon.LiveSnapshot{}
		}
		snap, _, err := readTUISnapshot(strings.NewReader(out))
		must(t, err)
		return snap
	}
	finished := func(snap daemon.LiveSnapshot, store string) bool {
		return slices.ContainsFunc(append(snap.Runs, snap.History...), func(r daemon.LiveRun) bool {
			return r.IssueID == store+"/"+issueID && r.Phase == "stopped: gate green"
		})
	}
	state := func(snap daemon.LiveSnapshot, store string) daemon.StoreState {
		for _, s := range snap.Stores {
			if s.Name == store {
				return s.State
			}
		}
		return ""
	}

	var reads sync.WaitGroup
	run := rig.start("only")
	rig.waitFor(120*time.Second, 500*time.Millisecond, "alpha and beta finished, gamma idle, broken down", func() bool {
		snap := snapshot()
		return finished(snap, "alpha") && finished(snap, "beta") &&
			state(snap, "gamma") == daemon.StoreIdle && state(snap, "broken") == daemon.StoreDown
	})
	if finished(snapshot(), "gamma") {
		t.Fatal("gamma ran a task it does not have")
	}
	// Commands that only read run side by side, and beside gamma's work.
	expect := func(args string, want int, fragments ...string) {
		reads.Go(func() {
			out, code := lambe(strings.Fields(args)...)
			if code != want {
				t.Errorf("lambe %s: exit %d, want %d:\n%s", args, code, want, out)
			}
			for _, fragment := range fragments {
				if !strings.Contains(out, fragment) {
					t.Errorf("lambe %s: missing %q in\n%s", args, fragment, out)
				}
			}
		})
	}
	expect("status --store alpha", 0, "active runs:")
	expect("claims list", 2)
	expect("doctor", 1, "3 of 4 stores supervised", "broken is down")
	expect("run", 3) // a second daemon must leave the first alone
	must(t, queue("gamma"))
	rig.waitFor(120*time.Second, 500*time.Millisecond, "the write to idle gamma to start and finish its task", func() bool {
		return finished(snapshot(), "gamma")
	})
	if pids, _ := rig.spawns(); len(pids) != 3 {
		t.Errorf("%d agent prompts, want one per task", len(pids))
	}

	expect("status", 1, "== broken (", "nothing to report in 3 of 4 stores: alpha, beta, gamma")
	expect("logs --store gamma --issue "+issueID, 0, "work in gamma")
	expect("logs --issue gamma/"+issueID, 0, "work in gamma")
	reads.Go(func() {
		out, code := lambe("status", "--json")
		var doc daemon.StoresSnapshot
		if err := json.Unmarshal([]byte(out), &doc); err != nil || code != 1 || len(doc.Stores) != 4 ||
			doc.Stores[2].Error == "" || doc.Stores[3].Snapshot == nil || !strings.HasSuffix(doc.Stores[3].Snapshot.Daemon.Actor, "/gamma") {
			t.Errorf("status --json exit %d, %v:\n%s", code, err, out)
		}
	})
	// Every store has the same task ID, and broken cannot say what it has.
	expect("act stop "+issueID+" --json", 1, `"bad_request"`, "alpha, beta, gamma")
	expect("act stop "+issueID+" --store beta --json", 1, `"not_stoppable"`, "closed")
	expect("act stop sup-none --store beta --json", 1, `"not_found"`)
	expect("act stop sup-none --json", 1, `"daemon_unavailable"`, "broken")
	expect("act stop "+issueID+" --store broken --json", 1, `"daemon_unavailable"`, "could not be opened")
	reads.Wait()
	stopDaemon(t, run)

	eachStore(func(name string) error {
		closed, err := stores[name].Dispatchable(t.Context(), tracker.DispatchQuery{IDs: []string{issueID}, Statuses: []tracker.Status{tracker.StatusClosed}})
		if err != nil || len(closed) != 1 || closed[0].Title != "work in "+name {
			return fmt.Errorf("closed = %+v, err %v", closed, err) //nolint:errorlint // err may be nil
		}
		return nil
	})
}
