package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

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

	result := httpstate.EnqueueResponse{Issue: req.Issue, Workflow: req.Workflow}
	apply := req.DryRun != nil && !*req.DryRun
	var path string
	var saved *enqueueReceipt
	if apply {
		sum := sha256.Sum256([]byte(InstanceLockName(d.opts.Config) + "\x00" + key))
		result.ReceiptID = hex.EncodeToString(sum[:])
		path = filepath.Join(d.opts.StateDir, "enqueue-receipt-"+result.ReceiptID+".json")
		saved = new(enqueueReceipt)
		data, err := os.ReadFile(path) // #nosec G304 -- state directory and hex digest
		switch {
		case errors.Is(err, os.ErrNotExist):
			saved = nil
		case err != nil:
			return empty, err
		default:
			if err := json.Unmarshal(data, saved); err != nil {
				return empty, err
			}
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
		if err := writeEnqueueReceipt(path, record); err != nil {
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
	if err := writeEnqueueReceipt(path, record); err != nil {
		return httpstate.EnqueueResponse{}, err
	}
	d.log.Info("workflow enqueue accepted", "issue", record.Issue, "workflow", record.Workflow, "receipt", record.ReceiptID)
	d.scheduleDispatch()
	return record.EnqueueResponse, nil
}

func writeEnqueueReceipt(path string, record enqueueReceipt) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".enqueue-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	data, err := json.Marshal(record)
	if err == nil {
		_, err = file.Write(data)
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	parent, err := os.Open(dir) // #nosec G304 -- daemon state directory
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	return parent.Sync()
}
