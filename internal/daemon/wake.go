package daemon

import (
	"context"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
)

func (d *Daemon) watchWakeCommand(ctx context.Context, dir string, argv []string) {
	for ctx.Err() == nil {
		err := proc.WaitCommand(ctx, dir, argv...)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			d.scheduleDispatch()
		} else {
			d.log.Warn("task-store notification command failed", "error", err)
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
