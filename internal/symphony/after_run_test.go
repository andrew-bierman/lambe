package symphony

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// putAttemptFails fails the first PutAttempt.
type putAttemptFails struct {
	*fakeTracker
	failed bool
}

func (p *putAttemptFails) PutAttempt(ctx context.Context, a tracker.Attempt) error {
	if !p.failed {
		p.failed = true
		return errors.New("tracker unavailable")
	}
	return p.fakeTracker.PutAttempt(ctx, a)
}

// TestAfterRunPairsWithBeforeRun aborts a run between before_run and the
// agent. after_run has to undo what before_run did, here a lock directory.
func TestAfterRunPairsWithBeforeRun(t *testing.T) {
	t.Parallel()
	const front = "---\nhooks:\n  before_run: mkdir lock\n  after_run: rmdir lock\n---\nwork {{ issue }}"
	tests := map[string]func(t *testing.T, f *fixture){
		"attempt record fails": func(t *testing.T, f *fixture) {
			t.Helper()
			f.loop.Tracker = &putAttemptFails{fakeTracker: f.tr}
		},
		"checkpoint fails": func(t *testing.T, f *fixture) {
			t.Helper()
			f.loop.CheckpointDir = filepath.Join(f.dir, "sessions")
			failed := false
			f.loop.Observe = func(p Progress) {
				if p.Phase != string(checkpointRunning) {
					return
				}
				if !failed { // the directory is replaced by a file for one write
					failed = true
					if err := errors.Join(os.Rename(f.loop.CheckpointDir, f.loop.CheckpointDir+".away"), os.WriteFile(f.loop.CheckpointDir, nil, 0o600)); err != nil {
						t.Error(err)
					}
				}
			}
		},
	}
	for name, breakOnce := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "", continueTurn)
			if err := os.WriteFile(f.wfPath, []byte(front), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := f.loader.Reload(); err != nil {
				t.Fatal(err)
			}
			breakOnce(t, f)
			if err := f.loop.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			if f.runner.count() != 0 {
				t.Fatal("the first run was not aborted")
			}
			if away := filepath.Join(f.dir, "sessions.away"); f.loop.CheckpointDir != "" {
				if err := errors.Join(os.Remove(f.loop.CheckpointDir), os.Rename(away, f.loop.CheckpointDir)); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.loop.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			if f.runner.count() != 1 {
				t.Fatal("before_run failed on the retry: after_run was skipped")
			}
		})
	}
}
