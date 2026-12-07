package tui

import (
	"slices"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/daemon"
)

func newSnapshotModel(snapshot daemon.LiveSnapshot, alive bool) *Model {
	model := New("")
	model.snapshotOnly = true
	model.keys.Copy.SetEnabled(false)
	model.keys.Open.SetEnabled(false)
	model.keys.OpenEditor.SetEnabled(false)
	model.keys.Refresh.SetEnabled(false)
	snapshot.PID = 0
	snapshot.Identity = ""
	if snapshot.UpdatedAt.IsZero() {
		snapshot.UpdatedAt = time.Now()
	}
	captured := snapshot.UpdatedAt
	model.now = func() time.Time { return captured }
	// Keep snapshot text inert, even where live runs use these fields for
	// workspace, shell, or agent-session actions.
	snapshot.Runs = snapshotRunText(snapshot.Runs)
	snapshot.History = snapshotRunText(snapshot.History)
	model.Update(snapshotMsg{snapshot: snapshot, alive: alive})
	return model
}

func snapshotRunText(runs []daemon.LiveRun) []daemon.LiveRun {
	out := slices.Clone(runs)
	for i := range out {
		run := &out[i]
		run.Workspace, run.Thread = "", ""
		run.IssueID = truncate(oneLine(run.IssueID), 128)
		run.Title = truncate(oneLine(run.Title), 256)
		run.Phase = truncate(oneLine(run.Phase), 128)
		run.Workflow = truncate(oneLine(run.Workflow), 128)
		run.LastGate = snapshotText(run.LastGate, 4096)
		run.Tail = snapshotText(run.Tail, 16<<10)
	}
	return out
}

func snapshotText(s string, maxBytes int) string {
	s = cleanTaskText(s)
	if len(s) > maxBytes {
		s = strings.ToValidUTF8(s[len(s)-maxBytes:], "�")
	}
	return s
}
