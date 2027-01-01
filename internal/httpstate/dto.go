// Package httpstate exposes the Symphony spec §13.7 optional read-only HTTP
// state surface: GET /api/v1/state, GET /api/v1/{issue_identifier}, and
// POST /api/v1/refresh, plus the additive queue and history reads the
// operator views need (GET /api/v1/queue, GET /api/v1/history). It is
// stdlib-only and intended to be wired to the daemon's state source.
package httpstate

// SchemaVersion is the wire schema version carried by every response DTO.
const SchemaVersion = 1

// maxTailBytes bounds the output tail served with an issue: full output
// lives with the run's artifacts, never in the response body.
const maxTailBytes = 4096

// DaemonDTO identifies the daemon behind a response: so a client can always
// tell which daemon it is attached to. Empty optional fields mean the
// daemon could not determine them; they are never fabricated.
type DaemonDTO struct {
	// PID is the serving process id.
	PID int `json:"pid"`
	// Identity identifies this process incarnation (pid alone is
	// recyclable); empty when the platform cannot provide one.
	Identity string `json:"identity,omitempty"`
	// Machine is the daemon's configured dispatch identity.
	Machine string `json:"machine,omitempty"`
	// Version is the daemon build version.
	Version string `json:"version,omitempty"`
	// ConfigPath is the configuration file the daemon loaded; empty when
	// it ran without one.
	ConfigPath string `json:"config_path,omitempty"`
	// Actor is the daemon's tracker identity for claims and heartbeats
	// (additive).
	Actor string `json:"actor,omitempty"`
}

// SnapshotResponse is the DTO for GET /api/v1/state.
type SnapshotResponse struct {
	// SchemaVersion is the version of this wire schema.
	SchemaVersion int `json:"schema_version"`
	// Daemon identifies the serving daemon.
	Daemon DaemonDTO `json:"daemon"`
	// Runs are the supervised runs, in report order.
	Runs []RunDTO `json:"runs"`
	// DeferredUntil is the time the supervisor deferred its next action, if
	// any, in RFC 3339 format; empty when not deferred.
	DeferredUntil string `json:"deferred_until,omitempty"`
	// WakeAt is the time the supervisor will wake to re-evaluate state, if
	// known, in RFC 3339 format; empty when unset.
	WakeAt string `json:"wake_at,omitempty"`
	// NeedsHuman lists items awaiting human attention.
	NeedsHuman []NeedsHumanDTO `json:"needs_human"`
	// GateRejections is the recent gate rejection history, oldest first.
	GateRejections []GateRejectionDTO `json:"gate_rejections"`
	// RunsAsOf is when the runs section was read, RFC 3339; the in-memory
	// registry is read per request, so it is the serve time.
	RunsAsOf string `json:"runs_as_of,omitempty"`
	// NeedsHumanAsOf is when the needs-human section was read from the
	// tracker, RFC 3339; empty before the daemon's first read.
	NeedsHumanAsOf string `json:"needs_human_as_of,omitempty"`
	// GateRejectionsAsOf is when the gate-rejection section was read, RFC
	// 3339; empty before the daemon's first read.
	GateRejectionsAsOf string `json:"gate_rejections_as_of,omitempty"`
	// TickAt is the daemon loop heartbeat, RFC 3339: stamped at the start
	// and end of every daemon cycle. A stale value on a live daemon means a
	// wedged loop. Empty before the first cycle or from an older daemon
	// (additive).
	TickAt string `json:"tick_at,omitempty"`
	// StallAfterSeconds is the single stall threshold (supervisor.stall_after)
	// behind every run's stalled flag; omitted when unknown (additive).
	StallAfterSeconds int `json:"stall_after_seconds,omitempty"`
	// CodexTotals is the aggregate usage since the daemon started, under its
	// Symphony §13.7 name; absent when the source does not track it
	// (additive).
	CodexTotals *UsageTotalsDTO `json:"codex_totals,omitempty"`
	// RateLimits is the latest rate-limit telemetry any agent reported;
	// absent until one does (additive).
	RateLimits *RateLimitsDTO `json:"rate_limits,omitempty"`
}

