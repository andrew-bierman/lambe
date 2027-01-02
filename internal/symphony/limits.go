package symphony

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// A limited harness is tried again before its reset time, because the reset
// may be a guess and an operator can switch accounts or buy credit. Probes
// start soon and back off, so a brief overload holds the queue for about a
// minute and an exhausted weekly quota costs few wasted starts.
const (
	firstLimitProbe = time.Minute
	maxLimitProbe   = 15 * time.Minute
)

// HarnessLimits is what every run of the process knows about provider limits.
// Without it each task would have to start an agent to discover a limit that
// another task already hit. Loops that share a value share that knowledge.
//
// It is a circuit breaker: a reported limit closes the harness to new work
// until its reset time, except for a single probing run now and then, and a turn
// that starts after the report and succeeds reopens it. The zero value is ready to
// use and is kept in memory only; Persist carries it over restarts.
type HarnessLimits struct {
	mu     sync.Mutex
	limits map[limitKey]*harnessLimit
	path   string // where changes are saved; empty keeps them in memory
	log    *slog.Logger
}

// limitKey names what a provider limit applies to. Worker hosts and agent
// environments can hold different accounts, so neither shares a limit with
// another.
type limitKey struct {
	host   string
	env    string // digest of the environment settings; empty without any
	choice HarnessChoice
}

type harnessLimit struct {
	since, until time.Time
	probeAt      time.Time
	step         time.Duration // the wait before the next probe
	probing      bool          // a probe was let through and has not reported
}

func newLimitKey(host string, run *RunSettings, choice HarnessChoice) limitKey {
	key := limitKey{host: host, choice: choice}
	if run != nil && len(run.Env) > 0 {
		sum := sha256.Sum256([]byte(strings.Join(slices.Sorted(slices.Values(run.Env)), "\x00")))
		key.env = hex.EncodeToString(sum[:])
	}
	return key
}

// report records a limit and returns whether the harness was open before.
func (h *HarnessLimits) report(key limitKey, until, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	limit := h.current(key, now)
	if limit == nil {
		if h.limits == nil {
			h.limits = map[limitKey]*harnessLimit{}
		}
		h.limits[key] = &harnessLimit{since: now, until: until, probeAt: now.Add(firstLimitProbe), step: firstLimitProbe}
		h.save(now)
		return true
	}
	limit.since = now
	if until.After(limit.until) {
		limit.until = until
		h.save(now)
	}
	// Runs that were already going when the limit hit report it together; only
	// a probe's own report says that more patience is needed.
	if limit.probing {
		limit.probing = false
		limit.step = min(2*limit.step, maxLimitProbe)
		limit.probeAt = now.Add(limit.step)
	}
	return false
}

// succeeded reopens the harness after a turn that began at started, and
// returns whether it was limited. A turn from before the limit proves nothing.
func (h *HarnessLimits) succeeded(key limitKey, started time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	limit := h.limits[key]
	if limit == nil || !started.After(limit.since) {
		return false
	}
	delete(h.limits, key)
	h.save(time.Now())
	return true
}

// until returns when the harness's limit ends, or zero when it has none.
func (h *HarnessLimits) until(key limitKey, now time.Time) time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	if limit := h.current(key, now); limit != nil {
		return limit.until
	}
	return time.Time{}
}

// limitPass is the answer to one request to use a harness.
type limitPass struct {
	allowed bool
	probe   bool      // allowed only to test the limit; see returnProbe
	until   time.Time // the limit's end; zero without one
	retryAt time.Time // when asking again can succeed; zero if allowed
}

// use asks to start a run on the harness, taking its probe when one is due.
func (h *HarnessLimits) use(key limitKey, now time.Time) limitPass {
	h.mu.Lock()
	defer h.mu.Unlock()
	limit := h.current(key, now)
	switch {
	case limit == nil:
		return limitPass{allowed: true}
	case now.Before(limit.probeAt):
		retryAt := limit.probeAt
		if limit.until.Before(retryAt) {
			retryAt = limit.until
		}
		return limitPass{until: limit.until, retryAt: retryAt}
	default:
		limit.probing, limit.probeAt = true, now.Add(limit.step)
		return limitPass{allowed: true, probe: true, until: limit.until}
	}
}

// returnProbe gives back a probe whose run never started.
func (h *HarnessLimits) returnProbe(key limitKey, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if limit := h.limits[key]; limit != nil && limit.probing {
		limit.probing, limit.probeAt = false, now
	}
}

// current returns the harness's live limit, forgetting one that has ended.
// The caller holds mu.
func (h *HarnessLimits) current(key limitKey, now time.Time) *harnessLimit {
	limit := h.limits[key]
	if limit != nil && !limit.until.After(now) {
		delete(h.limits, key)
		return nil
	}
	return limit
}

// harnessAdmission says whether a run may start under the known limits.
type harnessAdmission struct {
	allowed bool
	choice  HarnessChoice // the harness that is open, or the last limited one
	probe   func()        // set when the run is a probe; gives it back
	retryAt time.Time     // when to ask again; zero if allowed
}

