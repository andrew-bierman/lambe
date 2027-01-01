package tracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Default workflow status names for the GitHub Project tracker.
const (
	DefaultGitHubStatusTodo       = "Todo"
	DefaultGitHubStatusInProgress = "In Progress"
	DefaultGitHubStatusInReview   = "In Review"
	DefaultGitHubStatusNeedsHuman = "Needs Human"
	DefaultGitHubStatusDone       = "Done"
)

const (
	ghMetaEnsureKey      = "lambe_ensure_key"
	ghMetaOwner          = "lambe_owner"
	ghMetaHeartbeatAt    = "lambe_heartbeat_at"
	ghMetaAttempts       = "lambe_attempts"
	ghMetaAttemptSession = "lambe_attempt_session"
	ghMetaWakeAt         = "lambe_wake_at"
	ghMetaDeferReason    = "lambe_defer_reason"
	ghMetaNeedsHuman     = "lambe_needs_human_reason"
	ghMetaLastGateOutput = "lambe_last_gate_output"
	ghMetaTombstone      = "lambe_gate_tombstone"
	ghMetaReviewFindings = "lambe_review_findings"
	ghMetaPRURL          = "pr_url"
	ghMarkerBegin        = "<!-- lambe:metadata -->"
	ghMarkerEnd          = "<!-- /lambe:metadata -->"
	ghLabelAttempt       = "lambe-attempt"
	ghLabelClaimed       = "lambe:claimed"
	ghLabelInProgress    = "lambe:in-progress"
	ghLabelInReview      = "lambe:in-review"
	ghLabelNeedsHuman    = "lambe:needs-human"
	ghLabelGateFindings  = "lambe:gate-findings"
	ghLabelPRLink        = "lambe:pr-link"
	ghLabelDone          = "lambe:done"
	ghLabelDeferred      = "lambe:deferred"
	ghLabelTombstoned    = "lambe:tombstoned"
	ghReadLimit          = 100
	ghMaxPages           = 200
	ghCommandOutputCap   = 16 << 20
	ghErrorStderrCap     = 4096
	ghNeedsHumanOutCap   = 16 << 10
)

// ErrCloseComment reports that the terminal status move succeeded but the
// closing comment could not be recorded.
var ErrCloseComment = errors.New("close comment failed")

// ErrReadOnly reports that a tracker configured read-only refused a write.
var ErrReadOnly = errors.New("github project tracker is read-only")

// GitHubProjectConfig configures a tracker backed directly by GitHub Issues
// and a GitHub Projects v2 board.
type GitHubProjectConfig struct {
	Binary           string
	Owner            string
	ProjectNumber    int
	Repo             string
	StatusField      string
	StatusTodo       string
	StatusInProgress string
	StatusInReview   string
	StatusNeedsHuman string
	StatusDone       string
	Actor            string
	// ReadOnly refuses every mutation before gh is invoked.
	ReadOnly bool
}

// GitHubProject is a tracker.Tracker backed by GitHub Issues and Projects v2.
// All reads and writes go through the gh CLI; no local database is used.
type GitHubProject struct {
	cfg                  GitHubProjectConfig
	bin                  string
	statusFieldNorm      string
	statusTodoNorm       string
	statusInProgressNorm string
	statusInReviewNorm   string
	statusNeedsHumanNorm string
	statusDoneNorm       string
	mu                   sync.Mutex
	meta                 projectMeta
	writeGen             uint64
	pace                 readPace
}

type projectMeta struct {
	ID         string
	Title      string
	FieldID    string
	FieldName  string
	Options    []projectOption
	OptionsSet map[string]string
}

type projectOption struct {
	ID   string
	Name string
}

