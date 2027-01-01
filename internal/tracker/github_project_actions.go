package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (p *GitHubProject) loadItemFreshLocked(ctx context.Context, id string) (*projectItem, error) {
	if err := p.validateTaskID(id); err != nil {
		return nil, err
	}
	items, ok, err := p.readKnownLocked(ctx, []string{id})
	if err == nil && !ok {
		items, err = p.readItemsFreshLocked(ctx)
	}
	if err != nil {
		return nil, err
	}
	item := p.findItem(items, id)
	if item == nil {
		return nil, fmt.Errorf("github project tracker: issue %s not found", id)
	}
	return item, nil
}

func (p *GitHubProject) loadItemCachedLocked(ctx context.Context, id string) (*projectItem, error) {
	if err := p.validateTaskID(id); err != nil {
		return nil, err
	}
	item, err := p.findItemCachedLocked(ctx, id)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, fmt.Errorf("github project tracker: issue %s not found", id)
	}
	return item, nil
}

func actorMatches(owner, actor string) bool {
	return strings.EqualFold(strings.TrimSpace(owner), strings.TrimSpace(actor))
}

// Claim atomically takes ownership of a ready issue.
func (p *GitHubProject) Claim(ctx context.Context, id string) (Issue, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.loadItemFreshLocked(ctx, id)
	if err != nil {
		return Issue{}, err
	}
	if p.isClosedItem(*item) {
		return Issue{}, fmt.Errorf("claim %s: issue is closed: %w", id, ErrLostRace)
	}
	if owner := strings.TrimSpace(item.Meta[ghMetaOwner]); owner != "" {
		return Issue{}, fmt.Errorf("claim %s: already claimed by %s: %w", id, owner, ErrLostRace)
	}
	if !p.dispatchable(*item) {
		return Issue{}, fmt.Errorf("claim %s: issue is not dispatchable: %w", id, ErrLostRace)
	}
	now := timeNow().Format(time.RFC3339)
	meta := cloneMeta(item.Meta)
	meta[ghMetaOwner] = p.cfg.Actor
	meta["lambe_claimed_at"] = now
	delete(meta, ghMetaWakeAt)
	delete(meta, ghMetaDeferReason)
	delete(meta, ghMetaNeedsHuman)
	clearAttemptWakes(meta)
	item.Meta = meta
	if err := p.applyItemChanges(ctx, item, itemChange{
		metaChanged:  true,
		addLabels:    []string{ghLabelClaimed, ghLabelInProgress},
		removeLabels: []string{ghLabelDeferred, ghLabelNeedsHuman},
		status:       slotInProgress,
	}); err != nil {
		return Issue{}, err
	}
	_ = p.commentIssue(ctx, *item, fmt.Sprintf("lambe started work on this issue as %s.", p.cfg.Actor))
	return p.claimedIssue(*item), nil
}

func (p *GitHubProject) claimedIssue(item projectItem) Issue {
	issue := p.issueFromItem(item)
	issue.Status = StatusInProgress
	issue.Assignee = p.cfg.Actor
	issue.Dispatchable = false
	if issue.Metadata == nil {
		issue.Metadata = map[string]string{}
	}
	issue.Metadata[ghMetaOwner] = p.cfg.Actor
	return issue
}

// Release returns a held claim to the open pool. An issue that someone parked
// or blocked meanwhile keeps that status.
func (p *GitHubProject) Release(ctx context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.loadItemFreshLocked(ctx, id)
	if err != nil {
		return err
	}
	if p.isClosedItem(*item) {
		return fmt.Errorf("release %s: issue is closed: %w", id, ErrNotOwner)
	}
	owner := strings.TrimSpace(item.Meta[ghMetaOwner])
	if owner == "" || !actorMatches(owner, p.cfg.Actor) {
		return fmt.Errorf("release %s: not owned by %s: %w", id, p.cfg.Actor, ErrNotOwner)
	}
	status := slotTodo
	if now := p.logicalStatus(*item); now == StatusBlocked {
		status = slotNone
	} else if now == StatusNeedsHuman {
		// A label or reason alone can mark it parked. Its column must not stay
		// "In progress" without an owner, which nothing would pick up.
		if _, err := p.parkStatusLocked(); err == nil {
			status = slotNeedsHuman
		}
	}
	meta := cloneMeta(item.Meta)
	delete(meta, ghMetaOwner)
	delete(meta, ghMetaHeartbeatAt)
	delete(meta, "lambe_claimed_at")
	delete(meta, ghMetaWakeAt)
	delete(meta, ghMetaDeferReason)
	item.Meta = meta
	if err := p.applyItemChanges(ctx, item, itemChange{
		metaChanged:  true,
		removeLabels: []string{ghLabelClaimed, ghLabelInProgress, ghLabelInReview, ghLabelDeferred},
		status:       status,
	}); err != nil {
		return err
	}
	_ = p.commentIssue(ctx, *item, fmt.Sprintf("lambe released the claim held by %s.", p.cfg.Actor))
	return nil
}

