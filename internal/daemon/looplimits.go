package daemon

import (
	"math"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
)

// LoopLimits says how old a live daemon's loop heartbeat (LiveSnapshot.TickAt)
// may become. The daemon publishes the limits that match the wait its loop is
// in, so a viewer needs no configuration and a reload cannot mislead it.
type LoopLimits struct {
	// Late is the age past which a cycle is slow or hung.
	Late time.Duration
	// Stuck is the age past which the loop has stopped.
	Stuck time.Duration
}

// LoopHealth is what the age of the loop heartbeat says about the loop.
type LoopHealth int

// The loop states.
const (
	// LoopHealthy means the heartbeat is recent, or the daemon writes none.
	LoopHealthy LoopHealth = iota
	// LoopLate means a cycle is slow or hung.
	LoopLate
	// LoopStuck means the loop has stopped.
	LoopStuck
)

// newLoopLimits allows for one cycle, which can spend a bounded pull and a
// bounded flush before it stamps again, and three ticks. A tick too long to
// add up saturates.
func newLoopLimits(tick, bound time.Duration) LoopLimits {
	slack := time.Duration(math.MaxInt64) - 2*bound
	if tick <= slack/3 {
		slack = 3 * tick
	}
	return LoopLimits{Late: bound + slack, Stuck: 2*bound + slack}
}

// ConfigLoopLimits returns the limits for a daemon that runs cfg. Viewers use
// them for a snapshot whose daemon is too old to publish its own.
func ConfigLoopLimits(cfg *config.Config) LoopLimits {
	return newLoopLimits(time.Duration(cfg.Supervisor.TickSeconds)*time.Second, controlTimeout(cfg))
}

// LoopHealth is the one rule for the state of a live daemon's loop, shared by
// the dashboard and `lambe doctor`. It also returns the limits it applied:
// the daemon's own, or fallback when the snapshot has none.
func (s LiveSnapshot) LoopHealth(now time.Time, fallback LoopLimits) (LoopHealth, LoopLimits) {
	limits := s.LoopLimits
	if limits == (LoopLimits{}) {
		limits = fallback
	}
	age := now.Sub(s.TickAt)
	switch {
	case s.TickAt.IsZero() || age <= limits.Late:
		return LoopHealthy, limits
	case age <= limits.Stuck:
		return LoopLate, limits
	}
	return LoopStuck, limits
}
