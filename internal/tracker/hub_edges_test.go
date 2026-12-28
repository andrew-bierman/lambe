package tracker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// peers returns two actors sharing one real tracker.
func peers(t *testing.T) (a, b *Local) {
	t.Helper()
	a = newLocal(t, "lambe@a")
	b, err := NewLocal(a.bin, a.dir, "lambe@b")
	if err != nil {
		t.Fatal(err)
	}
	return a, b
}

func showIssue(t *testing.T, l *Local, id string) Issue {
	t.Helper()
	res, err := l.shell.Show(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	issue, err := decodeOneIssue(res.Data)
	if err != nil {
		t.Fatal(err)
	}
	return issue
}

// TestBDContendersShareOneClaim races two daemons for one task, then checks
// that every write by the loser is fenced off the winner's claim.
func TestBDContendersShareOneClaim(t *testing.T) {
	t.Parallel()
	a, b := peers(t)
	id := mkIssue(t, a, "contended")
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, l := range []*Local{a, b} {
		wg.Go(func() { _, errs[i] = l.Claim(t.Context(), id) })
	}
	wg.Wait()
	winner, loser, lost := a, b, errs[1]
	if errs[0] != nil {
		winner, loser, lost = b, a, errs[0]
	}
	if errs[0] != nil && errs[1] != nil || !errors.Is(lost, ErrLostRace) {
		t.Fatalf("claims = %v, want one winner and one ErrLostRace", errs)
	}
	for name, err := range map[string]error{
		"heartbeat": loser.Heartbeat(t.Context(), id),
		"release":   loser.Release(t.Context(), id),
		"defer":     loser.Defer(t.Context(), id, time.Now().Add(time.Hour), "not mine"),
	} {
		if !errors.Is(err, ErrNotOwner) {
			t.Errorf("loser %s = %v, want ErrNotOwner", name, err)
		}
	}
	if got := showIssue(t, winner, id); got.Status != StatusInProgress || got.Assignee != winner.actor {
		t.Fatalf("claim after the loser's writes: %s held by %q", got.Status, got.Assignee)
	}
	if err := winner.Heartbeat(t.Context(), id); err != nil {
		t.Fatalf("winner heartbeat: %v", err)
	}
}

// TestBDDeferIsGuarded pins which issues a defer may park.
func TestBDDeferIsGuarded(t *testing.T) {
	t.Parallel()
	a, _ := peers(t)
	until := time.Now().Add(time.Hour)

	owned := mkIssue(t, a, "owned")
	if _, err := a.Claim(t.Context(), owned); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second defer starts from "deferred"
		if err := a.Defer(t.Context(), owned, until, "provider limit"); err != nil {
			t.Fatalf("defer own claim: %v", err)
		}
	}
	if got := showIssue(t, a, owned); got.Status != StatusDeferred {
		t.Fatalf("own claim is %s, want deferred", got.Status)
	}

	closed := mkIssue(t, a, "closed")
	if _, err := a.Claim(t.Context(), closed); err != nil {
		t.Fatal(err)
	}
	if _, err := a.shell.Update(t.Context(), UpdateRequest{ID: closed, Status: StatusClosed}); err != nil {
		t.Fatal(err)
	}
	if err := a.Defer(t.Context(), closed, until, "late"); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("defer of a closed issue = %v, want ErrNotOwner", err)
	}
	if got := showIssue(t, a, closed); got.Status != StatusClosed {
		t.Fatalf("defer reopened a closed issue as %s", got.Status)
	}
}

