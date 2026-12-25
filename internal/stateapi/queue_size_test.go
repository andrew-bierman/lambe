package stateapi

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/httpstate"
)

// queueSource serves one queue; the other sections are empty.
type queueSource struct{ queue httpstate.Queue }

func (queueSource) Snapshot() httpstate.Snapshot              { return httpstate.Snapshot{} }
func (queueSource) Issue(string) (httpstate.IssueState, bool) { return httpstate.IssueState{}, false }
func (s queueSource) Queue() httpstate.Queue                  { return s.queue }
func (queueSource) History() httpstate.History                { return httpstate.History{} }
func (queueSource) Identity() httpstate.Daemon                { return httpstate.Daemon{} }
func (queueSource) Refresh() bool                             { return false }

// TestLargeQueueStaysReadable reads a big backlog from the real server.
// Beads limits ready tasks but reports every blocked one, so the queue
// document grows with the task store.
func TestLargeQueueStaysReadable(t *testing.T) {
	const tasks = 6000
	src := queueSource{}
	for i := range tasks {
		src.queue.Rows = append(src.queue.Rows, httpstate.QueueRow{
			ID: fmt.Sprintf("project-%d", i), Title: strings.Repeat("t", 80), Blocked: true, Reason: "blocked by 1 open task",
			Blockers: []httpstate.QueueBlocker{{ID: "project-epic", Title: strings.Repeat("b", 60)}},
		})
	}
	ln, err := httpstate.ListenLoopback()
	if err != nil {
		t.Fatal(err)
	}
	srv := httpstate.New(src, ln)
	served := make(chan error, 1)
	go func() { served <- srv.Start() }()
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
		if err := <-served; err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	c, err := NewClient(endpointFor(srv.Addr().String()))
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Queue(t.Context())
	if err != nil {
		t.Fatalf("queue of %d tasks: %v", tasks, err)
	}
	if len(got.Rows) != tasks {
		t.Fatalf("got %d rows, want %d", len(got.Rows), tasks)
	}
}
