package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/mcp"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// ActiveRun is one in-progress supervised run in the morning report.
type ActiveRun struct {
	Issue   string
	Session string
	Attempt int
	// LastFrameAge is the time since the run's last observed agent frame;
	// zero means unknown (no frame observation recorded).
	LastFrameAge time.Duration
	// Assignee is the claim holder.
	Assignee string
}

// DeferredRun is one parked issue with its wake time.
type DeferredRun struct {
	Issue  string
	WakeAt time.Time
	Reason string
}

// NeedsHumanItem is one item blocked on a person: with the reason the
// escalation wrote into tracker metadata when present, the summary of its
// last gate output when one exists, and when the tracker last updated the
// issue.
type NeedsHumanItem struct {
	Issue          string
	Title          string
	Reason         string
	LastGateOutput string
	// Findings carries structured review-gate findings stored for the task
	// when a review cycle cap parked it; nil for other escalations.
	Findings []gate.Finding
	// Since is the issue's last update time — the closest thing the parked
	// record carries to when it entered needs-human. Zero when the tracker
	// did not report one.
	Since time.Time
}

// GateRejection is one run the completion gate rejected overnight.
type GateRejection struct {
	Issue   string
	Attempt int
	Output  string
	// At is when the rejection was recorded; zero when unknown.
	At time.Time
}

// Report is the morning report: the daemon's whole supervised world as of
// one read.
type Report struct {
	Active         []ActiveRun
	Deferred       []DeferredRun
	NeedsHuman     []NeedsHumanItem
	GateRejections []GateRejection
	// GateRejectionsKnown is set when the rejection log was read, so an
	// empty GateRejections means "none" rather than "unavailable".
	GateRejectionsKnown bool
	// Queue is the dispatch-front readiness projection for the configured
	// label lanes, read in the same grouped pass as every other section so
	// the report, the queue route, and the TUI share one canonical result.
	Queue []tracker.ReadinessRow
	// Orphaned lists recovered claims with no continuation state that the
	// daemon keeps (or kept) heartbeating; see `lambe claims`.
	Orphaned []symphony.OrphanClaim
	// OrphanedError is why the orphan scan failed; empty when it ran. A
	// non-empty value means Orphaned is unknown, not empty.
	OrphanedError string
	// AttemptsUnreadable is set when the attempt records could not be read, so
	// attempt numbers and wake timers are unknown rather than zero.
	AttemptsUnreadable bool
}

// BuildReport reads the morning report from the local tracker: active runs
// from the in-progress front joined with each session's newest attempt,
// deferred runs from armed wake timers, issues parked as needs-human or
// blocked, and the queue readiness projection. When labels is non-empty,
// only issues carrying every listed label are included (opt-in work lane on
// a shared tracker); routeLabels, when non-empty, are the named-workflow
// routing labels and supersede it, matching the dispatcher's per-route
// reads.
//
// Attempt state arrives as one grouped read. On a shell transport every
// per-issue query costs an engine start, so joining the attempt records that
// way made a production-sized hub report take minutes; every section here
// joins the same grouped set instead.
func BuildReport(ctx context.Context, tr tracker.Tracker, labels, routeLabels []string) (Report, error) {
	return buildReportWithQueue(ctx, tr, labels, routeLabels, true)
}

// buildReport reads every section but the queue, which `lambe status` does
// not print and so does not pay for.
func buildReport(ctx context.Context, tr tracker.Tracker, labels []string) (Report, error) {
	return buildReportWithQueue(ctx, tr, labels, nil, false)
}

