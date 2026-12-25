package daemon

import (
	"context"
	"log/slog"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
)

func (d *Daemon) watchWakeCommand(ctx context.Context, dir string, argv []string) {
	watchWake(ctx, dir, argv, d.scheduleDispatch, d.log)
}

// watchWake runs the notification command until ctx ends, calling notify each
// time it reports a task-store change.
func watchWake(ctx context.Context, dir string, argv []string, notify func(), log *slog.Logger) {
	for ctx.Err() == nil {
		err := proc.WaitCommand(ctx, dir, argv...)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			notify()
		} else {
			log.Warn("task-store notification command failed", "error", err)
		}
		delay := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			delay.Stop()
			return
		case <-delay.C:
		}
	}
}
