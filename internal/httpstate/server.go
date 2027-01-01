// Package httpstate exposes the Symphony spec §13.7 optional HTTP state
// surface and Lambe operator actions. See dto.go for the package overview.
package httpstate

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode/utf8"
)

// Run is one supervised run as reported by the state source.
type Run struct {
	// Issue is the issue identifier the run is working on.
	Issue string
	// Identifier is the tracker's display identifier when it differs from
	// Issue; empty otherwise.
	Identifier string
	// Session identifies the harness session, if any.
	Session string
	// Attempt is the attempt number for this issue, starting at 1.
	Attempt int
	// State is the run state name (e.g. "running", "waiting", "stopped").
	State string
	// LastEvent is when the last event for this run was observed; zero when
	// no event has been observed.
	LastEvent time.Time
	// Phase is the operator-facing supervision phase (e.g. "running",
	// "gating", "stopped: gate red"); empty when not observed.
	Phase string
	// Workflow is the named workflow the run executes; empty when unknown.
	Workflow string
	// Machine and Actor are the daemon identity that owns the run.
	Machine string
	Actor   string
	// LastActivity is the last agent event of any kind; zero when none.
	LastActivity time.Time
	// Stalled is the source's verdict that a running run has had no
	// activity for the configured stall threshold.
	Stalled bool
}

// NeedsHuman is one item awaiting human attention.
type NeedsHuman struct {
	// Issue is the issue identifier the item concerns.
	Issue string
	// Title is the issue title.
	Title string
	// Reason is why the item needs a human: the recorded escalation reason
	// or its record-derived fallback. Never a placeholder.
	Reason string
	// Detail is a human-readable explanation.
	Detail string
	// Since is when the item was raised; zero when unknown.
	Since time.Time
	// Findings are structured review-gate findings stored for the task.
	// Nil for non-review escalations.
	Findings []ReviewFinding
}

// ReviewFinding is one structured finding from a failed review cycle.
type ReviewFinding struct {
	// Severity is the finding's severity label when supplied.
	Severity string
	// File is the repository-relative path the finding concerns.
	File string
	// Line is the 1-based line in File; zero when not line-specific.
	Line int
	// Message is the actionable problem statement.
	Message string
	// Suggestion is the reviewer's proposed fix, when supplied.
	Suggestion string
}

// GateRejection records one verified-completion gate rejection. Gate and At
// reflect only what the source record actually carries: zero/empty means
// unknown, and sources must not guess.
type GateRejection struct {
	// Issue is the issue identifier the rejection concerns.
	Issue string
	// Gate names the gate that rejected (e.g. "gh:pr"); empty when the
	// record does not carry the gate kind.
	Gate string
	// Reason is the rejection reason.
	Reason string
	// At is when the rejection occurred; zero when the record carries no
	// time.
	At time.Time
}

// Daemon identifies the serving daemon. Sources fill what they know.
type Daemon struct {
	// PID is the serving process id.
	PID int
	// Identity identifies this process incarnation; empty when the
	// platform cannot provide one.
	Identity string
	// Machine is the daemon's configured dispatch identity.
	Machine string
	// Version is the daemon build version.
	Version string
	// ConfigPath is the configuration file the daemon loaded.
	ConfigPath string
	// Actor is the daemon's tracker identity for claims.
	Actor string
}

// QueueRow is one readiness row in the queue read: a task that is
// dispatchable, or blocked from dispatch with the reason and blockers.
type QueueRow struct {
	ID       string
	Title    string
	Reason   string
	Blocked  bool
	Blockers []QueueBlocker
}

// QueueBlocker names one blocking issue.
type QueueBlocker struct {
	ID    string
	Title string
}

// Queue is the cached readiness view served at /api/v1/queue. AsOf is when
// the source read the tracker; zero before the first read.
type Queue struct {
	AsOf time.Time
	Rows []QueueRow
	// StatusCounts counts board issues and pull requests by status name, when
	// known.
	StatusCounts map[string]int
}

// HistoryRun is one terminal or archived run in the history read.
type HistoryRun struct {
	Issue     string
	Title     string
	Phase     string
	State     string
	Attempt   int
	Outcome   string
	UpdatedAt time.Time
	// Attempts lists every known attempt of the issue, newest first,
	// including this headline row as its first entry. Empty from sources
	// that do not group.
	Attempts []HistoryAttempt
}