func buildReportWithQueue(ctx context.Context, tr tracker.Tracker, labels, routeLabels []string, includeQueue bool) (Report, error) {
	ctx, releaseSnapshot := tracker.WithReadSnapshotScope(ctx)
	defer releaseSnapshot()

	qctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		wg          sync.WaitGroup
		attempts    map[string][]tracker.Attempt
		attemptsErr error
		issues      []tracker.Issue
		activeErr   error
		deferred    []tracker.Issue
		deferredErr error
		parked      []tracker.Issue
		parkedErr   error
		queueRows   []tracker.ReadinessRow
		queueErr    error
	)

	// A failed attempt read degrades to "no attempts known": the sections
	// below still render, with attempt numbers at zero and no wake timers.
	wg.Go(func() {
		attempts, attemptsErr = readAttempts(qctx, tr)
	})
	wg.Go(func() {
		var err error
		issues, err = tr.Dispatchable(qctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusInProgress}, Labels: labels, Unlimited: true})
		if err != nil {
			activeErr = fmt.Errorf("read active runs: %w", err)
			cancel()
		}
	})
	// Deferred: every attempt record with a future wake time. The tracker
	// surface exposes wake timers only through attempt records, so
	// deferred issues are discovered from the attempts of the non-active
	// front. "ready" is a bd pseudo-status only valid as a sole filter, so
	// the multi-status read must not include it; a deferred run's issue
	// stays open until its wake fires.
	wg.Go(func() {
		var err error
		deferred, err = tr.Dispatchable(qctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusOpen, tracker.StatusDeferred}, Labels: labels, Unlimited: true})
		if err != nil {
			deferredErr = fmt.Errorf("read deferred runs: %w", err)
			cancel()
		}
	})
	wg.Go(func() {
		var err error
		parked, err = readParkedIssues(qctx, tr, labels)
		if err != nil {
			parkedErr = fmt.Errorf("read issues needing human attention: %w", err)
			cancel()
		}
	})
	if includeQueue {
		// A failed readiness read degrades to no rows rather than discarding the
		// sections above: the queue is a viewer projection and the next refresh
		// retries it.
		wg.Go(func() {
			queueRows, queueErr = tracker.QueueReadiness(qctx, tr, labels, routeLabels)
		})
	}
	wg.Wait()

	rep := Report{AttemptsUnreadable: attemptsErr != nil}
	if err := firstReportError(ctx, activeErr, deferredErr, parkedErr); err != nil {
		return rep, err
	}

	for _, issue := range issues {
		run := ActiveRun{Issue: issue.ID, Session: issue.ID, Assignee: issue.Assignee}
		if session := attempts[issue.ID]; len(session) > 0 {
			run.Attempt = session[len(session)-1].Number
		}
		rep.Active = append(rep.Active, run)
	}

	now := time.Now()
	for _, issue := range deferred {
		for _, a := range attempts[issue.ID] {
			if a.WakeAt.After(now) {
				rep.Deferred = append(rep.Deferred, DeferredRun{Issue: issue.ID, WakeAt: a.WakeAt})
				break
			}
		}
	}
	sort.Slice(rep.Deferred, func(i, j int) bool { return rep.Deferred[i].WakeAt.Before(rep.Deferred[j].WakeAt) })

	for _, issue := range parked {
		if issue.Metadata[tracker.MetaKind] != "" {
			continue
		}
		output := issue.Metadata[gate.MetaLastGateOutput]
		rep.NeedsHuman = append(rep.NeedsHuman, NeedsHumanItem{
			Issue:          issue.ID,
			Title:          issue.Title,
			Reason:         needsHumanReason(issue, output),
			LastGateOutput: summarizeGateOutput(output),
			Findings:       gate.ParseReviewFindings(issue.Metadata[gate.MetaReviewFindings]),
			Since:          issue.UpdatedAt,
		})
	}
	if includeQueue && queueErr == nil {
		rep.Queue = queueRows
	}

	return rep, nil
}

func readParkedIssues(ctx context.Context, tr tracker.Tracker, labels []string) ([]tracker.Issue, error) {
	query := tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusBlocked, gate.StatusNeedsHuman}, Labels: labels, Unlimited: true}
	parked, err := tr.Dispatchable(ctx, query)
	var exitErr *tracker.ExitError
	if errors.As(err, &exitErr) && strings.Contains(exitErr.Stderr, `Error: invalid status "`+gate.StatusNeedsHuman.String()+`" `) {
		// Beads rejects the entire filter when the custom status is unconfigured.
		// Warnings, such as one about directory permissions, may come first.
		query.Statuses = query.Statuses[:1]
		parked, err = tr.Dispatchable(ctx, query)
	}
	return parked, err
}

