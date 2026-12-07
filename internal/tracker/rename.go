package tracker

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// TaskRenamer edits the title of an open, unassigned task.
type TaskRenamer interface {
	RenameTask(context.Context, string, string) error
}

// RenameTask replaces only the title, under Beads' atomic open/unassigned guard.
func (l *Local) RenameTask(ctx context.Context, id, title string) error {
	title, err := validatedTaskTitle(id, title)
	if err != nil {
		return err
	}
	_, err = l.shell.run(ctx, LaneWrite, []string{
		"update", id, "--title=" + title,
		"--if-status", StatusOpen.String(), "--if-assignee", "", "--json",
	})
	if classified := classifyExit(err); classified != nil {
		return classified
	}
	return err
}

// RenameTask uses the adapter's optional atomic title update.
func (c *Command) RenameTask(ctx context.Context, id, title string) error {
	title, err := validatedTaskTitle(id, title)
	if err != nil {
		return err
	}
	capabilities, err := c.Capabilities(ctx)
	if err != nil {
		return err
	}
	if !capabilities.RenameTask {
		return ErrUnsupported
	}
	return adapterWrite(ctx, c, "rename_task", struct {
		ID         string `json:"id"`
		Title      string `json:"title"`
		IfStatus   Status `json:"if_status"`
		IfAssignee string `json:"if_assignee"`
	}{id, title, StatusOpen, ""})
}

func validatedTaskTitle(id, title string) (string, error) {
	if strings.TrimSpace(id) == "" || strings.HasPrefix(id, "-") ||
		!utf8.ValidString(id) || strings.ContainsFunc(id, unicode.IsControl) {
		return "", fmt.Errorf("invalid task ID %q", id)
	}
	title = strings.TrimSpace(title)
	if title == "" || !utf8.ValidString(title) || strings.ContainsFunc(title, unicode.IsControl) {
		return "", fmt.Errorf("task title must be non-empty, valid text on one line")
	}
	return title, nil
}
