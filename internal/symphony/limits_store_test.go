package symphony

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func persisted(path string) *HarnessLimits {
	h := &HarnessLimits{}
	h.Persist(path, slog.New(slog.DiscardHandler))
	return h
}

// restarted is a fresh loop over n tasks that loads the limits saved at path.
func restarted(t *testing.T, path string, n int, steps ...func(TurnRequest) TurnResult) *fixture {
	t.Helper()
	f, _ := queueFixture(t, []string{"claude"}, n, steps...)
	f.loop.Limits = persisted(path)
	return f
}

func TestRestartKeepsTheQueueHeldAfterOneProbe(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "limits", "lambe.json")
	later := time.Now().Add(time.Hour)
	ticks(t, restarted(t, path, 1, limited(later)), 1)

	// With several free slots, a loop that forgot the limit fills them all.
	f := restarted(t, path, 5, limited(later), limited(later), limited(later), limited(later), limited(later))
	f.loop.Loader.Current().MaxConcurrentAgents = 4
	if got := harnesses(ticks(t, f, 6)); got != "claude" {
		t.Fatalf("agents started after the restart = %q, want one probe", got)
	}
	if unclaimed(f) != 4 {
		t.Errorf("unclaimed = %d, want the other 4 tasks left in the queue", unclaimed(f))
	}
}

func TestRestartedProbeThatWorksReopensTheHarness(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "lambe.json")
	ticks(t, restarted(t, path, 1, limited(time.Now().Add(time.Hour))), 1)

	f := restarted(t, path, 3, settle, settle, settle)
	f.gate.outcomes = []GateOutcome{{Verdict: GateGreen}, {Verdict: GateGreen}, {Verdict: GateGreen}}
	if got := harnesses(ticks(t, f, 8)); got != "claude claude claude" {
		t.Fatalf("agents started = %q, want every task to run", got)
	}
	if h := persisted(path); len(h.limits) != 0 {
		t.Errorf("limits after a success = %v, want none saved", h.limits)
	}
}

func TestPersistKeepsAccountsApartWithoutStoringTheirSettings(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "lambe.json")
	now, claude := time.Now(), HarnessChoice{Name: "claude", Model: "opus"}
	run := &RunSettings{Env: []string{"API_KEY=hunter2"}}
	key := newLimitKey("box", run, claude)
	h := persisted(path)
	h.report(key, now.Add(time.Hour), now)
	h.report(key, now.Add(2*time.Hour), now)
	h.report(newLimitKey("box", nil, HarnessChoice{Name: "pi"}), now.Add(time.Millisecond), now)

	time.Sleep(2 * time.Millisecond)
	again := persisted(path)
	if got := again.until(key, now); !got.Equal(now.Add(2 * time.Hour)) {
		t.Errorf("limit ends %v, want the extended reset time", got)
	}
	if len(again.limits) != 1 {
		t.Errorf("loaded %d limits, want the ended one dropped", len(again.limits))
	}
	if !again.until(newLimitKey("box", nil, claude), now).IsZero() || !again.until(newLimitKey(LocalHost, run, claude), now).IsZero() {
		t.Error("the limit spread to another account or host")
	}
	data, err := os.ReadFile(path) // #nosec G304 -- test-owned file
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "hunter2") || strings.Contains(string(data), "API_KEY") {
		t.Errorf("environment settings written to disk: %s", data)
	}
}

func TestPersistSurvivesAnUnusableFile(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{
		"empty":     "",
		"truncated": `{"version":1,"limits":[{"harn`,
		"newer":     `{"version":2,"limits":[]}`,
		"nameless":  `{"version":1,"limits":[{"until":"2999-01-01T00:00:00Z"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "lambe.json")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			h, now := persisted(path), time.Now()
			if len(h.limits) != 0 {
				t.Fatalf("limits = %v, want none", h.limits)
			}
			key := newLimitKey(LocalHost, nil, HarnessChoice{Name: "claude"})
			h.report(key, now.Add(time.Hour), now)
			if persisted(path).until(key, now).IsZero() {
				t.Error("a new limit did not replace the unusable file")
			}
		})
	}
}

func TestLimitsStillWorkWhenTheyCannotBeSaved(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h, now := persisted(filepath.Join(file, "lambe.json")), time.Now()
	key := newLimitKey(LocalHost, nil, HarnessChoice{Name: "claude"})
	h.report(key, now.Add(time.Hour), now)
	if h.use(key, now).allowed {
		t.Error("the limit was lost")
	}
}