// firstReportError returns the first fatal query error in deterministic order,
// preferring root causes over sibling context.Canceled errors triggered by
// canceling the shared query context.
func firstReportError(parentCtx context.Context, errs ...error) error {
	var fallback error
	for _, err := range errs {
		if err == nil {
			continue
		}
		if fallback == nil {
			fallback = err
		}
		if parentCtx.Err() != nil || !errors.Is(err, context.Canceled) {
			return err
		}
	}
	return fallback
}

// needsHumanReason resolves a parked issue's real reason: the authoritative
// metadata the escalation path stamps first, degrading to the gate-output
// summary when it is absent. It is never a hardcoded constant.
func needsHumanReason(issue tracker.Issue, gateOutput string) string {
	if reason := strings.TrimSpace(issue.Metadata[gate.MetaNeedsHumanReason]); reason != "" {
		return reason
	}
	return summarizeGateOutput(gateOutput)
}

// readAttempts reads lambe's whole attempt set in one query and groups it by
// session. An unreadable tracker yields nil so the report still renders.
func readAttempts(ctx context.Context, tr tracker.Tracker) (map[string][]tracker.Attempt, error) {
	switch store := tr.(type) {
	case interface {
		ListAttempts(context.Context) ([]tracker.Attempt, error)
	}:
		attempts, err := store.ListAttempts(ctx)
		if err != nil {
			return nil, err
		}
		groups := make(map[string][]tracker.Attempt)
		for _, a := range attempts {
			if a.SessionID == "" || a.Number < 1 {
				return nil, errors.New("invalid attempt in tracker response")
			}
			groups[a.SessionID] = append(groups[a.SessionID], a)
		}
		for _, g := range groups {
			sort.Slice(g, func(i, j int) bool { return g[i].Number < g[j].Number })
		}
		return groups, nil
	case interface {
		ListByMetadata(context.Context, string, string) ([]tracker.Issue, error)
	}:
		records, err := store.ListByMetadata(ctx, tracker.MetaKind, tracker.KindAttempt)
		if err != nil {
			return nil, err
		}
		return tracker.GroupAttempts(records), nil
	default:
		return nil, tracker.ErrUnsupported
	}
}

// summarizeGateOutput reduces a gate output blob to its first line, capped on a
// rune boundary and without terminal control sequences.
func summarizeGateOutput(out string) string {
	line, _, _ := strings.Cut(out, "\n")
	line = SanitizeGateOutput(line)
	const capLen = 72
	if len(line) > capLen {
		end := capLen
		for !utf8.RuneStart(line[end]) {
			end--
		}
		return line[:end] + "…"
	}
	return line
}

// RenderReport writes the morning report as a plain-text table: active
// runs, deferred with wake times, needs-human items with last gate output,
// and last-night gate rejections. No TUI dependencies. The first write
// error aborts rendering and is returned.
func RenderReport(w io.Writer, rep Report) error { return renderReport(w, rep, "") }

// reportSection is one table of the report. An empty table prints none in its
// place, or nothing at all when none is empty.
type reportSection struct {
	title  string
	header string // tab-separated column names
	rows   []string
	none   string
}

