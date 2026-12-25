package symphony

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// claimHookTracker substitutes the first Claim call.
type claimHookTracker struct {
	*fakeTracker
	once  sync.Once
	claim func(ctx context.Context, id string) (tracker.Issue, error)
}

func (c *claimHookTracker) Claim(ctx context.Context, id string) (issue tracker.Issue, err error) {
	hooked := false
	c.once.Do(func() {
		hooked = true
		issue, err = c.claim(ctx, id)
	})
	if hooked {
		return issue, err
	}
	return c.fakeTracker.Claim(ctx, id)
}

// lostOnceDoneTracker reports the claim lost, but only after the worker has
// returned on its own: the window between a tick's collection pass and its
// ownership check. Only the coordinator reads done.
type lostOnceDoneTracker struct {
	tracker.Tracker
	done <-chan struct{}
}

func (l *lostOnceDoneTracker) Heartbeat(context.Context, string) error {
	<-l.done
	return tracker.ErrNotOwner
}

// loseClaimAsWorkerReturns runs one worker whose turn returns res and has the
// same tick observe its claim as lost.
func loseClaimAsWorkerReturns(t *testing.T, f *fixture, res TurnResult) *closingRunner {
	t.Helper()
	release := make(chan struct{})
	closer := &closingRunner{fakeRunner: newFakeRunner(func(TurnRequest) TurnResult {
		<-release
		return res
	})}
	f.loop.Runner = closer
	lost := &lostOnceDoneTracker{Tracker: f.tr}
	f.loop.Tracker = lost
	if err := f.loop.Loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	lost.done = f.loop.active["i-1"].done
	time.AfterFunc(20*time.Millisecond, func() { close(release) })
	f.loop.reconcileWorkers(t.Context())
	if err := f.loop.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	return closer
}

func TestClaimLostAfterWorkerReturnedClosesItsAgent(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "work {{ issue }}")
	closer := loseClaimAsWorkerReturns(t, f, TurnResult{Exit: TurnSuccess})
	if got := closer.closeLog(); len(got) == 0 {
		t.Fatal("the agent kept for the next turn outlived the lost claim")
	}
}

func TestClaimGivenUpByDeferralKeepsContinuation(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "work {{ issue }}")
	f.loop.CheckpointDir = filepath.Join(f.dir, "sessions")
	wake := time.Now().Add(time.Hour).Round(0)
	loseClaimAsWorkerReturns(t, f, TurnResult{Exit: TurnDeferred, ThreadID: "kept", WakeAt: wake})
	saved, err := f.loop.readCheckpoint(f.loop.checkpointPath("i-1"))
	if err != nil {
		t.Fatalf("deferred continuation was lost: %v", err)
	}
	if saved.Phase != checkpointDeferred || saved.Attempt != 1 || saved.Thread != "kept" || !saved.Retry.At.Equal(wake) {
		t.Fatalf("deferred continuation = %+v", saved)
	}
}

func TestClaimRecordedDespiteErrorIsRecovered(t *testing.T) {
	t.Parallel()
	for _, recorded := range []bool{true, false} {
		t.Run(map[bool]string{true: "recorded", false: "not recorded"}[recorded], func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "work {{ issue }}", continueTurn)
			f.loop.CheckpointDir = filepath.Join(f.dir, "sessions")
			if err := f.loop.Restore(t.Context(), "lambe"); err != nil {
				t.Fatal(err)
			}
			f.loop.Tracker = &claimHookTracker{fakeTracker: f.tr, claim: func(ctx context.Context, id string) (tracker.Issue, error) {
				if recorded {
					if _, err := f.tr.Claim(ctx, id); err != nil {
						return tracker.Issue{}, err
					}
				}
				return tracker.Issue{}, context.DeadlineExceeded
			}}
			for range 2 {
				if err := f.loop.Tick(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			calls := f.runner.recorded()
			if len(calls) != 1 || calls[0].Attempt != 1 || calls[0].Turn != 1 {
				t.Fatalf("claim with an unknown outcome was stranded: %+v", calls)
			}
			if len(f.loop.recovery) != 0 {
				t.Fatalf("recovery still pending: %+v", f.loop.recovery)
			}
		})
	}
}

func TestFailedClaimDoesNotPinTheWorkflow(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "old prompt", continueTurn)
	f.loop.CheckpointDir = filepath.Join(f.dir, "sessions")
	f.loop.Tracker = &claimHookTracker{fakeTracker: f.tr, claim: func(context.Context, string) (tracker.Issue, error) {
		return tracker.Issue{}, tracker.ErrLostRace
	}}
	if err := f.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.wfPath, []byte("new prompt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.loader.Reload(); err != nil {
		t.Fatal(err)
	}
	if err := f.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls := f.runner.recorded()
	if len(calls) != 1 || calls[0].Prompt != "new prompt" {
		t.Fatalf("the reload did not apply to the next claim: %+v", calls)
	}
}

