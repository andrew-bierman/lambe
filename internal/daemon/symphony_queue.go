package daemon

import (
	"context"

	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

func (d *Daemon) refreshSymphonyQueue(ctx context.Context) {
	if d.workflow == nil {
		return
	}
	wf := d.workflow.Current()
	states := make([]tracker.Status, 0, len(wf.TrackerActiveStates))
	for _, state := range wf.TrackerActiveStates {
		states = append(states, tracker.Status(state))
	}
	issues, err := d.primary.Dispatchable(ctx, tracker.DispatchQuery{Statuses: states})
	if err != nil {
		d.log.Warn("Symphony queue refresh failed", "error", err)
		return
	}
	var rep Report
	for i, issue := range issues {
		if issue.Assignee != "" || !d.eligible(issue.Labels) ||
			!containsRequiredLabels(issue.Labels, wf.RequiredLabels) {
			continue
		}
		if rep.Queue == nil {
			rep.Queue = make([]tracker.ReadinessRow, 0, len(issues)-i)
		}
		rep.Queue = append(rep.Queue, tracker.ReadinessRow{
			ID: issue.ID, Title: issue.Title, Blocked: !issue.Dispatchable,
		})
	}
	d.asm.Reports.Store(rep)
}

func containsRequiredLabels(labels, requiredLabels []string) bool {
	for _, required := range requiredLabels {
		matched := false
		for _, label := range labels {
			if symphony.EqualTrimLower(label, required) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}