// renderReport renders rep. A non-empty store makes it one part of a
// multi-store report: sections with nothing in them are left out, and hints
// name the store.
func renderReport(w io.Writer, rep Report, store string) error {
	release := "lambe claims release ISSUE"
	if store != "" {
		release = "lambe claims release --store " + store + " ISSUE"
	}
	active := reportSection{title: "active runs:", header: "ISSUE\tSESSION\tATTEMPT\tLAST FRAME\tASSIGNEE", none: "(none)"}
	for _, r := range rep.Active {
		age := "unknown"
		if r.LastFrameAge > 0 {
			age = r.LastFrameAge.Truncate(time.Second).String() + " ago"
		}
		active.rows = append(active.rows, fmt.Sprintf("%s\t%s\t%d\t%s\t%s", r.Issue, r.Session, r.Attempt, age, orDash(r.Assignee)))
	}
	deferred := reportSection{title: "deferred:", header: "ISSUE\tWAKE AT", none: "(none)"}
	for _, d := range rep.Deferred {
		deferred.rows = append(deferred.rows, fmt.Sprintf("%s\t%s", d.Issue, d.WakeAt.Format(time.RFC3339)))
	}
	human := reportSection{title: "needs human:", header: "ISSUE\tLAST GATE OUTPUT", none: "(none)"}
	for _, n := range rep.NeedsHuman {
		human.rows = append(human.rows, fmt.Sprintf("%s\t%s", n.Issue, orDash(n.LastGateOutput)))
	}
	orphaned := reportSection{
		title:  "orphaned claims (no continuation state; release with `" + release + "`):",
		header: "ISSUE\tAGE\tOWNER\tWORKSPACE\tREASON",
	}
	for _, c := range rep.Orphaned {
		ws := "absent"
		if c.WorkspacePresent {
			ws = "present"
		}
		orphaned.rows = append(orphaned.rows, fmt.Sprintf("%s\t%s\t%s\t%s\t%s", c.Issue, time.Since(c.Since).Truncate(time.Minute), orDash(c.Owner), ws, c.Reason))
	}
	rejections := reportSection{title: "last-night gate rejections:", header: "ISSUE\tATTEMPT\tWHEN\tOUTPUT", none: "(none)"}
	for _, g := range rep.GateRejections {
		when := "-"
		if !g.At.IsZero() {
			when = g.At.Local().Format("Jan 2 15:04")
		}
		rejections.rows = append(rejections.rows, fmt.Sprintf("%s\t%d\t%s\t%s", g.Issue, g.Attempt, when, orDash(clip(g.Output, 160))))
	}
	if store != "" {
		active.none, deferred.none, human.none, rejections.none = "", "", "", ""
	}
	if !rep.GateRejectionsKnown {
		rejections.none = "(history unavailable)"
	}

	for _, s := range []reportSection{active, deferred, human} {
		if err := s.render(w); err != nil {
			return err
		}
	}
	if rep.OrphanedError != "" {
		if err := reportf(w, "orphaned claims: unavailable (%s)", rep.OrphanedError); err != nil {
			return err
		}
	}
	if err := orphaned.render(w); err != nil {
		return err
	}
	return rejections.render(w)
}

func (s reportSection) render(w io.Writer) error {
	if len(s.rows) == 0 && s.none == "" {
		return nil
	}
	if err := reportf(w, "%s", s.title); err != nil {
		return err
	}
	if len(s.rows) == 0 {
		return reportf(w, "  %s", s.none)
	}
	tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
	for _, line := range append([]string{s.header}, s.rows...) {
		if err := reportf(tw, "  %s", line); err != nil {
			return err
		}
	}
	return tw.Flush()
}

// reportf writes one formatted report line.
func reportf(w io.Writer, format string, args ...any) error {
	_, err := fmt.Fprintf(w, format+"\n", args...)
	return err
}

// readReport reads the morning report from the first configured tracker.
// No lock is taken and no daemon is contacted.
func readReport(ctx context.Context, cfg *config.Config, machine string) (Report, error) {
	if len(cfg.Trackers) == 0 {
		return Report{}, errors.New("no trackers configured")
	}
	ctx, releaseSnapshot := tracker.WithReadSnapshotScope(ctx)
	defer releaseSnapshot()
	t := cfg.Trackers[0]
	local, err := OpenTracker(t, "", "lambe@"+machine)
	if err != nil {
		return Report{}, fmt.Errorf("open tracker %s: %w", t.Name, err)
	}
	stateDir := DefaultStateDir()
	var (
		wg             sync.WaitGroup
		gateRejections []GateRejectionRecord
		gateErr        error
	)
	wg.Go(func() {
		gateRejections, gateErr = ReadGateRejections(GateRejectionLogPath(stateDir, cfg), time.Now().Add(-GateRejectionWindow))
	})
	rep, err := buildReport(ctx, local, cfg.Labels)
	if err != nil {
		wg.Wait()
		return rep, err
	}
	// A failed orphan scan must not pass for "none": record it and let the
	// report stand.
	var oerr error
	if rep.Orphaned, oerr = ListOrphanClaims(ctx, local, stateDir, cfg); oerr != nil {
		rep.OrphanedError = oerr.Error()
	}
	wg.Wait()
	// A failed read leaves the section "unavailable" rather than "none".
	if gateErr == nil {
		rep.GateRejectionsKnown = true
		for _, r := range gateRejections {
			rep.GateRejections = append(rep.GateRejections, GateRejection{Issue: r.Issue, Attempt: r.Attempt, Output: r.Output, At: r.At})
		}
	}
	return rep, nil
}

