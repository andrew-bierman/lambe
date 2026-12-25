// SPDX-License-Identifier: GPL-3.0-or-later

package daemon

import (
	"sync"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/httpstate"
)

// usageTotals aggregates token usage, agent runtime and the latest rate-limit
// telemetry across every run of one daemon life (Symphony §13.5). Agents
// report cumulative totals per conversation and repeat them, so only the
// growth since the previous report counts. The zero value is ready to use and
// is safe for concurrent use.
type usageTotals struct {
	mu     sync.Mutex
	totals tokenCounts
	// last holds the totals each conversation reported most recently. Entries
	// outlive the run because a later attempt can resume the conversation.
	last   map[string]tokenCounts
	limits *harness.RateLimitSnapshot
	// ended is the runtime of finished turns; started holds the open ones.
	ended   time.Duration
	started map[*time.Time]struct{}
}

type tokenCounts struct{ input, output, total int64 }

// observe records the usage carried by one agent event. counter names the
// token counter behind it; empty means the conversation has its own.
func (u *usageTotals) observe(counter string, ev harness.Event) {
	switch e := ev.(type) {
	case harness.RateLimitsEvent:
		u.mu.Lock()
		defer u.mu.Unlock()
		u.limits = &e.Snapshot
	case harness.TokenUsageEvent:
		if counter == "" {
			counter = e.Stats.SessionID
		}
		now := tokenCounts{e.Stats.InputTokens, e.Stats.OutputTokens, e.Stats.TotalTokens}
		u.mu.Lock()
		defer u.mu.Unlock()
		last := u.last[counter]
		if now.total < last.total {
			last = tokenCounts{} // the agent restarted its counter
		}
		u.totals.input += now.input - last.input
		u.totals.output += now.output - last.output
		u.totals.total += now.total - last.total
		if u.last == nil {
			u.last = make(map[string]tokenCounts)
		}
		u.last[counter] = now
	}
}

// turn starts the runtime clock of one agent turn and returns the function
// that stops it.
func (u *usageTotals) turn() (end func()) {
	start := time.Now()
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.started == nil {
		u.started = make(map[*time.Time]struct{})
	}
	u.started[&start] = struct{}{}
	return func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		delete(u.started, &start)
		u.ended += time.Since(start)
	}
}

// snapshot returns the totals as of now, open turns included, and the latest
// rate limits; limits is nil until an agent reports some.
func (u *usageTotals) snapshot(now time.Time) (*httpstate.UsageTotals, *harness.RateLimitSnapshot) {
	u.mu.Lock()
	defer u.mu.Unlock()
	running := u.ended
	for start := range u.started {
		running += now.Sub(*start)
	}
	return &httpstate.UsageTotals{
		InputTokens: u.totals.input, OutputTokens: u.totals.output, TotalTokens: u.totals.total,
		Running: running,
	}, u.limits
}