// UsageTotalsDTO is the token usage and agent runtime of one daemon life.
type UsageTotalsDTO struct {
	// InputTokens is the sum of input tokens over every conversation.
	InputTokens int64 `json:"input_tokens"`
	// OutputTokens is the sum of output tokens over every conversation.
	OutputTokens int64 `json:"output_tokens"`
	// TotalTokens is the sum of the agents' own totals.
	TotalTokens int64 `json:"total_tokens"`
	// SecondsRunning is the time agents spent on turns, open turns included.
	SecondsRunning float64 `json:"seconds_running"`
}

// RateLimitsDTO is one provider bucket's rate-limit telemetry.
type RateLimitsDTO struct {
	// ID identifies the bucket.
	ID string `json:"id,omitempty"`
	// Name is the provider's display name for the bucket.
	Name string `json:"name,omitempty"`
	// ReachedType is the provider's reason that a limit was reached.
	ReachedType string `json:"reached_type,omitempty"`
	// Primary is the bucket's first window.
	Primary *RateLimitWindowDTO `json:"primary,omitempty"`
	// Secondary is the bucket's second window.
	Secondary *RateLimitWindowDTO `json:"secondary,omitempty"`
}

// RateLimitWindowDTO is one provider usage window.
type RateLimitWindowDTO struct {
	// UsedPercent is the share of the window already consumed.
	UsedPercent int `json:"used_percent"`
	// WindowSeconds is the window length.
	WindowSeconds int64 `json:"window_seconds,omitempty"`
	// ResetsAt is when the window resets, RFC 3339.
	ResetsAt string `json:"resets_at,omitempty"`
}

// RunDTO describes one supervised run in the snapshot.
type RunDTO struct {
	// Issue is the issue identifier the run is working on.
	Issue string `json:"issue"`
	// Identifier is the tracker's display identifier; absent when it is the
	// same as Issue (additive).
	Identifier string `json:"identifier,omitempty"`
	// Session identifies the harness session, if any.
	Session string `json:"session,omitempty"`
	// Attempt is the attempt number for this issue, starting at 1.
	Attempt int `json:"attempt"`
	// State is the run state name (e.g. "running", "waiting", "stopped").
	State string `json:"state"`
	// LastEventAge is the human-readable age of the last observed event
	// (e.g. "5s"); "n/a" when no event has been observed.
	LastEventAge string `json:"last_event_age"`
	// LastEventAt is when the last event for this run was observed, RFC
	// 3339; the machine-readable counterpart of last_event_age, empty when
	// no event has been observed.
	LastEventAt string `json:"last_event_at,omitempty"`
	// Phase is the operator-facing supervision phase (e.g. "running",
	// "gating", "stopped: gate red"); richer than state and displayed
	// alongside it. Empty when the projection has not observed the run.
	Phase string `json:"phase,omitempty"`
	// Workflow is the named workflow the run executes (additive).
	Workflow string `json:"workflow,omitempty"`
	// Machine and Actor are the daemon identity that owns the run
	// (additive).
	Machine string `json:"machine,omitempty"`
	Actor   string `json:"actor,omitempty"`
	// LastActivityAt is the last agent event of any kind (tool, message,
	// diagnostic), RFC 3339; empty when none was observed (additive).
	LastActivityAt string `json:"last_activity_at,omitempty"`
	// Stalled is true when the run is running and its freshest sign of life
	// (activity or supervisor progress) is older than the snapshot's
	// stall_after_seconds. Deferred, gating-wait, and finished runs are
	// never stalled. Always present (additive).
	Stalled bool `json:"stalled"`
}