func TestReclaimedSessionReplaysInterruptedTurn(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		phase checkpointPhase
		retry *Retry
	}{
		// A crash leaves the running phase; a clean stop records the
		// canceled turn as an interrupted failure with a backoff.
		{checkpointRunning, nil},
		{checkpointInterrupted, &Retry{IssueID: "i-1", Kind: RetryFailure, At: time.Now().Add(time.Hour)}},
	} {
		t.Run(string(tt.phase), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "full prompt", continueTurn)
			f.loop.CheckpointDir = filepath.Join(f.dir, "sessions")
			issue, _ := f.tr.get("i-1") // ready and unassigned: the lease was reclaimed
			s := &session{issue: issue, wf: f.loader.Current(), key: issue.ID, attempt: 3, turn: 1, thread: "saved"}
			if err := f.loop.saveCheckpoint(s, tt.phase, tt.retry); err != nil {
				t.Fatal(err)
			}
			if err := f.loop.Restore(t.Context(), "lambe"); err != nil {
				t.Fatal(err)
			}
			if err := f.loop.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			calls := f.runner.recorded()
			if len(calls) != 1 || calls[0].Attempt != 3 || calls[0].Turn != 1 || calls[0].Prompt != "full prompt" || calls[0].ThreadID != "saved" {
				t.Fatalf("interrupted turn was not replayed within its attempt: %+v", calls)
			}
		})
	}
}

// failingAttempts fails the first Attempts read after a claim.
type failingAttempts struct {
	*fakeTracker
	failed bool
}

func (f *failingAttempts) Attempts(ctx context.Context, id string) ([]tracker.Attempt, error) {
	if !f.failed {
		f.failed = true
		return nil, errors.New("tracker unavailable")
	}
	return f.fakeTracker.Attempts(ctx, id)
}

func TestBlockedClaimKeepsSettledOutputForItsGate(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "work {{ issue }}")
	f.loop.CheckpointDir = filepath.Join(f.dir, "sessions")
	f.loop.recoveryActor = "lambe"
	issue, _ := f.tr.get("i-1")
	s := &session{issue: issue, wf: f.loader.Current(), key: issue.ID, attempt: 2, turn: 1, gateOutput: "settled evidence"}
	if err := f.loop.saveCheckpoint(s, checkpointGate, &Retry{IssueID: issue.ID, Kind: RetryGate, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	f.loop.Tracker = &failingAttempts{fakeTracker: f.tr}
	for range 2 {
		if err := f.loop.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.gate.calls) != 1 || f.gate.calls[0].Output != "settled evidence" || f.runner.count() != 0 {
		t.Fatalf("gate calls = %+v, prompts = %d", f.gate.calls, f.runner.count())
	}
}

// phaseLog records the last observed phase per issue.
type phaseLog struct {
	mu   sync.Mutex
	last map[string]string
}

func (p *phaseLog) observe(pr Progress) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.last == nil {
		p.last = map[string]string{}
	}
	p.last[pr.IssueID] = pr.Phase
}

func (p *phaseLog) get(id string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.last[id]
}

func TestLostClaimsAreNotReportedAsLiveRuns(t *testing.T) {
	t.Parallel()
	t.Run("race lost at dispatch", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, "work {{ issue }}")
		phases := &phaseLog{}
		f.loop.Observe = phases.observe
		f.loop.Tracker = &claimHookTracker{fakeTracker: f.tr, claim: func(context.Context, string) (tracker.Issue, error) {
			f.tr.set("i-1", tracker.StatusInProgress) // another supervisor won
			return tracker.Issue{}, tracker.ErrLostRace
		}}
		if err := f.loop.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := phases.get("i-1"); got != "" {
			t.Fatalf("phase = %q for an issue this supervisor never held", got)
		}
	})
	t.Run("lost while running", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, "work {{ issue }}")
		phases := &phaseLog{}
		f.loop.Observe = phases.observe
		loseClaimAsWorkerReturns(t, f, TurnResult{Exit: TurnSuccess})
		if got := phases.get("i-1"); got != phaseClaimLost {
			t.Fatalf("phase = %q, want %q", got, phaseClaimLost)
		}
	})
	t.Run("lost while waiting to retry", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, "work {{ issue }}", failTurn)
		phases := &phaseLog{}
		f.loop.Observe = phases.observe
		if err := f.loop.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		f.loop.Tracker = lostRetryClaimTracker{Tracker: f.tr}
		if err := f.loop.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := phases.get("i-1"); got != phaseClaimLost {
			t.Fatalf("phase = %q, want %q", got, phaseClaimLost)
		}
	})
}