// TestBDBatchCommentWithLineBreaks applies multi-line reasons through bd's
// one-line-per-command batch grammar.
func TestBDBatchCommentWithLineBreaks(t *testing.T) {
	t.Parallel()
	a, _ := peers(t)
	first, second, bystander := mkIssue(t, a, "first"), mkIssue(t, a, "second"), mkIssue(t, a, "bystander")
	for id, reason := range map[string]string{first: "tests pass\nlint clean", second: "done\nclose\t" + bystander} {
		if err := a.QueueClose(id, reason); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.FlushWrites(t.Context()); err != nil {
		t.Fatalf("flush: %v", err)
	}
	for id, want := range map[string]Status{first: StatusClosed, second: StatusClosed, bystander: StatusOpen} {
		if got := showIssue(t, a, id); got.Status != want {
			t.Errorf("%s is %s, want %s", id, got.Status, want)
		}
	}
}

// TestBatchTokenLineBreakCannotStartACommand covers a token with no other
// character that would force quoting.
func TestBatchTokenLineBreakCannotStartACommand(t *testing.T) {
	t.Parallel()
	line, err := BatchClose("x-1", "done\r\n#ok").Render()
	if err != nil || line != `close x-1 "done #ok"` {
		t.Fatalf("render = %q, %v", line, err)
	}
}

type heartbeatError struct {
	fakeTransport
	text string
}

func (h *heartbeatError) Heartbeat(context.Context, string) (Result, error) {
	return Result{}, &ExitError{Code: 1, Stderr: h.text}
}

// TestHeartbeatOutageIsNotClaimLoss pins that only bd's ownership refusals
// stop a worker; an outage must leave it running.
func TestHeartbeatOutageIsNotClaimLoss(t *testing.T) {
	t.Parallel()
	for text, lost := range map[string]bool{
		"heartbeat hq-1: issue already claimed by b":                      true,
		"heartbeat hq-1: issue not claimable: hq-1 status open":           true,
		"heartbeat hq-claim-9: dial tcp 127.0.0.1:3307: connection reset": false,
		"heartbeat hq-1: commit: failed to release connection":            false,
		"heartbeat hq-1: database is busy, please retry":                  false,
	} {
		err := NewBeads(&heartbeatError{text: text}, "lambe@test").Heartbeat(t.Context(), "hq-1")
		if err == nil || errors.Is(err, ErrNotOwner) != lost {
			t.Errorf("%q: got %v, want claim lost = %v", text, err, lost)
		}
	}
}

type replyTransport struct {
	fakeTransport
	data string
}

func (r *replyTransport) Update(context.Context, UpdateRequest) (Result, error) {
	return Result{Data: []byte(r.data)}, nil
}

// TestClaimRejectsReplyWithoutAnIssue pins that a malformed success is an
// error, not a claim on an issue with an empty id.
func TestClaimRejectsReplyWithoutAnIssue(t *testing.T) {
	t.Parallel()
	for _, data := range []string{"null", "{}", `{"ok":true}`, "[{}]", "[]", "", `[{"id":"x-1"`} {
		if issue, err := NewBeads(&replyTransport{data: data}, "lambe@test").Claim(t.Context(), "x-1"); err == nil {
			t.Errorf("reply %q accepted as claim %+v", data, issue)
		}
	}
}

type slowBatch struct {
	fakeTransport
	entered, resume chan struct{}
	batches         [][]BatchOp
}

func (s *slowBatch) Batch(_ context.Context, ops []BatchOp) (Result, error) {
	s.batches = append(s.batches, ops)
	if len(s.batches) == 1 {
		close(s.entered)
		<-s.resume
	}
	return Result{}, nil
}

// TestFlushKeepsWritesQueuedMeanwhile queues a write while a batch is in
// flight; it must go out exactly once, with the next flush.
func TestFlushKeepsWritesQueuedMeanwhile(t *testing.T) {
	t.Parallel()
	tr := &slowBatch{entered: make(chan struct{}), resume: make(chan struct{})}
	b := NewBeads(tr, "lambe@test")
	if err := b.QueueClose("x-1", ""); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- b.FlushWrites(t.Context()) }()
	<-tr.entered
	if err := b.QueueClose("x-2", ""); err != nil {
		t.Fatal(err)
	}
	close(tr.resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := b.BufferedWrites(); got != 1 {
		t.Fatalf("%d writes buffered after the flush, want the late one", got)
	}
	if err := b.FlushWrites(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(tr.batches) != 2 || len(tr.batches[1]) != 1 || tr.batches[1][0].ID != "x-2" {
		t.Fatalf("batches = %+v, want x-1 then x-2", tr.batches)
	}
}

// TestCompletedCallSurvivesALingeringDescendant covers a bd or adapter that
// commits, answers, and exits zero while a helper it started keeps stdout
// open. Reporting failure would strand a claim the store says we hold.
func TestCompletedCallSurvivesALingeringDescendant(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bd := filepath.Join(dir, "bd")
	writeExecutable(t, bd, "#!/bin/sh\nsleep 5 &\necho '{\"data\":[{\"id\":\"x-1\",\"status\":\"in_progress\",\"assignee\":\"lambe@test\"}]}'\n")
	adapter := filepath.Join(dir, "adapter")
	writeExecutable(t, adapter, "#!/bin/sh\nread -r _\nsleep 5 &\necho '{\"version\":1,\"result\":{\"ID\":\"x-1\",\"Status\":\"in_progress\",\"Assignee\":\"lambe@test\"}}'\n")
	command, err := NewCommand([]string{adapter}, dir, "lambe@test")
	if err != nil {
		t.Fatal(err)
	}
	for name, claim := range map[string]func(context.Context, string) (Issue, error){
		"bd":      NewBeads(NewShellTransport(bd, dir, "lambe@test"), "lambe@test").Claim,
		"adapter": command.Claim,
	} {
		if issue, err := claim(t.Context(), "x-1"); err != nil || issue.ID != "x-1" {
			t.Errorf("%s claim = %+v, %v", name, issue, err)
		}
	}
}

// TestBDClaimRecoversAfterFailedCalls drives one tracker through an outage:
// failed calls must leave no slot, buffer or prefix state behind.
func TestBDClaimRecoversAfterFailedCalls(t *testing.T) {
	t.Parallel()
	a, _ := peers(t)
	id := mkIssue(t, a, "outage")
	if err := a.QueueClose(id, "after recovery"); err != nil {
		t.Fatal(err)
	}
	store, away := filepath.Join(a.dir, ".beads"), filepath.Join(a.dir, "beads-away")
	if err := os.Rename(store, away); err != nil {
		t.Fatal(err)
	}
	for range DefaultMaxConcurrency + 1 {
		if err := a.Heartbeat(t.Context(), id); err == nil || errors.Is(err, ErrNotOwner) {
			t.Fatalf("heartbeat during outage = %v, want a plain failure", err)
		}
	}
	if err := a.FlushWrites(t.Context()); err == nil {
		t.Fatal("flush during outage succeeded")
	}
	if err := os.RemoveAll(store); err != nil { // anything bd left at the empty path
		t.Fatal(err)
	}
	if err := os.Rename(away, store); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Claim(t.Context(), id); err != nil {
		t.Fatalf("claim after recovery: %v", err)
	}
	if err := a.FlushWrites(t.Context()); err != nil {
		t.Fatalf("flush after recovery: %v", err)
	}
	if got := showIssue(t, a, id); got.Status != StatusClosed || !strings.HasSuffix(got.ID, "outage") {
		t.Fatalf("queued close not applied after recovery: %+v", got)
	}
}