// NeedsHumanDTO describes one item awaiting human attention.
type NeedsHumanDTO struct {
	// Issue is the issue identifier the item concerns.
	Issue string `json:"issue"`
	// Title is the issue title. Additive.
	Title string `json:"title,omitempty"`
	// Reason is why the item needs a human: the reason the escalation
	// recorded in the tracker, or the last gate output summary when no
	// recorded reason exists. Never a placeholder; empty only when no
	// record carries a reason at all.
	Reason string `json:"reason"`
	// Detail is a human-readable explanation.
	Detail string `json:"detail,omitempty"`
	// Since is when the item was raised, in RFC 3339 format; empty when
	// the record does not carry a time.
	Since string `json:"since,omitempty"`
	// Findings are the structured review-gate findings stored for the task
	// when review cycles parked it; absent for non-review escalations.
	// Additive.
	Findings []ReviewFindingDTO `json:"findings,omitempty"`
}

// ReviewFindingDTO is one structured finding from a failed review cycle.
type ReviewFindingDTO struct {
	// Severity is the finding's severity label when the reviewer supplied one.
	Severity string `json:"severity,omitempty"`
	// File is the repository-relative path the finding concerns.
	File string `json:"file,omitempty"`
	// Line is the 1-based line in File; absent when the finding is not
	// line-specific.
	Line int `json:"line,omitempty"`
	// Message is the actionable problem statement.
	Message string `json:"message,omitempty"`
	// Suggestion is the reviewer's proposed fix, when supplied.
	Suggestion string `json:"suggestion,omitempty"`
}

// GateRejectionDTO records one verified-completion gate rejection.
type GateRejectionDTO struct {
	// Issue is the issue identifier the rejection concerns.
	Issue string `json:"issue"`
	// Gate names the gate that rejected (e.g. "gh:pr"); empty when the
	// source record does not carry the gate kind — it is never guessed.
	Gate string `json:"gate,omitempty"`
	// Reason is the rejection reason.
	Reason string `json:"reason"`
	// At is when the rejection occurred, in RFC 3339 format; empty when
	// the source record does not carry a time — it is never guessed.
	At string `json:"at,omitempty"`
}

// IssueResponse is the DTO for GET /api/v1/{issue_identifier}.
type IssueResponse struct {
	// SchemaVersion is the version of this wire schema.
	SchemaVersion int `json:"schema_version"`
	// Daemon identifies the serving daemon.
	Daemon DaemonDTO `json:"daemon"`
	// Issue is the issue the response describes; it differs from the
	// requested segment when that was a display identifier.
	Issue string `json:"issue"`
	// Identifier is the tracker's display identifier; absent when it is the
	// same as Issue (additive).
	Identifier string `json:"identifier,omitempty"`
	// State is the issue's current state name.
	State string `json:"state"`
	// Attempt is the current attempt number for the issue.
	Attempt int `json:"attempt"`
	// Session identifies the active harness session, if any.
	Session string `json:"session,omitempty"`
	// LastEventAge is the human-readable age of the last observed event;
	// "n/a" when no event has been observed.
	LastEventAge string `json:"last_event_age"`
	// LastEventAt is when the last event was observed, RFC 3339; empty
	// when no event has been observed.
	LastEventAt string `json:"last_event_at,omitempty"`
	// Summary is a short human-readable status summary.
	Summary string `json:"summary,omitempty"`
	// Phase is the operator-facing supervision phase, richer than State;
	// empty when the projection has not observed the issue.
	Phase string `json:"phase,omitempty"`
	// Turn is the current conversation turn within the attempt.
	Turn int `json:"turn,omitempty"`
	// Thread is the harness conversation the run continues.
	Thread string `json:"thread,omitempty"`
	// Workspace is the run's working directory.
	Workspace string `json:"workspace,omitempty"`
	// Workflow is the named workflow the run executes.
	Workflow string `json:"workflow,omitempty"`
	// WakeAt is when a deferred run wakes, RFC 3339; empty unless
	// deferred.
	WakeAt string `json:"wake_at,omitempty"`
	// LastGate is a bounded preview of the last gate output.
	LastGate string `json:"last_gate,omitempty"`
	// Tail is at most 4KB of the run's most recent output; full output
	// lives in artifacts, never here.
	Tail string `json:"tail,omitempty"`
	// TailTruncated reports whether the tail was cut at the 4KB bound.
	TailTruncated bool `json:"tail_truncated,omitempty"`
	// Machine and Actor are the daemon identity that owns the run
	// (additive).
	Machine string `json:"machine,omitempty"`
	Actor   string `json:"actor,omitempty"`
	// LastActivityAt is the last agent event of any kind, RFC 3339 (additive).
	LastActivityAt string `json:"last_activity_at,omitempty"`
	// Stalled and StallAfterSeconds are the server-computed stall verdict
	// and its threshold (additive).
	Stalled           bool `json:"stalled"`
	StallAfterSeconds int  `json:"stall_after_seconds,omitempty"`
}

