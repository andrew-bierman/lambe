package tracker

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCommandBrSQLiteEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "adapters", "br-sqlite", "lambe-br-sqlite"))
	if err != nil {
		t.Fatalf("resolve adapter path: %v", err)
	}
	dir := t.TempDir()
	cmd, err := NewCommand([]string{script}, dir, "lambe@go-e2e")
	if err != nil {
		t.Fatalf("NewCommand: %v", err)
	}

	ctx := context.Background()
	if err := cmd.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	created, err := cmd.CreateTask(ctx, "Go E2E SQLite task", []string{"pilot"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	ready, err := cmd.Dispatchable(ctx, DispatchQuery{Statuses: []Status{StatusReady}, Labels: []string{"pilot"}})
	if err != nil {
		t.Fatalf("Dispatchable: %v", err)
	}
	if len(ready) != 1 || ready[0].ID != created.ID {
		t.Fatalf("got ready=%+v, want [%s]", ready, created.ID)
	}
	claimed, err := cmd.Claim(ctx, created.ID)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if claimed.Status != StatusInProgress || claimed.Assignee != "lambe@go-e2e" {
		t.Fatalf("unexpected claimed issue: %+v", claimed)
	}
	if err := cmd.Heartbeat(ctx, created.ID); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	if err := cmd.Close(ctx, created.ID, "lambe@go-e2e", "green"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	status, err := cmd.IssueStatus(ctx, created.ID)
	if err != nil {
		t.Fatalf("IssueStatus: %v", err)
	}
	if status != StatusClosed {
		t.Fatalf("got status %q, want %q", status, StatusClosed)
	}
	events, err := cmd.Events(ctx, 0)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	if len(events) < 3 {
		t.Fatalf("expected >= 3 events, got %d", len(events))
	}
}
