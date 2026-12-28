package tracker

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
)

func TestTaskMutationsUseGuards(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bd")
	writeExecutable(t, bin, `#!/bin/sh
case "$*" in
"--version") echo "bd version 1.3.4"; exit 0 ;;
"update task-1 --add-label=new --status open --if-status open --if-assignee  --json --remove-label=old"|\
"update task-1 --status closed --if-status open --if-assignee  --json") exit 13 ;;
*) exit 2 ;;
esac
`)
	store, err := NewLocal(bin, dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MoveTask(t.Context(), "task-1", "new", []string{"old"}); !errors.Is(err, ErrLostRace) {
		t.Errorf("guarded move = %v, want ErrLostRace", err)
	}
	if err := store.RemoveTask(t.Context(), "task-1"); !errors.Is(err, ErrLostRace) {
		t.Errorf("guarded close = %v, want ErrLostRace", err)
	}
}

func TestCommandTaskMutationsRequireCapabilitiesAndSendGuards(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "adapter")
	writeExecutable(t, bin, `#!/bin/sh
IFS= read -r request
case "$request" in
'{"version":1,"method":"capabilities","actor":"test","params":{}}')
  if [ "$1" = supported ]; then
    echo '{"version":1,"result":{"move_task":true,"delete_task":true}}'
  else
    echo '{"version":1,"result":{}}'
  fi ;;
'{"version":1,"method":"move_task","actor":"test","params":{"id":"work","label":"new","remove_labels":["old"],"if_status":"open","if_assignee":""}}'|\
'{"version":1,"method":"delete_task","actor":"test","params":{"id":"work","if_status":"open","if_assignee":""}}')
  test "$1" = supported || exit 1
  echo '{"version":1,"result":{}}' ;;
*) exit 2 ;;
esac
`)
	for _, tc := range []struct {
		arg  string
		want error
	}{{"supported", nil}, {"unsupported", ErrUnsupported}} {
		store, err := NewCommand([]string{bin, tc.arg}, dir, "test")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.MoveTask(t.Context(), "work", "new", []string{"old"}); !errors.Is(err, tc.want) {
			t.Errorf("%s move = %v, want %v", tc.arg, err, tc.want)
		}
		if err := store.RemoveTask(t.Context(), "work"); !errors.Is(err, tc.want) {
			t.Errorf("%s delete = %v, want %v", tc.arg, err, tc.want)
		}
	}
}

func TestBDGuardedMoveAndClose(t *testing.T) {
	t.Parallel()
	store := newLocal(t, "lambe@move")
	ctx := t.Context()
	created, err := store.CreateTask(ctx, "Task to move", []string{"old", "unrelated"})
	if err != nil {
		t.Fatal(err)
	}
	id := created.ID
	if err := store.MoveTask(ctx, id, "new", []string{"old", "absent"}); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveTask(ctx, id); err != nil {
		t.Fatal(err)
	}
	rows, err := store.Dispatchable(ctx, DispatchQuery{IDs: []string{id}, IncludeClosed: true})
	if err != nil || len(rows) != 1 {
		t.Fatalf("closed task lookup = %+v, %v", rows, err)
	}
	if got := rows[0]; got.Title != created.Title || got.Status != StatusClosed ||
		!slices.Contains(got.Labels, "new") || !slices.Contains(got.Labels, "unrelated") || slices.Contains(got.Labels, "old") {
		t.Fatalf("move or close changed unrelated task fields: %+v", got)
	}
	claimed, err := store.CreateTask(ctx, "Claimed task", []string{"old"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Claim(ctx, claimed.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.MoveTask(ctx, claimed.ID, "new", []string{"old"}); !errors.Is(err, ErrLostRace) {
		t.Errorf("move on claimed task = %v, want ErrLostRace", err)
	}
	if err := store.RemoveTask(ctx, claimed.ID); !errors.Is(err, ErrLostRace) {
		t.Errorf("close on claimed task = %v, want ErrLostRace", err)
	}
	rows, err = store.Dispatchable(ctx, DispatchQuery{IDs: []string{claimed.ID}})
	if err != nil || len(rows) != 1 || rows[0].Status != StatusInProgress ||
		!slices.Contains(rows[0].Labels, "old") || slices.Contains(rows[0].Labels, "new") {
		t.Fatalf("stale guards changed claimed task: %+v, %v", rows, err)
	}
}

func TestGuardedMoveRejectsUnsupportedBdBeforeWriting(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bd")
	writeExecutable(t, bin, `#!/bin/sh
if [ "$1" = --version ]; then
  echo "bd version 1.3.3"
  exit 0
fi
exit 2
`)
	store, err := NewLocal(bin, dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MoveTask(t.Context(), "task-1", "new", []string{"old"}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("older Beads move = %v, want ErrUnsupported", err)
	}
	for _, version := range []string{"garbage", "bd version 1.3", "bd version 1.3.4-dev", "bd version 1.3.3", "bd version 0.9.9"} {
		if supportsTaskMove(version) {
			t.Errorf("unverified version %q supports guarded move", version)
		}
	}
}
