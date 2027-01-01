// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/surface/tui"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// `lambe tui --bridge` serves the dashboard's data and task actions to an
// out-of-process UI as JSON lines: one hello object, then one reply per request.
// It hands out exactly what the built-in dashboard is wired to, so the two
// cannot drift. It exits when stdin closes.

type bridgeWorkflow struct {
	Name    string `json:"name"`
	Preview string `json:"preview"`
}

type bridgeHello struct {
	Bridge      int              `json:"bridge"`
	StallMillis int64            `json:"stall_after_ms"`
	TrackerPath string           `json:"tracker_path,omitempty"`
	Workflows   []bridgeWorkflow `json:"workflows,omitempty"`
	Queue       bool             `json:"queue"`
	Readiness   bool             `json:"readiness"`
	Rename      bool             `json:"rename"`
	Move        bool             `json:"move"`
	RemoveLabel string           `json:"remove_label,omitempty"`
}

type bridgeRequest struct {
	ID       int    `json:"id"`
	Op       string `json:"op"`
	Task     string `json:"task"`
	Title    string `json:"title"`
	Workflow string `json:"workflow"`
	Force    bool   `json:"force"`
}

type bridgeBlocker struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// bridgeRow is tracker.ReadinessRow with Blocked, which that type keeps off
// its own JSON.
type bridgeRow struct {
	ID       string          `json:"id"`
	Title    string          `json:"title"`
	Reason   string          `json:"reason"`
	Blocked  bool            `json:"blocked"`
	Blockers []bridgeBlocker `json:"blockers,omitempty"`
}

type bridgeReply struct {
	ID        int                  `json:"id"`
	Error     string               `json:"error,omitempty"`
	Missing   bool                 `json:"missing,omitempty"`
	Unchanged bool                 `json:"unchanged,omitempty"`
	Alive     bool                 `json:"alive,omitempty"`
	Snapshot  *daemon.LiveSnapshot `json:"snapshot,omitempty"`
	Rows      []bridgeRow          `json:"rows,omitempty"`
	Task      string               `json:"task,omitempty"`
}

type tuiBridge struct {
	path      string
	queue     func(string) (string, error)
	readiness func() ([]tracker.ReadinessRow, error)
	rename    func(string, string) error
	actions   tui.TaskActions
	workflows []tui.QueueWorkflow

	mu   sync.Mutex // guards the snapshot cache
	info os.FileInfo
	last daemon.LiveSnapshot
}

func (b *tuiBridge) snapshot(force bool) (reply bridgeReply) {
	b.mu.Lock()
	defer b.mu.Unlock()
	info, err := os.Stat(b.path)
	if err == nil && !force && b.info != nil && os.SameFile(b.info, info) &&
		b.info.ModTime().Equal(info.ModTime()) && b.info.Size() == info.Size() {
		return bridgeReply{Unchanged: true, Alive: daemon.LiveAlive(b.last)}
	}
	var snap daemon.LiveSnapshot
	var alive bool
	if err == nil {
		snap, alive, err = daemon.ReadLive(b.path)
	}
	if err != nil {
		b.info = nil
		return bridgeReply{Error: err.Error(), Missing: errors.Is(err, os.ErrNotExist)}
	}
	b.info, b.last = info, snap
	return bridgeReply{Snapshot: &snap, Alive: alive}
}

func (b *tuiBridge) handle(r bridgeRequest) bridgeReply {
	var reply bridgeReply
	var err error
	switch {
	case r.Op == "snapshot":
		reply = b.snapshot(r.Force)
	case r.Op == "readiness" && b.readiness != nil:
		var rows []tracker.ReadinessRow
		rows, err = b.readiness()
		for _, row := range rows {
			out := bridgeRow{ID: row.ID, Title: row.Title, Reason: row.Reason, Blocked: row.Blocked}
			for _, blocker := range row.Blockers {
				out.Blockers = append(out.Blockers, bridgeBlocker{blocker.ID, blocker.Title})
			}
			reply.Rows = append(reply.Rows, out)
		}
	case r.Op == "queue":
		queue := b.queue
		for _, w := range b.workflows {
			if w.Name == r.Workflow {
				queue = w.Queue
			}
		}
		if queue == nil {
			err = errors.New("task creation is unavailable")
		} else {
			reply.Task, err = queue(r.Title)
		}
	case r.Op == "rename" && b.rename != nil:
		err = b.rename(r.Task, r.Title)
	case r.Op == "move" && b.actions.Move != nil:
		err = b.actions.Move(r.Task, r.Workflow)
	case r.Op == "remove" && b.actions.Remove != nil:
		err = b.actions.Remove(r.Task)
	default:
		err = errors.New("unsupported operation: " + r.Op)
	}
	if err != nil {
		reply.Error = err.Error()
	}
	reply.ID = r.ID
	return reply
}

// serve answers requests until in closes or ctx ends. Task-store calls run
// concurrently so a slow one never holds up the snapshot poll.
func (b *tuiBridge) serve(ctx context.Context, stall time.Duration, trackerPath string, in io.Reader, out io.Writer) error {
	hello := bridgeHello{
		Bridge: 1, StallMillis: stall.Milliseconds(), TrackerPath: trackerPath,
		Queue: b.queue != nil, Readiness: b.readiness != nil, Rename: b.rename != nil,
		Move: b.actions.Move != nil,
	}
	if b.actions.Remove != nil {
		hello.RemoveLabel = b.actions.RemoveLabel
	}
	for _, w := range b.workflows {
		hello.Workflows = append(hello.Workflows, bridgeWorkflow{w.Name, w.Preview})
	}
	var write sync.Mutex
	encoder := json.NewEncoder(out)
	if err := encoder.Encode(hello); err != nil {
		return err
	}
	var pending sync.WaitGroup
	defer pending.Wait()
	lines := bufio.NewScanner(in)
	for ctx.Err() == nil && lines.Scan() {
		var request bridgeRequest
		if err := json.Unmarshal(lines.Bytes(), &request); err != nil {
			return usageError{err}
		}
		pending.Add(1)
		go func() {
			defer pending.Done()
			reply := b.handle(request)
			write.Lock()
			defer write.Unlock()
			if err := encoder.Encode(reply); err != nil {
				return // the UI is gone; its closed stdin ends the scan loop
			}
		}()
	}
	return lines.Err()
}
