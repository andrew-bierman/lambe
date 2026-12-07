package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

func liveTaskRenamer(ctx context.Context, cfg config.Tracker, actor string) func(string, string) error {
	return func(id, title string) error {
		store, err := daemon.OpenTracker(cfg, "", actor)
		if err != nil {
			return err
		}
		renamer, ok := store.(tracker.TaskRenamer)
		if !ok {
			return fmt.Errorf("task store does not support title edits")
		}
		writeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		err = renamer.RenameTask(writeCtx, id, title)
		switch {
		case errors.Is(err, tracker.ErrUnsupported):
			return fmt.Errorf("task store does not support title edits")
		case errors.Is(err, tracker.ErrLostRace):
			return fmt.Errorf("task %s is no longer open and unassigned", id)
		default:
			return err
		}
	}
}
