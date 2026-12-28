package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

type statusSlot int

const (
	slotNone statusSlot = iota
	slotTodo
	slotInProgress
	slotInReview
	slotNeedsHuman
	slotDone
)

func timeNow() time.Time { return time.Now().UTC() }

func parseGitHubTimeStrict(raw string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid RFC3339 time %q", raw)
}

func (p *GitHubProject) statusOptionName(slot statusSlot) string {
	switch slot {
	case slotTodo:
		return p.cfg.StatusTodo
	case slotInProgress:
		return p.cfg.StatusInProgress
	case slotInReview:
		return p.cfg.StatusInReview
	case slotNeedsHuman:
		return p.cfg.StatusNeedsHuman
	case slotDone:
		return p.cfg.StatusDone
	default:
		return ""
	}
}

func (p *GitHubProject) resolveStatusOption(slot statusSlot) string {
	want := p.statusOptionName(slot)
	if len(p.meta.OptionsSet) > 0 {
		if actual, ok := p.meta.OptionsSet[normalizeGitHubStatus(want)]; ok {
			return actual
		}
		if slot == slotNeedsHuman {
			if actual, ok := p.meta.OptionsSet["blocked"]; ok {
				return actual
			}
		}
	}
	return want
}

func (p *GitHubProject) statusFieldName() string {
	if strings.TrimSpace(p.meta.FieldName) != "" {
		return p.meta.FieldName
	}
	return p.cfg.StatusField
}

func (p *GitHubProject) setStatus(ctx context.Context, item *projectItem, slot statusSlot) error {
	if slot == slotNone {
		return nil
	}
	option := p.resolveStatusOption(slot)
	if option == "" {
		return fmt.Errorf("status option for %s is empty", p.trackerID(*item))
	}
	if normalizeGitHubStatus(item.StatusName) == normalizeGitHubStatus(option) {
		item.StatusName = option
		return nil
	}
	if strings.TrimSpace(item.URL) == "" {
		return fmt.Errorf("status update %s: item has no URL", p.trackerID(*item))
	}
	p.invalidateSnapshotLocked()
	_, err := p.runGH(ctx,
		"project", "item-edit", strconv.Itoa(p.cfg.ProjectNumber),
		"--owner", p.cfg.Owner,
		"--url", item.URL,
		"--field", p.statusFieldName(),
		"--value", option,
	)
	if err != nil {
		return fmt.Errorf("set status %s to %q: %w", p.trackerID(*item), option, err)
	}
	item.StatusName = option
	return nil
}

type itemChange struct {
	metaChanged  bool
	addLabels    []string
	removeLabels []string
	status       statusSlot
}

func (p *GitHubProject) applyItemChanges(ctx context.Context, item *projectItem, change itemChange) error {
	if change.metaChanged {
		body := renderGitHubBody(item.Visible, item.Meta)
		if body != item.RawBody {
			if err := p.editIssueBody(ctx, *item, body); err != nil {
				return err
			}
			item.RawBody = body
		}
	}
	var add, remove []string
	for _, label := range change.addLabels {
		if !hasFold(item.Labels, label) {
			add = appendUniqueFold(add, label)
		}
	}
	for _, label := range change.removeLabels {
		if hasFold(item.Labels, label) {
			remove = appendUniqueFold(remove, label)
		}
	}
	if len(add) > 0 || len(remove) > 0 {
		if err := p.editIssueLabels(ctx, *item, add, remove); err != nil {
			return err
		}
		for _, label := range add {
			item.Labels = appendUniqueFold(item.Labels, label)
		}
		for _, label := range remove {
			item.Labels = removeFold(item.Labels, label)
		}
	}
	if change.status != slotNone {
		if err := p.setStatus(ctx, item, change.status); err != nil {
			return err
		}
	}
	return nil
}