// QueueResponse is the DTO for GET /api/v1/queue.
type QueueResponse struct {
	// SchemaVersion is the version of this wire schema.
	SchemaVersion int `json:"schema_version"`
	// Daemon identifies the serving daemon.
	Daemon DaemonDTO `json:"daemon"`
	// AsOf is when the readiness projection was read from the tracker, RFC
	// 3339; empty before the daemon's first read. Rows are served from
	// that cached canonical read, never re-read per request.
	AsOf string `json:"as_of,omitempty"`
	// Rows are the readiness rows for the configured labels, ready rows
	// first. Empty (not null) when nothing is ready or blocked.
	Rows []QueueRowDTO `json:"rows"`
	// StatusCounts counts the issues and pull requests on the board by
	// displayed status name, when the tracker can count cheaply. Draft items
	// are excluded; status-less items count as No Status. Omitted when unknown.
	StatusCounts map[string]int `json:"status_counts,omitempty"`
}

// QueueRowDTO is one readiness row: a task that is dispatchable, or blocked
// from dispatch with the reason and blockers.
type QueueRowDTO struct {
	// ID is the issue identifier.
	ID string `json:"id"`
	// Title is the issue title.
	Title string `json:"title,omitempty"`
	// Reason is why the task is ready or blocked.
	Reason string `json:"reason,omitempty"`
	// Blocked reports that the task cannot be dispatched now.
	Blocked bool `json:"blocked"`
	// Blockers name the issues blocking this one.
	Blockers []QueueBlockerDTO `json:"blockers,omitempty"`
}

// StatusResponse is the DTO for GET /api/v1/status: a combined read of
// the daemon's live snapshot and cached queue readiness for remote
// multi-host aggregation (e.g. `lambe global --peer`).
type StatusResponse struct {
	SchemaVersion      int                `json:"schema_version"`
	Daemon             DaemonDTO          `json:"daemon"`
	Runs               []RunDTO           `json:"runs"`
	NeedsHuman         []NeedsHumanDTO    `json:"needs_human"`
	GateRejections     []GateRejectionDTO `json:"gate_rejections"`
	Rows               []QueueRowDTO      `json:"rows"`
	RunsAsOf           string             `json:"runs_as_of,omitempty"`
	NeedsHumanAsOf     string             `json:"needs_human_as_of,omitempty"`
	GateRejectionsAsOf string             `json:"gate_rejections_as_of,omitempty"`
	QueueAsOf          string             `json:"queue_as_of,omitempty"`
	TickAt             string             `json:"tick_at,omitempty"`
	StallAfterSeconds  int                `json:"stall_after_seconds,omitempty"`
}

// QueueBlockerDTO names one blocking issue.
type QueueBlockerDTO struct {
	// ID is the blocking issue identifier.
	ID string `json:"id"`
	// Title is the blocking issue title, when known.
	Title string `json:"title,omitempty"`
}

// HistoryResponse is the DTO for GET /api/v1/history.
type HistoryResponse struct {
	// SchemaVersion is the version of this wire schema.
	SchemaVersion int `json:"schema_version"`
	// Daemon identifies the serving daemon.
	Daemon DaemonDTO `json:"daemon"`
	// AsOf is when the history projection was read, RFC 3339.
	AsOf string `json:"as_of,omitempty"`
	// Runs are the finished and archived attempts, newest first, bounded
	// at 100 entries: terminal live rows merged with the attempts archived
	// across daemon restarts. Empty (not null) when there is none.
	Runs []HistoryRunDTO `json:"runs"`
}

