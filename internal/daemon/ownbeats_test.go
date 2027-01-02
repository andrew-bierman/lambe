package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// bdStore is a real embedded Beads store. Commands the daemon runs through
// wrapped are logged; those of the test itself are not.
type bdStore struct {
	t            *testing.T
	bin, wrapped string
	dir, log     string
}

func newBdStore(t *testing.T) *bdStore {
	t.Helper()
	bin := bdBin()
	if bin == "" {
		t.Skip("bd binary not found; set LAMBE_TEST_BD=1 with bd on PATH to run")
	}
	root := t.TempDir()
	s := &bdStore{t: t, bin: bin, wrapped: filepath.Join(root, "bd"), dir: filepath.Join(root, "repo"), log: filepath.Join(root, "log")}
	if err := os.MkdirAll(s.dir, 0o750); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> '%s'\nexec '%s' \"$@\"\n", s.log, bin)
	if err := os.WriteFile(s.wrapped, []byte(script), 0o700); err != nil { // #nosec G306 -- private test executable
		t.Fatal(err)
	}
	s.bd("init", "--prefix", "q", "--non-interactive")
	s.bd("config", "set", "status.custom", "needs-human") // as the daemon's wiring does
	return s
}

func (s *bdStore) bd(args ...string) {
	s.t.Helper()
	cmd := exec.Command(s.bin, args...) // #nosec G204 -- test binary
	cmd.Dir = s.dir
	if out, err := cmd.CombinedOutput(); err != nil {
		s.t.Fatalf("bd %v: %v: %s", args, err, out)
	}
}

