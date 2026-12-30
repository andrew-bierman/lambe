package daemon

import (
	"context"
	"errors"

	"github.com/andrew-bierman/lambe/internal/enqueue"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

type enqueueTracker interface {
	tracker.Tracker
	AddWorkflowLabelWithReceipt(context.Context, string, string, string) error
	HasEnqueueReceipt(context.Context, string, string) (bool, error)
}

type enqueueReceipt struct {
	httpstate.EnqueueResponse
	Label   string
	Tracker string
}

func (d *Daemon) enqueue(ctx context.Context, req httpstate.EnqueueRequest, key string) (httpstate.EnqueueResponse, error) {
	var empty httpstate.EnqueueResponse
	if !d.awaitCycleLock(ctx) {
		return empty, ctx.Err()
	}
	defer d.cycleMu.Unlock()
	if err := d.runCtx.Err(); err != nil {
		return empty, err
	}
	return d.enqueueLocked(ctx, req, key)
}

// enqueueLocked is enqueue for a caller holding the cycle mutex.
func (d *Daemon) enqueueLocked(ctx context.Context, req httpstate.EnqueueRequest, key string) (httpstate.EnqueueResponse, error) {
	var empty httpstate.EnqueueResponse
	result := httpstate.EnqueueResponse{Issue: req.Issue, Workflow: req.Workflow}
	apply := req.DryRun != nil && !*req.DryRun
	var path string
	var saved *enqueueReceipt
	if apply {
		result.ReceiptID, path = d.receipt("enqueue", key)
		saved = new(enqueueReceipt)
		found, err := readReceipt(path, saved)
		switch {
		case err != nil:
			return empty, err
		case !found:
			saved = nil
		default:
			if saved.Issue != req.Issue || saved.Workflow != req.Workflow {
				return empty, httpstate.ErrEnqueueConflict
			}
			if saved.Applied {
				return saved.EnqueueResponse, nil
			}
		}
	}
	tr, ok := d.primary.(enqueueTracker)
	cfg := d.config()
	if !ok || len(cfg.Trackers) == 0 {
		return empty, httpstate.ErrEnqueueUnavailable
	}

	if saved != nil {
		if cfg.Trackers[0].Path != saved.Tracker {
			return empty, httpstate.ErrEnqueueConflict
		}
		applied, err := tr.HasEnqueueReceipt(ctx, req.Issue, result.ReceiptID)
		if err != nil {
			return empty, err
		}
		if applied {
			return d.finishEnqueue(path, *saved)
		}
	}
	var plan enqueue.Plan
	run, err := PlanWorkflow(cfg, d.opts.Overrides.Layers(), req.Workflow)
	if err == nil {
		plan, err = enqueue.Prepare(ctx, cfg, tr, req.Issue, req.Workflow, run.Gates)
	}
	if errors.Is(err, enqueue.ErrInvalid) {
		return empty, httpstate.ErrEnqueueInvalid
	}
	if err != nil {
		return empty, err
	}
	result.WouldAddLabel = plan.WouldAdd
	if !apply {
		return result, nil
	}
	record := enqueueReceipt{EnqueueResponse: result, Label: plan.Workflow.Label, Tracker: cfg.Trackers[0].Path}
	if saved == nil && !plan.WouldAdd {
		return d.finishEnqueue(path, record)
	}
	if saved == nil {
		// Reserve the request before writing the tracker so a lost response can be reconciled.
		if err := writeReceipt(path, record); err != nil {
			return empty, err
		}
	} else {
		if saved.Label != plan.Workflow.Label {
			return empty, httpstate.ErrEnqueueConflict
		}
		record = *saved
	}
	if plan.WouldAdd {
		err := tr.AddWorkflowLabelWithReceipt(ctx, req.Issue, record.Label, record.ReceiptID)
		if errors.Is(err, tracker.ErrLostRace) {
			return empty, httpstate.ErrEnqueueInvalid
		}
		if err != nil {
			return empty, err
		}
	}
	return d.finishEnqueue(path, record)
}

func (d *Daemon) finishEnqueue(path string, record enqueueReceipt) (httpstate.EnqueueResponse, error) {
	record.Applied = true
	if err := writeReceipt(path, record); err != nil {
		return httpstate.EnqueueResponse{}, err
	}
	d.log.Info("workflow enqueue accepted", "issue", record.Issue, "workflow", record.Workflow, "receipt", record.ReceiptID)
	d.scheduleDispatch()
	return record.EnqueueResponse, nil
}
