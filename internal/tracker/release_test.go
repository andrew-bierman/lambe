package tracker

import (
	"errors"
	"testing"
)

// TestBDReleaseAfterTheIssueWasParked covers an operator who blocks, parks, or
// deletes an issue while Lambe works on it. bd refuses to unclaim it, and the
// loop retries any release error other than ErrNotOwner forever.
func TestBDReleaseAfterTheIssueWasParked(t *testing.T) {
	t.Parallel()
	l := newLocal(t, "lambe@test")
	for name, change := range map[string][]string{
		"blocked":  {"update", "", "--status", "blocked"},
		"deferred": {"update", "", "--status", "deferred"},
		"deleted":  {"delete", "", "--force"},
	} {
		id := mkIssue(t, l, name)
		if _, err := l.Claim(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		change[1] = id
		if _, err := l.shell.run(t.Context(), LaneWrite, change); err != nil {
			t.Fatal(err)
		}
		if err := l.Release(t.Context(), id); !errors.Is(err, ErrNotOwner) {
			t.Errorf("release of a %s issue = %v, want ErrNotOwner", name, err)
		}
		if name == "deleted" {
			continue
		}
		if got := showIssue(t, l, id); got.Status.String() != name {
			t.Errorf("release moved a %s issue to %s", name, got.Status)
		}
	}
}
