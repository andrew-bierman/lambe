// SPDX-License-Identifier: GPL-3.0-or-later

package proc

import (
	"sync/atomic"
	"time"
)

// ExpiryReason distinguishes which watchdog timer fired.
type ExpiryReason int

const (
	// ReasonSilence means the silence timeout elapsed with no valid frame.
	ReasonSilence ExpiryReason = iota
	// ReasonDeadline means the maximum run duration elapsed.
	ReasonDeadline
)

// String returns the reason's name for logs and test messages.
func (r ExpiryReason) String() string {
	switch r {
	case ReasonSilence:
		return "silence"
	case ReasonDeadline:
		return "deadline"
	default:
		return "unknown"
	}
}

// Watchdog carries the two independent timers each supervised child needs: a
// maximum-run deadline and a silence timeout that every valid frame resets.
// Whichever fires first invokes the expiry callback exactly once; the
// supervisor's callback runs the TerminateGroup ladder.
type Watchdog struct {
	silenceAfter time.Duration
	maxRun       time.Duration
	onExpire     func(ExpiryReason)
	silence      *time.Timer
	deadline     *time.Timer
	fired        atomic.Bool
	stopped      atomic.Bool
}

// NewWatchdog arms the requested timers. A non-positive duration disables
// the corresponding timer.
func NewWatchdog(maxRun, silenceAfter time.Duration, onExpire func(ExpiryReason)) *Watchdog {
	w := &Watchdog{
		silenceAfter: silenceAfter,
		maxRun:       maxRun,
		onExpire:     onExpire,
	}
	if silenceAfter > 0 {
		w.silence = time.AfterFunc(silenceAfter, func() { w.expire(ReasonSilence) })
	}
	if maxRun > 0 {
		w.deadline = time.AfterFunc(maxRun, func() { w.expire(ReasonDeadline) })
	}
	return w
}

// FrameSeen resets the silence timer after a valid frame arrived.
func (w *Watchdog) FrameSeen() {
	// A stopped watchdog must stay disarmed: Reset would re-arm its timer and
	// run the expiry callback, and with it the kill ladder, on a finished child.
	if w.silence != nil && !w.stopped.Load() {
		w.silence.Reset(w.silenceAfter)
	}
}

// Expired reports whether either timer has already fired.
func (w *Watchdog) Expired() bool {
	return w.fired.Load()
}

// Stop disarms both timers. It is idempotent and must be called on every path
// that ends a supervised child so a late expiry cannot fire the ladder.
func (w *Watchdog) Stop() {
	w.stopped.Store(true)
	if w.silence != nil {
		w.silence.Stop()
	}
	if w.deadline != nil {
		w.deadline.Stop()
	}
}

func (w *Watchdog) expire(reason ExpiryReason) {
	// First timer wins. The loser returns at once: parking it behind the
	// winner's callback (a kill ladder that can run for seconds) would leave a
	// stuck timer goroutine for the ladder's whole duration.
	if w.stopped.Load() || !w.fired.CompareAndSwap(false, true) {
		return
	}
	if w.onExpire != nil {
		w.onExpire(reason)
	}
}
