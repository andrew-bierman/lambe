package symphony

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// StatusActive reports whether a Lambe tracker status keeps a run alive.
func StatusActive(status tracker.Status) bool {
	switch status {
	case "", tracker.StatusOpen, tracker.StatusReady, tracker.StatusInProgress:
		return true
	default:
		return false
	}
}

type issueDisposition uint8

const (
	issueActive issueDisposition = iota
	issueMissing
	issueInactive
	issueTerminal
)

func (s issueDisposition) reason() string {
	switch s {
	case issueMissing:
		return "issue missing"
	case issueTerminal:
		return "closed externally"
	default:
		return "issue left active routing"
	}
}

func (l *Loop) stateLists() ([]tracker.State, []tracker.State) {
	active, terminal := l.ActiveStates, l.TerminalStates
	if l.Loader != nil {
		wf := l.Loader.Current()
		if wf.TrackerActiveStates != nil {
			active = wf.TrackerActiveStates
		}
		if wf.TrackerTerminalStates != nil {
			terminal = wf.TrackerTerminalStates
		}
	}
	return active, terminal
}

// equalTrimLower reports whether strings.ToLower(strings.TrimSpace(raw)) == lower
// without allocating in the common ASCII case.
func equalTrimLower(raw, lower string) bool {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == len(lower) {
		ascii := true
		for i := range len(trimmed) {
			a, b := trimmed[i], lower[i]
			if a >= 0x80 || b >= 0x80 {
				ascii = false
				break
			}
			if a >= 'A' && a <= 'Z' {
				a += 'a' - 'A'
			}
			if a != b {
				return false
			}
		}
		if ascii {
			return true
		}
	}
	return strings.ToLower(trimmed) == lower
}

func stateContains(states []tracker.State, state tracker.State) bool {
	key := normalizeState(string(state))
	if key == "" {
		return false
	}
	for _, s := range states {
		if equalTrimLower(string(s), key) {
			return true
		}
	}
	return false
}

func stateQuery(states []tracker.State) []tracker.Status {
	statuses := make([]tracker.Status, 0, len(states))
	for _, state := range states {
		statuses = append(statuses, tracker.Status(state))
	}
	return statuses
}

func (l *Loop) issueDisposition(issue tracker.Issue, exists bool) issueDisposition {
	if !exists {
		return issueMissing
	}
	if !l.SymphonyProfile {
		switch {
		case issue.Status == tracker.StatusClosed:
			return issueTerminal
		case StatusActive(issue.Status):
			return issueActive
		default:
			return issueInactive
		}
	}
	active, terminal := l.stateLists()
	switch {
	case stateContains(terminal, issue.State):
		return issueTerminal
	case !stateContains(active, issue.State), !issue.Dispatchable:
		return issueInactive
	case l.Loader != nil:
		for _, required := range l.Loader.Current().RequiredLabels {
			matched := false
			for _, label := range issue.Labels {
				if equalTrimLower(label, required) {
					matched = true
					break
				}
			}
			if !matched {
				return issueInactive
			}
		}
	}
	return issueActive
}

func (l *Loop) workspaceKey(issue tracker.Issue) string {
	if l.SymphonyProfile {
		return symphonyWorkspaceKey(issue.Identifier, issue.ID)
	}
	return issue.ID
}

// SweepTerminalWorkspaces removes workspaces for confirmed terminal issues in
// the Symphony profile. Call at startup before dispatching any workers.
func (l *Loop) SweepTerminalWorkspaces(ctx context.Context) error {
	if !l.SymphonyProfile {
		return nil
	}
	_, terminal := l.stateLists()
	if len(terminal) == 0 {
		return nil
	}
	issues, err := l.Tracker.Dispatchable(ctx, tracker.DispatchQuery{
		Statuses: stateQuery(terminal), IncludeClosed: true, Unlimited: true,
	})
	if err != nil {
		return fmt.Errorf("fetch terminal issues: %w", err)
	}
	var problems []error
	for _, issue := range issues {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(problems, err)...)
		}
		if issue.ID == "" || issue.Identifier == "" || !stateContains(terminal, issue.State) {
			continue
		}
		if err := l.sweepWorkspace(ctx, issue); err != nil {
			problems = append(problems, fmt.Errorf("terminal issue %s: %w", issue.Identifier, err))
		}
	}
	return errors.Join(problems...)
}

func (l *Loop) sweepWorkspace(ctx context.Context, issue tracker.Issue) error {
	key := l.workspaceKey(issue)
	dir, err := l.Spaces.dirFor(SanitizeKey(key))
	if err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("workspace %s is not a directory", dir)
	}
	if err := l.stopRecordedAgent(ctx, issue.ID); err != nil {
		return err
	}
	wf := l.Loader.Current()
	spaces := l.workspaceManager(wf, l.issueLog(issue))
	return localWorkspaces{&spaces}.Remove(ctx, key, wf.Hooks)
}

// Reconcile performs the ID-refresh read for the given issue ids and
// returns the subset whose runs must stop: issues that no longer appear in
// the dispatch answer or whose status is not active.
func Reconcile(ctx context.Context, tr tracker.Tracker, ids []string) ([]string, error) {
	present, err := refreshIssueStates(ctx, tr, ids)
	if err != nil {
		return nil, err
	}
	var stop []string
	for _, id := range ids {
		issue, ok := present[id]
		if !ok || !StatusActive(issue.Status) {
			stop = append(stop, id)
			continue
		}
	}
	return stop, nil
}

func refreshIssueStates(ctx context.Context, tr tracker.Tracker, ids []string) (map[string]tracker.Issue, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	issues, err := tr.Dispatchable(ctx, tracker.DispatchQuery{IDs: ids, IncludeClosed: true, Unlimited: true})
	if err != nil {
		return nil, fmt.Errorf("reconcile read: %w", err)
	}
	present := make(map[string]tracker.Issue, len(issues))
	for _, issue := range issues {
		present[issue.ID] = issue
	}
	return present, nil
}