// Heartbeat extends the lease on the actor's held claim.
func (p *GitHubProject) Heartbeat(ctx context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.loadItemFreshLocked(ctx, id)
	if err != nil {
		return err
	}
	if p.isClosedItem(*item) {
		return fmt.Errorf("heartbeat %s: issue is closed: %w", id, ErrNotOwner)
	}
	owner := strings.TrimSpace(item.Meta[ghMetaOwner])
	if owner == "" || !actorMatches(owner, p.cfg.Actor) {
		return fmt.Errorf("heartbeat %s: not owned by %s: %w", id, p.cfg.Actor, ErrNotOwner)
	}
	meta := cloneMeta(item.Meta)
	meta[ghMetaHeartbeatAt] = timeNow().Format(time.RFC3339)
	item.Meta = meta
	return p.applyItemChanges(ctx, item, itemChange{metaChanged: true})
}

// Reclaim reverts expired claims to the open pool.
func (p *GitHubProject) Reclaim(ctx context.Context, olderThan time.Duration, ids []string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	items, err := p.readItemsFreshLocked(ctx)
	if err != nil {
		return err
	}
	idFilter := map[string]bool{}
	for _, id := range ids {
		idFilter[strings.TrimSpace(id)] = true
	}
	now := timeNow()
	var errs []error
	for i := range items {
		item := &items[i]
		if hasFold(item.Labels, ghLabelAttempt) {
			continue
		}
		id := p.trackerID(*item)
		if len(idFilter) > 0 && !idFilter[id] {
			continue
		}
		owner := strings.TrimSpace(item.Meta[ghMetaOwner])
		if owner == "" || p.isClosedItem(*item) {
			continue
		}
		baseRaw := strings.TrimSpace(item.Meta[ghMetaHeartbeatAt])
		if baseRaw == "" {
			baseRaw = strings.TrimSpace(item.Meta["lambe_claimed_at"])
		}
		base, parseErr := parseGitHubTimeStrict(baseRaw)
		if parseErr != nil {
			continue
		}
		if now.Sub(base) <= olderThan {
			continue
		}
		meta := cloneMeta(item.Meta)
		delete(meta, ghMetaOwner)
		delete(meta, ghMetaHeartbeatAt)
		delete(meta, "lambe_claimed_at")
		delete(meta, ghMetaWakeAt)
		delete(meta, ghMetaDeferReason)
		item.Meta = meta
		if err := p.applyItemChanges(ctx, item, itemChange{
			metaChanged:  true,
			removeLabels: []string{ghLabelClaimed, ghLabelInProgress, ghLabelInReview, ghLabelDeferred},
			status:       slotTodo,
		}); err != nil {
			errs = append(errs, err)
			continue
		}
		_ = p.commentIssue(ctx, *item, fmt.Sprintf("lambe reclaimed an expired claim held by %s.", owner))
	}
	return errors.Join(errs...)
}

// Defer parks the issue until the given time and clears its claim.
func (p *GitHubProject) Defer(ctx context.Context, id string, until time.Time, reason string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.loadItemFreshLocked(ctx, id)
	if err != nil {
		return err
	}
	if p.isClosedItem(*item) {
		return fmt.Errorf("defer %s: issue is closed: %w", id, ErrNotOwner)
	}
	owner := strings.TrimSpace(item.Meta[ghMetaOwner])
	if !actorMatches(owner, p.cfg.Actor) {
		return fmt.Errorf("defer %s: not owned by %s: %w", id, p.cfg.Actor, ErrNotOwner)
	}
	if until.IsZero() {
		until = timeNow()
	}
	wake := until.UTC().Format(time.RFC3339)
	meta := cloneMeta(item.Meta)
	meta[ghMetaWakeAt] = wake
	meta[ghMetaDeferReason] = reason
	delete(meta, ghMetaOwner)
	delete(meta, ghMetaHeartbeatAt)
	delete(meta, "lambe_claimed_at")
	setLatestAttemptWake(meta, wake)
	item.Meta = meta
	if err := p.applyItemChanges(ctx, item, itemChange{
		metaChanged:  true,
		addLabels:    []string{ghLabelDeferred},
		removeLabels: []string{ghLabelClaimed, ghLabelInProgress, ghLabelInReview},
		status:       slotTodo,
	}); err != nil {
		return err
	}
	_ = p.commentIssue(ctx, *item, fmt.Sprintf("lambe deferred until %s: %s", wake, reason))
	return nil
}