// HistoryRunDTO is one issue's row in the history read: its latest attempt,
// with the count and list of the attempts behind it.
type HistoryRunDTO struct {
	// Issue is the issue identifier the attempt worked on.
	Issue string `json:"issue"`
	// Title is the issue title, when the projection carried it.
	Title string `json:"title,omitempty"`
	// Phase is the operator-facing phase the attempt ended in (e.g.
	// "stopped: gate red", "interrupted" for a run cut off by a daemon
	// restart).
	Phase string `json:"phase,omitempty"`
	// State is the coarse run state name, when known.
	State string `json:"state,omitempty"`
	// Attempt is the attempt number.
	Attempt int `json:"attempt"`
	// Outcome is how the run ended, when the record carries one.
	Outcome string `json:"outcome,omitempty"`
	// UpdatedAt is when the attempt was last observed, RFC 3339; the
	// newest-first ordering key.
	UpdatedAt string `json:"updated_at,omitempty"`
	// AttemptCount is how many attempts of the issue are known; the row's
	// other fields describe the latest one. Always present (additive), at
	// least 1.
	AttemptCount int `json:"attempt_count"`
	// Attempts lists the known attempts newest first, the headline attempt
	// included as the first entry. Absent from sources that do not group
	// (additive).
	Attempts []HistoryAttemptDTO `json:"attempts,omitempty"`
}

// HistoryAttemptDTO is one attempt of an issue's grouped history row.
type HistoryAttemptDTO struct {
	// Attempt is the attempt number.
	Attempt int `json:"attempt"`
	// Phase is the operator phase the attempt ended in, when known.
	Phase string `json:"phase,omitempty"`
	// State is the coarse run state name, when known.
	State string `json:"state,omitempty"`
	// Outcome is how the run ended, when the record carries one.
	Outcome string `json:"outcome,omitempty"`
	// UpdatedAt is when the attempt was last observed, RFC 3339.
	UpdatedAt string `json:"updated_at,omitempty"`
}

// RefreshResponse is the DTO for POST /api/v1/refresh.
type RefreshResponse struct {
	// SchemaVersion is the version of this wire schema.
	SchemaVersion int `json:"schema_version"`
	// Daemon identifies the serving daemon.
	Daemon DaemonDTO `json:"daemon"`
	// Accepted reports that the refresh request was accepted for processing.
	Accepted bool `json:"accepted"`
	// Queued reports that this request scheduled a background cycle.
	Queued bool `json:"queued"`
	// Coalesced reports that an existing refresh covers this request.
	Coalesced bool `json:"coalesced"`
}

// ErrorResponse is the DTO for all non-2xx responses.
type ErrorResponse struct {
	// SchemaVersion is the version of this wire schema.
	SchemaVersion int `json:"schema_version"`
	// Error is a short machine-stable error code (e.g. "not_found").
	Error string `json:"error"`
	// Message is a human-readable explanation.
	Message string `json:"message"`
}

// ConfigTrackerDTO describes one configured task store without secrets.
type ConfigTrackerDTO struct {
	// Name is the tracker's configured identifier.
	Name string `json:"name"`
	// Type is the tracker kind ("hub", "repo", or "command").
	Type string `json:"type"`
	// Path is the tracker's local directory.
	Path string `json:"path,omitempty"`
	// FormulaDir is the resolved formulas directory, when known.
	FormulaDir string `json:"formula_dir,omitempty"`
	// WorkflowPath is the store's dedicated WORKFLOW.md, when set.
	WorkflowPath string `json:"workflow_path,omitempty"`
}

