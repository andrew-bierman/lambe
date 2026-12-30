package tracker

import (
	"context"
	"fmt"
	"strings"
)

// HasActionReceipt implements Parker.
func (p *GitHubProject) HasActionReceipt(ctx context.Context, id, receipt string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.loadItemFreshLocked(ctx, id)
	if err != nil {
		return false, err
	}
	return receipt != "" && item.Meta[MetaActionReceipt] == receipt, nil
}

// Park implements Parker. A GitHub park takes several writes, the metadata
// first: repeating it with the same receipt finishes the labels and status.
func (p *GitHubProject) Park(ctx context.Context, id, reason, receipt string) error {
	if receipt == "" {
		return errNoReceipt
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.loadItemFreshLocked(ctx, id)
	if err != nil {
		return err
	}
	again := item.Meta[MetaActionReceipt] == receipt
	if again && item.Meta[ghMetaNeedsHuman] == "" {
		return nil // applied, and the issue has since moved on
	}
	if !again {
		if status := p.logicalStatus(*item); !parkable(status) {
			return fmt.Errorf("park %s: %w: status %s", id, ErrLostRace, status)
		}
	}
	if owner := strings.TrimSpace(item.Meta[ghMetaOwner]); owner != "" && !actorMatches(owner, p.cfg.Actor) {
		return fmt.Errorf("park %s: %w: owned by %s", id, ErrNotOwner, owner)
	}
	meta := cloneMeta(item.Meta)
	meta[ghMetaNeedsHuman] = boundGitHubText(reason, ghErrorStderrCap)
	meta[MetaActionReceipt] = receipt
	delete(meta, ghMetaOwner)
	delete(meta, ghMetaHeartbeatAt)
	delete(meta, "lambe_claimed_at")
	item.Meta = meta
	if err := p.applyItemChanges(ctx, item, itemChange{
		metaChanged:  true,
		addLabels:    []string{ghLabelNeedsHuman},
		removeLabels: []string{ghLabelClaimed, ghLabelInProgress, ghLabelInReview},
		status:       slotNeedsHuman,
	}); err != nil {
		return err
	}
	if !again {
		_ = p.commentIssue(ctx, *item, "lambe parked this issue for a human: "+meta[ghMetaNeedsHuman])
	}
	return nil
}

// Unpark implements Parker.
func (p *GitHubProject) Unpark(ctx context.Context, id, receipt string) error {
	if receipt == "" {
		return errNoReceipt
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.loadItemFreshLocked(ctx, id)
	if err != nil {
		return err
	}
	if item.Meta[MetaActionReceipt] == receipt {
		// Claimed, parked, deferred or closed since: the unpark was done and
		// the issue has moved on. Otherwise finish any unwritten labels.
		if item.Meta[ghMetaOwner] != "" || item.Meta[ghMetaNeedsHuman] != "" ||
			item.Meta[ghMetaWakeAt] != "" || p.isClosedItem(*item) {
			return nil
		}
	} else if issue := p.issueFromItem(*item); !Unparkable(issue) {
		return fmt.Errorf("unpark %s: %w: status %s", id, ErrLostRace, issue.Status)
	}
	meta := cloneMeta(item.Meta)
	for _, key := range []string{
		ghMetaOwner, ghMetaHeartbeatAt, "lambe_claimed_at", ghMetaWakeAt, ghMetaDeferReason,
		ghMetaNeedsHuman, ghMetaLastGateOutput, metaGateErrors, metaGateDeferrals, metaReviewCycles,
	} {
		delete(meta, key)
	}
	clearAttemptWakes(meta)
	meta[MetaActionReceipt] = receipt
	item.Meta = meta
	return p.applyItemChanges(ctx, item, itemChange{
		metaChanged:  true,
		removeLabels: []string{ghLabelNeedsHuman, ghLabelDeferred, ghLabelClaimed, ghLabelInProgress, ghLabelInReview, ghLabelGateFindings},
		status:       slotTodo,
	})
}
