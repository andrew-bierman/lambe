package daemon

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"math/bits"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/andrew-bierman/lambe/internal/contain"
	"github.com/andrew-bierman/lambe/internal/placement"
	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// Typed error categories for graceful degradation: when a tracker is
// unreachable the daemon keeps running its agents on last-known state and
// logs the category instead of a raw message.
const (
	// CategoryUnavailable marks transport and backend failures: retry next
	// tick, keep supervising on last-known state.
	CategoryUnavailable = "unavailable"
	// CategoryRace marks a lost guarded write; stand down, do not retry.
	CategoryRace = "lost_race"
	// CategoryLease marks a claim no longer held; stop supervising.
	CategoryLease = "lease_lost"
	// CategoryUnknown marks unclassified failures.
	CategoryUnknown = "unknown"
)

// ErrorCategory maps a tracker error to its degradation category.
func ErrorCategory(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, tracker.ErrLostRace):
		return CategoryRace
	case errors.Is(err, tracker.ErrNotOwner):
		return CategoryLease
	case errors.Is(err, tracker.ErrFrozen), errors.Is(err, tracker.ErrRateLimited), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return CategoryUnavailable
	default:
		return CategoryUnknown
	}
}

// MachineLabelPrefix is the label namespace that pins an issue to one
// machine: "lambe/machine:<name>" runs only on the machine, this daemon's or
// one of its worker hosts, named <name>. Package placement also routes by
// lambe/requires: and lambe/prefers: labels.
const MachineLabelPrefix = placement.MachinePrefix

// SkipsMachine reports whether the fixed label-skip rule excludes an issue
// from this machine: some label pins the issue to a different machine's
// identity. An issue with no machine labels is dispatchable everywhere.
func SkipsMachine(labels []string, machine string) bool {
	for _, label := range labels {
		name, ok := strings.CutPrefix(label, MachineLabelPrefix)
		if ok && name != machine {
			return true
		}
	}
	return false
}

// LabelSource resolves an issue's labels. It is a narrow seam over the
// tracker backend's label read, which the committed tracker interface does
// not yet surface; the assembly point wires the real source.
type LabelSource interface {
	Labels(ctx context.Context, issueID string) ([]string, error)
}

// MetadataLabelSource reads labels from an issue's metadata under the
// "labels" key (comma-separated), the representation the tracker layer
// stamps today. An issue without the key has no labels.
type MetadataLabelSource struct {
	Tracker tracker.Tracker
}

