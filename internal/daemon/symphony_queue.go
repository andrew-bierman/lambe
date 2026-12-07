package daemon

import (
	"context"
	"slices"
	"strings"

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
	for _, issue := range issues {
		if issue.Assignee != "" || SkipsMachine(issue.Labels, d.opts.Machine) ||
			!containsRequiredLabels(issue.Labels, wf.RequiredLabels) {
			continue
		}
		rep.Queue = append(rep.Queue, tracker.ReadinessRow{
			ID: issue.ID, Title: issue.Title, Blocked: !issue.Dispatchable,
		})
	}
	d.asm.Reports.Store(rep)
}

func containsRequiredLabels(labels, requiredLabels []string) bool {
	for _, required := range requiredLabels {
		if !slices.ContainsFunc(labels, func(label string) bool {
			return strings.ToLower(strings.TrimSpace(label)) == required
		}) {
			return false
		}
	}
	return true
}
