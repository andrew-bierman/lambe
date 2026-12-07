package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"
)

// SymphonyReader is the normalized read-only tracker contract for a Symphony scheduler.
type SymphonyReader interface {
	FetchIssuesByStates(context.Context, []string) ([]SymphonyIssue, error)
	FetchIssuesByIDs(context.Context, []string) ([]SymphonyIssue, error)
}

// SymphonyIssue is the normalized issue snapshot defined by Symphony Draft v1.
type SymphonyIssue struct {
	ID           string                     `json:"id"`
	NativeRef    map[string]json.RawMessage `json:"native_ref"`
	Identifier   string                     `json:"identifier"`
	Title        string                     `json:"title"`
	Description  *string                    `json:"description"`
	Priority     *int                       `json:"priority"`
	State        State                      `json:"state"`
	BranchName   *string                    `json:"branch_name"`
	URL          *string                    `json:"url"`
	AssigneeID   *string                    `json:"assignee_id"`
	Labels       []string                   `json:"labels"`
	BlockedBy    []SymphonyBlocker          `json:"blocked_by"`
	Dispatchable bool                       `json:"dispatchable"`
	CreatedAt    *time.Time                 `json:"created_at"`
	UpdatedAt    *time.Time                 `json:"updated_at"`
}

// SymphonyBlocker is optional display metadata from the task provider.
type SymphonyBlocker struct {
	ID         *string `json:"id"`
	Identifier *string `json:"identifier"`
	State      *State  `json:"state"`
}

// Issue provides the shared prompt fields without deriving a Lambe claim or status.
func (s SymphonyIssue) Issue() Issue {
	blockers := make([]BlockerRef, 0, len(s.BlockedBy))
	for _, b := range s.BlockedBy {
		blockers = append(blockers, BlockerRef{
			ID: deref(b.ID), Identifier: deref(b.Identifier), State: deref(b.State),
		})
	}
	return Issue{
		ID: s.ID, Identifier: s.Identifier, Title: s.Title, NativeRef: s.NativeRef,
		State: s.State, Labels: s.Labels, Dispatchable: s.Dispatchable, BlockedBy: blockers,
		Priority: deref(s.Priority), Description: deref(s.Description), URL: deref(s.URL),
		BranchName: deref(s.BranchName), AssigneeID: deref(s.AssigneeID),
		CreatedAt: deref(s.CreatedAt), UpdatedAt: deref(s.UpdatedAt),
	}
}

func deref[T any](p *T) T {
	if p != nil {
		return *p
	}
	var zero T
	return zero
}

// SymphonyCommand invokes only the two Symphony reads on a configured command adapter.
type SymphonyCommand struct{ command *Command }

// NewSymphonyCommand validates the executable and working directory without running the adapter.
func NewSymphonyCommand(argv []string, cwd string) (*SymphonyCommand, error) {
	if cwd != "" {
		info, err := os.Stat(cwd)
		if err != nil {
			return nil, &AdapterError{Category: "invalid_tracker_config", Cause: fmt.Errorf("task adapter working directory: %w", err)}
		}
		if !info.IsDir() {
			return nil, &AdapterError{Category: "invalid_tracker_config", Cause: fmt.Errorf("task adapter working directory %q is not a directory", cwd)}
		}
	}
	adapter, err := NewCommand(argv, cwd, "")
	if err != nil {
		return nil, &AdapterError{Category: "invalid_tracker_config", Cause: err}
	}
	return &SymphonyCommand{command: adapter}, nil
}

// FetchIssuesByStates fetches all visible issues in the requested provider states.
func (c *SymphonyCommand) FetchIssuesByStates(ctx context.Context, names []string) ([]SymphonyIssue, error) {
	if len(names) == 0 {
		return []SymphonyIssue{}, nil
	}
	rows, err := adapterCall[[]json.RawMessage](ctx, c.command, "fetch_issues_by_states", struct {
		StateNames []string `json:"state_names"`
	}{names})
	if err != nil {
		return nil, err
	}
	requested := make(map[string]bool, len(names))
	for _, name := range names {
		requested[strings.ToLower(strings.TrimSpace(name))] = true
	}
	return decodeSymphonyIssues(ctx, rows, requested, false)
}

