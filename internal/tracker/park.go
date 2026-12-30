package tracker

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// MetaActionReceipt records the operator action that last parked or unparked
// an issue, so a resent action is recognized after a lost reply.
const MetaActionReceipt = "lambe_action_receipt"

// Metadata the escalation and deferral paths leave behind, and the counters an
// unpark starts over. internal/gate owns the counter semantics.
const (
	metaNeedsHumanReason = "lambe_needs_human_reason"
	metaLastGateOutput   = "lambe_last_gate_output"
	metaGateErrors       = "lambe_gate_errors"
	metaGateDeferrals    = "lambe_gate_deferrals"
	metaReviewCycles     = "lambe_review_cycles"
	labelNeedsHuman      = "lambe:needs-human"
)

// Parker is the optional operator stop and retry capability of a tracker.
// Both writes are guarded by what the tracker holds at the time of the write,
// and both are safe to repeat with the same receipt.
type Parker interface {
	// Park moves an open or running issue to needs-human with the operator's
	// reason. An issue held by another actor fails with ErrNotOwner, and one
	// that changed under the write fails with ErrLostRace.
	Park(ctx context.Context, id, reason, receipt string) error
	// Unpark returns a needs-human, deferred, or lambe-parked blocked issue
	// to the open pool, clearing its owner, park and defer records and the
	// gate counters.
	Unpark(ctx context.Context, id, receipt string) error
	// HasActionReceipt reports whether the write named by receipt reached
	// the issue.
	HasActionReceipt(ctx context.Context, id, receipt string) (bool, error)
}

// ParkedByLambe reports whether lambe itself parked the issue, which is what
// makes a blocked one retryable.
func ParkedByLambe(issue Issue) bool {
	return strings.TrimSpace(issue.Metadata[metaNeedsHumanReason]) != ""
}

// Unparkable reports whether Unpark accepts the issue's current state.
func Unparkable(issue Issue) bool {
	switch issue.Status {
	case StatusNeedsHuman, StatusDeferred:
		return true
	case StatusBlocked:
		return ParkedByLambe(issue)
	default:
		return false
	}
}

func parkable(status Status) bool {
	return status == StatusOpen || status == StatusReady || status == StatusInProgress
}

func (l *Local) show(ctx context.Context, id string) (Issue, error) {
	if id == "" || strings.HasPrefix(id, "-") {
		return Issue{}, fmt.Errorf("invalid task ID %q", id)
	}
	res, err := l.shell.Show(ctx, id)
	if err != nil {
		return Issue{}, err
	}
	return decodeOneIssue(res.Data)
}

// HasActionReceipt implements Parker.
func (l *Local) HasActionReceipt(ctx context.Context, id, receipt string) (bool, error) {
	issue, err := l.show(ctx, id)
	if err != nil {
		return false, err
	}
	return receipt != "" && issue.Metadata[MetaActionReceipt] == receipt, nil
}

// Park implements Parker. Where bd has no needs-human status configured, the
// issue is parked as blocked, as a gate escalation is.
func (l *Local) Park(ctx context.Context, id, reason, receipt string) error {
	issue, err := l.show(ctx, id)
	if err != nil {
		return fmt.Errorf("park %s: %w", id, err)
	}
	if receipt != "" && issue.Metadata[MetaActionReceipt] == receipt {
		return nil
	}
	if issue.Assignee != "" && issue.Assignee != l.actor {
		return fmt.Errorf("park %s: %w: held by %q", id, ErrNotOwner, issue.Assignee)
	}
	if !parkable(issue.Status) {
		return fmt.Errorf("park %s: %w: status %s", id, ErrLostRace, issue.Status)
	}
	req := UpdateRequest{
		ID: id, IfAssignee: &issue.Assignee, IfStatus: issue.Status, Status: StatusNeedsHuman,
		Metadata: map[string]string{metaNeedsHumanReason: reason, MetaActionReceipt: receipt},
	}
	_, err = l.shell.Update(ctx, req)
	if typed := classifyExit(err); typed != nil {
		return fmt.Errorf("park %s: %w", id, typed)
	}
	if err != nil {
		// The write may have landed and only its reply been lost. The guarded
		// fallback would then lose the race and report the park as not applied.
		landed, readErr := l.HasActionReceipt(ctx, id, receipt)
		if readErr != nil {
			return fmt.Errorf("park %s: %w (recheck: %w)", id, err, readErr)
		}
		if !landed {
			req.Status = StatusBlocked
			if _, blockedErr := l.shell.Update(ctx, req); blockedErr != nil {
				if typed := classifyExit(blockedErr); typed != nil {
					return fmt.Errorf("park %s: %w", id, typed)
				}
				return fmt.Errorf("park %s: %w (blocked fallback: %w)", id, err, blockedErr)
			}
		}
	}
	// The reason is in the metadata; the comment is a courtesy.
	_, _ = l.shell.run(ctx, LaneWrite, []string{"comment", id, "--", "lambe parked this issue for a human: " + reason})
	return nil
}

// Unpark implements Parker.
func (l *Local) Unpark(ctx context.Context, id, receipt string) error {
	issue, err := l.show(ctx, id)
	if err != nil {
		return fmt.Errorf("unpark %s: %w", id, err)
	}
	if receipt != "" && issue.Metadata[MetaActionReceipt] == receipt {
		return nil
	}
	if !Unparkable(issue) {
		return fmt.Errorf("unpark %s: %w: status %s", id, ErrLostRace, issue.Status)
	}
	_, err = l.shell.Update(ctx, UpdateRequest{
		ID: id, IfAssignee: &issue.Assignee, IfStatus: issue.Status, Status: StatusOpen,
		ClearAssignee: true, DeferClear: true,
		Metadata: map[string]string{MetaActionReceipt: receipt},
		UnsetMetadata: []string{
			metaNeedsHumanReason, metaLastGateOutput, metaGateErrors, metaGateDeferrals, metaReviewCycles,
		},
		RemoveLabels: []string{labelNeedsHuman},
	})
	if typed := classifyExit(err); typed != nil {
		return fmt.Errorf("unpark %s: %w", id, typed)
	}
	if err != nil {
		return fmt.Errorf("unpark %s: %w", id, err)
	}
	return nil
}

var (
	_ Parker = (*Local)(nil)
	_ Parker = (*GitHubProject)(nil)
)

// errNoReceipt guards the GitHub writes, whose idempotency rests on the marker.
var errNoReceipt = errors.New("an action receipt is required")