// HistoryAttempt is one attempt inside a grouped history row.
type HistoryAttempt struct {
	Attempt   int
	Phase     string
	State     string
	Outcome   string
	UpdatedAt time.Time
}

// History is the merged terminal-and-archived view served at
// /api/v1/history: newest first, bounded at historyBound entries. AsOf is
// when the source built the merge.
type History struct {
	AsOf time.Time
	Runs []HistoryRun
}

// UsageTotals is the token usage and agent runtime of one daemon life.
type UsageTotals struct {
	// InputTokens, OutputTokens and TotalTokens sum every conversation.
	InputTokens, OutputTokens, TotalTokens int64
	// Running is the time agents spent on turns, open turns included.
	Running time.Duration
}

// RateLimits is the latest rate-limit telemetry an agent reported.
type RateLimits struct {
	// ID and Name identify the provider bucket; empty when not reported.
	ID, Name string
	// ReachedType is the provider's reason that a limit was reached.
	ReachedType string
	// Primary and Secondary are the provider's windows, if present.
	Primary, Secondary *RateLimitWindow
}

// RateLimitWindow is one provider usage window.
type RateLimitWindow struct {
	// UsedPercent is the share of the window already consumed.
	UsedPercent int
	// Duration is the window length; zero when unknown.
	Duration time.Duration
	// ResetsAt is when the window resets; zero when unknown.
	ResetsAt time.Time
}

// Snapshot is the full supervised state as reported by the state source.
type Snapshot struct {
	// Runs are the supervised runs, in report order.
	Runs []Run
	// DeferredUntil is the time the supervisor deferred its next action;
	// zero when not deferred.
	DeferredUntil time.Time
	// WakeAt is the time the supervisor will wake to re-evaluate state;
	// zero when unset.
	WakeAt time.Time
	// NeedsHuman lists items awaiting human attention.
	NeedsHuman []NeedsHuman
	// GateRejections is the recent gate rejection history, oldest first.
	GateRejections []GateRejection
	// RunsAsOf is when the runs section was read; zero when unknown.
	RunsAsOf time.Time
	// TickAt is the daemon loop heartbeat; zero when unknown.
	TickAt time.Time
	// StallAfter is the stall threshold behind every Run.Stalled; zero when
	// unknown.
	StallAfter time.Duration
	// NeedsHumanAsOf is when the needs-human section was read from the
	// tracker; zero before the first read.
	NeedsHumanAsOf time.Time
	// GateRejectionsAsOf is when the gate-rejection section was read; zero
	// before the first read.
	GateRejectionsAsOf time.Time
	// Totals is the aggregate usage; nil when the source does not track it.
	Totals *UsageTotals
	// RateLimits is the latest rate-limit telemetry; nil when none was seen.
	RateLimits *RateLimits
}

// IssueState is the per-issue detail returned by Issue. Every field beyond
// the §13.7 core is additive: a source that cannot observe it leaves the
// zero value, and the server omits it.
type IssueState struct {
	// ID is the run's issue id; empty means the requested one.
	ID string
	// Identifier is the tracker's display identifier when it differs from ID.
	Identifier string
	// State is the issue's current state name.
	State string
	// Attempt is the current attempt number for the issue.
	Attempt int
	// Session identifies the active harness session, if any.
	Session string
	// LastEvent is when the last event was observed; zero when none.
	LastEvent time.Time
	// Summary is a short human-readable status summary.
	Summary string
	// Phase is the operator-facing supervision phase; empty when not
	// observed.
	Phase string
	// Turn is the current conversation turn within the attempt.
	Turn int
	// Thread is the harness conversation the run continues.
	Thread string
	// Workspace is the run's working directory.
	Workspace string
	// Workflow is the named workflow the run executes.
	Workflow string
	// WakeAt is when a deferred run wakes; zero unless deferred.
	WakeAt time.Time
	// LastGate is a bounded preview of the last gate output.
	LastGate string
	// Tail is the run's bounded recent output tail.
	Tail string
	// Machine and Actor are the daemon identity that owns the run.
	Machine string
	Actor   string
	// LastActivity is the last agent event of any kind; zero when none.
	LastActivity time.Time
	// Stalled and StallAfter mirror the snapshot's server-side verdict.
	Stalled    bool
	StallAfter time.Duration
}