// ConfigWorkflowDTO describes one configured named workflow route.
type ConfigWorkflowDTO struct {
	// Name is the human-facing workflow name.
	Name string `json:"name"`
	// Label is the tracker routing label for this workflow.
	Label string `json:"label"`
	// Path is the WORKFLOW.md path for this route.
	Path string `json:"path"`
	// GateDir is the workflow's completion-gate directory, when set.
	GateDir string `json:"gate_dir,omitempty"`
	// Harness is the workflow's harness override, when set.
	Harness string `json:"harness,omitempty"`
}

// ConfigHostDTO describes one configured remote worker or query host.
type ConfigHostDTO struct {
	// Name is the configured host name.
	Name string `json:"name"`
	// Transport is the remote transport ("ssh" or "rex").
	Transport string `json:"transport"`
	// Target is the transport target address or identifier.
	Target string `json:"target"`
	// Capabilities lists the host's advertised placement capabilities.
	Capabilities []string `json:"capabilities,omitempty"`
	// MaxConcurrent is the host's concurrency cap, when configured.
	MaxConcurrent int `json:"max_concurrent,omitempty"`
	// StateDirs lists the host's configured remote state directories.
	StateDirs []string `json:"state_dirs,omitempty"`
}

// ConfigSummaryDTO is the non-secret runtime configuration view shared by
// GET /api/v1/config, lambe config show --json, and the lambe_config MCP tool.
// Credentials and raw environment maps are deliberately excluded.
type ConfigSummaryDTO struct {
	// Machine is the resolved dispatch identity.
	Machine string `json:"machine,omitempty"`
	// Actor is the resolved tracker claim identity.
	Actor string `json:"actor,omitempty"`
	// Harness is the configured default agent harness or profile name.
	Harness string `json:"harness,omitempty"`
	// WorkflowPath is the resolved default WORKFLOW.md path.
	WorkflowPath string `json:"workflow_path,omitempty"`
	// WorkspaceRoot is the configured per-issue workspace root, when set.
	WorkspaceRoot string `json:"workspace_root,omitempty"`
	// Labels lists the top-level dispatch lane labels, when configured.
	Labels []string `json:"labels,omitempty"`
	// StateAPIEnable reports whether the local HTTP state API is enabled.
	StateAPIEnable bool `json:"stateapi_enable"`
	// StateAPIAddr is the configured loopback bind address.
	StateAPIAddr string `json:"stateapi_addr,omitempty"`
	// MultiplexEnable reports whether multi-store multiplexing is active.
	MultiplexEnable bool `json:"multiplex_enable"`
	// RexEnable reports whether daemon-side Rex integration is enabled.
	RexEnable bool `json:"rex_enable"`
	// TickSeconds is the supervisor tick interval in seconds.
	TickSeconds int `json:"tick_seconds,omitempty"`
	// AttemptCap is the configured maximum attempts per issue.
	AttemptCap int `json:"attempt_cap,omitempty"`
	// StallAfterSeconds is the configured stall threshold in seconds.
	StallAfterSeconds int `json:"stall_after_seconds,omitempty"`
	// Trackers lists the configured task stores; empty ([]), never null.
	Trackers []ConfigTrackerDTO `json:"trackers"`
	// Workflows lists the configured named workflows; empty ([]), never null.
	Workflows []ConfigWorkflowDTO `json:"workflows"`
	// Hosts lists configured remote hosts, when any.
	Hosts []ConfigHostDTO `json:"hosts,omitempty"`
}

// ConfigResponse is the DTO for GET /api/v1/config.
type ConfigResponse struct {
	// SchemaVersion is the version of this wire schema.
	SchemaVersion int `json:"schema_version"`
	// Daemon identifies the serving daemon.
	Daemon DaemonDTO `json:"daemon"`
	// Config is the non-secret runtime configuration summary.
	Config ConfigSummaryDTO `json:"config"`
}