type projectItem struct {
	NodeID     string
	TrackerID  string
	Repo       string
	Number     int
	URL        string
	Title      string
	RawBody    string
	Visible    string
	Meta       map[string]string
	Labels     []string
	Assignees  []string
	StatusName string
	Priority   string
	State      string
	Closed     bool
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

type attemptRecord struct {
	PGID            int    `json:"pgid,omitempty"`
	ProcessIdentity string `json:"process_identity,omitempty"`
	WakeAt          string `json:"wake_at,omitempty"`
}

type ghError struct {
	Arg    string
	Stderr string
	Err    error
}

func (e *ghError) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if len(msg) > ghErrorStderrCap {
		msg = msg[:ghErrorStderrCap]
	}
	if msg != "" {
		return fmt.Sprintf("gh %s: %v: %s", e.Arg, e.Err, msg)
	}
	return fmt.Sprintf("gh %s: %v", e.Arg, e.Err)
}

func (e *ghError) Unwrap() error { return e.Err }

// NewGitHubProject constructs a GitHub Issues/Projects v2 tracker. Owner,
// project number and repo are required; empty status fields take the
// documented defaults.
func NewGitHubProject(cfg GitHubProjectConfig) (*GitHubProject, error) {
	if strings.TrimSpace(cfg.Owner) == "" {
		return nil, fmt.Errorf("github project tracker: owner is required")
	}
	if cfg.ProjectNumber == 0 {
		return nil, fmt.Errorf("github project tracker: project_number is required")
	}
	if cfg.ProjectNumber < 1 {
		return nil, fmt.Errorf("github project tracker: project number must be positive, got %d", cfg.ProjectNumber)
	}
	if strings.TrimSpace(cfg.Repo) == "" {
		return nil, fmt.Errorf("github project tracker: repo is required")
	}
	if strings.TrimSpace(cfg.StatusField) == "" {
		cfg.StatusField = "Status"
	}
	if strings.TrimSpace(cfg.StatusTodo) == "" {
		cfg.StatusTodo = DefaultGitHubStatusTodo
	}
	if strings.TrimSpace(cfg.StatusInProgress) == "" {
		cfg.StatusInProgress = DefaultGitHubStatusInProgress
	}
	if strings.TrimSpace(cfg.StatusInReview) == "" {
		cfg.StatusInReview = DefaultGitHubStatusInReview
	}
	if strings.TrimSpace(cfg.StatusNeedsHuman) == "" {
		cfg.StatusNeedsHuman = DefaultGitHubStatusNeedsHuman
	}
	if strings.TrimSpace(cfg.StatusDone) == "" {
		cfg.StatusDone = DefaultGitHubStatusDone
	}
	bin, err := resolveGHBinary(cfg.Binary)
	if err != nil {
		return nil, fmt.Errorf("github project tracker: %w", err)
	}
	return &GitHubProject{
		cfg:                  cfg,
		bin:                  bin,
		statusFieldNorm:      normalizeGitHubStatus(cfg.StatusField),
		statusTodoNorm:       normalizeGitHubStatus(cfg.StatusTodo),
		statusInProgressNorm: normalizeGitHubStatus(cfg.StatusInProgress),
		statusInReviewNorm:   normalizeGitHubStatus(cfg.StatusInReview),
		statusNeedsHumanNorm: normalizeGitHubStatus(cfg.StatusNeedsHuman),
		statusDoneNorm:       normalizeGitHubStatus(cfg.StatusDone),
		pace:                 readPace{now: time.Now, targetFrom: ghPageSize + 1},
	}, nil
}

// Config returns the normalized configuration used by the tracker.
func (p *GitHubProject) Config() GitHubProjectConfig { return p.cfg }

// ghArgsMutate reports whether one gh invocation changes GitHub state.
func ghArgsMutate(args []string) bool {
	if len(args) < 2 {
		return false
	}
	switch args[0] {
	case "project":
		return args[1] == "item-edit" || args[1] == "item-add"
	case "issue":
		return args[1] == "edit" || args[1] == "comment" || args[1] == "close" || args[1] == "create"
	}
	return false
}

// StatusOptions returns the configured status field's option names learned
// by the last read. It returns nil before any read or when the board did not
// expose the field options.
func (p *GitHubProject) StatusOptions() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	names := make([]string, 0, len(p.meta.Options))
	for _, opt := range p.meta.Options {
		names = append(names, opt.Name)
	}
	return names
}