// StateSource is the narrow interface httpstate reads from. The daemon is the
// intended implementor: it wires its live supervision state into these
// methods. Implementations must be safe for concurrent use; httpstate serves
// each request on its own goroutine.
type StateSource interface {
	// Snapshot returns the full supervised state.
	Snapshot() Snapshot
	// Issue returns the state of a single issue, named by its issue id or
	// by its display identifier. The second return is false when the issue
	// is unknown.
	Issue(id string) (IssueState, bool)
	// Queue returns the cached readiness projection for the configured
	// labels.
	Queue() Queue
	// History returns the merged terminal-and-archived runs.
	History() History
	// Identity returns the serving daemon's identity facts.
	Identity() Daemon
	// Refresh requests a background cycle and reports whether it queued a new one.
	Refresh() bool
}

const (
	// requestBodyTimeout bounds how long a client may take to deliver a
	// request body. It covers bodies no handler reads too: net/http drains
	// those before it answers.
	requestBodyTimeout = 5 * time.Second
	// shutdownDrain bounds the wait for in-flight requests at shutdown. The
	// daemon spends one shutdown budget on this surface and on stopping its
	// agents, so a stalled client must not use it up.
	shutdownDrain = 3 * time.Second
)

// Server serves the HTTP state surface (and optional mounted /mcp endpoint) on
// a listener the caller owns. Use New to construct one with defaults; the
// daemon wires the StateSource and owns the lifecycle via Start/Shutdown.
type Server struct {
	source     StateSource
	mcpHandler http.Handler
	http       *http.Server
	ln         net.Listener
	log        func(format string, args ...any)
	// bodyTimeout and drain are requestBodyTimeout and shutdownDrain, except
	// in tests.
	bodyTimeout time.Duration
	drain       time.Duration
}

// New creates a Server serving source over the given listener. The listener
// must already be bound; loopback binding is the caller's choice (see
// ListenLoopback). The server is not started until Start is called.
func New(source StateSource, ln net.Listener) *Server {
	s := &Server{source: source, ln: ln, bodyTimeout: requestBodyTimeout, drain: shutdownDrain}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/state", s.handleState)
	mux.HandleFunc("GET /api/v1/status", s.handleStatus)
	mux.HandleFunc("GET /api/v1/queue", s.handleQueue)
	mux.HandleFunc("GET /api/v1/history", s.handleHistory)
	mux.HandleFunc("GET /api/v1/config", s.handleConfig)
	mux.HandleFunc("GET /api/v1/claims", s.handleClaims)
	mux.HandleFunc("GET /api/v1/quota", s.handleQuota)
	mux.HandleFunc("GET /api/v1/{issue}", s.handleIssue)
	mux.HandleFunc("POST /api/v1/refresh", s.handleRefresh)
	mux.HandleFunc("POST /api/v1/enqueue", s.handleEnqueue)
	mux.HandleFunc("POST /api/v1/actions", s.handleAction)
	mux.HandleFunc("POST /api/v1/claims/release", s.handleClaimRelease)
	mux.HandleFunc("POST /api/v1/runs/spawn", s.handleRunSpawn)
	mux.HandleFunc("POST /api/v1/runs/cancel", s.handleRunCancel)
	// GET on a POST-only single-segment route would otherwise match {issue}.
	mux.HandleFunc("GET /api/v1/refresh", s.jsonNotFound)
	mux.HandleFunc("GET /api/v1/enqueue", s.jsonNotFound)
	mux.HandleFunc("GET /api/v1/actions", s.jsonNotFound)
	mux.HandleFunc("/mcp", s.handleMCP)
	mux.HandleFunc("/", s.jsonNotFound)
	s.http = &http.Server{
		Handler:           s.canonicalPaths(mux),
		ReadHeaderTimeout: 5 * time.Second,
	}
	return s
}

// SetMCPHandler mounts an optional HTTP MCP handler at /mcp behind any
// middleware installed with Wrap (including BearerAuth). When unset, /mcp
// answers with the standard 404 JSON envelope. It must be called before Start.
func (s *Server) SetMCPHandler(h http.Handler) { s.mcpHandler = h }

