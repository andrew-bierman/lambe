package tracker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLocalRenameUsesAtomicOpenUnassignedGuard(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bd")
	writeExecutable(t, bin, `#!/bin/sh
printf called > marker
[ "$#" = 8 ] || exit 2
[ "$1" = update ] && [ "$2" = task-1 ] && [ "$3" = "--title=--new title" ] || exit 2
[ "$4" = --if-status ] && [ "$5" = open ] && [ "$6" = --if-assignee ] && [ "$7" = "" ] && [ "$8" = --json ] || exit 2
printf 'guard precondition failed\n' >&2
exit 13
`)
	local, err := NewLocal(bin, dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ id, title string }{
		{"--claim", "Valid task"},
		{"task-1", " "},
		{"task-1", "two\nlines"},
		{"task-1", "escape\x1b"},
	} {
		if err := local.RenameTask(t.Context(), tc.id, tc.title); err == nil {
			t.Errorf("invalid rename %q/%q passed", tc.id, tc.title)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "marker")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid rename invoked bd: %v", err)
	}
	if err := local.RenameTask(t.Context(), "task-1", " --new title "); !errors.Is(err, ErrLostRace) {
		t.Fatalf("guarded rename = %v, want ErrLostRace", err)
	}
}

func TestCommandRenameRequiresCapabilityAndSendsGuard(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "adapter")
	writeExecutable(t, bin, `#!/bin/sh
IFS= read -r request
case "$request" in
'{"version":1,"method":"capabilities","actor":"test","params":{}}')
  if [ "$1" = supported ]; then
    echo '{"version":1,"result":{"rename_task":true}}'
  else
    echo '{"version":1,"result":{}}'
  fi ;;
'{"version":1,"method":"rename_task","actor":"test","params":{"id":"work","title":"Revised","if_status":"open","if_assignee":""}}')
  if [ "$1" = supported ]; then
    echo '{"version":1,"result":{}}'
  else
    exit 1
  fi ;;
*) exit 2 ;;
esac
`)
	for _, tc := range []struct {
		arg  string
		want error
	}{{"supported", nil}, {"unsupported", ErrUnsupported}} {
		adapter, err := NewCommand([]string{bin, tc.arg}, dir, "test")
		if err != nil {
			t.Fatal(err)
		}
		if err := adapter.RenameTask(t.Context(), "work", "Revised"); !errors.Is(err, tc.want) {
			t.Errorf("%s rename = %v, want %v", tc.arg, err, tc.want)
		}
	}
}

func TestBDRenameTaskLeavesClaimsAndOtherTaskFieldsIntact(t *testing.T) {
	t.Parallel()
	local := newLocal(t, "lambe@rename")
	ctx := t.Context()
	created, err := local.CreateTask(ctx, "Original title", []string{"keep-label"})
	if err != nil {
		t.Fatal(err)
	}
	if err := local.RenameTask(ctx, created.ID, "--new title"); err != nil {
		t.Fatal(err)
	}
	if _, err := local.Claim(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	if err := local.RenameTask(ctx, created.ID, "Overwrite"); !errors.Is(err, ErrLostRace) {
		t.Fatalf("rename on active claim = %v, want ErrLostRace", err)
	}
	rows, err := local.Dispatchable(ctx, DispatchQuery{IDs: []string{created.ID}})
	if err != nil || len(rows) != 1 {
		t.Fatalf("lookup = %+v, %v", rows, err)
	}
	if got := rows[0]; got.Title != "--new title" || got.Status != StatusInProgress ||
		got.Assignee != "lambe@rename" || len(got.Labels) != 1 || got.Labels[0] != "keep-label" {
		t.Fatalf("task changed beyond approved title or claim: %+v", got)
	}
}
