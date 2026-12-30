package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
)

// ghPageSize is how many items one board query returns.
const ghPageSize = 100

const ghItemsQuery = `query($statusField: String!, $ids: [ID!]!) {
  nodes(ids: $ids) {
    ... on ProjectV2Item {
      id
      isArchived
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
      status: fieldValueByName(name: $statusField) { ... on ProjectV2ItemFieldSingleSelectValue { name optionId field { ... on ProjectV2SingleSelectField { name id } } } }
      priority: fieldValueByName(name: "Priority") { ... on ProjectV2ItemFieldSingleSelectValue { name optionId field { ... on ProjectV2SingleSelectField { name id } } } }
    }
  }
}`

// readItemsByIDLocked reads the items a query names, falling back to the whole
// board when they cannot be read on their own.
func (p *GitHubProject) readItemsByIDLocked(ctx context.Context, ids []string) ([]projectItem, error) {
	if snap := snapshotFromContext(ctx); snap != nil {
		if entry, ok := snap.getEntry(p, p.writeGen); ok {
			p.meta = entry.meta
			return entry.items, nil
		}
	}
	items, ok, err := p.readKnownLocked(ctx, ids)
	if err != nil || ok {
		return items, err
	}
	return p.readItemsFreshLocked(ctx)
}

// readKnownLocked reads just the board items behind ids, as they are now. It
// reports false when only a whole-board read can answer: the board fits one
// query anyway, or an ID is not where the last board read had it.
func (p *GitHubProject) readKnownLocked(ctx context.Context, ids []string) ([]projectItem, bool, error) {
	last := p.pace.last
	if last == nil || len(last.items) < p.pace.targetFrom {
		return nil, false, nil
	}
	nodeIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		item := last.findItem(id)
		if item == nil || item.NodeID == "" {
			return nil, false, nil
		}
		nodeIDs = append(nodeIDs, item.NodeID)
	}
	items, ok, err := p.readNodesLocked(ctx, nodeIDs)
	if err != nil || !ok {
		return nil, false, err
	}
	for _, id := range ids {
		if p.findItem(items, id) == nil {
			return nil, false, nil
		}
	}
	return items, true, nil
}

// readStaleLocked reads again the items written since the reusable board.
func (p *GitHubProject) readStaleLocked(ctx context.Context) ([]projectItem, bool, error) {
	last := p.pace.last
	if last == nil || len(last.items) < p.pace.targetFrom {
		return nil, false, nil
	}
	nodeIDs := make([]string, 0, len(p.pace.stale))
	for nodeID := range p.pace.stale {
		nodeIDs = append(nodeIDs, nodeID)
	}
	slices.Sort(nodeIDs)
	return p.readNodesLocked(ctx, nodeIDs)
}

// readNodesLocked reads board items by node ID and puts them into the reusable
// board. It reports false when any of them cannot be read this way; an
// exhausted quota is the only error.
func (p *GitHubProject) readNodesLocked(ctx context.Context, nodeIDs []string) ([]projectItem, bool, error) {
	meta := p.pace.last.meta
	items := make([]projectItem, 0, len(nodeIDs))
	for chunk := range slices.Chunk(nodeIDs, ghPageSize) {
		args := []string{"api", "graphql", "-f", "query=" + ghItemsQuery, "-f", "statusField=" + p.cfg.StatusField}
		for _, id := range chunk {
			args = append(args, "-f", "ids[]="+id)
		}
		out, err := p.runGH(ctx, args...)
		if isRateLimit(err) {
			p.pace.refused()
			return nil, false, fmt.Errorf("github project read failed: %w: %w", ErrRateLimited, err)
		}
		var resp struct {
			Data struct {
				Nodes []*struct {
					ghItemNode
					IsArchived bool          `json:"isArchived"`
					Status     *ghFieldValue `json:"status"`
					Priority   *ghFieldValue `json:"priority"`
				} `json:"nodes"`
			} `json:"data"`
		}
		if err != nil || json.Unmarshal(out, &resp) != nil || len(resp.Data.Nodes) != len(chunk) {
			return nil, false, nil
		}
		for _, node := range resp.Data.Nodes {
			if node == nil || node.IsArchived {
				return nil, false, nil
			}
			for _, value := range []*ghFieldValue{node.Status, node.Priority} {
				if value != nil {
					node.FieldValues.Nodes = append(node.FieldValues.Nodes, *value)
				}
			}
			item, ok := p.itemFromNode(node.ghItemNode, meta)
			if !ok {
				return nil, false, nil
			}
			items = append(items, item)
		}
	}
	p.meta = meta
	p.spliceLocked(items)
	return items, true, nil
}

// spliceLocked updates the reusable board with items just read.
func (p *GitHubProject) spliceLocked(fresh []projectItem) {
	board := p.pace.board
	if board == nil {
		return
	}
	byNode := make(map[string]projectItem, len(fresh))
	for _, item := range fresh {
		byNode[item.NodeID] = item
		delete(p.pace.stale, item.NodeID)
	}
	items := slices.Clone(board.items)
	for i := range items {
		if item, ok := byNode[items[i].NodeID]; ok {
			items[i] = item
		}
	}
	p.pace.board = newSnapshotEntry(p, p.writeGen, items, board.meta)
}
