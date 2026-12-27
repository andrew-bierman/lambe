// SPDX-License-Identifier: GPL-3.0-or-later

package proc

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"time"
)

// TerminateGrace bounds the wait between the SIGTERM and SIGKILL rungs of the
// kill ladder when the caller does not choose one.
const TerminateGrace = 5 * time.Second

// terminatePoll is how often TerminateGroup checks whether the group has
// already exited, so an orderly exit does not cost the whole grace period.
const terminatePoll = 25 * time.Millisecond

// killSettle bounds the wait for a SIGKILLed group to disappear. Death is
// normally immediate; the bound covers members no parent reaps.
const killSettle = 500 * time.Millisecond

// TerminateGroup runs the kill ladder against a whole process group: SIGTERM
// to the group, a grace period for orderly exit, then SIGKILL to the group.
// It returns as soon as the group is gone rather than waiting out the grace.
// If the context is done before the grace period expires, the ladder skips
// straight to SIGKILL. A group that is already gone is a success. After
// SIGKILL it waits briefly, even on a done context, for the group to vanish, so
// callers that probe the group next do not mistake dying members for live ones.
func TerminateGroup(ctx context.Context, pgid int, grace time.Duration) error {
	if grace <= 0 {
		grace = TerminateGrace
	}
	handled, err := killGroupGraceful(pgid)
	if err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("terminate group %d: %w", pgid, err)
	}
	if !GroupAlive(pgid) {
		return nil
	}
	if handled {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		poll := time.NewTicker(terminatePoll)
		defer poll.Stop()
	wait:
		for {
			select {
			case <-timer.C:
				break wait
			case <-ctx.Done():
				break wait
			case <-poll.C:
				if !GroupAlive(pgid) {
					return nil
				}
			}
		}
		if !GroupAlive(pgid) {
			return nil
		}
	}
	if err := Kill(pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("kill group %d: %w", pgid, err)
	}
	for deadline := time.Now().Add(killSettle); GroupAlive(pgid) && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	return nil
}