func TestAfterRunRunsForReconciledCancellation(t *testing.T) {
	t.Parallel()
	for _, hook := range []string{"turn", "before_run"} {
		t.Run(hook, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "work {{ issue }}")
			started := filepath.Join(f.dir, "started")
			marker := filepath.Join(f.dir, "after-ran")
			hooks := f.loader.Current().Hooks
			hooks[HookAfterRun] = "touch " + marker
			f.loop.Runner = turnFunc(func(ctx context.Context, _ TurnRequest) (TurnResult, error) {
				if err := os.WriteFile(started, nil, 0o600); err != nil {
					return TurnResult{}, err
				}
				<-ctx.Done()
				return TurnResult{Exit: TurnCanceled}, ctx.Err()
			})
			if hook == "before_run" {
				hooks[HookBeforeRun] = "touch " + started + "; sleep 30"
			}
			if err := f.loop.Loop.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, err := os.Stat(started); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("worker did not start")
				}
				time.Sleep(time.Millisecond)
			}
			f.tr.set("i-1", tracker.StatusClosed)
			if err := f.loop.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("after_run was skipped for a canceled attempt: %v", err)
			}
		})
	}
}

func TestLoaderWatchAppliesEditMadeBeforeItArmed(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "WORKFLOW.md")
	if err := os.WriteFile(path, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	loader, err := NewLoader(path, fixedEnv(nil), slog.New(slog.NewTextHandler(&strings.Builder{}, nil)))
	if err != nil {
		t.Fatal(err)
	}
	// Startup recovery runs between the load and the watch.
	if err := os.WriteFile(path, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- loader.Watch(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	for loader.Current().PromptBody != "second" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := loader.Current().PromptBody; got != "second" {
		t.Fatalf("prompt = %q, the edit was never applied", got)
	}
}

// slowDeferTracker commits a deferral and then holds the caller, like a bd
// process that has written its change but not exited yet.
type slowDeferTracker struct {
	tracker.Tracker
	issues            *fakeTracker
	committed, finish chan struct{}
	// raced makes the next scan still see the claim, so only its heartbeat
	// meets the deferral.
	raced bool
}

func (d *slowDeferTracker) Defer(ctx context.Context, id string, _ time.Time, _ string) error {
	if !d.raced {
		d.issues.set(id, tracker.StatusDeferred)
	}
	close(d.committed)
	<-d.finish
	return ctx.Err()
}

func (d *slowDeferTracker) Heartbeat(ctx context.Context, id string) error {
	select {
	case <-d.committed:
		d.issues.set(id, tracker.StatusDeferred)
		return tracker.ErrNotOwner
	default:
		return d.Tracker.Heartbeat(ctx, id)
	}
}

// A scan can see the deferral before the worker that is making it returns.
// Canceling the worker then would lose the continuation of a parked task.
func TestReconcileDoesNotInterruptDeferral(t *testing.T) {
	t.Parallel()
	for name, raced := range map[string]bool{"seen by the state read": false, "seen by the heartbeat": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wake := time.Now().Add(time.Hour).Round(0)
			f := newFixture(t, "work {{ issue }}", limited(wake))
			f.loop.CheckpointDir = filepath.Join(f.dir, "sessions")
			slow := &slowDeferTracker{Tracker: f.tr, issues: f.tr, committed: make(chan struct{}), finish: make(chan struct{}), raced: raced}
			f.loop.Tracker = slow
			if err := f.loop.Loop.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			select {
			case <-slow.committed:
			case <-time.After(10 * time.Second):
				t.Fatal("the limited turn was never deferred")
			}
			if err := f.loop.Loop.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			close(slow.finish)
			if err := f.loop.Wait(t.Context()); err != nil {
				t.Fatal(err)
			}
			saved, err := f.loop.readCheckpoint(f.loop.checkpointPath("i-1"))
			if err != nil {
				t.Fatalf("deferred continuation was lost: %v", err)
			}
			if saved.Phase != checkpointDeferred || saved.Retry == nil || !saved.Retry.At.Equal(wake) {
				t.Fatalf("saved %s with retry %+v, want a deferral until %s", saved.Phase, saved.Retry, wake)
			}
		})
	}
}
