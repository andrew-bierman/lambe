package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/andrew-bierman/lambe/internal/httpstate"
)

// act routes one operator action that arrived with this store's token. The
// token's store is meant unless the request names another or asks for the one
// that holds the task. The chosen store's daemon then does what a single-store
// daemon does, with its own lock, receipts, actor and loop.
func (s *muxStore) act(ctx context.Context, req httpstate.ActionRequest, key string) (httpstate.ActionResponse, error) {
	var empty httpstate.ActionResponse
	if !s.mux.cfg.Load().StateAPI.Actions {
		return empty, actionsOff()
	}
	target, err := s.mux.actionStore(ctx, s, req, key)
	var d *Daemon
	if err == nil {
		d, err = target.openDaemon()
	}
	if err != nil {
		if req.Apply() {
			s.mux.auditRefusal(req, key, err)
		}
		return empty, err
	}
	req.Store = target.name
	return d.act(ctx, req, key)
}

// actionStore returns the store req is about.
func (m *Mux) actionStore(ctx context.Context, own *muxStore, req httpstate.ActionRequest, key string) (*muxStore, error) {
	switch req.Store {
	case "", own.name:
		return own, nil
	case httpstate.AnyStore:
		if req.Apply() {
			if s, err := m.receiptStore(req, key); s != nil || err != nil {
				return s, err
			}
		}
		return m.holder(ctx, req.Issue)
	}
	for _, s := range m.stores {
		if s.name == req.Store {
			return s, nil
		}
	}
	return nil, unknownStore(req.Store)
}

// receiptStore returns the store that already took an action under key, or
// nil. A resent action must reach that store even if it is down now, or if
// the same task ID has appeared in another store since.
func (m *Mux) receiptStore(req httpstate.ActionRequest, key string) (*muxStore, error) {
	var same, used []*muxStore
	for _, s := range m.stores {
		var saved actionReceipt
		_, path := receiptPath(m.opts.StateDir, s.lockName, "action", key)
		found, err := readReceipt(path, &saved)
		switch {
		case err != nil:
			return nil, unknownOutcome("read the action receipt", err)
		case found && saved.matches(req):
			same = append(same, s)
		case found:
			used = append(used, s)
		}
	}
	switch {
	case len(same) > 1:
		return nil, ambiguousStore(req.Issue, same)
	case len(same) == 1:
		return same[0], nil
	case len(used) > 0:
		return used[0], nil // refuses the key as used for another action
	}
	return nil, nil
}

// holder finds the one open store that has the task. An open store that
// cannot be read might have it too, so it refuses. A store that is not open
// does not stop the others, but without a match the task may be there.
func (m *Mux) holder(ctx context.Context, issue string) (*muxStore, error) {
	errs := make([]error, len(m.stores))
	var group errgroup.Group
	group.SetLimit(muxScanConcurrency)
	for i, s := range m.stores {
		d, err := s.openDaemon()
		if err != nil {
			errs[i] = err
			continue
		}
		group.Go(func() error {
			_, errs[i] = d.readIssue(ctx, issue)
			return nil
		})
	}
	_ = group.Wait()

	var holders []*muxStore
	var unread, down []string
	for i, s := range m.stores {
		var closed *httpstate.ActionError
		switch err := errs[i]; {
		case err == nil:
			holders = append(holders, s)
		case errors.Is(err, errNoIssue):
		case errors.As(err, &closed):
			down = append(down, s.name)
		default:
			unread = append(unread, fmt.Sprintf("%s (%v)", s.name, err))
		}
	}
	switch {
	case len(holders) > 1:
		return nil, ambiguousStore(issue, holders)
	case len(unread) > 0:
		return nil, httpstate.NewActionError(httpstate.CodeTrackerUnavailable,
			fmt.Sprintf("cannot tell which store has %s; name the store, or try again when these can be read: %s", issue, strings.Join(unread, ", ")))
	case len(holders) == 1:
		return holders[0], nil
	case len(down) > 0:
		return nil, httpstate.NewActionError(httpstate.CodeDaemonUnavailable,
			fmt.Sprintf("no open store has %s, and these stores are not open: %s", issue, NameList(down)))
	}
	return nil, httpstate.NewActionError(httpstate.CodeNotFound, "no supervised store has issue "+issue)
}

// openDaemon returns the store's running daemon, or the refusal of an action on a
// store that is not open.
func (s *muxStore) openDaemon() (*Daemon, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.daemon != nil:
		return s.daemon, nil
	case s.err != nil:
		return nil, httpstate.NewActionError(httpstate.CodeDaemonUnavailable, fmt.Sprintf("store %q could not be opened: %v", s.name, s.err))
	}
	return nil, httpstate.NewActionError(httpstate.CodeDaemonUnavailable, fmt.Sprintf("store %q is not open yet", s.name))
}

// auditRefusal records an apply that no store's daemon took.
func (m *Mux) auditRefusal(req httpstate.ActionRequest, key string, refusal error) {
	line := newAuditLine(req, key)
	if line.Store == httpstate.AnyStore {
		line.Store = ""
	}
	err := appendAudit(m.opts.StateDir, line)
	if err == nil {
		line.finish(refusal)
		err = appendAudit(m.opts.StateDir, line)
	}
	if err != nil {
		m.log.Error("refused action not audited", "error", err)
	}
}

func ambiguousStore(issue string, stores []*muxStore) *httpstate.ActionError {
	names := make([]string, len(stores))
	for i, s := range stores {
		names[i] = s.name
	}
	return httpstate.NewActionError(httpstate.CodeBadRequest, fmt.Sprintf("several stores have %s; name one of them: %s", issue, NameList(names)))
}
