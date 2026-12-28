package stateapi

import (
	"context"
	"errors"
	"fmt"

	"github.com/andrew-bierman/lambe/internal/httpstate"
)

// ErrNotNeedsHuman reports that the requested issue is not in the state
// snapshot's needs-human section.
var ErrNotNeedsHuman = errors.New("stateapi: issue is not parked in needs-human")

// NeedsHumanFindings returns the structured review-gate findings the daemon
// surfaces for a task parked in needs-human. An issue parked for another
// reason yields an empty slice and a nil error; an issue absent from the
// needs-human section returns ErrNotNeedsHuman.
func (c *Client) NeedsHumanFindings(ctx context.Context, issue string) ([]httpstate.ReviewFindingDTO, error) {
	snap, err := c.State(ctx)
	if err != nil {
		return nil, err
	}
	for _, nh := range snap.NeedsHuman {
		if nh.Issue == issue {
			return append([]httpstate.ReviewFindingDTO(nil), nh.Findings...), nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrNotNeedsHuman, issue)
}
