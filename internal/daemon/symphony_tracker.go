package daemon

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

type symphonyTracker struct {
	reader  tracker.SymphonyReader
	actor   string
	mu      sync.Mutex
	records map[string]*symphonyTask
}

type symphonyTask struct {
	claimed  bool
	wakeAt   time.Time
	attempts map[int]tracker.Attempt
}

// NewSymphonyTracker adapts the two provider reads to the scheduler's local claim
// and attempt bookkeeping. It never mutates provider state or stores leases on
// disk. The scheduler must be the sole authority for its configured board.
func NewSymphonyTracker(reader tracker.SymphonyReader, actor string) tracker.Tracker {
	return &symphonyTracker{reader: reader, actor: actor, records: make(map[string]*symphonyTask)}
}

func (s *symphonyTracker) Capabilities(context.Context) (tracker.Capabilities, error) {
	return tracker.Capabilities{}, nil
}

func (s *symphonyTracker) Dispatchable(ctx context.Context, q tracker.DispatchQuery) ([]tracker.Issue, error) {
	if q.Empty() {
		return nil, nil
	}
	if len(q.Metadata) != 0 {
		return nil, tracker.ErrUnsupported
	}
	byID := len(q.IDs) > 0
	var rows []tracker.SymphonyIssue
	var err error
	if byID {
		rows, err = s.reader.FetchIssuesByIDs(ctx, q.IDs)
	} else {
		states := make([]string, 0, len(q.Statuses))
		for _, state := range q.Statuses {
			states = append(states, string(state))
		}
		rows, err = s.reader.FetchIssuesByStates(ctx, states)
	}
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !byID {
		now := time.Now()
		for id, local := range s.records {
			if !local.claimed && !local.wakeAt.After(now) {
				delete(s.records, id)
			}
		}
	}
	issues := make([]tracker.Issue, 0, len(rows))
	for _, row := range rows {
		local := s.records[row.ID]
		if !byID && local != nil && !local.claimed {
			continue
		}
		issue := row.Issue()
		if local != nil && local.claimed {
			issue.Assignee, issue.Status = s.actor, tracker.StatusInProgress
		}
		issues = append(issues, issue)
	}
	return issues, nil
}

func (s *symphonyTracker) Claim(ctx context.Context, id string) (tracker.Issue, error) {
	if id == "" {
		return tracker.Issue{}, tracker.ErrLostRace
	}
	rows, err := s.reader.FetchIssuesByIDs(ctx, []string{id})
	if err != nil {
		return tracker.Issue{}, err
	}
	if len(rows) != 1 || rows[0].ID != id || !rows[0].Dispatchable {
		return tracker.Issue{}, tracker.ErrLostRace
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return tracker.Issue{}, err
	}
	if local := s.records[id]; local != nil && (local.claimed || local.wakeAt.After(time.Now())) {
		return tracker.Issue{}, tracker.ErrLostRace
	}
	s.records[id] = &symphonyTask{claimed: true, attempts: make(map[int]tracker.Attempt)}
	issue := rows[0].Issue()
	issue.Assignee, issue.Status = s.actor, tracker.StatusInProgress
	return issue, nil
}

func (s *symphonyTracker) Release(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if local := s.records[id]; local == nil || !local.claimed {
		return tracker.ErrNotOwner
	}
	delete(s.records, id)
	return nil
}

func (s *symphonyTracker) Heartbeat(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if local := s.records[id]; local == nil || !local.claimed {
		return tracker.ErrNotOwner
	}
	return nil
}

func (s *symphonyTracker) Reclaim(context.Context, time.Duration, []string) error {
	return nil
}

func (s *symphonyTracker) Defer(_ context.Context, id string, until time.Time, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	local := s.records[id]
	if local == nil || !local.claimed {
		return tracker.ErrNotOwner
	}
	local.claimed = false
	local.wakeAt = until
	return nil
}

func (s *symphonyTracker) Events(context.Context, int64) ([]tracker.Event, error) {
	return nil, tracker.ErrJournalDisabled
}

func (s *symphonyTracker) EnsureIssue(context.Context, string, tracker.IssueSpec) (tracker.Issue, error) {
	return tracker.Issue{}, tracker.ErrUnsupported
}

func (s *symphonyTracker) PutAttempt(ctx context.Context, a tracker.Attempt) error {
	if a.SessionID == "" || a.Number < 1 {
		return fmt.Errorf("put attempt: session ID and positive attempt number required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	local := s.records[a.SessionID]
	if local == nil || !local.claimed {
		return tracker.ErrNotOwner
	}
	if previous := local.attempts[a.Number]; a.PGID == 0 {
		a.PGID, a.ProcessIdentity = previous.PGID, previous.ProcessIdentity
	}
	local.attempts[a.Number] = a
	return nil
}

func (s *symphonyTracker) Attempts(_ context.Context, sessionID string) ([]tracker.Attempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	local := s.records[sessionID]
	if local == nil {
		return nil, nil
	}
	attempts := make([]tracker.Attempt, 0, len(local.attempts))
	for _, a := range local.attempts {
		attempts = append(attempts, a)
	}
	sort.Slice(attempts, func(i, j int) bool { return attempts[i].Number < attempts[j].Number })
	return attempts, nil
}
