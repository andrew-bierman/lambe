package symphony

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Reasons and history kept in a checkpoint are bounded so a noisy provider
// cannot grow the file.
const (
	maxFailoverReason  = 512
	maxFailoverHistory = 20
)

// HarnessChoice is one entry of a run's harness chain.
type HarnessChoice struct {
	Name string `json:"name"`
	// Model is passed to the agent; empty keeps the agent's own default.
	Model string `json:"model,omitempty"`
}

// String renders the choice as "harness" or "harness (model)". Failover state
// is keyed by it, so two models on one harness are separate choices.
func (h HarnessChoice) String() string {
	if h.Model == "" {
		return h.Name
	}
	return h.Name + " (" + h.Model + ")"
}

// RunSettings are the resolved per-run settings that WORKFLOW.md and its
// override layers control beyond the Symphony fields. They are pinned with
// the workflow at claim time. Zero values inherit the daemon configuration.
type RunSettings struct {
	// Harnesses is the primary harness followed by its fallbacks, in order.
	Harnesses []HarnessChoice `json:"harnesses,omitempty"`
	// Env holds KEY=value entries added to the agent's environment.
	Env            []string      `json:"env,omitempty"`
	SilenceTimeout time.Duration `json:"silence_timeout,omitempty"`
	TurnTimeout    time.Duration `json:"turn_timeout,omitempty"`
	ProbeWindow    time.Duration `json:"probe_window,omitempty"`
	// MaxRetryBackoff caps the failure backoff, ahead of the live workflow's.
	MaxRetryBackoff  time.Duration `json:"max_retry_backoff,omitempty"`
	AttemptCap       int           `json:"attempt_cap,omitempty"`
	GateCheckTimeout time.Duration `json:"gate_check_timeout,omitempty"`
}

// HarnessChecker is an optional AgentRunner seam. It reports why a harness
// cannot be launched here, so failover can pass over it.
type HarnessChecker interface {
	HarnessAvailable(choice HarnessChoice) error
}

// FailoverEvent records one switch between harnesses.
type FailoverEvent struct {
	At     time.Time `json:"at"`
	From   string    `json:"from"`
	To     string    `json:"to"`
	Until  time.Time `json:"limited_until"`
	Reason string    `json:"reason,omitempty"`
}

// failover is a session's position in its harness chain. One round tries each
// harness at most once; a round ends when a turn succeeds, a new attempt
// starts, or every harness is limited and the task is deferred. That bound is
// what keeps a chain of exhausted providers from looping.
type failover struct {
	Active HarnessChoice `json:"active,omitzero"`
	// Reselect asks for a fresh choice at the start of the next run.
	Reselect bool                 `json:"reselect,omitempty"`
	Tried    []string             `json:"tried,omitempty"`
	Limited  map[string]time.Time `json:"limited,omitempty"`
	History  []FailoverEvent      `json:"history,omitempty"`
	// Outages counts the provider outages since the last successful turn.
	Outages int `json:"outages,omitempty"`
}

// succeeded ends the round after a successful turn.
func (f *failover) succeeded() { f.Tried, f.Outages = nil, 0 }

// maxFreeOutages is how many outages in a row a run may meet before they use up
// attempts. With the waits of outageWait that is more than an hour and a half.
// The bound is for a request that itself makes the provider answer 500, which
// would otherwise be repeated forever.
const maxFreeOutages = 10

// outageWait is how long a run without a usable fallback waits after its nth
// outage in a row, counting from 1.
func outageWait(n int) time.Duration {
	wait := firstLimitProbe
	for ; n > 1 && wait < maxLimitProbe; n-- {
		wait *= 2
	}
	return min(wait, maxLimitProbe)
}

// defers reports whether the turn ended in a way that moves the run to a
// fallback or postpones it, instead of failing the attempt. The Symphony
// specification retries an outage like any other failure.
func (l *Loop) defers(f *failover, res TurnResult) bool {
	return res.Exit == TurnDeferred && (!res.Outage || (!l.SymphonyProfile && f.Outages < maxFreeOutages))
}

func (w *Workflow) harnessChain() []HarnessChoice {
	if w == nil || w.Run == nil {
		return nil
	}
	return w.Run.Harnesses
}