// Status reads the morning report from the configured local tracker and
// writes it to w. It is the body of `lambe status`: no lock is taken and no
// daemon needs to be running. Tracker open failures surface as errors so
// the caller can report them distinctly from an empty report.
func Status(w io.Writer, cfg *config.Config, machine string) error {
	rep, err := readReport(context.Background(), cfg, machine)
	if err != nil {
		return err
	}
	return RenderReport(w, rep)
}

// StatusJSON is `lambe status -json`: the same tracker read as Status,
// written as a state-API snapshot (see RenderStatusJSON).
func StatusJSON(w io.Writer, cfg *config.Config, id httpstate.Daemon, now time.Time) error {
	doc, err := statusDocument(context.Background(), cfg, id, now)
	if err != nil {
		return err
	}
	return encodeStatus(w, doc)
}

func statusDocument(ctx context.Context, cfg *config.Config, id httpstate.Daemon, now time.Time) (httpstate.SnapshotResponse, error) {
	rep, err := readReport(ctx, cfg, id.Machine)
	if err != nil {
		return httpstate.SnapshotResponse{}, err
	}
	if rep.AttemptsUnreadable {
		return httpstate.SnapshotResponse{}, errors.New("read attempts: tracker attempt records unreadable, so attempt numbers would be wrong")
	}
	stall := config.DefaultStallAfter
	if cfg.Supervisor.StallAfter > 0 {
		stall = cfg.Supervisor.StallAfter
	}
	return statusResponse(rep, id, stall, now), nil
}

// RenderStatusJSON writes rep as a GET /api/v1/state document, built with
// the same conversion the daemon's route uses. It is a documented subset
// because only the tracker was read: runs are the tracker's in-progress
// claims (state "running", no phase, no event times), and needs_human comes
// from the tracker. Gate rejections, the loop heartbeat, and per-run
// phases live only in a running daemon's projection, so gate_rejections is
// empty with no gate_rejections_as_of, tick_at is absent, and the daemon
// block carries no pid or identity: this process is not the daemon.
func RenderStatusJSON(w io.Writer, rep Report, id httpstate.Daemon, stallAfter time.Duration, now time.Time) error {
	return encodeStatus(w, statusResponse(rep, id, stallAfter, now))
}

func statusResponse(rep Report, id httpstate.Daemon, stallAfter time.Duration, now time.Time) httpstate.SnapshotResponse {
	reports := &ReportCache{}
	reports.Store(rep)
	src := NewStateSource(NewRunRegistry(nil, nil), reports, nil)
	src.info = id
	src.SetStallAfter(func() time.Duration { return stallAfter })
	snap := src.Snapshot()
	snap.RunsAsOf, snap.NeedsHumanAsOf = now, now
	snap.GateRejectionsAsOf, snap.GateRejections = time.Time{}, nil
	for _, a := range rep.Active {
		snap.Runs = append(snap.Runs, httpstate.Run{
			Issue: a.Issue, Session: a.Session, Attempt: a.Attempt,
			State: stateName(mcp.StateRunning), Actor: a.Assignee,
		})
	}
	return httpstate.NewSnapshotResponse(snap, id, now)
}

// statusDoc is a document `lambe status -json` prints.
type statusDoc interface {
	httpstate.SnapshotResponse | StoresSnapshot
}

func encodeStatus[D statusDoc](w io.Writer, doc D) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(doc)
}

// queueLanes resolves a configuration's readiness lanes: the configured
// required labels and the named-workflow routing labels, joined through the
// tracker package's one code source for that selection. A nil configuration
// has no lanes.
func queueLanes(cfg *config.Config) (labels, routeLabels []string) {
	if cfg == nil {
		return nil, nil
	}
	for _, route := range cfg.Workflows {
		routeLabels = append(routeLabels, route.Label)
	}
	return cfg.Labels, routeLabels
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// clip truncates s to n runes with an ellipsis.
func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