// Events reports that the GitHub Project tracker has no event journal.
func (p *GitHubProject) Events(context.Context, int64) ([]Event, error) {
	return nil, ErrUnsupported
}

// EnsureIssue idempotently creates the issue keyed by spec key.
func (p *GitHubProject) EnsureIssue(ctx context.Context, key string, spec IssueSpec) (Issue, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return Issue{}, errors.New("ensure issue: key is required")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	items, err := p.readItemsFreshLocked(ctx)
	if err != nil {
		return Issue{}, err
	}
	if existing := p.findItem(items, key); existing != nil {
		return p.issueFromItem(*existing), nil
	}
	for i := range items {
		if items[i].Meta[ghMetaEnsureKey] == key {
			return p.issueFromItem(items[i]), nil
		}
	}
	title := strings.TrimSpace(spec.Title)
	if title == "" {
		title = key
	}
	meta := cloneMeta(spec.Metadata)
	meta[ghMetaEnsureKey] = key
	body := renderGitHubBody("", meta)
	url, err := p.createIssue(ctx, p.cfg.Repo, title, body, spec.Labels)
	if err != nil {
		return Issue{}, err
	}
	if err := p.addIssueToProject(ctx, url); err != nil {
		return Issue{}, err
	}
	repo, num := parseGitHubIssueURL(url)
	if repo == "" {
		repo = p.cfg.Repo
	}
	item := projectItem{
		Repo:      repo,
		Number:    num,
		URL:       url,
		Title:     title,
		RawBody:   body,
		Visible:   "",
		Meta:      meta,
		Labels:    append([]string(nil), spec.Labels...),
		State:     "",
		Closed:    false,
		CreatedAt: timeNow(),
		UpdatedAt: timeNow(),
	}
	if err := p.setStatus(ctx, &item, slotTodo); err != nil {
		return Issue{}, err
	}
	p.finalizeItem(&item)
	return p.issueFromItem(item), nil
}

// CreateTask creates a workflow task issue on the configured repository.
func (p *GitHubProject) CreateTask(ctx context.Context, title string, labels []string) (Issue, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return Issue{}, errors.New("create task: title is required")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	url, err := p.createIssue(ctx, p.cfg.Repo, title, "", labels)
	if err != nil {
		return Issue{}, err
	}
	if err := p.addIssueToProject(ctx, url); err != nil {
		return Issue{}, err
	}
	repo, num := parseGitHubIssueURL(url)
	if repo == "" {
		repo = p.cfg.Repo
	}
	item := projectItem{
		Repo:      repo,
		Number:    num,
		URL:       url,
		Title:     title,
		Meta:      map[string]string{},
		Labels:    append([]string(nil), labels...),
		State:     "",
		CreatedAt: timeNow(),
		UpdatedAt: timeNow(),
	}
	if items, readErr := p.readItemsFreshLocked(ctx); readErr == nil {
		if existing := p.findItem(items, fmt.Sprintf("%s#%d", repo, num)); existing != nil {
			item = *existing
		}
	}
	if err := p.setStatus(ctx, &item, slotTodo); err != nil {
		return Issue{}, err
	}
	p.finalizeItem(&item)
	return p.issueFromItem(item), nil
}

// Comment appends a comment and records PR links on the board item.
func (p *GitHubProject) Comment(ctx context.Context, issue, body string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.loadItemFreshLocked(ctx, issue)
	if err != nil {
		return err
	}
	if err := p.commentIssue(ctx, *item, body); err != nil {
		return err
	}
	prURL := extractGitHubURL(body, "pull")
	if prURL == "" {
		return nil
	}
	meta := cloneMeta(item.Meta)
	meta[ghMetaPRURL] = prURL
	item.Meta = meta
	return p.applyItemChanges(ctx, item, itemChange{
		metaChanged:  true,
		addLabels:    []string{ghLabelPRLink, ghLabelInReview},
		removeLabels: []string{ghLabelInProgress},
		status:       slotInReview,
	})
}

