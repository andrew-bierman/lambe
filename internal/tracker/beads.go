package tracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Beads is the Tracker implementation over a Transport. All typed-outcome
// mapping (lost races, freezes, lease loss, journal truncation) lives here,
// so neither transport needs to know the semantics.
type Beads struct {
	t     Transport
	actor string

	flushMu  sync.Mutex // serializes FlushWrites so no batch is applied twice
	prefixMu sync.Mutex // serializes first issue_prefix fetch without blocking b.mu
	prefix   atomic.Pointer[string]

	mu      sync.Mutex
	pending []BatchOp
}

// NewBeads returns a tracker bound to t, writing guarded operations as
// actor.
func NewBeads(t Transport, actor string) *Beads {
	return &Beads{t: t, actor: actor}
}

// issueJSON mirrors the bead fields lambe reads. Metadata values arrive as
// arbitrary JSON scalars, so they are normalized to strings.
type issueJSON struct {
	ID          string         `json:"id"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	Status      string         `json:"status"`
	Assignee    string         `json:"assignee"`
	Revision    string         `json:"revision"`
	Priority    int            `json:"priority"`
	Labels      []string       `json:"labels"`
	CreatedAt   time.Time      `json:"created_at"`
	UpdatedAt   time.Time      `json:"updated_at"`
	Metadata    map[string]any `json:"metadata"`
}

func (j issueJSON) toIssue() Issue {
	return decodeIssue(&j)
}

func decodeIssue(j *issueJSON) Issue {
	meta := make(map[string]string, len(j.Metadata))
	for k, v := range j.Metadata {
		meta[k] = metadataString(v)
	}
	labels := make([]string, len(j.Labels))
	for i, label := range j.Labels {
		labels[i] = normalizeBeadLabel(label)
	}
	return Issue{
		ID:           j.ID,
		Identifier:   j.ID,
		Title:        j.Title,
		Description:  j.Description,
		Status:       ParseStatus(j.Status),
		State:        State(j.Status),
		Assignee:     j.Assignee,
		Revision:     j.Revision,
		Priority:     j.Priority,
		Labels:       labels,
		CreatedAt:    j.CreatedAt,
		UpdatedAt:    j.UpdatedAt,
		Metadata:     meta,
		Dispatchable: true,
	}
}

// normalizeBeadLabel trims and lowercases a bead label, avoiding allocations
// for the common case of already-normalized ASCII labels.
func normalizeBeadLabel(label string) string {
	n := len(label)
	if n == 0 {
		return ""
	}
	if label[0] <= ' ' || label[n-1] <= ' ' {
		return strings.ToLower(strings.TrimSpace(label))
	}
	for i := range n {
		c := label[i]
		if (c >= 'A' && c <= 'Z') || c >= 0x80 {
			return strings.ToLower(strings.TrimSpace(label))
		}
	}
	return label
}

// metadataString renders a decoded metadata value losslessly. bd returns
// numbers as JSON floats; plain %v formatting turns large integers (real
// process-group ids are typically >= 1e6) into scientific notation like
// "2.900324e+06", which strconv.Atoi rejects and crash recovery then loses
// the pgid binding. Integral floats below 1e15 render as plain integers.
func metadataString(v any) string {
	switch n := v.(type) {
	case string:
		return n
	case float64:
		if n == math.Trunc(n) && math.Abs(n) < 1e15 {
			return strconv.FormatInt(int64(n), 10)
		}
	case bool:
		return strconv.FormatBool(n)
	case nil:
		return ""
	}
	return fmt.Sprintf("%v", v)
}

// classifyExit maps bd exit codes to typed outcomes. It returns nil when
// the error carries no recognized code, leaving the original error in play.
func classifyExit(err error) error {
	var exitErr *ExitError
	if !errors.As(err, &exitErr) {
		return nil
	}
	switch exitErr.Code {
	case 13:
		return fmt.Errorf("%w: guard precondition no longer held: %w", ErrLostRace, err)
	case 14:
		return fmt.Errorf("%w: retry later: %w", ErrFrozen, err)
	default:
		return nil
	}
}

// Capabilities implements Tracker by parsing the backend version: the
// journal-watch, tombstone, and HTTP-lease features all landed after
// 1.3.x.
func (b *Beads) Capabilities(ctx context.Context) (Capabilities, error) {
	ver, err := b.t.Version(ctx)
	if err != nil {
		return Capabilities{}, fmt.Errorf("read bd version: %w", err)
	}
	major, minor, ok := parseBdVersion(ver)
	if !ok {
		return Capabilities{}, fmt.Errorf("unparseable bd version %q", ver)
	}
	atLeast := major > 1 || (major == 1 && minor >= 4)
	return Capabilities{SSEWatch: atLeast, RetainedTombstones: atLeast, HTTPHeartbeat: atLeast}, nil
}

// parseBdVersion pulls major and minor from strings like
// "bd version 1.3.4 (7ef2fd05e)".
func parseBdVersion(s string) (int, int, bool) {
	majStr, rest, ok := strings.Cut(bdVersionField(s), ".")
	if !ok {
		return 0, 0, false
	}
	minStr, _, _ := strings.Cut(rest, ".")
	maj, err1 := strconv.Atoi(majStr)
	minor, err2 := strconv.Atoi(minStr)
	return maj, minor, err1 == nil && err2 == nil
}

func bdVersionField(s string) string {
	for len(s) > 0 {
		s = strings.TrimLeft(s, " \t\r\n\v\f")
		if s == "" {
			return ""
		}
		i := 0
		for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' && s[i] != '\n' && s[i] != '\v' && s[i] != '\f' {
			i++
		}
		tok := s[:i]
		s = s[i:]
		if tok == "version" {
			s = strings.TrimLeft(s, " \t\r\n\v\f")
			j := 0
			for j < len(s) && s[j] != ' ' && s[j] != '\t' && s[j] != '\r' && s[j] != '\n' && s[j] != '\v' && s[j] != '\f' {
				j++
			}
			return s[:j]
		}
	}
	return ""
}

// Dispatchable implements Tracker. The empty query must not touch the
// tracker at all.
func (b *Beads) Dispatchable(ctx context.Context, q DispatchQuery) ([]Issue, error) {
	if q.Empty() {
		return nil, nil
	}
	res, err := b.t.List(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("list dispatchable: %w", err)
	}
	issues, err := decodeIssues(res)
	if err != nil {
		return nil, fmt.Errorf("decode dispatchable: %w", err)
	}
	return issues, nil
}

// decodeIssues normalizes a list reply into typed issues.
func decodeIssues(res Result) ([]Issue, error) {
	var rows []issueJSON
	if err := json.Unmarshal(res.Data, &rows); err != nil {
		return nil, err
	}
	issues := make([]Issue, len(rows))
	for i := range rows {
		issues[i] = decodeIssue(&rows[i])
	}
	return issues, nil
}

// recordStatuses returns the statuses lambe's own records live under.
// Attempt beads are blocked once recorded, but a record caught before its
// status flip is still open or in progress, so the record-set read spans all
// three.
func recordStatuses() []Status {
	return []Status{StatusOpen, StatusInProgress, StatusBlocked}
}

// ListByMetadata implements Tracker: one query returns every non-terminal
// record carrying key=value, uncapped by the backend's default row limit.
func (b *Beads) ListByMetadata(ctx context.Context, key, value string) ([]Issue, error) {
	if key == "" || value == "" {
		return nil, fmt.Errorf("list by metadata: key and value required")
	}
	res, err := b.t.List(ctx, DispatchQuery{
		Statuses:  recordStatuses(),
		Metadata:  map[string]string{key: value},
		Unlimited: true,
	})
	if err != nil {
		return nil, fmt.Errorf("list by metadata %s=%s: %w", key, value, err)
	}
	issues, err := decodeIssues(res)
	if err != nil {
		return nil, fmt.Errorf("decode %s=%s records: %w", key, value, err)
	}
	return issues, nil
}

// Claim implements Tracker.
func (b *Beads) Claim(ctx context.Context, id string) (Issue, error) {
	res, err := b.t.Update(ctx, UpdateRequest{ID: id, Claim: true})
	if err != nil {
		if typed := classifyExit(err); typed != nil {
			return Issue{}, fmt.Errorf("claim %s: %w", id, typed)
		}
		if claimsRace(err) {
			return Issue{}, fmt.Errorf("claim %s: %w: already held by another actor: %w", id, ErrLostRace, err)
		}
		return Issue{}, fmt.Errorf("claim %s: %w", id, err)
	}
	issue, err := decodeOneIssue(res.Data)
	if err != nil {
		return Issue{}, fmt.Errorf("claim %s: %w", id, err)
	}
	return issue, nil
}

// claimsRace recognizes the non-guarded claim refusal: bd exit 1 with the
// "already claimed by" body. The guarded path (exit 13) is classified by
// exit code.
func claimsRace(err error) bool {
	var exitErr *ExitError
	return errors.As(err, &exitErr) &&
		(strings.Contains(exitErr.Stderr, "already claimed by") || strings.Contains(exitErr.Stdout, "already claimed by"))
}

// Release implements Tracker. The release is guarded by our own identity so
// we never drop another actor's claim; a mismatch reads as lease loss.
func (b *Beads) Release(ctx context.Context, id string) error {
	_, err := b.t.Unclaim(ctx, id, b.actor)
	if err != nil {
		if typed := classifyExit(err); typed != nil {
			return fmt.Errorf("release %s: %w", id, typed)
		}
		if strings.Contains(exitText(err), "assignee mismatch") {
			return fmt.Errorf("release %s: %w: held by another actor: %w", id, ErrNotOwner, err)
		}
		if strings.Contains(exitText(err), "cannot unclaim closed issue") {
			return fmt.Errorf("release %s: %w: issue is closed: %w", id, ErrNotOwner, err)
		}
		// Someone blocked, deferred, or deleted the issue meanwhile. bd only
		// unclaims running or open work, so retrying can never succeed.
		if text := exitText(err); strings.Contains(text, "no matching row") || strings.Contains(text, "no issue found") {
			return fmt.Errorf("release %s: %w: issue was parked or deleted: %w", id, ErrNotOwner, err)
		}
		return fmt.Errorf("release %s: %w", id, err)
	}
	return nil
}

// Heartbeat implements Tracker. bd distinguishes "you no longer hold this"
// only by message (the failure is a plain exit 1), so the texts bd uses for
// reclaimed, released, and closed claims are matched here.
func (b *Beads) Heartbeat(ctx context.Context, id string) error {
	_, err := b.t.Heartbeat(ctx, id)
	if err == nil {
		return nil
	}
	if typed := classifyExit(err); typed != nil {
		return fmt.Errorf("heartbeat %s: %w", id, typed)
	}
	if lostClaim(exitText(err)) {
		return fmt.Errorf("heartbeat %s: %w: %w", id, ErrNotOwner, err)
	}
	return fmt.Errorf("heartbeat %s: %w", id, err)
}

var lostClaimPhrases = [...]string{"already claimed by", "not claimable", "not owner"}

// containsFoldASCII reports whether s contains lowerSubstr (lowercase ASCII)
// using case-insensitive ASCII matching without allocating.
func containsFoldASCII(s, lowerSubstr string) bool {
	n := len(lowerSubstr)
	if n == 0 {
		return true
	}
	if len(s) < n {
		return false
	}
	firstLower := lowerSubstr[0]
	firstUpper := firstLower
	if firstLower >= 'a' && firstLower <= 'z' {
		firstUpper = firstLower - ('a' - 'A')
	}
	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		c := s[i]
		if c != firstLower && c != firstUpper {
			continue
		}
		matched := true
		for j := 1; j < n; j++ {
			sc := s[i+j]
			if sc >= 'A' && sc <= 'Z' {
				sc += 'a' - 'A'
			}
			if sc != lowerSubstr[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// lostClaim recognizes bd's two refusals to extend a lease: another actor
// holds the claim, or the issue is no longer in progress. It matches whole
// phrases because every bd error repeats the issue id, and a false match
// kills a healthy agent: "claim" alone matches an id like hq-claim-9, and
// "lease" alone matches "release" and "please retry".
func lostClaim(text string) bool {
	for _, phrase := range lostClaimPhrases {
		if containsFoldASCII(text, phrase) {
			return true
		}
	}
	return false
}

// Reclaim implements Tracker.
func (b *Beads) Reclaim(ctx context.Context, olderThan time.Duration, ids []string) error {
	_, err := b.t.Reclaim(ctx, olderThan, ids)
	if err != nil {
		if typed := classifyExit(err); typed != nil {
			return fmt.Errorf("reclaim: %w", typed)
		}
		return fmt.Errorf("reclaim: %w", err)
	}
	return nil
}

// Defer implements Tracker: the until date is the wake timer, enforced
// lazily by the next dispatch read. `bd defer` itself checks nothing, so a
// stale owner could park a peer's live claim or reopen a closed issue. The
// write is instead a guarded update: it expects our own running claim, and
// on a mismatch re-reads the issue and tries once more against what it saw.
// An issue held by another actor, or closed, fails with ErrNotOwner.
func (b *Beads) Defer(ctx context.Context, id string, until time.Time, reason string) error {
	err := b.deferGuarded(ctx, id, until, reason, b.actor, StatusInProgress)
	if errors.Is(err, ErrLostRace) {
		res, showErr := b.t.Show(ctx, id)
		if showErr != nil {
			return fmt.Errorf("defer %s: recheck owner: %w", id, showErr)
		}
		issue, decErr := decodeOneIssue(res.Data)
		if decErr != nil {
			return fmt.Errorf("defer %s: recheck owner: %w", id, decErr)
		}
		// A parked issue keeps its assignee; deferring it would undo the park.
		parked := issue.Status == StatusNeedsHuman || (issue.Status == StatusBlocked && ParkedByLambe(issue))
		if issue.Status == StatusClosed || parked || (issue.Assignee != "" && issue.Assignee != b.actor) {
			return fmt.Errorf("defer %s: %w: status %s, held by %q", id, ErrNotOwner, issue.State, issue.Assignee)
		}
		err = b.deferGuarded(ctx, id, until, reason, issue.Assignee, Status(issue.State))
	}
	if err != nil {
		return fmt.Errorf("defer %s: %w", id, err)
	}
	return nil
}

func (b *Beads) deferGuarded(ctx context.Context, id string, until time.Time, reason, assignee string, status Status) error {
	_, err := b.t.Update(ctx, UpdateRequest{
		ID: id, IfAssignee: &assignee, IfStatus: status,
		Status: StatusDeferred, DeferUntil: &until, DeferReason: reason,
	})
	if typed := classifyExit(err); typed != nil {
		return typed
	}
	return err
}

// eventJSON mirrors one journal record line.
type eventJSON struct {
	Seq     int64  `json:"seq"`
	TS      string `json:"ts"`
	Op      string `json:"op"`
	IssueID string `json:"issue_id"`
	Actor   string `json:"actor"`
}

// Events implements Tracker. A checkpoint below the retained floor yields
// a *TruncatedError so the consumer re-baselines from Floor.
func (b *Beads) Events(ctx context.Context, since int64) ([]Event, error) {
	res, err := b.t.Events(ctx, since)
	if err != nil {
		if trunc := asTruncated(err); trunc != nil {
			return nil, trunc
		}
		if typed := classifyExit(err); typed != nil {
			return nil, typed
		}
		if strings.Contains(exitText(err), "journal is disabled") {
			return nil, ErrJournalDisabled
		}
		return nil, fmt.Errorf("read events: %w", err)
	}
	var events []Event
	raw := res.Raw
	for len(raw) > 0 {
		var line []byte
		if idx := bytes.IndexByte(raw, '\n'); idx >= 0 {
			line = raw[:idx]
			raw = raw[idx+1:]
		} else {
			line = raw
			raw = nil
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' {
			continue // bd prints human notes alongside the records
		}
		var r eventJSON
		if err := json.Unmarshal(line, &r); err != nil {
			return nil, fmt.Errorf("decode event line %q: %w", line, err)
		}
		at, err := time.Parse(time.RFC3339, r.TS)
		if err != nil {
			return nil, fmt.Errorf("decode event %d timestamp: %w", r.Seq, err)
		}
		events = append(events, Event{Seq: r.Seq, At: at, Op: r.Op, IssueID: r.IssueID, Actor: r.Actor})
	}
	return events, nil
}

// asTruncated pulls the structured truncation reply out of a failed events
// call. bd reports it as exit 1 whose stdout envelope carries the code and
// the retained window.
func asTruncated(err error) *TruncatedError {
	var exitErr *ExitError
	if !errors.As(err, &exitErr) {
		return nil
	}
	var env struct {
		Data struct {
			Code  string `json:"code"`
			Floor int64  `json:"floor"`
			Head  int64  `json:"head"`
		} `json:"data"`
	}
	if jsonErr := json.Unmarshal([]byte(exitErr.Stdout), &env); jsonErr != nil {
		return nil
	}
	if env.Data.Code != "events_journal_truncated" {
		return nil
	}
	return &TruncatedError{Floor: env.Data.Floor, Head: env.Data.Head}
}

// issuePrefix returns (and caches) the tracker's issue id prefix so pinned
// creates can compose prefix-qualified ids.
func (b *Beads) issuePrefix(ctx context.Context) (string, error) {
	if p := b.prefix.Load(); p != nil {
		return *p, nil
	}
	b.prefixMu.Lock()
	defer b.prefixMu.Unlock()
	if p := b.prefix.Load(); p != nil {
		return *p, nil
	}
	p, err := b.t.ConfigGet(ctx, "issue_prefix")
	if err != nil {
		return "", fmt.Errorf("read issue_prefix: %w", err)
	}
	if p == "" {
		return "", fmt.Errorf("tracker reported empty issue_prefix")
	}
	b.prefix.Store(&p)
	return p, nil
}

// EnsureIssue implements Tracker.
func (b *Beads) EnsureIssue(ctx context.Context, key string, spec IssueSpec) (Issue, error) {
	prefix, err := b.issuePrefix(ctx)
	if err != nil {
		return Issue{}, err
	}
	id := prefix + "-" + key
	res, err := b.t.Create(ctx, CreateRequest{
		ID:        id,
		Title:     spec.Title,
		Type:      spec.Type,
		Priority:  spec.Priority,
		Labels:    spec.Labels,
		Metadata:  spec.Metadata,
		Ephemeral: spec.Ephemeral,
	})
	if err == nil {
		issue, err := decodeOneIssue(res.Data)
		if err != nil {
			return Issue{}, fmt.Errorf("ensure %s: %w", id, err)
		}
		return issue, nil
	}
	if strings.Contains(exitText(err), "already exists") {
		show, showErr := b.t.Show(ctx, id)
		if showErr != nil {
			return Issue{}, fmt.Errorf("ensure %s: show existing: %w", id, showErr)
		}
		issue, decErr := decodeOneIssue(show.Data)
		if decErr != nil {
			return Issue{}, fmt.Errorf("ensure %s: decode existing: %w", id, decErr)
		}
		return issue, nil
	}
	if typed := classifyExit(err); typed != nil {
		return Issue{}, fmt.Errorf("ensure %s: %w", id, typed)
	}
	return Issue{}, fmt.Errorf("ensure %s: %w", id, err)
}

// Metadata keys lambe stamps on its operational records.
const (
	metaKind            = "lambe_kind"
	metaSession         = "lambe_session"
	metaAttempt         = "lambe_attempt"
	metaPGID            = "lambe_pgid"
	metaProcessIdentity = "lambe_process_identity"
	metaWakeAt          = "lambe_wake_at"
)

// MetaKind is the exported name of the metadata key marking lambe's own
// operational records (attempt bindings). Surfaces reading the dispatch
// front use it to hide internal beads from human-facing views.
const MetaKind = metaKind

// kindAttempt is the lambe_kind value of attempt records.
const kindAttempt = "attempt"

// KindAttempt is the exported name of the lambe_kind value marking attempt
// records. Pair it with MetaKind in ListByMetadata to read every attempt in
// one query.
const KindAttempt = kindAttempt

// attemptFromIssue decodes one attempt record. It reports false for a record
// missing its session or attempt number, which a partial write can leave
// behind.
func attemptFromIssue(issue Issue) (Attempt, bool) {
	meta := issue.Metadata
	session := meta[metaSession]
	n, err := strconv.Atoi(meta[metaAttempt])
	if session == "" || err != nil {
		return Attempt{}, false
	}
	a := Attempt{SessionID: session, Number: n}
	if pgid, err := strconv.Atoi(meta[metaPGID]); err == nil {
		a.PGID = pgid
		a.ProcessIdentity = meta[metaProcessIdentity]
	}
	if wake := meta[metaWakeAt]; wake != "" {
		if t, err := time.Parse(time.RFC3339, wake); err == nil {
			a.WakeAt = t
		}
	}
	return a, true
}

// GroupAttempts buckets attempt records by session id, sorted by attempt
// number within each session. Feed it the result of ListByMetadata(MetaKind,
// KindAttempt): the whole attempt set arrives in one read instead of a query
// per session, which is the difference between one engine start and one per
// issue when the transport shells out.
func GroupAttempts(records []Issue) map[string][]Attempt {
	grouped := make(map[string][]Attempt, len(records))
	for i := range records {
		a, ok := attemptFromIssue(records[i])
		if !ok {
			continue
		}
		grouped[a.SessionID] = append(grouped[a.SessionID], a)
	}
	for _, list := range grouped {
		if len(list) > 1 {
			sort.Slice(list, func(i, j int) bool { return list[i].Number < list[j].Number })
		}
	}
	return grouped
}

// attemptKey builds the pinned-id key for one attempt record.
func attemptKey(sessionID string, number int) string {
	return "att-" + sessionID + "-" + strconv.Itoa(number)
}

// knownAttempts remembers attempt bead ids this process has created or
// updated, so a re-put (the daemon's pgid persist) goes straight to the
// update instead of paying a failed create first. A stale entry is harmless:
// an update of a missing bead falls back to create.
var knownAttempts sync.Map

// attemptProbeMax bounds the attempt numbers an id-addressed read probes for
// one session; it matches the attempt_cap ceiling.
const attemptProbeMax = 100

// PutAttempt implements Tracker: a pinned-id create that already carries the
// blocked status and every metadata field (one bd call for a new record),
// and an idempotent metadata update for a re-put.
func (b *Beads) PutAttempt(ctx context.Context, a Attempt) error {
	if a.SessionID == "" || a.Number < 1 {
		return fmt.Errorf("put attempt: session id and positive attempt number required")
	}
	prefix, err := b.issuePrefix(ctx)
	if err != nil {
		return err
	}
	id := prefix + "-" + attemptKey(a.SessionID, a.Number)
	meta := map[string]string{
		metaKind:            kindAttempt,
		metaSession:         a.SessionID,
		metaAttempt:         strconv.Itoa(a.Number),
		metaPGID:            strconv.Itoa(a.PGID),
		metaProcessIdentity: a.ProcessIdentity,
	}
	if !a.WakeAt.IsZero() {
		meta[metaWakeAt] = a.WakeAt.UTC().Format(time.RFC3339)
	}
	// Operational records stay off the ready dispatch front: an open attempt
	// bead would be dispatched as work by the loop's own two-read within the
	// same tick that wrote it, so the create itself is "blocked". The record
	// stays readable by id and by metadata query.
	create := func() error {
		_, err := b.t.Create(ctx, CreateRequest{
			ID:       id,
			Title:    fmt.Sprintf("attempt %d of session %s", a.Number, a.SessionID),
			Priority: 2,
			Labels:   []string{"lambe", kindAttempt},
			Metadata: meta,
			Status:   StatusBlocked,
		})
		return err
	}
	// A re-put finds the issue existing (whose create metadata is not
	// applied), so the pgid/wake fields ride on an update.
	update := func() error {
		fields := map[string]string{metaWakeAt: ""}
		if a.PGID > 0 {
			fields[metaPGID] = strconv.Itoa(a.PGID)
			fields[metaProcessIdentity] = a.ProcessIdentity
		}
		if !a.WakeAt.IsZero() {
			fields[metaWakeAt] = a.WakeAt.UTC().Format(time.RFC3339)
		}
		_, err := b.t.Update(ctx, UpdateRequest{ID: id, Status: StatusBlocked, Metadata: fields})
		return err
	}
	done := func(err error) error {
		if err == nil {
			knownAttempts.Store(id, struct{}{})
			return nil
		}
		if typed := classifyExit(err); typed != nil {
			return fmt.Errorf("put attempt %s: %w", id, typed)
		}
		return fmt.Errorf("put attempt %s: %w", id, err)
	}
	if _, known := knownAttempts.Load(id); known {
		err := update()
		if err == nil || !strings.Contains(exitText(err), "no issue found") {
			return done(err)
		}
	}
	err = create()
	if err != nil && strings.Contains(exitText(err), "already exists") {
		err = update()
	}
	return done(err)
}

// Attempts implements Tracker: an id-addressed read. Attempt ids are
// deterministic (<prefix>-att-<session>-<n>), so one `list --id` over the
// candidate numbers replaces the metadata-field scan, which costs a full
// table pass on a large hub. Ordered by attempt number. A whole-set read is
// ListByMetadata plus GroupAttempts.
func (b *Beads) Attempts(ctx context.Context, sessionID string) ([]Attempt, error) {
	prefix, err := b.issuePrefix(ctx)
	if err != nil {
		return nil, fmt.Errorf("list attempts for %s: %w", sessionID, err)
	}
	ids := make([]string, 0, attemptProbeMax)
	for n := 1; n <= attemptProbeMax; n++ {
		ids = append(ids, prefix+"-"+attemptKey(sessionID, n))
	}
	res, err := b.t.List(ctx, DispatchQuery{IDs: ids})
	if err != nil {
		return nil, fmt.Errorf("list attempts for %s: %w", sessionID, err)
	}
	rows, err := decodeIssues(res)
	if err != nil {
		return nil, fmt.Errorf("decode attempts: %w", err)
	}
	attempts := make([]Attempt, 0, len(rows))
	for _, r := range rows {
		if r.Metadata[metaKind] != kindAttempt || r.Metadata[metaSession] != sessionID {
			continue
		}
		a, ok := attemptFromIssue(r)
		if !ok {
			continue
		}
		attempts = append(attempts, a)
	}
	sort.Slice(attempts, func(i, j int) bool { return attempts[i].Number < attempts[j].Number })
	return attempts, nil
}

// queue validates op against the batch grammar and buffers it for the next
// FlushWrites.
func (b *Beads) queue(op BatchOp) error {
	if _, err := op.Render(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pending = append(b.pending, op)
	return nil
}

// QueueClose buffers a terminal close whose comment rides as the close
// reason. The write is applied by the next FlushWrites.
func (b *Beads) QueueClose(id, comment string) error {
	return b.queue(BatchClose(id, comment))
}

// QueueUpdate buffers a grammar-legal field update (status, priority,
// title, assignee, force). Metadata is not settable through the batch
// grammar, so metadata writes — attempt re-puts included — must keep using
// the single-op Update path. The write is applied by the next FlushWrites.
func (b *Beads) QueueUpdate(id string, f BatchFields) error {
	return b.queue(BatchUpdate(id, f))
}

// QueueCreate buffers a grammar-legal create (type, priority, title only;
// no pinned id, labels, or metadata — those need the single-op path).
func (b *Beads) QueueCreate(typ string, priority int, title string) error {
	return b.queue(BatchCreate(typ, priority, title))
}

// QueueDepAdd buffers a dependency add. An empty depType is bd's default.
func (b *Beads) QueueDepAdd(fromID, toID, depType string) error {
	return b.queue(BatchDepAdd(fromID, toID, depType))
}

// QueueDepRemove buffers a dependency removal.
func (b *Beads) QueueDepRemove(fromID, toID string) error {
	return b.queue(BatchDepRemove(fromID, toID))
}

// FlushWrites applies every queued write in one bd batch transaction: one
// engine start and one commit instead of N. An empty buffer contacts
// nothing. A failed batch is rolled back atomically by bd, so the buffer is
// kept and the caller may retry (or drop it by re-queuing nothing and
// abandoning the tracker). Claims, defers, and heartbeats are outside the
// batch grammar and always go single-op; queue only what the grammar
// allows. Writes queued while a flush is running stay queued for the next.
func (b *Beads) FlushWrites(ctx context.Context) error {
	b.flushMu.Lock()
	defer b.flushMu.Unlock()
	b.mu.Lock()
	pending := b.pending[:len(b.pending):len(b.pending)]
	b.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	if _, err := b.t.Batch(ctx, pending); err != nil {
		if typed := classifyExit(err); typed != nil {
			return fmt.Errorf("flush writes: %w", typed)
		}
		return fmt.Errorf("flush writes: %w", err)
	}
	b.mu.Lock()
	remaining := copy(b.pending, b.pending[len(pending):])
	clear(b.pending[remaining:])
	if remaining == 0 && cap(b.pending) > 64 {
		b.pending = nil
	} else {
		b.pending = b.pending[:remaining]
	}
	b.mu.Unlock()
	return nil
}

// BufferedWrites reports how many writes are queued, awaiting the next
// FlushWrites.
func (b *Beads) BufferedWrites() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pending)
}

// decodeOneIssue accepts the single bead or single-element array shapes bd
// uses across create, update, claim, and show.
func decodeOneIssue(data json.RawMessage) (Issue, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return Issue{}, fmt.Errorf("empty issue payload")
	}
	if trimmed[0] == '[' {
		var rows []issueJSON
		if err := json.Unmarshal(trimmed, &rows); err != nil {
			return Issue{}, err
		}
		if len(rows) != 1 {
			return Issue{}, fmt.Errorf("expected one issue, got %d", len(rows))
		}
		return identified(&rows[0])
	}
	var row issueJSON
	if err := json.Unmarshal(trimmed, &row); err != nil {
		return Issue{}, err
	}
	return identified(&row)
}

// identified rejects a reply that decodes but names no issue (null, {}, or
// an unrelated object), which would otherwise pass as a successful write.
func identified(row *issueJSON) (Issue, error) {
	if row.ID == "" {
		return Issue{}, fmt.Errorf("issue payload has no id")
	}
	return decodeIssue(row), nil
}

// exitText concatenates a failed command's output for message-based
// classification.
func exitText(err error) string {
	var exitErr *ExitError
	if !errors.As(err, &exitErr) {
		return err.Error()
	}
	return exitErr.Stdout + exitErr.Stderr
}

// ExitOutput returns a failed bd command's combined output for
// message-based classification. Non-exit errors render as their message
// text.
func ExitOutput(err error) string {
	return exitText(err)
}

// compile-time interface check.
var _ Tracker = (*Beads)(nil)