// Labels implements LabelSource.
func (m MetadataLabelSource) Labels(ctx context.Context, issueID string) ([]string, error) {
	issue, ok, err := lookupIssue(ctx, m.Tracker, issueID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	raw, stamped := issue.Metadata["labels"]
	if !stamped {
		return issue.Labels, nil
	}
	if raw == "" {
		return nil, nil
	}
	return strings.Split(raw, ","), nil
}

// FilteredTracker wraps a tracker and enforces label routing on every
// dispatch read: issues that no machine of this daemon could ever run are
// never dispatched here. Labels are read from the "labels" metadata key already
// present on each dispatch result or from native tracker labels; the LabelSource
// fallback runs only when neither representation is available, and its failure is logged with the issue
// kept — an unreadable affinity never silently drops work.
type FilteredTracker struct {
	tracker.Tracker
	Machine string
	Labels  LabelSource
	Log     *slog.Logger
	// Eligible reports whether this machine or a worker host could ever run
	// an issue with these labels; see placement.Pool.Eligible. Nil applies
	// only the SkipsMachine rule.
	Eligible func(labels []string) bool
}

// Unwrap returns the filtered tracker, for its optional interfaces.
func (f *FilteredTracker) Unwrap() tracker.Tracker { return f.Tracker }

// Dispatchable implements tracker.Tracker with the machine filter applied.
func (f *FilteredTracker) Dispatchable(ctx context.Context, q tracker.DispatchQuery) ([]tracker.Issue, error) {
	issues, err := f.Tracker.Dispatchable(ctx, q)
	if err != nil {
		return nil, err
	}
	// Routing controls new claims; an ID refresh must still see owned work after a label change.
	if len(q.IDs) > 0 {
		return issues, nil
	}
	out := issues[:0]
	for _, issue := range issues {
		labels := placement.Labels(issue)
		if _, stamped := issue.Metadata["labels"]; !stamped && issue.Labels == nil && f.Labels != nil {
			fallback, lerr := f.Labels.Labels(ctx, issue.ID)
			if lerr != nil {
				if f.Log != nil {
					f.Log.Warn("label read failed, keeping issue dispatchable",
						"issue", issue.ID, "category", ErrorCategory(lerr), "error", lerr)
				}
				out = append(out, issue)
				continue
			}
			labels = fallback
			if f.Eligible != nil {
				// Placement reads the issue itself and must see the same labels.
				issue.Labels = fallback
			}
		}
		skip := SkipsMachine(labels, f.Machine)
		if f.Eligible != nil {
			skip = !f.Eligible(labels)
		}
		if skip {
			if f.Log != nil {
				f.Log.Info("issue labeled for another machine, skipped", "issue", issue.ID, "machine", f.Machine)
			}
			continue
		}
		out = append(out, issue)
	}
	return out, nil
}

// Ticker is one tick of the symphony loop; *symphony.Loop satisfies it.
type Ticker interface {
	Tick(ctx context.Context) error
}

// Flusher applies a tracker's queued batched writes in one transaction.
// *tracker.Local satisfies it through its embedded Beads.
type Flusher interface {
	FlushWrites(ctx context.Context) error
}

// heartbeatConcurrency bounds how many lease beats are extended at once
// per beat round; the rest of a large claim set waits for the next beats.
const heartbeatConcurrency = 4

// heartbeatRoundBound is the wall-clock bound of one whole beat round: the
// dispatch read plus every bounded-concurrency beat. A hung tracker call
// fails the round instead of stretching it across beat intervals.
const heartbeatRoundBound = 30 * time.Second

// WriteCounter reports how many writes are queued awaiting the next
// flush. *tracker.Local satisfies it through its embedded Beads; the tick
// cycle uses it to skip the hub push after a write-free tick.
type WriteCounter interface {
	BufferedWrites() int
}

// RunTicks drives the daemon's cadence until ctx is done: every interval it
// runs one cycle — pull, tick, flush, push, report — through the supplied
// body. A failing step is logged with its category inside the cycle and
// never stops the daemon — degradation keeps agents running on last-known
// state.
func RunTicks(ctx context.Context, interval time.Duration, cycle func(context.Context)) {
	runTicks(ctx, func() time.Duration { return interval }, cycle)
}

// runTicks is RunTicks with the interval re-read after each tick, so a config
// reload applies live.
func runTicks(ctx context.Context, interval func() time.Duration, cycle func(context.Context)) {
	if cycle == nil {
		cycle = func(context.Context) {}
	}
	runEventTicks(ctx, interval, cycle, tickEvents{})
}

// eventGap separates an event cycle from the cycle before it, so a burst of
// events costs one cycle and not one each.
const eventGap = time.Second

// tickEvents are the reasons to look at the loop between regular ticks.
type tickEvents struct {
	// wakeups signals that a worker finished; nil never does.
	wakeups <-chan struct{}
	// nextAt is when the work scheduled by the last cycle is due, or zero.
	nextAt func() time.Time
	// cycle handles an event.
	cycle func(context.Context)
}

// runEventTicks runs regular at every interval, starting now, and events.cycle
// between them as soon as something happens. Events do not postpone the
// regular cycles.
func runEventTicks(ctx context.Context, interval func() time.Duration, regular func(context.Context), events tickEvents) {
	lastTick := time.Now()
	regular(ctx)
	lastCycle := time.Now()
	finished := false // a worker finished since the last cycle
	for ctx.Err() == nil {
		next, event := lastTick.Add(interval()), false
		consider := func(at time.Time) {
			if earliest := lastCycle.Add(eventGap); at.Before(earliest) {
				at = earliest
			}
			if at.Before(next) {
				next, event = at, true
			}
		}
		if finished {
			consider(lastCycle)
		}
		if events.nextAt != nil {
			if at := events.nextAt(); !at.IsZero() {
				consider(at)
			}
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-events.wakeups:
			timer.Stop()
			finished = true
			continue
		case <-timer.C:
		}
		finished = false
		if event {
			events.cycle(ctx)
		} else {
			lastTick = time.Now()
			regular(ctx)
		}
		lastCycle = time.Now()
	}
}

// HeartbeatLoop extends the lease on every in-progress claim this actor
// holds, at the configured interval, independent of the tick loop. The
// interval is re-read through the getter each beat so a config reload
// applies live. Lease losses downgrade the claim to standing-down state;
// other errors are logged and retried on the next beat.
func HeartbeatLoop(ctx context.Context, tr tracker.Tracker, actor string, interval func() time.Duration, log *slog.Logger, labels ...[]string) {
	var l []string
	if len(labels) > 0 {
		l = labels[0]
	}
	RunHeartbeats(ctx, HeartbeatConfig{Tracker: tr, Actor: actor, Interval: interval, Log: log, Labels: l})
}

// HeartbeatConfig configures RunHeartbeats.
type HeartbeatConfig struct {
	Tracker  tracker.Tracker
	Actor    string
	Interval func() time.Duration
	Log      *slog.Logger
	Labels   []string
	// Orphans lists blocked claims: live work is beaten first, orphans
	// after it, and lapsed orphans not at all.
	Orphans *symphony.OrphanRegistry
	// Idle, when set and true, says no claim needs a heartbeat, so the round
	// skips its tracker read.
	Idle func() bool
	// RoundBound overrides the per-round wall-clock bound; zero uses
	// heartbeatRoundBound.
	RoundBound time.Duration
}

// maxBackoffRounds caps how many beats are skipped after slow rounds.
const maxBackoffRounds = 8

// RunHeartbeats is HeartbeatLoop with options. A round that hits its
// wall-clock bound means the tracker is saturated: the next beats are
// skipped with exponential backoff instead of piling more `bd` calls onto
// it, and each round starts after a small random delay so several daemons
// sharing a hub do not beat in lockstep.
func RunHeartbeats(ctx context.Context, c HeartbeatConfig) {
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	interval := c.Interval
	if interval == nil {
		d := 150 * time.Second
		interval = func() time.Duration { return d }
	}
	tick := interval()
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	slow, skip := 0, 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			next := interval()
			if next != tick {
				tick = next
				ticker.Reset(tick)
			}
			if c.Idle != nil && c.Idle() {
				continue
			}
			if skip > 0 {
				skip--
				log.Warn("heartbeat round skipped; tracker is slow", "remaining_skips", skip)
				continue
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(rand.N(tick/10 + 1)): // #nosec G404 -- jitter, not security
			}
			saturated := false
			_ = contain.Do(log, "heartbeat round", func() {
				saturated = beatRound(ctx, c.Tracker, c.Actor, c.Labels, c.Orphans, log, cmp.Or(c.RoundBound, heartbeatRoundBound))
			})
			if saturated {
				slow = min(slow+1, maxBackoffRounds)
				skip = backoffSkips(slow)
			} else {
				slow = 0
			}
		}
	}
}