func (s *bdStore) commands() []string {
	b, _ := os.ReadFile(s.log)
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func count(commands []string, part string) (n int) {
	for _, c := range commands {
		if strings.Contains(c, part) {
			n++
		}
	}
	return n
}

// A running task's heartbeats leave the report at its sixth-tick pace, while
// any other write, the daemon's own included, still rebuilds it at once.
func TestMuxRunningTaskKeepsReportPace(t *testing.T) {
	t.Parallel()
	store := newBdStore(t)
	store.bd("create", "work", "--id", "q-work")
	rig := newMuxRig(t, 2, func(c *config.Config) {
		c.StateAPI.Enable = true
		c.Trackers[0].Path = store.dir
	})
	rig.runner.hold = time.Hour
	var local *tracker.Local
	wireFake := rig.opts.WireStore
	rig.opts.WireStore = func(one *config.Config) func(*Assembly) error {
		if one.Store != "s000" {
			return wireFake(one)
		}
		return func(asm *Assembly) (err error) {
			if local, err = tracker.NewLocal(store.wrapped, store.dir, one.Actor); err != nil {
				return err
			}
			asm.Trackers = []tracker.Tracker{local}
			asm.Runner, asm.Gates = rig.runner, rig.stores[one.Store]
			return nil
		}
	}
	rig.start(t)

	// Each tick heartbeats the running task once, and each report reads the
	// attempts once.
	const beat, report = "heartbeat q-work", "lambe_kind=attempt"
	waitFor := func(part string, n int) []string {
		t.Helper()
		var got []string
		// A bd command can take a second or more on a busy disk.
		eventually(t, 4*time.Minute, func() bool {
			got = store.commands()
			return count(got, part) >= n
		})
		return got
	}
	waitFor(beat, 3) // the claim's own report is done
	before := store.commands()
	const ticks = 7
	after := waitFor(beat, count(before, beat)+ticks)
	window := after[len(before):]
	t.Logf("%d bd commands and %d reports in %d ticks", len(window), count(window, report), count(window, beat))
	if got := count(window, report); got < 1 || got > 2 {
		t.Errorf("%d reports in %d ticks, want one every %d:\n%s", got, ticks, reportRefreshTicks, strings.Join(window, "\n"))
	}
	// A tick's own work is 3 commands and a report's is 6.
	if limit := 3*(ticks+1) + 2*6; len(window) > limit {
		t.Errorf("%d bd commands in %d ticks, want at most %d", len(window), ticks, limit)
	}

	for _, tc := range []struct {
		name  string
		write func()
	}{
		{"someone else", func() { store.bd("create", "theirs") }},
		{"the daemon", func() {
			if _, err := local.EnsureIssue(t.Context(), "ours", tracker.IssueSpec{Title: "ours"}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		tc.write()
		start := store.commands()
		next := waitFor(report, count(start, report)+1)
		if got := count(next[len(start):], beat); got > 2 {
			t.Errorf("a write by %s was reported after %d ticks", tc.name, got)
		}
	}
}

func TestOwnHeartbeatIsNotAChange(t *testing.T) {
	t.Parallel()
	store := newBdStore(t)
	for _, id := range []string{"q-a", "q-b"} {
		store.bd("create", id, "--id", id)
		store.bd("update", id, "--claim")
	}
	cfg := &config.Config{Trackers: []config.Tracker{{Type: "repo", Path: store.dir}}}
	local, err := tracker.NewLocal(store.bin, store.dir, "")
	if err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(store.dir, ".beads", "embeddeddolt", "q", ".dolt", "noms", "manifest")
	beat := func(id string) func() error {
		return func() error {
			store.bd("heartbeat", id)
			return nil
		}
	}

	for _, tc := range []struct {
		name    string
		run     func(*muxStore) error
		changed bool
	}{
		{name: "one after another", run: func(s *muxStore) error {
			return errors.Join(s.heartbeat(beat("q-a")), s.heartbeat(beat("q-b")))
		}},
		{name: "overlapping", run: func(s *muxStore) error {
			return s.heartbeat(func() error { return errors.Join(s.heartbeat(beat("q-b")), beat("q-a")()) })
		}},
		{name: "a write before it", changed: true, run: func(s *muxStore) error {
			store.bd("create", "x")
			return s.heartbeat(beat("q-a"))
		}},
		{name: "a write while it runs", changed: true, run: func(s *muxStore) error {
			return s.heartbeat(func() error {
				store.bd("create", "x")
				return beat("q-a")()
			})
		}},
		{name: "a write after it", changed: true, run: func(s *muxStore) error {
			err := s.heartbeat(beat("q-a"))
			store.bd("create", "x")
			return err
		}},
		{name: "a write that had not reached the manifest", changed: true, run: func(s *muxStore) error {
			old, err := os.ReadFile(manifest) // #nosec G304 -- test fixture
			if err != nil {
				return err
			}
			store.bd("create", "x")
			written, err := os.ReadFile(manifest) // #nosec G304 -- test fixture
			if err != nil {
				return err
			}
			if err := os.WriteFile(manifest, old, 0o600); err != nil { // #nosec G703 -- test fixture
				return err
			}
			return s.heartbeat(func() error {
				if err := os.WriteFile(manifest, written, 0o600); err != nil { // #nosec G703 -- test fixture
					return err
				}
				return beat("q-a")()
			})
		}},
		{name: "a heartbeat that failed after writing", changed: true, run: func(s *muxStore) error {
			failed := errors.New("timed out")
			if err := s.heartbeat(func() error { return errors.Join(beat("q-a")(), failed) }); !errors.Is(err, failed) {
				return fmt.Errorf("heartbeat = %w, want the tracker's error", err)
			}
			return nil
		}},
	} {
		// bd keeps lease times in whole seconds, so a second heartbeat on an
		// issue within one writes nothing. No case repeats an issue.
		time.Sleep(1100 * time.Millisecond)
		s := &muxStore{cfg: cfg}
		if _, ok := s.observe(cfg.Trackers[0], cycleRegular); !ok {
			t.Fatal("the store has no fingerprint")
		}
		if err := tc.run(s); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if sum, _ := storeFingerprint(cfg.Trackers[0]); (sum != s.seen) != tc.changed {
			t.Errorf("%s: changed = %t, want %t", tc.name, sum != s.seen, tc.changed)
		}
	}

	// The loop parks through the wrapper, which must not hide the tracker.
	wrapped := (&muxStore{}).ownHeartbeats(&FilteredTracker{Tracker: local})
	if u, ok := wrapped.(interface{ Unwrap() tracker.Tracker }); !ok || u.Unwrap() != tracker.Tracker(local) {
		t.Error("the wrapper hides the store's tracker")
	}
}

// Without a journal to prove otherwise, a heartbeat counts as a change, also
// when several overlap.
func TestHeartbeatWithoutJournalIsAChange(t *testing.T) {
	t.Parallel()
	rig := newMuxRig(t, 1, nil)
	store := rig.stores["s000"]
	s := &muxStore{cfg: rig.cfg}
	s.observe(rig.cfg.Trackers[0], cycleRegular)
	tr := s.ownHeartbeats(&beatingTracker{muxTracker: store})
	var beats sync.WaitGroup
	for range 4 {
		beats.Go(func() {
			if err := tr.Heartbeat(t.Context(), "app-1"); err != nil {
				t.Error(err)
			}
		})
	}
	beats.Wait()
	if sum, ok := storeFingerprint(rig.cfg.Trackers[0]); !ok || sum == s.seen {
		t.Error("an unproven heartbeat was not treated as a change")
	}
}

// beatingTracker is a muxTracker whose heartbeats write, as bd's do.
type beatingTracker struct{ *muxTracker }

func (b *beatingTracker) Heartbeat(context.Context, string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.wrote()
	return nil
}

// A scan never takes in a change without reporting it.
func TestScanKeepsUnreportedChange(t *testing.T) {
	t.Parallel()
	rig := newMuxRig(t, 1, nil)
	store, tr := rig.stores["s000"], rig.cfg.Trackers[0]
	s := &muxStore{cfg: rig.cfg}
	for i, step := range []struct {
		write      bool
		kind, want cycleKind
	}{
		{kind: cycleRegular, want: cycleRegular}, // the first scan
		{kind: cycleRegular, want: cycleRegular},
		{write: true, kind: cycleRegular, want: cycleImmediate},
		{kind: cycleRegular, want: cycleRegular},
		{write: true, kind: cycleEvent, want: cycleEvent},
		{kind: cycleRegular, want: cycleImmediate}, // what the event scan left
		{write: true, kind: cycleImmediate, want: cycleImmediate},
		{kind: cycleRegular, want: cycleRegular},
	} {
		if step.write {
			store.wrote()
		}
		if got, _ := s.observe(tr, step.kind); got != step.want {
			t.Errorf("step %d: scan kind = %d, want %d", i, got, step.want)
		}
	}
}