// isCanonicalPath reports whether sent is already in path.Clean form without
// allocating. Any path with "//", a "." or ".." segment, a trailing slash
// (other than "/"), or no leading slash falls back to path.Clean.
func isCanonicalPath(sent string) bool {
	if len(sent) == 0 || sent[0] != '/' {
		return false
	}
	if len(sent) == 1 {
		return true
	}
	if sent[len(sent)-1] == '/' {
		return false
	}
	for i := 0; i < len(sent)-1; i++ {
		if sent[i] != '/' {
			continue
		}
		switch sent[i+1] {
		case '/':
			return false
		case '.':
			rest := sent[i+2:]
			if rest == "" || rest[0] == '/' || (rest[0] == '.' && (len(rest) == 1 || rest[1] == '/')) {
				return false
			}
		}
	}
	return true
}

// canonicalPaths answers 404 for a path http.ServeMux would redirect, such as
// one with a doubled slash: the contract has no redirects, and clients must
// refuse them.
func (s *Server) canonicalPaths(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent := r.URL.EscapedPath()
		if !isCanonicalPath(sent) {
			if clean := path.Clean(sent); sent != clean && sent != clean+"/" {
				s.jsonNotFound(w, r)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// Listen binds the given TCP host:port address for the state surface. It
// is ListenLoopback with an explicit address; port 0 selects an ephemeral
// port. The daemon's configuration validation is responsible for
// restricting the address to loopback before this is called.
func Listen(addr string) (net.Listener, error) {
	return net.Listen("tcp", addr)
}

// ListenLoopback binds a loopback listener on an ephemeral port and returns
// it. It is the recommended default binding for the state surface.
func ListenLoopback() (net.Listener, error) {
	return Listen("127.0.0.1:0")
}

// Addr returns the bound address of the server's listener.
func (s *Server) Addr() net.Addr { return s.ln.Addr() }

// SetLogger sets an optional printf-style error logger for the underlying
// http.Server. It must be called before Start.
func (s *Server) SetLogger(log func(format string, args ...any)) { s.log = log }

// Wrap wraps the server's route handler with middleware. It must be called
// before Start. The daemon installs the bearer-auth middleware here, so
// every route — including the refresh POST — is guarded while the route
// handlers and DTOs stay untouched behind the middleware.
func (s *Server) Wrap(mw func(http.Handler) http.Handler) {
	s.http.Handler = mw(s.http.Handler)
}

// Handler returns the server's current route handler, including any Wrap
// middleware, for a caller that serves several state sources from one
// listener.
func (s *Server) Handler() http.Handler { return s.http.Handler }

// Start serves requests on the bound listener, blocking until the server is
// shut down or the listener fails. Start always returns a non-nil error.
func (s *Server) Start() error {
	if s.log != nil {
		s.http.ErrorLog = log.New(stdWriter(s.log), "", 0)
	}
	s.http.Handler = s.boundBody(s.http.Handler)
	err := s.http.Serve(s.ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// boundBody puts a read deadline on every request that announces a body. It
// is not http.Server.ReadTimeout because that deadline also cancels the
// context of a handler still working after the body arrived.
func (s *Server) boundBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength != 0 {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.bodyTimeout))
		}
		next.ServeHTTP(w, r)
	})
}

// Shutdown gracefully stops the server, waiting for in-flight requests until
// the drain bound or the context ends, whichever happens first. Connections
// still open then are closed, which cancels their requests, and the error
// reports the incomplete drain.
func (s *Server) Shutdown(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, s.drain)
	defer cancel()
	err := s.http.Shutdown(ctx)
	if err != nil {
		_ = s.http.Close()
	}
	// Serve may not have registered the bound listener when startup fails.
	_ = s.ln.Close()
	return err
}

func (s *Server) handleState(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, NewSnapshotResponse(s.source.Snapshot(), s.source.Identity(), time.Now()))
}