// useHarness asks both the shared limits and the loop's outages for the
// harness. When a pass is a probe, release gives it back.
func (l *Loop) useHarness(key limitKey, now time.Time) (admitted limitPass, release func()) {
	var probed []*HarnessLimits
	release = func() {
		for _, h := range probed {
			h.returnProbe(key, time.Now())
		}
	}
	for _, h := range []*HarnessLimits{l.Limits, l.outages} {
		pass := h.use(key, now)
		if !pass.allowed {
			release()
			return pass, func() {}
		}
		if pass.probe {
			probed = append(probed, h)
		}
	}
	return limitPass{allowed: true, probe: len(probed) > 0}, release
}

// admitHarness finds the first harness of chain that known limits leave open
// on host, and teaches f about the limited ones before it, so that selection
// passes over them without starting an agent.
func (l *Loop) admitHarness(s *session, f *failover, chain []HarnessChoice, host string, now time.Time) harnessAdmission {
	if len(chain) == 0 {
		if choice := gateBuilderFor(l.Runner, s.issue, HarnessChoice{}); choice.Name != "" {
			chain = []HarnessChoice{choice}
		}
	}
	var held harnessAdmission
	for i, choice := range chain {
		// As in pick, the primary reports its own launch failure.
		if i > 0 && l.harnessAvailable(choice) != nil {
			continue
		}
		key := newLimitKey(host, s.wf.Run, choice)
		pass, release := l.useHarness(key, now)
		if pass.allowed {
			admitted := harnessAdmission{allowed: true, choice: choice}
			if pass.probe {
				admitted.probe = release
			}
			return admitted
		}
		if len(chain) > 1 {
			f.learn(choice, pass.until)
		}
		held.choice = choice
		if held.retryAt.IsZero() || pass.retryAt.Before(held.retryAt) {
			held.retryAt = pass.retryAt
		}
	}
	held.allowed = len(chain) == 0
	return held
}

// learnLimits copies the known limits of chain into f without taking a probe.
func (l *Loop) learnLimits(s *session, f *failover, chain []HarnessChoice, now time.Time) {
	for _, choice := range chain {
		key := newLimitKey(s.host, s.wf.Run, choice)
		for _, h := range []*HarnessLimits{l.Limits, l.outages} {
			if until := h.until(key, now); !until.IsZero() {
				f.learn(choice, until)
			}
		}
	}
}

// learn records a limit that another run discovered.
func (f *failover) learn(choice HarnessChoice, until time.Time) {
	if key := choice.String(); until.After(f.Limited[key]) {
		limited := maps.Clone(f.Limited)
		if limited == nil {
			limited = map[string]time.Time{}
		}
		limited[key] = until
		f.Limited = limited
	}
}

// selecting reports that the next selectHarness call makes a fresh choice.
func (f *failover) selecting() bool { return f.Reselect || f.Active.Name == "" }

// limitedHarness is the harness a turn ran on, for the shared limits.
func (l *Loop) limitedHarness(s *session, active HarnessChoice) limitKey {
	return newLimitKey(s.host, s.wf.Run, gateBuilderFor(l.Runner, s.issue, active))
}

// harnessWorked tells the shared limits that a turn begun at started succeeded.
func (l *Loop) harnessWorked(s *session, active HarnessChoice, started time.Time) {
	key := l.limitedHarness(s, active)
	if l.Limits.succeeded(key, started) {
		l.Log.Info("harness works again; resuming dispatch to it", "harness", key.choice.String(), "host", hostName(key.host))
	}
}

// holdForLimits reports whether starting the issue would only run into
// limits or start failures that are already known, in which case it stays
// unclaimed in the queue. release undoes an admission whose run did not start.
func (l *Loop) holdForLimits(s *session, kind RetryKind, host string) (held bool, release func()) {
	release = func() {}
	// Stages choose their harnesses one by one, a gate retry needs none, and
	// the Symphony profile dispatches every eligible issue.
	if l.SymphonyProfile || kind == RetryGate || len(s.wf.Stages) > 0 {
		return false, release
	}
	admission := l.admitHarness(s, &s.failover, s.wf.harnessChain(), host, time.Now())
	if admission.probe != nil {
		l.Log.Info("trying a limited or failing harness with one task", "issue", s.issue.ID, "harness", admission.choice.String(), "host", hostName(host))
		release = admission.probe
	}
	if admission.allowed {
		return false, release
	}
	if l.limitedUntil.IsZero() {
		l.Log.Debug("dispatch held: every usable harness is limited or cannot start", "issue", s.issue.ID, "harness", admission.choice.String(), "next_try", admission.retryAt.UTC().Format(time.RFC3339))
	}
	if l.limitedUntil.IsZero() || admission.retryAt.Before(l.limitedUntil) {
		l.limitedUntil = admission.retryAt
	}
	return true, release
}
