package daemon

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
)

func loopConfig(tick int, silence time.Duration) *config.Config {
	return &config.Config{Supervisor: config.Supervisor{TickSeconds: tick, SilenceTimeout: silence}}
}

func TestConfigLoopLimits(t *testing.T) {
	t.Parallel()
	const longest = math.MaxInt64 / int(time.Second)
	for _, tc := range []struct {
		name string
		cfg  *config.Config
		want LoopLimits
	}{
		{"defaults", loopConfig(10, 10*time.Minute), LoopLimits{Late: 330 * time.Second, Stuck: 630 * time.Second}},
		{"short silence", loopConfig(10, time.Minute), LoopLimits{Late: 90 * time.Second, Stuck: 150 * time.Second}},
		{"slow tick", loopConfig(180, time.Minute), LoopLimits{Late: 10 * time.Minute, Stuck: 11 * time.Minute}},
		{"longest tick", loopConfig(longest, time.Minute), LoopLimits{Late: math.MaxInt64 - time.Minute, Stuck: math.MaxInt64}},
	} {
		if got := ConfigLoopLimits(tc.cfg); got != tc.want {
			t.Errorf("%s: limits = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestLoopHealth(t *testing.T) {
	t.Parallel()
	now := time.Now()
	slow, fallback := ConfigLoopLimits(loopConfig(180, time.Minute)), ConfigLoopLimits(loopConfig(10, time.Minute))
	for _, tc := range []struct {
		name   string
		age    time.Duration
		limits LoopLimits
		want   LoopHealth
	}{
		{"slow tick, whole tick", 180 * time.Second, slow, LoopHealthy},
		{"slow tick, late", 10*time.Minute + time.Second, slow, LoopLate},
		{"slow tick, stopped", 12 * time.Minute, slow, LoopStuck},
		{"older daemon, recent", 30 * time.Second, LoopLimits{}, LoopHealthy},
		{"older daemon, stopped", 180 * time.Second, LoopLimits{}, LoopStuck},
	} {
		snap := LiveSnapshot{TickAt: now.Add(-tc.age), LoopLimits: tc.limits}
		if got, _ := snap.LoopHealth(now, fallback); got != tc.want {
			t.Errorf("%s: health = %v, want %v", tc.name, got, tc.want)
		}
	}
	if got, _ := (LiveSnapshot{}).LoopHealth(now, fallback); got != LoopHealthy {
		t.Errorf("no heartbeat: health = %v, want healthy", got)
	}
}

// watchLoop checks the snapshot every second for a while and fails at the
// first moment a viewer would not call the loop healthy.
func watchLoop(t *testing.T, name string, snapshot func() LiveSnapshot, during time.Duration) {
	t.Helper()
	for range int(during / time.Second) {
		time.Sleep(time.Second)
		synctest.Wait()
		snap := snapshot()
		if snap.TickAt.IsZero() || snap.LoopLimits == (LoopLimits{}) {
			t.Fatalf("%s: snapshot has no heartbeat or limits: %+v", name, snap)
		}
		if got, limits := snap.LoopHealth(time.Now(), LoopLimits{}); got != LoopHealthy {
			t.Fatalf("%s: health = %v with a heartbeat %s old and limits %+v", name, got, time.Since(snap.TickAt), limits)
		}
	}
}

// stopped checks that a viewer reports a loop that no longer runs.
func stopped(t *testing.T, name string, snap LiveSnapshot) {
	t.Helper()
	later := snap.TickAt.Add(time.Hour)
	if got, _ := snap.LoopHealth(later, LoopLimits{}); got != LoopStuck {
		t.Errorf("%s: an hour after the last heartbeat health = %v, want stuck", name, got)
	}
}

func TestTickLoopPublishesItsLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		d := &Daemon{runCtx: ctx, log: slogDiscard(), asm: Assembly{Reports: &ReportCache{}, Sync: NopSyncer{}}}
		d.live = newLiveView(filepath.Join(t.TempDir(), "live.json"), nil)
		d.cfg.Store(loopConfig(180, time.Minute))
		done := d.startTicks(ctx)

		watchLoop(t, "slow tick", d.live.current, 7*time.Minute)

		// The loop still sleeps on the old interval after a reload, and a
		// requested cycle in between does not change that.
		d.cfg.Store(loopConfig(3600, time.Minute))
		watchLoop(t, "raised", d.live.current, 2*time.Hour)
		d.cfg.Store(loopConfig(10, time.Minute))
		d.cycle(ctx, "poke", true)
		watchLoop(t, "lowered", d.live.current, 2*time.Hour)
		if got, want := d.live.current().LoopLimits, ConfigLoopLimits(d.config()); got != want {
			t.Errorf("limits after the reload took hold = %+v, want %+v", got, want)
		}

		cancel()
		<-done
		stopped(t, "single", d.live.current())
	})
}

func TestMuxPublishesItsLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		m := &Mux{log: slogDiscard(), nudge: make(chan struct{}, 1), scanSlots: make(chan struct{}, 1)}
		m.budget = &workerBudget{max: 1, wake: (*muxStore).reschedule}
		dir := t.TempDir()
		// An embedded store has a change signal, so an idle one is not scanned.
		noms := filepath.Join(dir, ".beads", "embeddeddolt", "db", ".dolt", "noms")
		if err := os.MkdirAll(noms, 0o750); err != nil {
			t.Fatal(err)
		}
		for path, data := range map[string]string{
			filepath.Join(dir, ".beads", "metadata.json"): `{"dolt_mode":"embedded"}`,
			filepath.Join(noms, "manifest"):               "1",
		} {
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		d := &Daemon{log: slogDiscard(), asm: Assembly{Reports: &ReportCache{}, Sync: NopSyncer{}}}
		d.live = newLiveView(filepath.Join(dir, "store.json"), nil)
		s := &muxStore{mux: m, name: "a", daemon: d, live: d.live}
		m.stores = []*muxStore{s}
		m.view = newMuxView(filepath.Join(dir, "live.json"), m.stores, slogDiscard())
		reload := func(tick int, silence time.Duration) {
			cfg := loopConfig(tick, silence)
			cfg.Multiplex.IdlePoll = 100 * time.Hour
			cfg.Trackers = []config.Tracker{{Name: "a", Type: "repo", Path: dir}}
			m.cfg.Store(cfg)
			s.mu.Lock()
			s.cfg = cfg
			d.cfg.Store(cfg)
			s.mu.Unlock()
		}
		reload(180, time.Minute)
		var ended atomic.Bool
		go func() {
			m.schedule(ctx)
			ended.Store(true)
		}()
		combined := func() LiveSnapshot { return m.view.combine(time.Now()) }
		watch := func(name string, during time.Duration) {
			t.Helper()
			for range int(during / time.Minute) {
				watchLoop(t, name+", combined", combined, 30*time.Second)
				watchLoop(t, name+", store", d.live.current, 30*time.Second)
			}
		}
		watch("slow tick", 10*time.Minute)
		reload(10, time.Minute)
		watch("lowered", 10*time.Minute)
		reload(10, time.Hour)
		watch("longer silence", time.Hour)
		reload(180, time.Hour)
		watch("raised", 2*time.Hour)

		cancel()
		synctest.Wait()
		if !ended.Load() {
			t.Fatal("the scheduler did not stop")
		}
		stoppedAt := combined()
		if got, _ := stoppedAt.LoopHealth(stoppedAt.TickAt.Add(2*time.Hour), LoopLimits{}); got != LoopStuck {
			t.Errorf("a stopped scheduler is %v, want stuck", got)
		}
	})
}