// NewSnapshotResponse converts a state snapshot and the serving identity to
// the GET /api/v1/state wire DTO. It is the one conversion: the daemon's
// route and `lambe status -json` both use it, so the two shapes cannot
// drift. now anchors the human age strings.
func NewSnapshotResponse(snap Snapshot, id Daemon, now time.Time) SnapshotResponse {
	resp := SnapshotResponse{
		SchemaVersion:      SchemaVersion,
		Daemon:             daemonDTO(id),
		Runs:               make([]RunDTO, 0, len(snap.Runs)), // empty lists encode as [], never null
		NeedsHuman:         make([]NeedsHumanDTO, 0, len(snap.NeedsHuman)),
		GateRejections:     make([]GateRejectionDTO, 0, len(snap.GateRejections)),
		DeferredUntil:      formatTime(snap.DeferredUntil),
		WakeAt:             formatTime(snap.WakeAt),
		RunsAsOf:           formatTime(snap.RunsAsOf),
		NeedsHumanAsOf:     formatTime(snap.NeedsHumanAsOf),
		GateRejectionsAsOf: formatTime(snap.GateRejectionsAsOf),
		TickAt:             formatTime(snap.TickAt),
		StallAfterSeconds:  int(snap.StallAfter.Seconds()),
		RateLimits:         rateLimitsDTO(snap.RateLimits),
	}
	if t := snap.Totals; t != nil {
		resp.CodexTotals = &UsageTotalsDTO{
			InputTokens: t.InputTokens, OutputTokens: t.OutputTokens, TotalTokens: t.TotalTokens,
			SecondsRunning: t.Running.Seconds(),
		}
	}
	for i := range snap.Runs {
		run := &snap.Runs[i]
		resp.Runs = append(resp.Runs, RunDTO{
			Issue:          run.Issue,
			Identifier:     run.Identifier,
			Session:        run.Session,
			Attempt:        run.Attempt,
			State:          run.State,
			LastEventAge:   formatAge(run.LastEvent, now),
			LastEventAt:    formatTime(run.LastEvent),
			Phase:          run.Phase,
			Workflow:       run.Workflow,
			Machine:        run.Machine,
			Actor:          run.Actor,
			LastActivityAt: formatTime(run.LastActivity),
			Stalled:        run.Stalled,
		})
	}
	for i := range snap.NeedsHuman {
		nh := &snap.NeedsHuman[i]
		dto := NeedsHumanDTO{
			Issue:  nh.Issue,
			Title:  nh.Title,
			Reason: nh.Reason,
			Detail: nh.Detail,
			Since:  formatTime(nh.Since),
		}
		if len(nh.Findings) > 0 {
			dto.Findings = make([]ReviewFindingDTO, len(nh.Findings))
			for j, f := range nh.Findings {
				dto.Findings[j] = ReviewFindingDTO(f)
			}
		}
		resp.NeedsHuman = append(resp.NeedsHuman, dto)
	}
	for i := range snap.GateRejections {
		gr := &snap.GateRejections[i]
		resp.GateRejections = append(resp.GateRejections, GateRejectionDTO{
			Issue:  gr.Issue,
			Gate:   gr.Gate,
			Reason: gr.Reason,
			At:     formatTime(gr.At),
		})
	}
	return resp
}

func rateLimitsDTO(r *RateLimits) *RateLimitsDTO {
	if r == nil {
		return nil
	}
	window := func(w *RateLimitWindow) *RateLimitWindowDTO {
		if w == nil {
			return nil
		}
		return &RateLimitWindowDTO{UsedPercent: w.UsedPercent, WindowSeconds: int64(w.Duration.Seconds()), ResetsAt: formatTime(w.ResetsAt)}
	}
	return &RateLimitsDTO{ID: r.ID, Name: r.Name, ReachedType: r.ReachedType, Primary: window(r.Primary), Secondary: window(r.Secondary)}
}

// handleStatus serves a combined snapshot + queue readiness view for
// multi-host aggregation.
func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, NewStatusResponse(s.source.Snapshot(), s.source.Queue(), s.source.Identity(), time.Now()))
}

// NewStatusResponse builds the GET /api/v1/status DTO from snapshot and queue.
func NewStatusResponse(snap Snapshot, queue Queue, id Daemon, now time.Time) StatusResponse {
	s := NewSnapshotResponse(snap, id, now)
	return StatusResponse{
		SchemaVersion:      s.SchemaVersion,
		Daemon:             s.Daemon,
		Runs:               s.Runs,
		NeedsHuman:         s.NeedsHuman,
		GateRejections:     s.GateRejections,
		Rows:               queueRowsDTO(queue.Rows),
		RunsAsOf:           s.RunsAsOf,
		NeedsHumanAsOf:     s.NeedsHumanAsOf,
		GateRejectionsAsOf: s.GateRejectionsAsOf,
		QueueAsOf:          formatTime(queue.AsOf),
		TickAt:             s.TickAt,
		StallAfterSeconds:  s.StallAfterSeconds,
	}
}

// handleQueue serves the cached readiness projection; it never touches the
// tracker, so repeated calls cost one cache read.
func (s *Server) handleQueue(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, NewQueueResponse(s.source.Queue(), s.source.Identity()))
}