// backoffSkips returns how many heartbeat rounds to skip after slow
// consecutive slow rounds: 1, 3, then maxBackoffRounds-1. The shift is
// bounded so a long tracker outage cannot overflow it into a skip count
// that never drains.
func backoffSkips(slow int) int {
	if slow <= 0 {
		return 0
	}
	rounds := maxBackoffRounds
	if slow < bits.Len(uint(maxBackoffRounds)) {
		rounds = min(1<<slow, maxBackoffRounds)
	}
	return rounds - 1
}

// beatRound runs one heartbeat round and reports whether it ran out of
// its wall-clock bound. At most heartbeatConcurrency beats are in flight.
func beatRound(ctx context.Context, tr tracker.Tracker, actor string, labels []string, orphans *symphony.OrphanRegistry, log *slog.Logger, bound time.Duration) (slow bool) {
	roundCtx, roundCancel := context.WithTimeout(ctx, bound)
	defer roundCancel()
	issues, err := tr.Dispatchable(roundCtx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusInProgress}, Labels: labels, Unlimited: true})
	if err != nil {
		log.Warn("heartbeat dispatch read failed", "category", ErrorCategory(err), "error", err)
		return roundCtx.Err() != nil && ctx.Err() == nil
	}
	var live, parked []string
	for _, issue := range issues {
		if issue.Assignee != actor {
			continue
		}
		switch c, ok := orphans.Get(issue.ID); {
		case !ok:
			live = append(live, issue.ID)
		case !c.Lapsed:
			parked = append(parked, issue.ID)
		}
	}
	sem := make(chan struct{}, heartbeatConcurrency)
	var wg sync.WaitGroup
	for _, id := range append(live, parked...) {
		if roundCtx.Err() != nil {
			break // budget spent: the rest wait for the next round
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(id string) {
			defer wg.Done()
			defer func() { <-sem }()
			// One bad issue must not cost the other claims their lease.
			var err error
			if contain.Do(log.With("issue", id), "heartbeat", func() { err = tr.Heartbeat(roundCtx, id) }) != nil {
				return
			}
			if err != nil {
				if errors.Is(err, tracker.ErrNotOwner) {
					log.Info("heartbeat lost claim", "issue", id, "category", CategoryLease)
					return
				}
				log.Warn("heartbeat failed", "issue", id, "category", ErrorCategory(err), "error", err)
			}
		}(id)
	}
	wg.Wait()
	return roundCtx.Err() != nil && ctx.Err() == nil
}