// Close moves the issue to Done and closes it, guarding on the expected assignee.
func (p *GitHubProject) Close(ctx context.Context, issue, assignee, reason string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.loadItemFreshLocked(ctx, issue)
	if err != nil {
		return err
	}
	if p.isClosedItem(*item) {
		return fmt.Errorf("close %s: issue is already closed: %w", issue, ErrLostRace)
	}
	owner := strings.TrimSpace(item.Meta[ghMetaOwner])
	if strings.TrimSpace(assignee) != "" {
		if owner == "" || !actorMatches(owner, assignee) {
			return fmt.Errorf("close %s: assignee is %q, want %q: %w", issue, owner, assignee, ErrLostRace)
		}
	}
	if err := p.closeIssue(ctx, *item); err != nil {
		return err
	}
	item.Closed = true
	item.State = "CLOSED"
	meta := cloneMeta(item.Meta)
	meta["lambe_done_at"] = timeNow().Format(time.RFC3339)
	item.Meta = meta
	if err := p.applyItemChanges(ctx, item, itemChange{
		metaChanged:  true,
		addLabels:    []string{ghLabelDone},
		removeLabels: []string{ghLabelClaimed, ghLabelInProgress, ghLabelInReview, ghLabelDeferred, ghLabelNeedsHuman},
		status:       slotDone,
	}); err != nil {
		return err
	}
	if strings.TrimSpace(reason) != "" {
		if err := p.commentIssue(ctx, *item, reason); err != nil {
			return fmt.Errorf("close %s: %w: %w", issue, ErrCloseComment, err)
		}
	}
	return nil
}

// NeedsHuman parks the issue for human attention with the gate findings and
// clears ownership so a reopened task can be dispatched again.
func (p *GitHubProject) NeedsHuman(ctx context.Context, issue, reason, output string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.loadItemFreshLocked(ctx, issue)
	if err != nil {
		return err
	}
	if p.isClosedItem(*item) {
		return fmt.Errorf("needs-human %s: issue is closed: %w", issue, ErrNotOwner)
	}
	owner := strings.TrimSpace(item.Meta[ghMetaOwner])
	if owner != "" && !actorMatches(owner, p.cfg.Actor) {
		return fmt.Errorf("needs-human %s: owned by %s: %w", issue, owner, ErrNotOwner)
	}
	boundedReason := boundGitHubText(reason, ghErrorStderrCap)
	boundedOutput := boundGitHubText(output, ghNeedsHumanOutCap)
	meta := cloneMeta(item.Meta)
	meta[ghMetaNeedsHuman] = boundedReason
	if boundedOutput != "" {
		meta[ghMetaLastGateOutput] = boundedOutput
	}
	delete(meta, ghMetaOwner)
	delete(meta, ghMetaHeartbeatAt)
	delete(meta, "lambe_claimed_at")
	item.Meta = meta
	if err := p.applyItemChanges(ctx, item, itemChange{
		metaChanged:  true,
		addLabels:    []string{ghLabelNeedsHuman, ghLabelGateFindings},
		removeLabels: []string{ghLabelClaimed, ghLabelInProgress, ghLabelInReview},
		status:       slotNeedsHuman,
	}); err != nil {
		return err
	}
	body := fmt.Sprintf("lambe gate escalated this issue to needs-human: %s", boundedReason)
	if strings.TrimSpace(boundedOutput) != "" {
		body += "\n\nLast gate output:\n" + boundedOutput
	}
	_ = p.commentIssue(ctx, *item, body)
	return nil
}

// Tombstone records that a completed issue must not be re-dispatched.
func (p *GitHubProject) Tombstone(ctx context.Context, issue string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.loadItemFreshLocked(ctx, issue)
	if err != nil {
		return err
	}
	meta := cloneMeta(item.Meta)
	meta[ghMetaTombstone] = "1"
	item.Meta = meta
	return p.applyItemChanges(ctx, item, itemChange{
		metaChanged: true,
		addLabels:   []string{ghLabelTombstoned},
	})
}