// FetchIssuesByIDs refreshes the requested opaque dispatch IDs in their current states.
func (c *SymphonyCommand) FetchIssuesByIDs(ctx context.Context, ids []string) ([]SymphonyIssue, error) {
	if len(ids) == 0 {
		return []SymphonyIssue{}, nil
	}
	requested := make(map[string]bool, len(ids))
	keys := make([]string, 0, len(ids))
	for _, id := range ids {
		if !requested[id] {
			keys = append(keys, id)
			requested[id] = true
		}
	}
	rows, err := adapterCall[[]json.RawMessage](ctx, c.command, "fetch_issues_by_ids", struct {
		IssueIDs []string `json:"issue_ids"`
	}{keys})
	if err != nil {
		return nil, err
	}
	return decodeSymphonyIssues(ctx, rows, requested, true)
}

func decodeSymphonyIssues(ctx context.Context, rows []json.RawMessage, requested map[string]bool, byID bool) ([]SymphonyIssue, error) {
	issues := make([]SymphonyIssue, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	identifiers := make(map[string]bool, len(rows))
	for i, row := range rows {
		issue, err := normalizeSymphonyIssue(row)
		if err != nil {
			if byID {
				return nil, &AdapterError{Category: "tracker_response", Cause: fmt.Errorf("task adapter ID refresh row %d: %w", i, err)}
			}
			slog.WarnContext(ctx, "task adapter state list omitted malformed issue", "row", i, "error", err)
			continue
		}
		requestKey := strings.ToLower(strings.TrimSpace(string(issue.State)))
		if byID {
			requestKey = issue.ID
		}
		if !requested[requestKey] {
			return nil, &AdapterError{Category: "tracker_response", Cause: fmt.Errorf("task adapter returned an unrequested row")}
		}
		if seen[issue.ID] {
			return nil, &AdapterError{Category: "tracker_pagination", Cause: fmt.Errorf("task adapter returned a duplicate dispatch ID")}
		}
		if identifiers[issue.Identifier] {
			return nil, &AdapterError{Category: "tracker_response", Cause: fmt.Errorf("task adapter returned a duplicate workspace identifier")}
		}
		seen[issue.ID] = true
		identifiers[issue.Identifier] = true
		issues = append(issues, issue)
	}
	return issues, nil
}

func normalizeSymphonyIssue(raw json.RawMessage) (SymphonyIssue, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return SymphonyIssue{}, fmt.Errorf("expected issue object")
	}
	issue := SymphonyIssue{
		ID:          optionalCommandField[string](fields["id"]),
		Identifier:  optionalCommandField[string](fields["identifier"]),
		Title:       optionalCommandField[string](fields["title"]),
		State:       optionalCommandField[State](fields["state"]),
		NativeRef:   optionalCommandField[map[string]json.RawMessage](fields["native_ref"]),
		Description: optionalCommandField[*string](fields["description"]),
		Priority:    optionalCommandField[*int](fields["priority"]),
		BranchName:  optionalCommandField[*string](fields["branch_name"]),
		URL:         optionalCommandField[*string](fields["url"]),
		AssigneeID:  optionalCommandField[*string](fields["assignee_id"]),
		CreatedAt:   optionalCommandField[*time.Time](fields["created_at"]),
		UpdatedAt:   optionalCommandField[*time.Time](fields["updated_at"]),
		Labels:      commandLabels(fields["labels"]),
		BlockedBy:   []SymphonyBlocker{},
	}
	if strings.TrimSpace(issue.ID) == "" || strings.TrimSpace(issue.Identifier) == "" ||
		strings.TrimSpace(issue.Title) == "" || strings.TrimSpace(string(issue.State)) == "" {
		return SymphonyIssue{}, fmt.Errorf("id, identifier, title and state must be non-empty strings")
	}
	dispatchable := optionalCommandField[*bool](fields["dispatchable"])
	if dispatchable == nil {
		return SymphonyIssue{}, fmt.Errorf("dispatchable must be explicit")
	}
	issue.Dispatchable = *dispatchable
	for _, rawBlocker := range optionalCommandField[[]json.RawMessage](fields["blocked_by"]) {
		blocker := optionalCommandField[SymphonyBlocker](rawBlocker)
		if blocker != (SymphonyBlocker{}) {
			issue.BlockedBy = append(issue.BlockedBy, blocker)
		}
	}
	return issue, nil
}