// ReclaimLoop reverts stale-lease claims (dead-worker recovery) every
// interval: in_progress issues whose lease expired more than grace ago go
// back to open so a live host can claim them. It is opt-in
// (supervisor.auto_reclaim) because a reaper on a shared tracker can
// revert a live-but-partitioned worker's unit; the ownership fences (guarded
// close, heartbeat ErrNotOwner) make that safe, not free. Errors are logged
// and retried on the next beat.
func ReclaimLoop(ctx context.Context, tr tracker.Tracker, interval, grace time.Duration, log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			roundCtx, cancel := context.WithTimeout(ctx, heartbeatRoundBound)
			_ = contain.Do(log, "reclaim", func() {
				if err := tr.Reclaim(roundCtx, grace, nil); err != nil {
					log.Warn("reclaim failed", "category", ErrorCategory(err), "error", err)
				}
			})
			cancel()
		}
	}
}

// ChildSet tracks the live supervised children so shutdown can run the
// bounded kill ladder against every process group.
type ChildSet struct {
	mu       sync.Mutex
	children map[int]*proc.Child
}

// NewChildSet returns an empty ChildSet.
func NewChildSet() *ChildSet {
	return &ChildSet{children: map[int]*proc.Child{}}
}

// Add registers a live child; re-adding the same pgid replaces it.
func (s *ChildSet) Add(c *proc.Child) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.children[c.Pgid()] = c
}

// TerminateAll runs the SIGTERM → bounded grace → SIGKILL ladder against
// every tracked process group concurrently and waits for all of them.
func (s *ChildSet) TerminateAll(ctx context.Context) error {
	s.mu.Lock()
	children := make([]*proc.Child, 0, len(s.children))
	for _, c := range s.children {
		children = append(children, c)
	}
	s.children = map[int]*proc.Child{}
	s.mu.Unlock()

	var wg sync.WaitGroup
	errs := make([]error, len(children))
	for i, c := range children {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = c.Terminate(ctx, 0)
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}