// selectHarness picks the harness for a starting run: the current one unless
// a new round is due, else the first in the chain that is neither limited nor
// unavailable, else the one whose limit ends first. It reports whether the
// choice changed.
func (f *failover) selectHarness(chain []HarnessChoice, now time.Time, available func(HarnessChoice) error) bool {
	if len(chain) == 0 || (!f.Reselect && f.Active.Name != "") {
		return false
	}
	previous := f.Active
	f.Reselect, f.Tried = false, nil
	f.Active = f.pick(chain, now, available)
	return previous.Name != "" && previous != f.Active
}

func (f *failover) pick(chain []HarnessChoice, now time.Time, available func(HarnessChoice) error) HarnessChoice {
	soonest := chain[0]
	for i, choice := range chain {
		until := f.Limited[choice.String()]
		if until.After(now) {
			if until.Before(f.Limited[soonest.String()]) {
				soonest = choice
			}
			continue
		}
		// The primary was checked at claim; let it report its own failure.
		if i == 0 || available(choice) == nil {
			return choice
		}
	}
	return soonest
}

// trip marks the active harness limited and moves to the next one in order
// that has not been tried this round, is not still limited, and passes
// available. It returns false when none is left.
func (f *failover) trip(chain []HarnessChoice, until, now time.Time, reason string, available func(HarnessChoice) error, skipped func(HarnessChoice, error)) (HarnessChoice, bool) {
	from := f.Active.String()
	if f.Limited == nil {
		f.Limited = map[string]time.Time{}
	}
	f.Limited[from] = until
	f.Tried = append(f.Tried, from)
	for _, choice := range chain {
		key := choice.String()
		if slices.Contains(f.Tried, key) || f.Limited[key].After(now) {
			continue
		}
		if err := available(choice); err != nil {
			skipped(choice, err)
			f.Tried = append(f.Tried, key)
			continue
		}
		reason = strings.ToValidUTF8(reason[:min(len(reason), maxFailoverReason)], "")
		f.History = append(f.History, FailoverEvent{At: now.UTC(), From: from, To: key, Until: until.UTC(), Reason: reason})
		f.History = f.History[max(0, len(f.History)-maxFailoverHistory):]
		f.Active = choice
		return choice, true
	}
	return HarnessChoice{}, false
}

// exhausted ends the round and returns when the first limited harness of the
// chain is due back.
func (f *failover) exhausted(chain []HarnessChoice, now time.Time) time.Time {
	var wake time.Time
	for _, choice := range chain {
		if until := f.Limited[choice.String()]; until.After(now) && (wake.IsZero() || until.Before(wake)) {
			wake = until
		}
	}
	f.Reselect, f.Tried = true, nil
	// A limit that has lapsed or is about to must still leave a pause.
	if floor := now.Add(minFailoverPause); wake.Before(floor) {
		wake = floor
	}
	return wake
}

// minFailoverPause separates two rounds over a fully limited chain.
const minFailoverPause = time.Minute

// describe lists why each harness of the chain is out, for logs and the
// tracker's defer reason. broken reports the ones that could not be started.
func (f *failover) describe(chain []HarnessChoice, now time.Time, broken func(HarnessChoice) bool) string {
	parts := make([]string, 0, len(chain))
	for _, choice := range chain {
		state := "unavailable"
		if until := f.Limited[choice.String()]; broken(choice) {
			state = "cannot start"
		} else if until.After(now) {
			state = "limited until " + until.UTC().Format(time.RFC3339)
		}
		parts = append(parts, choice.String()+" "+state)
	}
	return strings.Join(parts, ", ")
}

// harnessAvailable asks the runner whether a harness can be launched; a
// runner without the seam accepts every choice.
func (l *Loop) harnessAvailable(choice HarnessChoice) error {
	if checker, ok := l.Runner.(HarnessChecker); ok {
		return checker.HarnessAvailable(choice)
	}
	return nil
}