func resolveGHBinary(explicit string) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		path, err := exec.LookPath(explicit)
		if err != nil {
			return "", fmt.Errorf("gh binary %q: %w", explicit, err)
		}
		return path, nil
	}
	path, err := exec.LookPath("gh")
	if err != nil {
		return "", fmt.Errorf("gh binary: %w", err)
	}
	return path, nil
}

type cappedBuffer struct {
	buf      bytes.Buffer
	limit    int
	exceeded bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.buf.Len() < c.limit {
		remain := c.limit - c.buf.Len()
		if len(p) > remain {
			_, _ = c.buf.Write(p[:remain])
			c.exceeded = true
		} else {
			_, _ = c.buf.Write(p)
		}
	} else if len(p) > 0 {
		c.exceeded = true
	}
	return len(p), nil
}

func (p *GitHubProject) runGH(ctx context.Context, args ...string) ([]byte, error) {
	if p.cfg.ReadOnly && ghArgsMutate(args) {
		return nil, fmt.Errorf("%w: refusing gh %s", ErrReadOnly, strings.Join(args[:min(2, len(args))], " "))
	}
	// #nosec G204 -- the gh binary is resolved by NewGitHubProject and argv is fixed flags.
	cmd := exec.CommandContext(ctx, p.bin, args...)
	stdout := &cappedBuffer{limit: ghCommandOutputCap}
	stderr := &cappedBuffer{limit: ghErrorStderrCap * 2}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		arg := ""
		if len(args) > 0 {
			arg = args[0]
		}
		return nil, &ghError{Arg: arg, Stderr: stderr.buf.String(), Err: err}
	}
	if stdout.exceeded {
		return nil, fmt.Errorf("gh %s: response exceeds %d bytes", strings.Join(args[:min(2, len(args))], " "), ghCommandOutputCap)
	}
	return stdout.buf.Bytes(), nil
}

type ghGraphQLResponse struct {
	Data struct {
		RepositoryOwner struct {
			ProjectV2 *ghProjectNode `json:"projectV2"`
		} `json:"repositoryOwner"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

type ghProjectNode struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Field *struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Options []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"options"`
	} `json:"field"`
	Items struct {
		PageInfo struct {
			HasNextPage bool   `json:"hasNextPage"`
			EndCursor   string `json:"endCursor"`
		} `json:"pageInfo"`
		Nodes []ghItemNode `json:"nodes"`
	} `json:"items"`
}

type ghItemNode struct {
	ID      string `json:"id"`
	Content *struct {
		Typename   string `json:"__typename"`
		Number     int    `json:"number"`
		Title      string `json:"title"`
		Body       string `json:"body"`
		State      string `json:"state"`
		URL        string `json:"url"`
		CreatedAt  string `json:"createdAt"`
		UpdatedAt  string `json:"updatedAt"`
		Repository *struct {
			NameWithOwner string `json:"nameWithOwner"`
		} `json:"repository"`
		Labels struct {
			Nodes []struct {
				Name string `json:"name"`
			} `json:"nodes"`
		} `json:"labels"`
		Assignees struct {
			Nodes []struct {
				Login string `json:"login"`
			} `json:"nodes"`
		} `json:"assignees"`
	} `json:"content"`
	FieldValues struct {
		Nodes []struct {
			Name     string `json:"name"`
			OptionID string `json:"optionId"`
			Field    *struct {
				Name string `json:"name"`
				ID   string `json:"id"`
			} `json:"field"`
		} `json:"nodes"`
	} `json:"fieldValues"`
}