// IsTombstoned reports whether the issue carries a tombstone marker.
func (p *GitHubProject) IsTombstoned(ctx context.Context, issue string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.loadItemCachedLocked(ctx, issue)
	if err != nil {
		return false, err
	}
	return item.Meta[ghMetaTombstone] == "1", nil
}

// IssueStatus reads the logical status of an issue.
func (p *GitHubProject) IssueStatus(ctx context.Context, issue string) (Status, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.loadItemCachedLocked(ctx, issue)
	if err != nil {
		return StatusUnknown, err
	}
	return p.logicalStatus(*item), nil
}

// Get reads one metadata value stored on the issue.
func (p *GitHubProject) Get(ctx context.Context, issue, key string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.loadItemCachedLocked(ctx, issue)
	if err != nil {
		return "", err
	}
	return item.Meta[key], nil
}

// Put writes one metadata value, with side effects for gate findings and PR links.
func (p *GitHubProject) Put(ctx context.Context, issue, key, value string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.loadItemFreshLocked(ctx, issue)
	if err != nil {
		return err
	}
	old := item.Meta[key]
	meta := cloneMeta(item.Meta)
	if value == "" {
		delete(meta, key)
	} else {
		meta[key] = value
	}
	item.Meta = meta
	change := itemChange{metaChanged: true}
	switch key {
	case ghMetaReviewFindings, ghMetaLastGateOutput:
		if strings.TrimSpace(value) != "" {
			change.addLabels = append(change.addLabels, ghLabelGateFindings)
			if strings.TrimSpace(value) != strings.TrimSpace(old) && key == ghMetaReviewFindings {
				if err := p.commentIssue(ctx, *item, "lambe review findings:\n\n"+value); err != nil {
					return err
				}
			}
		} else if key == ghMetaReviewFindings {
			change.removeLabels = append(change.removeLabels, ghLabelGateFindings)
		}
	case ghMetaPRURL:
		if strings.TrimSpace(value) != "" {
			change.addLabels = append(change.addLabels, ghLabelPRLink, ghLabelInReview)
			change.removeLabels = append(change.removeLabels, ghLabelInProgress)
			change.status = slotInReview
		} else {
			change.removeLabels = append(change.removeLabels, ghLabelPRLink, ghLabelInReview)
		}
	}
	return p.applyItemChanges(ctx, item, change)
}

// MaterializeFormula is unsupported because the GitHub tracker has no formula store.
func (p *GitHubProject) MaterializeFormula(context.Context, string, string) error {
	return ErrUnsupported
}

func clearAttemptWakes(meta map[string]string) {
	records := decodeAttemptRecords(meta[ghMetaAttempts])
	if len(records) == 0 {
		return
	}
	for n, rec := range records {
		rec.WakeAt = ""
		records[n] = rec
	}
	encodeAttemptRecords(meta, records)
}

func setLatestAttemptWake(meta map[string]string, wake string) {
	records := decodeAttemptRecords(meta[ghMetaAttempts])
	if len(records) == 0 {
		return
	}
	nums := make([]int, 0, len(records))
	for n := range records {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	rec := records[nums[len(nums)-1]]
	rec.WakeAt = wake
	records[nums[len(nums)-1]] = rec
	encodeAttemptRecords(meta, records)
}

func decodeAttemptRecords(raw string) map[int]attemptRecord {
	records := map[int]attemptRecord{}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return records
	}
	var byString map[string]attemptRecord
	if err := json.Unmarshal([]byte(raw), &byString); err == nil {
		for k, v := range byString {
			n, err := strconv.Atoi(strings.TrimSpace(k))
			if err == nil && n > 0 {
				records[n] = v
			}
		}
		return records
	}
	var byInt map[int]attemptRecord
	if err := json.Unmarshal([]byte(raw), &byInt); err == nil {
		for n, v := range byInt {
			if n > 0 {
				records[n] = v
			}
		}
	}
	return records
}

func encodeAttemptRecords(meta map[string]string, records map[int]attemptRecord) {
	if len(records) == 0 {
		delete(meta, ghMetaAttempts)
		return
	}
	byString := make(map[string]attemptRecord, len(records))
	for n, rec := range records {
		byString[strconv.Itoa(n)] = rec
	}
	data, err := json.Marshal(byString)
	if err != nil {
		return
	}
	meta[ghMetaAttempts] = string(data)
}
