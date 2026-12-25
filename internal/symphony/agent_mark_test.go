package symphony

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// TestRecoveryStopsMarkedMembersThatOutlivedTheirLeader covers a daemon crash
// after which the agent leader has exited while its helpers still run.
func TestRecoveryStopsMarkedMembersThatOutlivedTheirLeader(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reading another process's environment needs /proc")
	}
	t.Parallel()
	for _, tc := range []struct {
		name, env, saved string
		resumes          bool
	}{
		{"marker matches", "run-marker", "run-marker", true},
		{"different marker", "other-marker", "run-marker", false},
		{"unmarked group", "", "run-marker", false},
		{"older checkpoint", "run-marker", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			leader := exec.Command("sh", "-c", "sleep 30 & sleep 30 & sleep 0.3")
			leader.Env = append(os.Environ(), proc.AgentRunEnv+"="+tc.env)
			leader.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := leader.Start(); err != nil {
				t.Fatal(err)
			}
			pgid := leader.Process.Pid
			defer func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) }()
			identity, err := proc.ProcessIdentity(pgid)
			if err != nil {
				t.Fatal(err)
			}
			if err := leader.Wait(); err != nil {
				t.Fatal(err)
			}

			f := newFixture(t, "work {{ issue }}", continueTurn)
			f.loop.CheckpointDir = filepath.Join(f.dir, "sessions")
			issue := tracker.Issue{ID: "i-1", Status: tracker.StatusInProgress, Assignee: "lambe"}
			f.tr.issues[issue.ID] = issue
			f.tr.attempts = []tracker.Attempt{{SessionID: issue.ID, Number: 1, PGID: pgid, ProcessIdentity: identity}}
			s := &session{issue: issue, wf: f.loader.Current(), key: issue.ID, attempt: 1, turn: 1, agentMark: tc.saved}
			if err := f.loop.saveCheckpoint(s, checkpointRunning, nil); err != nil {
				t.Fatal(err)
			}
			if err := f.loop.Restore(t.Context(), "lambe"); err != nil {
				t.Fatal(err)
			}
			if err := f.loop.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			calls := f.runner.recorded()
			if tc.resumes {
				if len(calls) != 1 || calls[0].Attempt != 1 || calls[0].Turn != 1 {
					t.Fatalf("claim did not resume its turn: %+v", calls)
				}
				return
			}
			if len(calls) != 0 || !proc.GroupAlive(pgid) {
				t.Fatalf("unverified group: alive=%t prompts=%d, want it left alone and the claim blocked", proc.GroupAlive(pgid), len(calls))
			}
			if reason := f.loop.recovery[issue.ID].Error; reason == "" || strings.Contains(reason, "marker") {
				t.Fatalf("blocked reason = %q, want one that does not reveal the marker", reason)
			}
		})
	}
}

func TestAgentMarkIsDurableBeforeTheAgentAndStableAcrossRetries(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "work {{ issue }}")
	f.loop.CheckpointDir = filepath.Join(f.dir, "sessions")
	var saved []string
	record := func(req TurnRequest) TurnResult {
		cp, err := f.loop.readCheckpoint(f.loop.checkpointPath(req.SessionID))
		if err != nil {
			t.Error(err)
		}
		saved = append(saved, cp.AgentMark)
		return failTurn(req)
	}
	f.runner.script = []func(TurnRequest) TurnResult{record, record}
	for range 2 {
		if err := f.loop.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	calls := f.runner.recorded()
	if len(calls) != 2 || len(saved) != 2 {
		t.Fatalf("attempts = %d, want 2", len(calls))
	}
	for i, call := range calls {
		if call.AgentMark == "" || call.AgentMark != saved[i] || call.AgentMark != calls[0].AgentMark {
			t.Fatalf("attempt %d: request and checkpoint markers differ or are empty", i+1)
		}
	}
}
