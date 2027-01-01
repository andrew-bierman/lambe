package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ghItemListResponse struct {
	Items []ghItemListEntry `json:"items"`
}

type ghItemListEntry struct {
	ID         string             `json:"id"`
	Status     string             `json:"status"`
	Priority   string             `json:"priority"`
	Title      string             `json:"title"`
	Repository string             `json:"repository"`
	URL        string             `json:"url"`
	Labels     []string           `json:"labels"`
	Assignees  []string           `json:"assignees"`
	Content    *ghItemListContent `json:"content"`
}

type ghItemListContent struct {
	Typename   string `json:"__typename"`
	Type       string `json:"type"`
	Number     int    `json:"number"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	State      string `json:"state"`
	URL        string `json:"url"`
	Repository any    `json:"repository"`
	CreatedAt  string `json:"createdAt"`
	UpdatedAt  string `json:"updatedAt"`
}

type ghFieldListResponse struct {
	Fields []ghFieldListField `json:"fields"`
}

type ghFieldListField struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Options []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"options"`
}

func (p *GitHubProject) readItemListFallback(ctx context.Context) ([]projectItem, projectMeta, error) {
	projNum := strconv.Itoa(p.cfg.ProjectNumber)
	var (
		wg       sync.WaitGroup
		out      []byte
		err      error
		fieldOut []byte
		fieldErr error
	)
	wg.Go(func() {
		out, err = p.runGH(ctx,
			"project", "item-list", projNum,
			"--owner", p.cfg.Owner,
			"--format", "json",
			"--limit", "1000",
		)
	})
	wg.Go(func() {
		fieldOut, fieldErr = p.runGH(ctx,
			"project", "field-list", projNum,
			"--owner", p.cfg.Owner,
			"--format", "json",
			"--limit", "100",
		)
	})
	wg.Wait()
	if err != nil {
		return nil, projectMeta{}, err
	}
	var resp ghItemListResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, projectMeta{}, fmt.Errorf("decode project item-list: %w", err)
	}
	meta := projectMeta{FieldName: p.cfg.StatusField, OptionsSet: map[string]string{}}
	if fieldErr == nil {
		var fields ghFieldListResponse
		if json.Unmarshal(fieldOut, &fields) == nil {
			want := p.statusFieldNorm
			for _, f := range fields.Fields {
				if normalizeGitHubStatus(f.Name) != want {
					continue
				}
				meta.FieldID = f.ID
				meta.FieldName = f.Name
				for _, opt := range f.Options {
					meta.Options = append(meta.Options, projectOption{ID: opt.ID, Name: opt.Name})
					meta.OptionsSet[normalizeGitHubStatus(opt.Name)] = opt.Name
				}
				break
			}
		}
	}
	items := make([]projectItem, 0, len(resp.Items))
	for _, entry := range resp.Items {
		item := projectItem{
			NodeID:     entry.ID,
			StatusName: entry.Status,
			Priority:   entry.Priority,
			Title:      entry.Title,
			URL:        entry.URL,
		}
		if entry.Content != nil {
			c := entry.Content
			item.Number = c.Number
			if c.Title != "" {
				item.Title = c.Title
			}
			item.RawBody = c.Body
			item.State = strings.ToUpper(strings.TrimSpace(c.State))
			if c.URL != "" {
				item.URL = c.URL
			}
			item.CreatedAt = parseGitHubTime(c.CreatedAt)
			item.UpdatedAt = parseGitHubTime(c.UpdatedAt)
			item.Repo = repoFromAny(c.Repository)
		}
		if item.Repo == "" {
			item.Repo = entry.Repository
		}
		if parsedRepo, parsedNum := parseGitHubIssueURL(item.URL); parsedRepo != "" {
			if item.Repo == "" {
				item.Repo = parsedRepo
			}
			if item.Number == 0 {
				item.Number = parsedNum
			}
		}
		item.Visible, item.Meta = splitGitHubBody(item.RawBody)
		for _, l := range entry.Labels {
			item.Labels = appendUniqueFold(item.Labels, l)
		}
		for _, a := range entry.Assignees {
			item.Assignees = appendUniqueFold(item.Assignees, a)
		}
		if item.Repo == "" || item.Number == 0 {
			continue
		}
		p.finalizeItem(&item)
		items = append(items, item)
	}
	return items, meta, nil
}

