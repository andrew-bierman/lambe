package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/enqueue"
	"github.com/andrew-bierman/lambe/internal/surface/tui"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

func liveTaskActions(ctx context.Context, cfg *config.Config, actor string) tui.TaskActions {
	store, err := daemon.OpenTracker(cfg.Trackers[0], "", actor)
	if err != nil {
		return tui.TaskActions{}
	}
	localStore, local := store.(*tracker.Local)
	move, remove := false, local
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if local && len(cfg.Workflows) > 1 {
		move = localStore.SupportsTaskMove(probeCtx)
	}
	if !local {
		capabilities, err := store.Capabilities(probeCtx)
		if err != nil {
			return tui.TaskActions{}
		}
		move, remove = capabilities.MoveTask, capabilities.DeleteTask
	}

	var actions tui.TaskActions
	checkpoints := daemon.CheckpointDir(daemon.DefaultStateDir(), cfg)
	if mover, ok := store.(tracker.TaskMover); ok && move && len(cfg.Workflows) > 1 {
		actions.Move = func(id, workflow string) error {
			writeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			run, err := planWorkflow(cfg, workflow)
			if err != nil {
				return err
			}
			plan, err := enqueue.PrepareMove(writeCtx, cfg, store, id, workflow, run.Gates)
			if err != nil {
				return err
			}
			if err := requireUnpinnedTask(checkpoints, id); err != nil {
				return err
			}
			var remove []string
			for _, route := range cfg.Workflows {
				if route.Label != plan.Workflow.Label {
					remove = append(remove, route.Label)
				}
			}
			return explainTaskGuard(id, mover.MoveTask(writeCtx, id, plan.Workflow.Label, remove))
		}
	}
	if remover, ok := store.(tracker.TaskRemover); ok && remove {
		actions.RemoveLabel = "Delete"
		if local {
			actions.RemoveLabel = "Close"
		}
		actions.Remove = func(id string) error {
			writeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			if err := requireUnpinnedTask(checkpoints, id); err != nil {
				return err
			}
			return explainTaskGuard(id, remover.RemoveTask(writeCtx, id))
		}
	}
	return actions
}

func requireUnpinnedTask(checkpoints, id string) error {
	// A sanitized-key collision also blocks edits rather than bypassing a pin.
	path := filepath.Join(checkpoints, symphony.SanitizeKey(id)+".json")
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("check task continuation: %w", err)
	}
	return fmt.Errorf("task %s has a pinned continuation", id)
}

func explainTaskGuard(id string, err error) error {
	if errors.Is(err, tracker.ErrLostRace) {
		return fmt.Errorf("task %s is no longer open and unassigned", id)
	}
	return err
}