// limitReached handles a provider limit or outage. It returns
// true when the worker switched harness and scheduled the replay; otherwise
// until and reason describe the deferral to make. f is the position in chain of
// the run, or of the stage, that hit the limit.
func (w *worker) limitReached(s *session, f *failover, chain []HarnessChoice, res TurnResult) (switched bool, until time.Time, reason string) {
	l, now := w.loop, time.Now()
	until, reason = res.WakeAt, res.Output
	if until.IsZero() {
		until = now.Add(DefaultDeferHorizon)
	}
	closedUntil, closed, switching := until, "harness limited; new tasks will not start on it", "harness limit reached; failing over"
	if res.Outage {
		// This run looks again soon. Other tasks stay off the harness for
		// longer, except for the probes, so they do not all pile onto it.
		f.Outages++
		until, closedUntil = now.Add(outageWait(f.Outages)), now.Add(outageHorizon)
		closed, switching = "provider down; new tasks will not start on it", "provider down; failing over"
	}
	limited := l.limitedHarness(s, f.Active)
	if l.Limits.report(limited, closedUntil, now) && !l.SymphonyProfile {
		l.Log.Warn(closed, "harness", limited.choice.String(),
			"host", hostName(limited.host), "limited_until", closedUntil.UTC().Format(time.RFC3339), "reason", res.Output)
	}
	if len(chain) < 2 || w.interrupted {
		return false, until, reason
	}
	from := f.Active.String()
	l.learnLimits(s, f, chain, now)
	next, ok := l.nextHarness(s, f, chain, until, now, res.Output)
	if !ok {
		limits := f.describe(chain, now, func(choice HarnessChoice) bool {
			return !l.outages.until(newLimitKey(s.host, s.wf.Run, choice), now).IsZero()
		})
		until = f.exhausted(chain, now)
		l.Log.Warn("every harness in the fallback chain is limited; deferring", "issue", s.issue.ID, "limits", limits, "wake_at", until.UTC().Format(time.RFC3339))
		return false, until, fmt.Sprintf("no harness available (%s): %s", limits, cmp.Or(res.Output, "provider limit"))
	}
	l.Log.Warn(switching, "issue", s.issue.ID, "attempt", s.attempt,
		"from", from, "to", next.String(), "limited_until", until.UTC().Format(time.RFC3339), "reason", res.Output)
	return true, until, reason
}

// nextHarness moves f past its active harness, which is out until the given
// time, and returns the fallback to use, if one is left.
func (l *Loop) nextHarness(s *session, f *failover, chain []HarnessChoice, until, now time.Time, reason string) (HarnessChoice, bool) {
	return f.trip(chain, until, now, reason, l.harnessAvailable, func(choice HarnessChoice, err error) {
		l.Log.Warn("fallback harness unavailable; skipping it", "issue", s.issue.ID, "harness", choice.String(), "error", err)
	})
}

// outageHorizon is how long a harness that could not be started, or whose
// provider is down, is passed over. Probes look for a repair earlier; see HarnessLimits.
const outageHorizon = 15 * time.Minute

// startFailed handles an agent that could not be started. It keeps new tasks
// off the harness and returns true when the run, or the stage, moved to a
// fallback. Otherwise the attempt has failed. The parameters are those of
// limitReached.
func (w *worker) startFailed(s *session, f *failover, chain []HarnessChoice, cause error) bool {
	l, now := w.loop, time.Now()
	if l.SymphonyProfile || w.interrupted {
		return false
	}
	until := now.Add(outageHorizon)
	key := l.limitedHarness(s, f.Active)
	if l.outages.report(key, until, now) {
		l.Log.Warn("harness cannot start; new tasks will not start on it", "harness", key.choice.String(),
			"host", hostName(key.host), "error", cause)
	}
	if len(chain) < 2 {
		return false
	}
	from := f.Active.String()
	l.learnLimits(s, f, chain, now)
	next, ok := l.nextHarness(s, f, chain, until, now, cause.Error())
	if ok {
		l.Log.Warn("harness cannot start; failing over", "issue", s.issue.ID, "attempt", s.attempt,
			"from", from, "to", next.String(), "error", cause)
	}
	return ok
}

// harnessStarted tells the loop that an agent of the harness just started.
func (l *Loop) harnessStarted(s *session, active HarnessChoice) {
	key := l.limitedHarness(s, active)
	if l.outages.succeeded(key, time.Now()) {
		l.Log.Info("harness starts again; resuming dispatch to it", "harness", key.choice.String(), "host", hostName(key.host))
	}
}