func repoFromAny(v any) string {
	switch value := v.(type) {
	case string:
		return value
	case map[string]any:
		if s, ok := value["nameWithOwner"].(string); ok {
			return s
		}
		if s, ok := value["name"].(string); ok {
			return s
		}
	}
	return ""
}

// logicalStatus maps persisted provider state onto Lambe's task status model.
func (p *GitHubProject) logicalStatus(item projectItem) Status {
	return p.logicalStatusAt(item, timeNow())
}

func (p *GitHubProject) logicalStatusAt(item projectItem, now time.Time) Status {
	if item.Closed || item.State == "CLOSED" || item.State == "MERGED" {
		return StatusClosed
	}
	raw := normalizeGitHubStatus(p.stateName(item))
	if raw == p.statusDoneNorm {
		return StatusClosed
	}
	if hasFold(item.Labels, ghLabelNeedsHuman) {
		return StatusNeedsHuman
	}
	if p.statusNeedsHumanNorm == raw || raw == "needs-human" {
		return StatusNeedsHuman
	}
	if strings.TrimSpace(item.Meta[ghMetaNeedsHuman]) != "" &&
		raw != p.statusTodoNorm &&
		raw != "ready" && raw != "open" {
		return StatusNeedsHuman
	}
	if wakeRaw := strings.TrimSpace(item.Meta[ghMetaWakeAt]); wakeRaw != "" {
		if at, err := parseGitHubTimeStrict(wakeRaw); err == nil && at.After(now) {
			return StatusDeferred
		}
	}
	switch raw {
	case p.statusInProgressNorm,
		p.statusInReviewNorm,
		"in_progress", "in-progress", "in review", "in_progress_review":
		return StatusInProgress
	case "blocked":
		return StatusBlocked
	}
	if owner := strings.TrimSpace(item.Meta[ghMetaOwner]); owner != "" {
		return StatusInProgress
	}
	return StatusOpen
}

func (p *GitHubProject) isClosedItem(item projectItem) bool {
	return p.logicalStatus(item) == StatusClosed
}

func (p *GitHubProject) dispatchable(item projectItem) bool {
	return p.dispatchableWithStatus(item, p.logicalStatus(item))
}

func (p *GitHubProject) dispatchableWithStatus(item projectItem, logical Status) bool {
	if logical != StatusOpen {
		return false
	}
	if strings.TrimSpace(item.Meta[ghMetaOwner]) != "" || len(item.Assignees) > 0 {
		return false
	}
	if hasFold(item.Labels, ghLabelNeedsHuman) || hasFold(item.Labels, ghLabelAttempt) ||
		hasFold(item.Labels, ghLabelTombstoned) || item.Meta[ghMetaTombstone] == "1" {
		return false
	}
	raw := normalizeGitHubStatus(p.stateName(item))
	if raw == "" || raw == "ready" || raw == "open" {
		return true
	}
	return raw == p.statusTodoNorm
}

func (p *GitHubProject) issueFromItem(item projectItem) Issue {
	logical := p.logicalStatus(item)
	return p.issueFromItemWith(item, logical, p.dispatchableWithStatus(item, logical))
}

func (p *GitHubProject) issueFromItemWith(item projectItem, logical Status, disp bool) Issue {
	labels := append([]string(nil), item.Labels...)
	if labels == nil {
		labels = []string{}
	}
	meta := cloneMeta(item.Meta)
	meta["labels"] = strings.Join(labels, ",")
	assignee := strings.TrimSpace(item.Meta[ghMetaOwner])
	if assignee == "" && len(item.Assignees) > 0 {
		assignee = item.Assignees[0]
	}
	native := map[string]json.RawMessage{}
	if item.Repo != "" {
		if raw, err := json.Marshal(item.Repo); err == nil {
			native["repository"] = raw
		}
	}
	if item.Number > 0 {
		if raw, err := json.Marshal(item.Number); err == nil {
			native["number"] = raw
		}
	}
	id := p.trackerID(item)
	return Issue{
		ID:           id,
		Identifier:   id,
		Title:        item.Title,
		Status:       logical,
		Dispatchable: disp,
		Assignee:     assignee,
		Labels:       labels,
		Metadata:     meta,
		Description:  item.Visible,
		URL:          item.URL,
		Priority:     priorityInt(item.Priority),
		State:        State(p.stateName(item)),
		NativeRef:    native,
		CreatedAt:    item.CreatedAt,
		UpdatedAt:    item.UpdatedAt,
	}
}