const ghProjectQuery = `query($owner: String!, $number: Int!, $statusField: String!, $cursor: String) {
  repositoryOwner(login: $owner) {
    ... on User {
      projectV2(number: $number) {
        id
        title
        field(name: $statusField) { ... on ProjectV2SingleSelectField { id name options { id name } } }
        items(first: 100, after: $cursor) {
          pageInfo { hasNextPage endCursor }
          nodes {
            id
            content {
              __typename
              ... on Issue {
                number title body state url createdAt updatedAt
                repository { nameWithOwner }
                labels(first: 50) { nodes { name } }
                assignees(first: 20) { nodes { login } }
              }
              ... on PullRequest {
                number title body state url createdAt updatedAt
                repository { nameWithOwner }
                labels(first: 50) { nodes { name } }
                assignees(first: 20) { nodes { login } }
              }
            }
            fieldValues(first: 50) {
              nodes {
                ... on ProjectV2ItemFieldSingleSelectValue {
                  name optionId
                  field { ... on ProjectV2SingleSelectField { name id } }
                }
              }
            }
          }
        }
      }
    }
    ... on Organization {
      projectV2(number: $number) {
        id
        title
        field(name: $statusField) { ... on ProjectV2SingleSelectField { id name options { id name } } }
        items(first: 100, after: $cursor) {
          pageInfo { hasNextPage endCursor }
          nodes {
            id
            content {
              __typename
              ... on Issue {
                number title body state url createdAt updatedAt
                repository { nameWithOwner }
                labels(first: 50) { nodes { name } }
                assignees(first: 20) { nodes { login } }
              }
              ... on PullRequest {
                number title body state url createdAt updatedAt
                repository { nameWithOwner }
                labels(first: 50) { nodes { name } }
                assignees(first: 20) { nodes { login } }
              }
            }
            fieldValues(first: 50) {
              nodes {
                ... on ProjectV2ItemFieldSingleSelectValue {
                  name optionId
                  field { ... on ProjectV2SingleSelectField { name id } }
                }
              }
            }
          }
        }
      }
    }
  }
}`

// invalidateItemLocked records a write to one board item: open snapshots are
// dropped, and the reusable board must read that item again.
func (p *GitHubProject) invalidateItemLocked(nodeID string) {
	if nodeID == "" {
		p.invalidateBoardLocked()
		return
	}
	p.writeGen++
	if p.pace.board != nil {
		if p.pace.stale == nil {
			p.pace.stale = map[string]bool{}
		}
		p.pace.stale[nodeID] = true
	}
}

// invalidateBoardLocked records a write that may change which items the board
// holds.
func (p *GitHubProject) invalidateBoardLocked() {
	p.writeGen++
	p.pace.drop()
}

func (p *GitHubProject) readItemsFreshLocked(ctx context.Context) ([]projectItem, error) {
	started := p.pace.now()
	items, meta, err := p.readGraphQL(ctx)
	if err == nil {
		p.boardLandedLocked(ctx, started, items, meta)
		return items, nil
	}
	if isRateLimit(err) {
		// The item-list fallback draws on the same exhausted quota.
		p.pace.refused()
		return nil, fmt.Errorf("github project read failed: %w: %w", ErrRateLimited, err)
	}
	gqlErr := err
	items, meta, fallbackErr := p.readItemListFallback(ctx)
	if fallbackErr == nil {
		p.boardLandedLocked(ctx, started, items, meta)
		return items, nil
	}
	if isRateLimit(fallbackErr) {
		p.pace.refused()
		fallbackErr = fmt.Errorf("%w: %w", ErrRateLimited, fallbackErr)
	}
	return nil, fmt.Errorf("github project read failed: %w", errors.Join(
		fmt.Errorf("graphql: %w", gqlErr),
		fmt.Errorf("item-list: %w", fallbackErr),
	))
}

// boardLandedLocked keeps a completed read for the snapshot in ctx and, when it
// was slow, for later polls. Callers may modify items, so both get a copy.
func (p *GitHubProject) boardLandedLocked(ctx context.Context, started time.Time, items []projectItem, meta projectMeta) {
	p.meta = meta
	entry := newSnapshotEntry(p, p.writeGen, items, meta)
	p.pace.landed(started, entry)
	snapshotFromContext(ctx).set(p, entry)
}

