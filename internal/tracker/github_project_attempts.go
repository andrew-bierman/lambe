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

// PutAttempt durably records one supervised attempt on its session issue.
func (p *GitHubProject) PutAttempt(ctx context.Context, a Attempt) error {
	if strings.TrimSpace(a.SessionID) == "" {
		return errors.New("put attempt: session id is required")
	}
	if a.Number < 1 {
		return fmt.Errorf("put attempt: number must be positive, got %d", a.Number)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	items, err := p.readItemsFreshLocked(ctx)
	if err != nil {
		return err
	}
	item := p.findItem(items, a.SessionID)
	if item == nil {
		item, err = p.createAttemptIssueLocked(ctx, a.SessionID, items)
		if err != nil {
			return err
		}
	}
	records := decodeAttemptRecords(item.Meta[ghMetaAttempts])
	rec := records[a.Number]
	if a.PGID != 0 {
		rec.PGID = a.PGID
	}
	if a.ProcessIdentity != "" {
		rec.ProcessIdentity = a.ProcessIdentity
	}
	if !a.WakeAt.IsZero() {
		rec.WakeAt = a.WakeAt.UTC().Format(time.RFC3339)
	}
	records[a.Number] = rec
	meta := cloneMeta(item.Meta)
	encodeAttemptRecords(meta, records)
	item.Meta = meta
	return p.applyItemChanges(ctx, item, itemChange{metaChanged: true})
}

func (p *GitHubProject) createAttemptIssueLocked(ctx context.Context, sessionID string, items []projectItem) (*projectItem, error) {
	meta := map[string]string{
		ghMetaAttemptSession: sessionID,
		"lambe_kind":         KindAttempt,
	}
	body := renderGitHubBody("", meta)
	title := "lambe attempt: " + sessionID
	url, err := p.createIssue(ctx, p.cfg.Repo, title, body, []string{ghLabelAttempt})
	if err != nil {
		return nil, err
	}
	if err := p.addIssueToProject(ctx, url); err != nil {
		return nil, err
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
		Meta:      meta,
		Labels:    []string{ghLabelAttempt},
		CreatedAt: timeNow(),
		UpdatedAt: timeNow(),
	}
	if err := p.setStatus(ctx, &item, slotTodo); err != nil {
		return nil, err
	}
	_ = items
	return &item, nil
}

// Attempts returns the recorded attempts for one session in numeric order.
func (p *GitHubProject) Attempts(ctx context.Context, sessionID string) ([]Attempt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	items, err := p.readItemsCachedLocked(ctx)
	if err != nil {
		return nil, err
	}
	item := p.findItem(items, sessionID)
	if item == nil {
		return nil, nil
	}
	return attemptsFromMeta(sessionID, item.Meta), nil
}

func attemptsFromMeta(sessionID string, meta map[string]string) []Attempt {
	records := decodeAttemptRecords(meta[ghMetaAttempts])
	if len(records) == 0 {
		return nil
	}
	nums := make([]int, 0, len(records))
	for n := range records {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	out := make([]Attempt, 0, len(nums))
	for _, n := range nums {
		rec := records[n]
		a := Attempt{
			SessionID:       sessionID,
			Number:          n,
			PGID:            rec.PGID,
			ProcessIdentity: rec.ProcessIdentity,
		}
		if strings.TrimSpace(rec.WakeAt) != "" {
			if at, err := parseGitHubTimeStrict(rec.WakeAt); err == nil {
				a.WakeAt = at
			}
		}
		out = append(out, a)
	}
	return out
}

// ListAttempts returns every attempt across all sessions.
func (p *GitHubProject) ListAttempts(ctx context.Context) ([]Attempt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	items, err := p.readItemsCachedLocked(ctx)
	if err != nil {
		return nil, err
	}
	var out []Attempt
	for _, item := range items {
		session := strings.TrimSpace(item.Meta[ghMetaAttemptSession])
		if session == "" {
			session = p.trackerID(item)
		}
		out = append(out, attemptsFromMeta(session, item.Meta)...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SessionID != out[j].SessionID {
			return out[i].SessionID < out[j].SessionID
		}
		return out[i].Number < out[j].Number
	})
	return out, nil
}

// ListByMetadata implements the tracker record-set read used by GroupAttempts.
func (p *GitHubProject) ListByMetadata(ctx context.Context, key, value string) ([]Issue, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	items, err := p.readItemsCachedLocked(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Issue, 0)
	for _, item := range items {
		if key == MetaKind && value == KindAttempt {
			session := strings.TrimSpace(item.Meta[ghMetaAttemptSession])
			if session == "" {
				session = p.trackerID(item)
			}
			attempts := attemptsFromMeta(session, item.Meta)
			for _, a := range attempts {
				labels := append([]string(nil), item.Labels...)
				if labels == nil {
					labels = []string{}
				}
				meta := map[string]string{
					MetaKind:    KindAttempt,
					metaSession: a.SessionID,
					metaAttempt: strconv.Itoa(a.Number),
					"labels":    strings.Join(labels, ","),
				}
				if a.PGID != 0 {
					meta[metaPGID] = strconv.Itoa(a.PGID)
				}
				if a.ProcessIdentity != "" {
					meta[metaProcessIdentity] = a.ProcessIdentity
				}
				if !a.WakeAt.IsZero() {
					meta[metaWakeAt] = a.WakeAt.UTC().Format(time.RFC3339)
				}
				id := fmt.Sprintf("%s#attempt-%d", p.trackerID(item), a.Number)
				out = append(out, Issue{
					ID:          id,
					Identifier:  id,
					Title:       item.Title,
					Status:      StatusOpen,
					Labels:      labels,
					Metadata:    meta,
					Description: item.Visible,
					URL:         item.URL,
					State:       State(item.State),
				})
			}
			continue
		}
		if item.Meta[key] == value {
			out = append(out, p.issueFromItem(item))
		}
	}
	return out, nil
}

// AddWorkflowLabel adds a routing label to an open, unassigned issue.
func (p *GitHubProject) AddWorkflowLabel(ctx context.Context, id, label string) error {
	return p.AddWorkflowLabelWithReceipt(ctx, id, label, "")
}

// AddWorkflowLabelWithReceipt adds a routing label with an idempotency witness.
func (p *GitHubProject) AddWorkflowLabelWithReceipt(ctx context.Context, id, label, receipt string) error {
	label = strings.TrimSpace(label)
	if label == "" {
		return errors.New("workflow label is required")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.loadItemFreshLocked(ctx, id)
	if err != nil {
		return err
	}
	if p.isClosedItem(*item) {
		return fmt.Errorf("add workflow label %s: issue is closed: %w", id, ErrLostRace)
	}
	if owner := strings.TrimSpace(item.Meta[ghMetaOwner]); owner != "" {
		return fmt.Errorf("add workflow label %s: issue is claimed by %s: %w", id, owner, ErrLostRace)
	}
	if !p.dispatchable(*item) {
		return fmt.Errorf("add workflow label %s: issue is not open and unassigned: %w", id, ErrLostRace)
	}
	receiptKey := ""
	if receipt != "" {
		receiptKey = "lambe.enqueue." + receipt
		if item.Meta[receiptKey] == "applied" {
			return nil
		}
	}
	meta := cloneMeta(item.Meta)
	if receiptKey != "" {
		meta[receiptKey] = "applied"
	}
	item.Meta = meta
	return p.applyItemChanges(ctx, item, itemChange{
		metaChanged: receiptKey != "",
		addLabels:   []string{label},
	})
}

// HasEnqueueReceipt reports whether the enqueue receipt is stamped on the issue.
func (p *GitHubProject) HasEnqueueReceipt(ctx context.Context, id, receipt string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.loadItemCachedLocked(ctx, id)
	if err != nil {
		return false, err
	}
	if receipt == "" {
		return false, nil
	}
	return item.Meta["lambe.enqueue."+receipt] == "applied", nil
}

var (
	_ Tracker         = (*GitHubProject)(nil)
	_ ReadinessSource = (*GitHubProject)(nil)
	_ SymphonyReader  = (*GitHubProject)(nil)
)

// compile-time JSON sanity for metadata helpers.
var _ = json.Valid