func priorityInt(raw string) int {
	raw = strings.ToUpper(strings.TrimSpace(raw))
	if len(raw) == 2 && raw[0] == 'P' && raw[1] >= '0' && raw[1] <= '9' {
		return int(raw[1] - '0')
	}
	if n, err := strconv.Atoi(raw); err == nil {
		return n
	}
	return 0
}

// Capabilities reports the optional features this tracker supports.
func (p *GitHubProject) Capabilities(context.Context) (Capabilities, error) {
	return Capabilities{RetainedTombstones: true}, nil
}

// Init verifies that the configured project can be read through gh.
func (p *GitHubProject) Init(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, err := p.readItemsFreshLocked(ctx)
	return err
}

// ghNoStatusName is the label GitHub Projects displays for an item with no
// value in the status field.
const ghNoStatusName = "No Status"

// StatusCounts implements StatusCounter: every issue and pull request on the
// board is counted under its displayed status name, including closed and done
// items. Draft items are not returned by the project read and are excluded.
// Items without a status are counted as "No Status", and Lambe's own attempt
// records are skipped.
func (p *GitHubProject) StatusCounts(ctx context.Context) (map[string]int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	items, err := p.readItemsPolledLocked(ctx)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int)
	for _, item := range items {
		if hasFold(item.Labels, ghLabelAttempt) {
			continue
		}
		name := strings.TrimSpace(item.StatusName)
		if name == "" {
			name = ghNoStatusName
		}
		counts[name]++
	}
	return counts, nil
}