// OrphanClaimDTO describes one orphaned claim held in the tracker without
// live continuation state.
type OrphanClaimDTO struct {
	// Issue is the claimed issue identifier.
	Issue string `json:"issue"`
	// Owner is the actor recorded as holding the claim.
	Owner string `json:"owner,omitempty"`
	// Workspace is the issue's recorded workspace directory, when known.
	Workspace string `json:"workspace,omitempty"`
	// WorkspacePresent reports whether Workspace currently exists on disk.
	WorkspacePresent bool `json:"workspace_present"`
	// Since is when the claim was marked blocked, RFC 3339 UTC.
	Since string `json:"since,omitempty"`
	// AgeSeconds is whole seconds elapsed since Since, when Since is known.
	AgeSeconds int64 `json:"age_seconds,omitempty"`
	// Reason explains why the claim is orphaned.
	Reason string `json:"reason,omitempty"`
}

// ClaimsResponse is the DTO for GET /api/v1/claims.
type ClaimsResponse struct {
	// SchemaVersion is the version of this wire schema.
	SchemaVersion int `json:"schema_version"`
	// Daemon identifies the serving daemon.
	Daemon DaemonDTO `json:"daemon"`
	// AsOf is when the claims list was read, RFC 3339 UTC.
	AsOf string `json:"as_of,omitempty"`
	// Claims lists orphaned claims oldest first; empty ([]), never null.
	Claims []OrphanClaimDTO `json:"claims"`
}

// ClaimReleaseRequest is the request body for POST /api/v1/claims/release.
type ClaimReleaseRequest struct {
	// Issue is the issue identifier whose claim should be released.
	Issue string `json:"issue"`
	// Force releases without checking the orphan record, workspace, or agent.
	Force bool `json:"force,omitempty"`
}

// ClaimReleaseResponse is the DTO for POST /api/v1/claims/release.
type ClaimReleaseResponse struct {
	// SchemaVersion is the version of this wire schema.
	SchemaVersion int `json:"schema_version"`
	// Daemon identifies the serving daemon.
	Daemon DaemonDTO `json:"daemon"`
	// Issue is the released issue identifier.
	Issue string `json:"issue"`
	// Released reports that the claim was released.
	Released bool `json:"released"`
	// Forced reports whether safety checks were bypassed.
	Forced bool `json:"forced,omitempty"`
}

// RunSpawnRequest is the request body for POST /api/v1/runs/spawn.
type RunSpawnRequest struct {
	// IssueID is the tracker issue identifier to register a supervised run for.
	IssueID string `json:"issue_id"`
	// Prompt is the initial prompt handed to the spawned agent.
	Prompt string `json:"prompt,omitempty"`
	// Workspace is the optional working directory for the run.
	Workspace string `json:"workspace,omitempty"`
	// CallerDepth is the non-negative supervision depth of a proxied caller;
	// the daemon computes run depth as CallerDepth+1 and enforces its ceiling.
	CallerDepth int `json:"caller_depth,omitempty"`
}

// RunSpawnResponse is the DTO for POST /api/v1/runs/spawn.
type RunSpawnResponse struct {
	// SchemaVersion is the version of this wire schema.
	SchemaVersion int `json:"schema_version"`
	// Daemon identifies the serving daemon.
	Daemon DaemonDTO `json:"daemon"`
	// Handle identifies the run for status, output, and cancel operations.
	Handle string `json:"handle"`
	// IssueID is the tracker issue identifier the run works on.
	IssueID string `json:"issue_id"`
	// Status is the run's initial coarse state name.
	Status string `json:"status"`
}

// RunCancelRequest is the request body for POST /api/v1/runs/cancel.
type RunCancelRequest struct {
	// Handle identifies the supervised run to cancel.
	Handle string `json:"handle"`
}

// RunCancelResponse is the DTO for POST /api/v1/runs/cancel.
type RunCancelResponse struct {
	// SchemaVersion is the version of this wire schema.
	SchemaVersion int `json:"schema_version"`
	// Daemon identifies the serving daemon.
	Daemon DaemonDTO `json:"daemon"`
	// Handle echoes the canceled run handle.
	Handle string `json:"handle"`
	// State is the run's coarse state after applying the cancel.
	State string `json:"state"`
	// Outcome describes the cancel result, when available.
	Outcome string `json:"outcome,omitempty"`
}