func (p *GitHubProject) readItemsCachedLocked(ctx context.Context) ([]projectItem, error) {
	if snap := snapshotFromContext(ctx); snap != nil {
		if entry, ok := snap.getEntry(p, p.writeGen); ok {
			p.meta = entry.meta
			return entry.items, nil
		}
	}
	return p.readItemsFreshLocked(ctx)
}

func (p *GitHubProject) findItemCachedLocked(ctx context.Context, id string) (*projectItem, error) {
	if snap := snapshotFromContext(ctx); snap != nil {
		if entry, ok := snap.getEntry(p, p.writeGen); ok {
			p.meta = entry.meta
			return entry.findItem(id), nil
		}
	}
	found, ok, err := p.readKnownLocked(ctx, []string{id})
	if err != nil {
		return nil, err
	}
	if ok {
		return p.findItem(found, id), nil
	}
	items, err := p.readItemsFreshLocked(ctx)
	if err != nil {
		return nil, err
	}
	return p.findItem(items, id), nil
}

func (p *GitHubProject) readGraphQL(ctx context.Context) ([]projectItem, projectMeta, error) {
	var items []projectItem
	var meta projectMeta
	cursor := ""
	seen := map[string]bool{}
	for page := 0; ; page++ {
		if page > ghMaxPages {
			return nil, meta, fmt.Errorf("project items exceed %d pages", ghMaxPages)
		}
		args := []string{
			"api", "graphql",
			"-f", "query=" + ghProjectQuery,
			"-F", "owner=" + p.cfg.Owner,
			"-F", "number=" + strconv.Itoa(p.cfg.ProjectNumber),
			"-f", "statusField=" + p.cfg.StatusField,
		}
		if cursor != "" {
			args = append(args, "-f", "cursor="+cursor)
		}
		out, err := p.runGH(ctx, args...)
		if err != nil {
			return nil, meta, err
		}
		var resp ghGraphQLResponse
		if err := json.Unmarshal(out, &resp); err != nil {
			return nil, meta, fmt.Errorf("decode graphql response: %w", err)
		}
		if len(resp.Errors) > 0 {
			return nil, meta, fmt.Errorf("graphql error: %s", resp.Errors[0].Message)
		}
		project := resp.Data.RepositoryOwner.ProjectV2
		if project == nil || strings.TrimSpace(project.ID) == "" {
			return nil, meta, fmt.Errorf("project %s#%d not found or not accessible", p.cfg.Owner, p.cfg.ProjectNumber)
		}
		if meta.ID == "" {
			meta = projectMeta{ID: project.ID, Title: project.Title, FieldName: p.cfg.StatusField, OptionsSet: map[string]string{}}
			if project.Field != nil {
				meta.FieldID = project.Field.ID
				if project.Field.Name != "" {
					meta.FieldName = project.Field.Name
				}
				for _, opt := range project.Field.Options {
					meta.Options = append(meta.Options, projectOption{ID: opt.ID, Name: opt.Name})
					meta.OptionsSet[normalizeGitHubStatus(opt.Name)] = opt.Name
				}
			}
		}
		for _, node := range project.Items.Nodes {
			item, ok := p.itemFromNode(node, meta)
			if !ok {
				continue
			}
			items = append(items, item)
		}
		if !project.Items.PageInfo.HasNextPage || project.Items.PageInfo.EndCursor == "" || seen[project.Items.PageInfo.EndCursor] {
			break
		}
		seen[project.Items.PageInfo.EndCursor] = true
		cursor = project.Items.PageInfo.EndCursor
	}
	return items, meta, nil
}

