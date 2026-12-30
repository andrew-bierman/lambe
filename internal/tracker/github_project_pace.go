package tracker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrRateLimited reports that GitHub refused a read because the account's API
// quota is used up. Nothing is wrong with the project or the credentials.
var ErrRateLimited = errors.New("github api rate limit exceeded")

const (
	// ghReuseThreshold is the shortest board read worth reusing. Quicker reads
	// cost little and are always repeated.
	ghReuseThreshold = 2 * time.Second
	// ghReuseFactor is how many times its own duration a slow read stays
	// reusable, so polling spends at most a quarter of the time reading.
	ghReuseFactor = 3
	// ghReuseMax bounds the reuse of even the slowest read.
	ghReuseMax = 2 * time.Minute
	// ghPauseFirst and ghPauseLongest bound the pause between polls that GitHub
	// refuses for its rate limit; it doubles from the first to the second.
	ghPauseFirst   = time.Minute
	ghPauseLongest = 10 * time.Minute
)

// readPace keeps polling reads of a large board from using up the account's
// GitHub quota. The tracker's mutex guards it.
type readPace struct {
	now func() time.Time
	// board is the last slow read, reusable by polls until boardUntil.
	board      *ghSnapshotEntry
	boardUntil time.Time
	// stale holds the board items written since board was read.
	stale map[string]bool
	// last is the last whole-board read. It maps an issue ID to its board item,
	// so a later lookup can read that item alone once the board has at least
	// targetFrom items. Its other contents may be long out of date.
	last       *ghSnapshotEntry
	targetFrom int
	// pause is the current step of the rate-limit backoff, zero when the last
	// read was not refused. Polls do not reach GitHub before pausedUntil.
	pause       time.Duration
	pausedUntil time.Time
}

// reuseFor returns how long a read that took d may serve later polls.
func reuseFor(d time.Duration) time.Duration {
	if d < ghReuseThreshold {
		return 0
	}
	return min(ghReuseFactor*d, ghReuseMax)
}

// landed records a successful read that started at the given time.
func (r *readPace) landed(started time.Time, entry *ghSnapshotEntry) {
	r.pause, r.pausedUntil = 0, time.Time{}
	r.last = entry
	r.drop()
	now := r.now()
	if keep := reuseFor(now.Sub(started)); keep > 0 {
		r.board, r.boardUntil = entry, now.Add(keep)
	}
}

// refused records a read that GitHub rejected for its rate limit. A refusal
// during a pause comes from a read that may not wait, and does not extend it.
func (r *readPace) refused() {
	now := r.now()
	if now.Before(r.pausedUntil) {
		return
	}
	r.pause = min(max(2*r.pause, ghPauseFirst), ghPauseLongest)
	r.pausedUntil = now.Add(r.pause)
}

// reusable returns the last board when it is recent enough for a poll. Items
// listed in stale must be read again first.
func (r *readPace) reusable() *ghSnapshotEntry {
	if r.board != nil && !r.now().Before(r.boardUntil) {
		r.drop()
	}
	return r.board
}

// drop ends the reuse of the board.
func (r *readPace) drop() { r.board, r.stale = nil, nil }

// paused returns the error a poll gets while the rate-limit pause lasts.
func (r *readPace) paused() error {
	if left := r.pausedUntil.Sub(r.now()); left > 0 {
		return fmt.Errorf("%w; next poll in %s", ErrRateLimited, left.Round(time.Second))
	}
	return nil
}

// isRateLimit recognizes GitHub's primary and secondary rate-limit refusals,
// which gh reports only as text.
func isRateLimit(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "rate limit")
}

// readItemsPolledLocked reads the board for a query that only looks for work or
// reports on it. Within a polling scope it may answer from a recent slow read;
// see WithPollingSnapshotScope.
func (p *GitHubProject) readItemsPolledLocked(ctx context.Context) ([]projectItem, error) {
	snap := snapshotFromContext(ctx)
	if !snap.allowsReuse() {
		return p.readItemsCachedLocked(ctx)
	}
	if entry, ok := snap.getEntry(p, p.writeGen); ok {
		p.meta = entry.meta
		return entry.items, nil
	}
	if entry := p.pace.reusable(); entry != nil {
		if len(p.pace.stale) > 0 {
			if err := p.pace.paused(); err != nil {
				return nil, err
			}
			_, ok, err := p.readStaleLocked(ctx)
			if err != nil {
				return nil, err
			}
			if !ok {
				return p.readItemsFreshLocked(ctx)
			}
			entry = p.pace.board
		}
		p.meta = entry.meta
		return entry.items, nil
	}
	if err := p.pace.paused(); err != nil {
		return nil, err
	}
	return p.readItemsFreshLocked(ctx)
}