// NewQueueResponse converts a readiness queue and daemon identity to the
// GET /api/v1/queue wire DTO so HTTP, CLI, and MCP share one conversion.
func NewQueueResponse(queue Queue, id Daemon) QueueResponse {
	return QueueResponse{
		SchemaVersion: SchemaVersion,
		Daemon:        daemonDTO(id),
		AsOf:          formatTime(queue.AsOf),
		Rows:          queueRowsDTO(queue.Rows),
		StatusCounts:  queue.StatusCounts,
	}
}

func queueRowsDTO(rows []QueueRow) []QueueRowDTO {
	out := make([]QueueRowDTO, len(rows))
	for i := range rows {
		row := &rows[i]
		qr := QueueRowDTO{
			ID:      row.ID,
			Title:   row.Title,
			Reason:  row.Reason,
			Blocked: row.Blocked,
		}
		if len(row.Blockers) > 0 {
			qr.Blockers = make([]QueueBlockerDTO, len(row.Blockers))
			for j, b := range row.Blockers {
				qr.Blockers[j] = QueueBlockerDTO(b)
			}
		}
		out[i] = qr
	}
	return out
}

// handleHistory serves the merged terminal-and-archived runs.
func (s *Server) handleHistory(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, NewHistoryResponse(s.source.History(), s.source.Identity()))
}

// NewHistoryResponse converts a grouped history read and daemon identity to
// the GET /api/v1/history wire DTO so HTTP, CLI, and MCP share one conversion.
func NewHistoryResponse(history History, id Daemon) HistoryResponse {
	resp := HistoryResponse{
		SchemaVersion: SchemaVersion,
		Daemon:        daemonDTO(id),
		AsOf:          formatTime(history.AsOf),
		Runs:          make([]HistoryRunDTO, len(history.Runs)),
	}
	for i := range history.Runs {
		run := &history.Runs[i]
		hr := HistoryRunDTO{
			Issue:        run.Issue,
			Title:        run.Title,
			Phase:        run.Phase,
			State:        run.State,
			Attempt:      run.Attempt,
			AttemptCount: max(1, len(run.Attempts)),
			Outcome:      run.Outcome,
			UpdatedAt:    formatTime(run.UpdatedAt),
		}
		if len(run.Attempts) > 0 {
			hr.Attempts = make([]HistoryAttemptDTO, len(run.Attempts))
			for j := range run.Attempts {
				a := &run.Attempts[j]
				hr.Attempts[j] = HistoryAttemptDTO{
					Attempt:   a.Attempt,
					Phase:     a.Phase,
					State:     a.State,
					Outcome:   a.Outcome,
					UpdatedAt: formatTime(a.UpdatedAt),
				}
			}
		}
		resp.Runs[i] = hr
	}
	return resp
}

func (s *Server) handleIssue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("issue")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{
			SchemaVersion: SchemaVersion,
			Error:         "bad_request",
			Message:       "missing issue identifier",
		})
		return
	}
	st, ok := s.source.Issue(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{
			SchemaVersion: SchemaVersion,
			Error:         "not_found",
			Message:       fmt.Sprintf("unknown issue %q", id),
		})
		return
	}
	writeJSON(w, http.StatusOK, NewIssueResponse(id, st, s.source.Identity(), time.Now()))
}

// NewIssueResponse converts one issue's state and daemon identity to the
// GET /api/v1/{issue} wire DTO so HTTP, CLI, and MCP share one conversion.
func NewIssueResponse(id string, st IssueState, daemonID Daemon, now time.Time) IssueResponse {
	tail, truncated := boundTail(st.Tail)
	return IssueResponse{
		SchemaVersion:     SchemaVersion,
		Daemon:            daemonDTO(daemonID),
		Issue:             cmp.Or(st.ID, id),
		Identifier:        st.Identifier,
		State:             st.State,
		Attempt:           st.Attempt,
		Session:           st.Session,
		LastEventAge:      formatAge(st.LastEvent, now),
		LastEventAt:       formatTime(st.LastEvent),
		Summary:           st.Summary,
		Phase:             st.Phase,
		Turn:              st.Turn,
		Thread:            st.Thread,
		Workspace:         st.Workspace,
		Workflow:          st.Workflow,
		WakeAt:            formatTime(st.WakeAt),
		LastGate:          st.LastGate,
		Tail:              tail,
		TailTruncated:     truncated,
		Machine:           st.Machine,
		Actor:             st.Actor,
		LastActivityAt:    formatTime(st.LastActivity),
		Stalled:           st.Stalled,
		StallAfterSeconds: int(st.StallAfter.Seconds()),
	}
}

