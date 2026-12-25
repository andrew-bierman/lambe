package symphony

import "time"

// Progress is a read-only projection of a supervised issue, never scheduler state.
type Progress struct {
	IssueID string
	// Identifier is the tracker's display identifier when it differs from IssueID.
	Identifier string `json:",omitempty"`
	Title      string
	Phase      string
	Attempt    int
	Turn       int
	Thread     string
	Workspace  string
	WakeAt     time.Time
	LastGate   string
	Workflow   string
	// Host names the worker host running the issue; empty is this host.
	Host string `json:",omitempty"`
	// Stage lists the workflow stages running now, separated by ", ".
	Stage string `json:",omitempty"`
}

// phaseClaimLost ends the projection of a run whose claim another owner took.
const phaseClaimLost = "stopped: claim lost"

func (l *Loop) progress(s *session, phase string, retry *Retry) {
	if l.Observe == nil {
		return
	}
	p := Progress{IssueID: s.issue.ID, Title: s.issue.Title, Phase: phase, Attempt: s.attempt, Turn: s.turn, Thread: s.thread, Workspace: s.workspace, Host: s.host}
	if s.issue.Identifier != s.issue.ID {
		p.Identifier = s.issue.Identifier
	}
	const maxGatePreview = 2048
	p.LastGate = s.lastGate[:min(maxGatePreview, len(s.lastGate))]
	p.Workflow = s.wf.Name
	p.Stage = activeStages(s)
	if retry != nil {
		p.WakeAt = retry.At
	}
	l.Observe(p)
}
