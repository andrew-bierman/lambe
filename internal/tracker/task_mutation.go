package tracker

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// TaskMover replaces one task's workflow labels while it is open and unassigned.
type TaskMover interface {
	MoveTask(context.Context, string, string, []string) error
}

// TaskRemover closes or deletes an open, unassigned task.
type TaskRemover interface {
	RemoveTask(context.Context, string) error
}

// SupportsTaskMove verifies that Beads uses the guarded mixed-write lifecycle.
func (l *Local) SupportsTaskMove(ctx context.Context) bool {
	version, err := l.shell.Version(ctx)
	return err == nil && supportsTaskMove(version)
}

func supportsTaskMove(version string) bool {
	parts := strings.Split(bdVersionField(version), ".")
	if len(parts) != 3 {
		return false
	}
	values := [3]int{}
	for i, part := range parts {
		value, err := strconv.Atoi(part)
		if err != nil || part != strconv.Itoa(value) || value < 0 {
			return false
		}
		values[i] = value
	}
	major, minor, patch := values[0], values[1], values[2]
	return major > 1 || (major == 1 && (minor > 3 || minor == 3 && patch >= 4))
}

// MoveTask updates the destination and removes other workflow labels atomically.
func (l *Local) MoveTask(ctx context.Context, id, label string, remove []string) error {
	if err := validateMove(id, label, remove); err != nil {
		return err
	}
	if !l.SupportsTaskMove(ctx) {
		return fmt.Errorf("%w: guarded Beads move requires bd 1.3.4 or later", ErrUnsupported)
	}
	// bd 1.3.4 rejects a label-only guard. Restating the guarded open
	// status keeps it unchanged and routes the labels through its atomic patch.
	args := []string{"update", id, "--add-label=" + label, "--status", "open", "--if-status", "open", "--if-assignee", "", "--json"}
	for _, old := range remove {
		args = append(args, "--remove-label="+old)
	}
	return l.guardedTaskUpdate(ctx, args)
}

// RemoveTask closes the issue while retaining its references in Beads.
func (l *Local) RemoveTask(ctx context.Context, id string) error {
	if err := validateTaskID(id); err != nil {
		return err
	}
	return l.guardedTaskUpdate(ctx, []string{"update", id, "--status", "closed", "--if-status", "open", "--if-assignee", "", "--json"})
}

func (l *Local) guardedTaskUpdate(ctx context.Context, args []string) error {
	_, err := l.shell.run(ctx, LaneWrite, args)
	if classified := classifyExit(err); classified != nil {
		return classified
	}
	return err
}

// MoveTask requests the adapter's optional guarded routing-label update.
func (c *Command) MoveTask(ctx context.Context, id, label string, remove []string) error {
	if err := validateMove(id, label, remove); err != nil {
		return err
	}
	capabilities, err := c.Capabilities(ctx)
	if err != nil {
		return err
	}
	if !capabilities.MoveTask {
		return ErrUnsupported
	}
	return adapterWrite(ctx, c, "move_task", struct {
		ID         string   `json:"id"`
		Label      string   `json:"label"`
		Remove     []string `json:"remove_labels"`
		IfStatus   Status   `json:"if_status"`
		IfAssignee string   `json:"if_assignee"`
	}{id, label, remove, StatusOpen, ""})
}

// RemoveTask requests the adapter's optional atomic deletion.
func (c *Command) RemoveTask(ctx context.Context, id string) error {
	if err := validateTaskID(id); err != nil {
		return err
	}
	capabilities, err := c.Capabilities(ctx)
	if err != nil {
		return err
	}
	if !capabilities.DeleteTask {
		return ErrUnsupported
	}
	return adapterWrite(ctx, c, "delete_task", struct {
		ID         string `json:"id"`
		IfStatus   Status `json:"if_status"`
		IfAssignee string `json:"if_assignee"`
	}{id, StatusOpen, ""})
}

func validateMove(id, label string, remove []string) error {
	if err := validateTaskID(id); err != nil {
		return err
	}
	if label == "" || strings.ContainsAny(label, ", \t\r\n\x00") {
		return fmt.Errorf("invalid destination workflow label %q", label)
	}
	for _, old := range remove {
		if old == "" || strings.EqualFold(old, label) || strings.ContainsAny(old, ", \t\r\n\x00") {
			return fmt.Errorf("invalid source workflow label %q", old)
		}
	}
	return nil
}