func (s *Server) handleRefresh(w http.ResponseWriter, _ *http.Request) {
	queued := s.source.Refresh()
	writeJSON(w, http.StatusAccepted, RefreshResponse{
		SchemaVersion: SchemaVersion,
		Daemon:        daemonDTO(s.source.Identity()),
		Accepted:      true,
		Queued:        queued,
		Coalesced:     !queued,
	})
}

const allowGetHead = http.MethodGet + ", " + http.MethodHead

func unescapePathSegment(seg string) (string, error) {
	if strings.IndexByte(seg, '%') < 0 {
		return seg, nil
	}
	return url.PathUnescape(seg)
}

// allowedMethods returns the Allow header value for a known endpoint, given
// its path as sent, or "" when the path names no endpoint. The issue wildcard
// is exactly one non-empty segment under /api/v1/; an escaped slash is part of
// the segment.
func allowedMethods(escapedPath string) string {
	rest, ok := strings.CutPrefix(escapedPath, "/api/v1/")
	if !ok || rest == "" || rest == "." || rest == ".." {
		return ""
	}
	if first, second, nested := strings.Cut(rest, "/"); nested {
		// Segments unescape one at a time, as the mux matches them.
		a, errA := unescapePathSegment(first)
		b, errB := unescapePathSegment(second)
		if errA != nil || errB != nil {
			return ""
		}
		switch [2]string{a, b} {
		case [2]string{"claims", "release"}, [2]string{"runs", "spawn"}, [2]string{"runs", "cancel"}:
			return http.MethodPost
		}
		return ""
	}
	if name, err := unescapePathSegment(rest); err == nil && (name == "refresh" || name == "enqueue" || name == "actions") {
		return http.MethodPost
	}
	return allowGetHead
}

// jsonNotFound is the fallback: every request no handler serves gets the ErrorResponse DTO rather than the net/http plaintext
// page. A known endpoint reached with the wrong method answers 405 with
// the Allow header RFC 9110 requires; everything else answers 404.
func (s *Server) jsonNotFound(w http.ResponseWriter, r *http.Request) {
	if allow := allowedMethods(r.URL.EscapedPath()); allow != "" {
		w.Header().Set("Allow", allow)
		writeJSON(w, http.StatusMethodNotAllowed, ErrorResponse{
			SchemaVersion: SchemaVersion,
			Error:         "method_not_allowed",
			Message:       "wrong method for this endpoint",
		})
		return
	}
	writeJSON(w, http.StatusNotFound, ErrorResponse{
		SchemaVersion: SchemaVersion,
		Error:         "not_found",
		Message:       "unknown route",
	})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	// Headers are already sent, so an encode failure has no response to
	// change; the only failure for our DTOs is a client that went away.
	_ = enc.Encode(body) //nolint:errchkjson // see above
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// daemonDTO converts the source's identity facts to the wire form.
func daemonDTO(d Daemon) DaemonDTO { return DaemonDTO(d) }

// boundTail caps a tail at maxTailBytes, cutting at the trailing bound and
// reporting whether anything was cut. The source is expected to bound the
// tail; this enforces the contract locally even if a source misbehaves.
func boundTail(tail string) (string, bool) {
	if len(tail) <= maxTailBytes {
		return tail, false
	}
	return trimToRuneStart(tail[len(tail)-maxTailBytes:]), true
}

// trimToRuneStart drops leading continuation bytes so a truncated tail
// begins on a UTF-8 rune boundary instead of surfacing mojibake.
func trimToRuneStart(s string) string {
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		if r != utf8.RuneError || size != 1 {
			return s
		}
		s = s[size:]
	}
	return s
}

func formatAge(t, now time.Time) string {
	if t.IsZero() {
		return "n/a"
	}
	return strings.TrimSpace(roundDuration(now.Sub(t)).String())
}

// roundDuration clamps negative ages to zero and rounds to whole seconds.
func roundDuration(d time.Duration) time.Duration {
	if d < 0 {
		return 0
	}
	return d.Round(time.Second)
}

// stdWriter adapts a printf-style function to io.Writer for use as an
// http.Server error log sink.
type stdWriter func(format string, args ...any)

func (f stdWriter) Write(p []byte) (int, error) {
	f("%s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}