func (p *GitHubProject) editIssueBody(ctx context.Context, item projectItem, body string) error {
	p.invalidateSnapshotLocked()
	_, err := p.runGH(ctx,
		"issue", "edit", strconv.Itoa(item.Number),
		"--repo", item.Repo,
		"--body", body,
	)
	if err != nil {
		return fmt.Errorf("edit issue %s body: %w", p.trackerID(item), err)
	}
	return nil
}

func (p *GitHubProject) editIssueLabels(ctx context.Context, item projectItem, add, remove []string) error {
	p.invalidateSnapshotLocked()
	args := []string{"issue", "edit", strconv.Itoa(item.Number), "--repo", item.Repo}
	if len(add) > 0 {
		args = append(args, "--add-label", strings.Join(add, ","))
	}
	if len(remove) > 0 {
		args = append(args, "--remove-label", strings.Join(remove, ","))
	}
	if _, err := p.runGH(ctx, args...); err != nil {
		return fmt.Errorf("edit issue %s labels: %w", p.trackerID(item), err)
	}
	return nil
}

func (p *GitHubProject) commentIssue(ctx context.Context, item projectItem, body string) error {
	if strings.TrimSpace(body) == "" {
		return fmt.Errorf("comment %s: body is required", p.trackerID(item))
	}
	p.invalidateSnapshotLocked()
	_, err := p.runGH(ctx,
		"issue", "comment", strconv.Itoa(item.Number),
		"--repo", item.Repo,
		"--body", body,
	)
	if err != nil {
		return fmt.Errorf("comment %s: %w", p.trackerID(item), err)
	}
	return nil
}

func (p *GitHubProject) closeIssue(ctx context.Context, item projectItem) error {
	p.invalidateSnapshotLocked()
	_, err := p.runGH(ctx,
		"issue", "close", strconv.Itoa(item.Number),
		"--repo", item.Repo,
		"--reason", "completed",
	)
	if err != nil {
		return fmt.Errorf("close issue %s: %w", p.trackerID(item), err)
	}
	return nil
}

func (p *GitHubProject) createIssue(ctx context.Context, repo, title, body string, labels []string) (string, error) {
	if strings.TrimSpace(title) == "" {
		return "", errors.New("issue title is required")
	}
	args := []string{"issue", "create", "--repo", repo, "--title", title, "--body", body}
	cleanLabels := make([]string, 0, len(labels))
	for _, l := range labels {
		l = strings.TrimSpace(l)
		if l != "" {
			cleanLabels = appendUniqueFold(cleanLabels, l)
		}
	}
	if len(cleanLabels) > 0 {
		args = append(args, "--label", strings.Join(cleanLabels, ","))
	}
	p.invalidateSnapshotLocked()
	out, err := p.runGH(ctx, args...)
	if err != nil {
		return "", fmt.Errorf("create issue in %s: %w", repo, err)
	}
	raw := strings.TrimSpace(string(out))
	var parsed struct {
		URL string `json:"url"`
	}
	if strings.HasPrefix(raw, "{") && json.Unmarshal([]byte(raw), &parsed) == nil && parsed.URL != "" {
		return parsed.URL, nil
	}
	if u := extractGitHubURL(raw, ""); u != "" {
		return u, nil
	}
	return "", fmt.Errorf("create issue: cannot parse URL from gh output %q", raw)
}

func (p *GitHubProject) addIssueToProject(ctx context.Context, url string) error {
	p.invalidateSnapshotLocked()
	_, err := p.runGH(ctx,
		"project", "item-add", strconv.Itoa(p.cfg.ProjectNumber),
		"--owner", p.cfg.Owner,
		"--url", url,
		"--format", "json",
	)
	if err != nil {
		var ge *ghError
		if errors.As(err, &ge) && strings.Contains(strings.ToLower(ge.Stderr), "already exists") {
			return nil
		}
		return fmt.Errorf("add %s to project: %w", url, err)
	}
	return nil
}

func cloneMeta(meta map[string]string) map[string]string {
	out := make(map[string]string, len(meta))
	for k, v := range meta {
		out[k] = v
	}
	return out
}