// Dispatchable reads the dispatch front from the GitHub Project board.
func (p *GitHubProject) Dispatchable(ctx context.Context, q DispatchQuery) ([]Issue, error) {
	if q.Empty() {
		return nil, nil
	}
	if len(q.Metadata) != 0 {
		return nil, ErrUnsupported
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	read := p.readItemsPolledLocked
	if len(q.IDs) > 0 {
		// A question about particular issues steers their runs.
		read = func(ctx context.Context) ([]projectItem, error) { return p.readItemsByIDLocked(ctx, q.IDs) }
	}
	items, err := read(ctx)
	if err != nil {
		return nil, err
	}
	idFilter := map[string]bool{}
	for _, id := range q.IDs {
		idFilter[id] = true
	}
	explicitClosed := queryAllowsClosed(q)
	now := timeNow()
	out := make([]Issue, 0)
	for _, item := range items {
		if hasFold(item.Labels, ghLabelAttempt) {
			continue
		}
		id := p.trackerID(item)
		byID := len(idFilter) > 0
		if byID && !idFilter[id] {
			continue
		}
		logical := p.logicalStatusAt(item, now)
		if logical == StatusClosed && !byID && !q.IncludeClosed && !explicitClosed {
			continue
		}
		if !matchesAllLabels(item.Labels, q.Labels) {
			continue
		}
		disp := p.dispatchableWithStatus(item, logical)
		matched := false
		if byID {
			matched = len(q.Statuses) == 0 || p.matchesStatusesWith(item, q.Statuses, logical, disp)
		} else {
			matched = p.matchesStatusesWith(item, q.Statuses, logical, disp)
		}
		if matched {
			out = append(out, p.issueFromItemWith(item, logical, disp))
		}
	}
	return out, nil
}

func queryAllowsClosed(q DispatchQuery) bool {
	for _, st := range q.Statuses {
		if st == StatusClosed {
			return true
		}
	}
	return false
}

func matchesAllLabels(labels, required []string) bool {
	for _, want := range required {
		if !hasFold(labels, want) {
			return false
		}
	}
	return true
}

func (p *GitHubProject) matchesStatusesWith(item projectItem, statuses []Status, logical Status, disp bool) bool {
	rawActual := normalizeGitHubStatus(p.stateName(item))
	for _, st := range statuses {
		switch st {
		case StatusReady:
			if disp {
				return true
			}
		case StatusOpen:
			if logical == StatusOpen {
				return true
			}
		case StatusInProgress:
			if logical == StatusInProgress {
				return true
			}
		case StatusBlocked:
			if logical == StatusBlocked {
				return true
			}
		case StatusDeferred:
			if logical == StatusDeferred {
				return true
			}
		case StatusClosed:
			if logical == StatusClosed {
				return true
			}
		case StatusNeedsHuman:
			if logical == StatusNeedsHuman {
				return true
			}
		case StatusUnknown, "":
			continue
		default:
			raw := normalizeGitHubStatus(string(st))
			if rawActual == raw || normalizeGitHubStatus(string(logical)) == raw {
				return true
			}
			if raw == "done" && logical == StatusClosed {
				return true
			}
			if raw == "open" && logical == StatusOpen {
				return true
			}
		}
	}
	return false
}

// Readiness returns dispatch-front rows; FilterReadinessRows cross-checks them.
func (p *GitHubProject) Readiness(ctx context.Context, labels, anyLabels []string) ([]ReadinessRow, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	items, err := p.readItemsPolledLocked(ctx)
	if err != nil {
		return nil, err
	}
	now := timeNow()
	rows := make([]ReadinessRow, 0)
	for _, item := range items {
		logical := p.logicalStatusAt(item, now)
		if !p.dispatchableWithStatus(item, logical) {
			continue
		}
		if hasFold(item.Labels, ghLabelAttempt) {
			continue
		}
		if len(anyLabels) > 0 {
			matched := false
			for _, want := range anyLabels {
				if hasFold(item.Labels, want) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		} else if !matchesAllLabels(item.Labels, labels) {
			continue
		}
		rows = append(rows, ReadinessRow{
			ID:    p.trackerID(item),
			Title: item.Title,
		})
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	return rows, nil
}

// FetchIssuesByStates implements SymphonyReader over the GitHub Project board.
func (p *GitHubProject) FetchIssuesByStates(ctx context.Context, names []string) ([]SymphonyIssue, error) {
	if len(names) == 0 {
		return []SymphonyIssue{}, nil
	}
	query := DispatchQuery{Statuses: make([]Status, 0, len(names))}
	for _, name := range names {
		norm := normalizeGitHubStatus(name)
		if norm == p.statusDoneNorm || norm == "closed" || norm == "done" {
			query.IncludeClosed = true
		}
		query.Statuses = append(query.Statuses, Status(name))
	}
	issues, err := p.Dispatchable(ctx, query)
	if err != nil {
		return nil, err
	}
	out := make([]SymphonyIssue, 0, len(issues))
	for _, issue := range issues {
		out = append(out, symphonyIssueFromIssue(issue))
	}
	return out, nil
}

// FetchIssuesByIDs implements SymphonyReader for opaque dispatch IDs.
func (p *GitHubProject) FetchIssuesByIDs(ctx context.Context, ids []string) ([]SymphonyIssue, error) {
	if len(ids) == 0 {
		return []SymphonyIssue{}, nil
	}
	issues, err := p.Dispatchable(ctx, DispatchQuery{IDs: ids, IncludeClosed: true, Unlimited: true})
	if err != nil {
		return nil, err
	}
	out := make([]SymphonyIssue, 0, len(issues))
	for _, issue := range issues {
		out = append(out, symphonyIssueFromIssue(issue))
	}
	return out, nil
}

func symphonyIssueFromIssue(issue Issue) SymphonyIssue {
	labels := make([]string, 0, len(issue.Labels))
	seen := make(map[string]bool, len(issue.Labels))
	for _, raw := range issue.Labels {
		label := strings.ToLower(strings.TrimSpace(raw))
		if label == "" || seen[label] {
			continue
		}
		seen[label] = true
		labels = append(labels, label)
	}
	s := SymphonyIssue{
		ID:           issue.ID,
		NativeRef:    issue.NativeRef,
		Identifier:   issue.Identifier,
		Title:        issue.Title,
		State:        issue.State,
		Labels:       labels,
		BlockedBy:    []SymphonyBlocker{},
		Dispatchable: issue.Dispatchable,
	}
	if s.NativeRef == nil {
		s.NativeRef = map[string]json.RawMessage{}
	}
	if issue.Description != "" {
		d := issue.Description
		s.Description = &d
	}
	if issue.Priority != 0 {
		pr := issue.Priority
		s.Priority = &pr
	}
	if issue.BranchName != "" {
		b := issue.BranchName
		s.BranchName = &b
	}
	if issue.URL != "" {
		u := issue.URL
		s.URL = &u
	}
	if issue.AssigneeID != "" {
		a := issue.AssigneeID
		s.AssigneeID = &a
	}
	if !issue.CreatedAt.IsZero() {
		c := issue.CreatedAt
		s.CreatedAt = &c
	}
	if !issue.UpdatedAt.IsZero() {
		u := issue.UpdatedAt
		s.UpdatedAt = &u
	}
	return s
}