func (p *GitHubProject) itemFromNode(node ghItemNode, meta projectMeta) (projectItem, bool) {
	if node.Content == nil {
		return projectItem{}, false
	}
	c := node.Content
	repo := ""
	if c.Repository != nil {
		repo = c.Repository.NameWithOwner
	}
	if repo == "" || c.Number == 0 {
		parsedRepo, parsedNum := parseGitHubIssueURL(c.URL)
		if repo == "" {
			repo = parsedRepo
		}
		if c.Number == 0 {
			c.Number = parsedNum
		}
	}
	if repo == "" || c.Number == 0 {
		return projectItem{}, false
	}
	item := projectItem{
		NodeID:     node.ID,
		Repo:       repo,
		Number:     c.Number,
		URL:        c.URL,
		Title:      c.Title,
		RawBody:    c.Body,
		StatusName: "",
		State:      strings.ToUpper(strings.TrimSpace(c.State)),
	}
	item.Visible, item.Meta = splitGitHubBody(c.Body)
	for _, l := range c.Labels.Nodes {
		item.Labels = appendUniqueFold(item.Labels, l.Name)
	}
	for _, a := range c.Assignees.Nodes {
		item.Assignees = appendUniqueFold(item.Assignees, a.Login)
	}
	item.CreatedAt = parseGitHubTime(c.CreatedAt)
	item.UpdatedAt = parseGitHubTime(c.UpdatedAt)
	statusField := p.statusFieldNorm
	if meta.FieldName != "" {
		statusField = normalizeGitHubStatus(meta.FieldName)
	}
	for _, fv := range node.FieldValues.Nodes {
		name := ""
		if fv.Field != nil {
			name = fv.Field.Name
		}
		norm := normalizeGitHubStatus(name)
		if fv.Name == "" && norm == "" {
			continue
		}
		switch norm {
		case statusField, "status":
			if fv.Name != "" {
				item.StatusName = fv.Name
			}
		case "priority":
			item.Priority = fv.Name
		}
	}
	p.finalizeItem(&item)
	return item, true
}

func isValidGitHubSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
		if !ok {
			return false
		}
	}
	return true
}

// parseGitHubURL parses a strict GitHub issue or pull-request URL using
// net/url and exact host validation. kindFilter may be "issues", "pull", or
// "" to accept either.
func parseGitHubURL(raw, kindFilter string) (repo string, num int, canonical string, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", 0, "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return "", 0, "", false
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return "", 0, "", false
	}
	if !strings.EqualFold(u.Host, "github.com") {
		return "", 0, "", false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 4 {
		return "", 0, "", false
	}
	owner, name, kind, rawNum := parts[0], parts[1], parts[2], parts[3]
	if !isValidGitHubSegment(owner) || !isValidGitHubSegment(name) {
		return "", 0, "", false
	}
	if kind != "issues" && kind != "pull" {
		return "", 0, "", false
	}
	if kindFilter != "" && kind != kindFilter {
		return "", 0, "", false
	}
	n, err := strconv.Atoi(rawNum)
	if err != nil || n < 1 {
		return "", 0, "", false
	}
	repo = owner + "/" + name
	canonical = fmt.Sprintf("https://github.com/%s/%s/%d", repo, kind, n)
	return repo, n, canonical, true
}

func parseGitHubIssueURL(raw string) (string, int) {
	repo, num, _, ok := parseGitHubURL(raw, "")
	if !ok {
		return "", 0
	}
	return repo, num
}

func extractGitHubURL(text, kindFilter string) string {
	for _, field := range strings.Fields(text) {
		trimmed := strings.Trim(field, "()[]<>\"'.,;:!")
		if _, _, canonical, ok := parseGitHubURL(trimmed, kindFilter); ok {
			return canonical
		}
	}
	return ""
}

func boundGitHubText(s string, maxBytes int) string {
	s = strings.ReplaceAll(s, "\x00", "")
	s = strings.ToValidUTF8(s, "")
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const suffix = "\n...(truncated)"
	cut := max(maxBytes-len(suffix), 0)
	for cut > 0 && cut < len(s) && (s[cut]&0xc0) == 0x80 {
		cut--
	}
	return s[:cut] + suffix
}

func parseGitHubTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func normalizeGitHubStatus(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func appendUniqueFold(list []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return list
	}
	for _, existing := range list {
		if strings.EqualFold(existing, value) {
			return list
		}
	}
	return append(list, value)
}

