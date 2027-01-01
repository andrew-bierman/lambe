package daemon

import (
	"context"
	"errors"
	"fmt"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// TaskStore supplies the tracker operations used by the daemon and local CLI.
type TaskStore interface {
	tracker.Tracker
	tracker.ReadinessSource
	Init(context.Context) error
	CreateTask(context.Context, string, []string) (tracker.Issue, error)
	AddWorkflowLabel(context.Context, string, string) error
}

// OpenTracker resolves the configured task store without mutating it.
func OpenTracker(t config.Tracker, bdBin, actor string) (TaskStore, error) {
	switch t.Type {
	case "command":
		return tracker.NewCommand(t.Command, t.Path, actor)
	case "github-project", "github":
		return newGitHubProjectTracker(t, actor)
	case "", "hub", "repo":
		return tracker.NewLocal(bdBin, t.Path, actor)
	default:
		return nil, fmt.Errorf("unknown task store type %q", t.Type)
	}
}

// newGitHubProjectTracker builds the zero-Dolt tracker from one configured
// entry. Both OpenTracker and DefaultWire go through it so offline commands
// and the supervised daemon see the same project, status mapping, and actor.
func newGitHubProjectTracker(t config.Tracker, actor string) (*tracker.GitHubProject, error) {
	gh, err := tracker.NewGitHubProject(tracker.GitHubProjectConfig{
		Owner:            t.Owner,
		ProjectNumber:    t.ProjectNumber,
		Repo:             t.Repo,
		StatusField:      t.StatusField,
		StatusTodo:       t.StatusTodo,
		StatusInProgress: t.StatusInProgress,
		StatusInReview:   t.StatusInReview,
		StatusNeedsHuman: t.StatusNeedsHuman,
		StatusDone:       t.StatusDone,
		Actor:            actor,
		ReadOnly:         t.ReadOnly,
	})
	if err != nil {
		return nil, fmt.Errorf("github project tracker: %w", err)
	}
	return gh, nil
}

// CheckTracker checks that the configured task store can answer a read-only probe.
func CheckTracker(ctx context.Context, t config.Tracker, actor string) error {
	store, err := OpenTracker(t, "", actor)
	if err != nil {
		return err
	}
	_, err = store.Capabilities(ctx)
	return err
}

type gateStore interface {
	gate.Hub
	gate.KV
}

type commandGateStore struct {
	*tracker.Command
}

func (s commandGateStore) Close(ctx context.Context, issue, assignee, reason string) error {
	err := s.Command.Close(ctx, issue, assignee, reason)
	if errors.Is(err, tracker.ErrLostRace) {
		return errors.Join(gate.ErrCloseRace, err)
	}
	return err
}

type commandMaterializer struct {
	*tracker.Command
}

func (m commandMaterializer) Materialize(ctx context.Context, f symphony.Formula) error {
	return m.MaterializeFormula(ctx, f.Name, f.Path)
}