func removeFold(list []string, value string) []string {
	out := list[:0]
	for _, existing := range list {
		if !strings.EqualFold(existing, value) {
			out = append(out, existing)
		}
	}
	return out
}

func hasFold(list []string, value string) bool {
	for _, existing := range list {
		if strings.EqualFold(existing, value) {
			return true
		}
	}
	return false
}

func splitGitHubBody(raw string) (string, map[string]string) {
	meta := map[string]string{}
	begin := strings.LastIndex(raw, ghMarkerBegin)
	if begin < 0 {
		return raw, meta
	}
	end := strings.Index(raw[begin:], ghMarkerEnd)
	if end < 0 {
		return raw, meta
	}
	end += begin
	block := raw[begin+len(ghMarkerBegin) : end]
	visible := strings.TrimRight(raw[:begin], "\r\n")
	if parsed, ok := decodeMetadataBlock(block); ok {
		return visible, parsed
	}
	return visible, meta
}

func decodeMetadataBlock(block string) (map[string]string, bool) {
	meta := map[string]string{}
	trimmed := strings.TrimSpace(block)
	if strings.HasPrefix(trimmed, "{") {
		if err := json.Unmarshal([]byte(trimmed), &meta); err != nil {
			return nil, false
		}
		return meta, true
	}
	for _, line := range strings.Split(block, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key == "" {
			continue
		}
		if unquoted, err := strconv.Unquote(value); err == nil {
			value = unquoted
		}
		meta[key] = value
	}
	return meta, true
}

func renderGitHubBody(visible string, meta map[string]string) string {
	visible = strings.TrimRight(visible, "\r\n")
	if len(meta) == 0 {
		if visible == "" {
			return ""
		}
		return visible + "\n"
	}
	data, err := json.Marshal(meta)
	if err != nil {
		data = []byte("{}")
	}
	block := ghMarkerBegin + "\n" + string(data) + "\n" + ghMarkerEnd
	if visible == "" {
		return block + "\n"
	}
	return visible + "\n\n" + block + "\n"
}

func (p *GitHubProject) finalizeItem(item *projectItem) {
	if item.Meta == nil {
		item.Meta = map[string]string{}
	}
	if item.Repo != "" && item.Number > 0 {
		item.TrackerID = item.Repo + "#" + strconv.Itoa(item.Number)
		if item.URL == "" {
			item.URL = fmt.Sprintf("https://github.com/%s/issues/%d", item.Repo, item.Number)
		}
	}
	if item.State == "" {
		item.State = p.stateName(*item)
	}
	statusIsDone := normalizeGitHubStatus(item.StatusName) == p.statusDoneNorm
	item.Closed = item.State == "CLOSED" || item.State == "MERGED" || statusIsDone
	if item.State == "" || (item.State != "CLOSED" && item.State != "MERGED" && statusIsDone) {
		item.State = p.cfg.StatusDone
	}
}

func (p *GitHubProject) stateName(item projectItem) string {
	if strings.TrimSpace(item.StatusName) != "" {
		return item.StatusName
	}
	return p.cfg.StatusTodo
}

func (p *GitHubProject) trackerID(item projectItem) string {
	if item.TrackerID != "" {
		return item.TrackerID
	}
	return item.Repo + "#" + strconv.Itoa(item.Number)
}

func (p *GitHubProject) findItem(items []projectItem, id string) *projectItem {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil
	}
	for i := range items {
		item := &items[i]
		if p.trackerID(*item) == id || item.NodeID == id || item.Meta[ghMetaEnsureKey] == id {
			return item
		}
	}
	for i := range items {
		item := &items[i]
		if item.Meta[ghMetaAttemptSession] == id || item.Meta["lambe_session"] == id {
			return item
		}
	}
	return nil
}

func (p *GitHubProject) validateTaskID(id string) error {
	id = strings.TrimSpace(id)
	if id == "" || strings.HasPrefix(id, "-") {
		return fmt.Errorf("invalid task ID %q", id)
	}
	return nil
}
