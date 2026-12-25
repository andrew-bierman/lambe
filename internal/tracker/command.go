package tracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	commandProtocolVersion = 1
	maxAdapterResponse     = 16 << 20
)

// Command implements the task-store protocol by invoking a configured executable once per call.
type Command struct {
	argv  []string
	dir   string
	actor string
}

// NewCommand resolves the executable without invoking a shell or running the adapter.
func NewCommand(argv []string, dir, actor string) (*Command, error) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return nil, errors.New("task adapter command requires an executable")
	}
	for _, arg := range argv {
		if strings.ContainsRune(arg, 0) {
			return nil, errors.New("task adapter command arguments must not contain NUL")
		}
	}
	executable := argv[0]
	if strings.ContainsRune(executable, filepath.Separator) && !filepath.IsAbs(executable) {
		var err error
		executable, err = filepath.Abs(filepath.Join(dir, executable))
		if err != nil {
			return nil, fmt.Errorf("resolve task adapter: %w", err)
		}
	}
	path, err := exec.LookPath(executable)
	if err != nil {
		return nil, fmt.Errorf("find task adapter: %w", err)
	}
	return &Command{argv: append([]string{path}, argv[1:]...), dir: dir, actor: actor}, nil
}

type adapterRequest[P any] struct {
	Version int    `json:"version"`
	Method  string `json:"method"`
	Actor   string `json:"actor"`
	Params  P      `json:"params"`
}

type adapterResponse struct {
	Version int             `json:"version"`
	Result  json.RawMessage `json:"result"`
	Error   *adapterError   `json:"error"`
}

type adapterError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Floor   int64  `json:"floor"`
	Head    int64  `json:"head"`
}

// AdapterError classifies a command adapter failure while retaining its underlying error.
type AdapterError struct {
	Category string
	Cause    error
}

// Error implements error.
func (e *AdapterError) Error() string { return fmt.Sprintf("%s: %v", e.Category, e.Cause) }

// Unwrap returns the underlying command or response failure.
func (e *AdapterError) Unwrap() error { return e.Cause }

func (e *adapterError) err() error {
	switch e.Code {
	case "lost_race":
		return fmt.Errorf("%w: %s", ErrLostRace, e.Message)
	case "not_owner":
		return fmt.Errorf("%w: %s", ErrNotOwner, e.Message)
	case "frozen":
		return fmt.Errorf("%w: %s", ErrFrozen, e.Message)
	case "journal_disabled":
		return fmt.Errorf("%w: %s", ErrJournalDisabled, e.Message)
	case "journal_truncated":
		return &TruncatedError{Floor: e.Floor, Head: e.Head}
	case "unsupported":
		return fmt.Errorf("%w: %s", ErrUnsupported, e.Message)
	default:
		category := e.Code
		if strings.TrimSpace(category) == "" {
			category = "tracker_response"
		}
		return &AdapterError{Category: category, Cause: errors.New(e.Message)}
	}
}

var errAdapterResponseTooLarge = errors.New("response exceeds 16 MiB")

type adapterOutput struct {
	buffer   bytes.Buffer
	overflow bool
}

func (b *adapterOutput) Write(p []byte) (int, error) {
	if len(p) > maxAdapterResponse-b.buffer.Len() {
		b.overflow = true
		return 0, errAdapterResponseTooLarge
	}
	return b.buffer.Write(p)
}

func adapterCall[R, P any](ctx context.Context, c *Command, method string, params P) (R, error) {
	var result R
	input, err := json.Marshal(adapterRequest[P]{Version: commandProtocolVersion, Method: method, Actor: c.actor, Params: params})
	if err != nil {
		return result, err
	}
	ctx, cancel := context.WithTimeout(ctx, DefaultCommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.argv[0], c.argv[1:]...) // #nosec G204 -- explicit operator configuration
	cmd.Dir = c.dir
	cmd.Stdin = bytes.NewReader(append(input, '\n'))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	kill := func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.Cancel = kill
	var stdout adapterOutput
	cmd.Stdout = &stdout
	err = cmd.Run()
	if cmd.Process != nil {
		_ = kill()
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		// The adapter exited zero; only a helper it left behind held stdout.
		// Its response is complete, so judge the call by that.
		err = nil
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	} else if stdout.overflow {
		// The adapter usually dies of the broken pipe this causes, and its
		// exit status would hide the reason.
		err = errAdapterResponseTooLarge
	}
	if err != nil {
		return result, &AdapterError{Category: "tracker_request", Cause: fmt.Errorf("task adapter %s: %w", method, err)}
	}
	var response adapterResponse
	if err := json.Unmarshal(stdout.buffer.Bytes(), &response); err != nil {
		return result, &AdapterError{Category: "tracker_response", Cause: fmt.Errorf("decode task adapter %s response: %w", method, err)}
	}
	if response.Version != commandProtocolVersion {
		return result, &AdapterError{Category: "tracker_response", Cause: fmt.Errorf("task adapter %s: protocol version %d, expected %d", method, response.Version, commandProtocolVersion)}
	}
	if response.Error != nil {
		// Serializers without omit-empty send "result": null beside an
		// error; that is an absent result, not a second answer.
		if payload := bytes.TrimSpace(response.Result); len(payload) != 0 && !bytes.Equal(payload, []byte("null")) {
			return result, &AdapterError{Category: "tracker_response", Cause: fmt.Errorf("task adapter %s: response contains both result and error", method)}
		}
		return result, fmt.Errorf("task adapter %s: %w", method, response.Error.err())
	}
	if bytes.Equal(bytes.TrimSpace(response.Result), []byte("null")) {
		return result, &AdapterError{Category: "tracker_response", Cause: fmt.Errorf("task adapter %s: result must not be null", method)}
	}
	if err := json.Unmarshal(response.Result, &result); err != nil {
		return result, &AdapterError{Category: "tracker_response", Cause: fmt.Errorf("decode task adapter %s result: %w", method, err)}
	}
	return result, nil
}

func adapterWrite[P any](ctx context.Context, c *Command, method string, params P) error {
	_, err := adapterCall[struct{}](ctx, c, method, params)
	return err
}

// commandIssue keeps the command protocol's optional metadata errors local to each field.
type commandIssue struct{ Issue }

func (i *commandIssue) UnmarshalJSON(data []byte) error {
	wire := struct {
		*Issue
		NativeRef   json.RawMessage `json:"native_ref"`
		BranchName  json.RawMessage `json:"branch_name"`
		AssigneeID  json.RawMessage `json:"assignee_id"`
		Description json.RawMessage
		Priority    json.RawMessage
		Labels      json.RawMessage
		BlockedBy   json.RawMessage
		URL         json.RawMessage
		CreatedAt   json.RawMessage
		UpdatedAt   json.RawMessage
	}{Issue: &i.Issue}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	i.NativeRef = optionalCommandField[map[string]json.RawMessage](wire.NativeRef)
	i.BranchName = optionalCommandField[string](wire.BranchName)
	i.AssigneeID = optionalCommandField[string](wire.AssigneeID)
	i.Description = optionalCommandField[string](wire.Description)
	i.Priority = optionalCommandField[int](wire.Priority)
	i.URL = optionalCommandField[string](wire.URL)
	i.CreatedAt = optionalCommandField[time.Time](wire.CreatedAt)
	i.UpdatedAt = optionalCommandField[time.Time](wire.UpdatedAt)
	if labels := commandLabels(wire.Labels); len(labels) > 0 {
		i.Labels = labels
	}
	for _, raw := range optionalCommandField[[]json.RawMessage](wire.BlockedBy) {
		if blocker := optionalCommandField[BlockerRef](raw); blocker != (BlockerRef{}) {
			i.BlockedBy = append(i.BlockedBy, blocker)
		}
	}
	return nil
}

func commandLabels(data json.RawMessage) []string {
	labels := []string{}
	for _, label := range optionalCommandField[[]json.RawMessage](data) {
		value := strings.ToLower(strings.TrimSpace(optionalCommandField[string](label)))
		if value != "" && !slices.Contains(labels, value) {
			labels = append(labels, value)
		}
	}
	return labels
}

func optionalCommandField[T any](data json.RawMessage) T {
	var value T
	if len(data) > 0 && json.Unmarshal(data, &value) == nil {
		return value
	}
	var zero T
	return zero
}

func adapterIssueCall[P any](ctx context.Context, c *Command, method string, params P) (Issue, error) {
	decoded, err := adapterCall[commandIssue](ctx, c, method, params)
	return decoded.Issue, err
}

// Init verifies the command speaks the supported protocol without creating tracker state.
func (c *Command) Init(ctx context.Context) error {
	_, err := c.Capabilities(ctx)
	return err
}

// AddWorkflowLabel adds a routing label without replacing existing labels.
func (c *Command) AddWorkflowLabel(ctx context.Context, id, label string) error {
	return c.AddWorkflowLabelWithReceipt(ctx, id, label, "")
}

// Readiness returns ready and blocked tasks for the requested lanes.
func (c *Command) Readiness(ctx context.Context, labels, anyLabels []string) ([]ReadinessRow, error) {
	rows, err := adapterCall[[]struct {
		ReadinessRow
		Blocked bool `json:"blocked"`
	}](ctx, c, "readiness", struct {
		Labels    []string `json:"labels"`
		AnyLabels []string `json:"any_labels"`
	}{labels, anyLabels})
	if err != nil {
		return nil, err
	}
	out := make([]ReadinessRow, 0, len(rows))
	for _, row := range rows {
		row.ReadinessRow.Blocked = row.Blocked
		out = append(out, row.ReadinessRow)
	}
	return out, nil
}

// Capabilities calls the adapter's capabilities operation.
func (c *Command) Capabilities(ctx context.Context) (Capabilities, error) {
	return adapterCall[Capabilities](ctx, c, "capabilities", struct{}{})
}

// Dispatchable calls the adapter's dispatchable operation.
func (c *Command) Dispatchable(ctx context.Context, q DispatchQuery) ([]Issue, error) {
	if q.Empty() {
		return nil, nil
	}
	rows, err := adapterCall[[]json.RawMessage](ctx, c, "dispatchable", struct {
		Query DispatchQuery `json:"query"`
	}{q})
	if err != nil {
		return nil, err
	}
	issues := make([]Issue, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	requested := make(map[string]bool, len(q.IDs))
	for _, id := range q.IDs {
		requested[id] = true
	}
	for index, row := range rows {
		var decoded commandIssue
		err := json.Unmarshal(row, &decoded)
		issue := decoded.Issue
		if err != nil || strings.TrimSpace(issue.ID) == "" {
			if len(requested) != 0 {
				return nil, fmt.Errorf("task adapter dispatchable: malformed ID refresh row %d", index)
			}
			slog.WarnContext(ctx, "task adapter state list omitted malformed issue", "row", index)
			continue
		}
		if len(requested) != 0 && !requested[issue.ID] {
			return nil, fmt.Errorf("task adapter dispatchable: ID refresh returned an unrequested ID")
		}
		if len(requested) != 0 && !issue.Status.Known() {
			return nil, fmt.Errorf("task adapter dispatchable: ID refresh row %d requires a known status", index)
		}
		if seen[issue.ID] {
			return nil, fmt.Errorf("task adapter dispatchable: response contains a duplicate ID")
		}
		seen[issue.ID] = true
		issues = append(issues, issue)
	}
	return issues, nil
}

// Claim calls the adapter's claim operation.
func (c *Command) Claim(ctx context.Context, id string) (Issue, error) {
	issue, err := adapterIssueCall(ctx, c, "claim", struct {
		ID string `json:"id"`
	}{id})
	if err == nil && (issue.ID != id || issue.Status != StatusInProgress || issue.Assignee != c.actor) {
		return Issue{}, fmt.Errorf("task adapter claim: response must identify the requested task and its new owner")
	}
	return issue, err
}

// Release calls the adapter's release operation.
func (c *Command) Release(ctx context.Context, id string) error {
	return adapterWrite(ctx, c, "release", struct {
		ID string `json:"id"`
	}{id})
}

// Heartbeat calls the adapter's heartbeat operation.
func (c *Command) Heartbeat(ctx context.Context, id string) error {
	return adapterWrite(ctx, c, "heartbeat", struct {
		ID string `json:"id"`
	}{id})
}

// Reclaim calls the adapter's reclaim operation.
func (c *Command) Reclaim(ctx context.Context, olderThan time.Duration, ids []string) error {
	return adapterWrite(ctx, c, "reclaim", struct {
		OlderThanMS int64    `json:"older_than_ms"`
		IDs         []string `json:"ids"`
	}{olderThan.Milliseconds(), ids})
}

// Defer calls the adapter's defer operation.
func (c *Command) Defer(ctx context.Context, id string, until time.Time, reason string) error {
	return adapterWrite(ctx, c, "defer", struct {
		ID     string    `json:"id"`
		Until  time.Time `json:"until"`
		Reason string    `json:"reason"`
	}{id, until, reason})
}

// Events calls the adapter's events operation.
func (c *Command) Events(ctx context.Context, since int64) ([]Event, error) {
	return adapterCall[[]Event](ctx, c, "events", struct {
		Since int64 `json:"since"`
	}{since})
}

// EnsureIssue calls the adapter's ensure_issue operation.
func (c *Command) EnsureIssue(ctx context.Context, key string, spec IssueSpec) (Issue, error) {
	return adapterIssueCall(ctx, c, "ensure_issue", struct {
		Key  string    `json:"key"`
		Spec IssueSpec `json:"spec"`
	}{key, spec})
}

// PutAttempt calls the adapter's put_attempt operation.
func (c *Command) PutAttempt(ctx context.Context, a Attempt) error {
	return adapterWrite(ctx, c, "put_attempt", struct {
		Attempt Attempt `json:"attempt"`
	}{a})
}

// Attempts calls the adapter's attempts operation. Every returned row must
// belong to the requested session: callers use the recorded process group
// to stop a stale agent, so another session's row must never get through.
func (c *Command) Attempts(ctx context.Context, sessionID string) ([]Attempt, error) {
	attempts, err := adapterCall[[]Attempt](ctx, c, "attempts", struct {
		SessionID string `json:"session_id"`
	}{sessionID})
	if err != nil {
		return nil, err
	}
	for _, a := range attempts {
		if a.SessionID != sessionID {
			return nil, &AdapterError{Category: "tracker_response", Cause: fmt.Errorf("task adapter attempts: got session %q, requested %q", a.SessionID, sessionID)}
		}
	}
	return attempts, nil
}

// ListAttempts reads the adapter's full attempt set for reports and crash recovery.
func (c *Command) ListAttempts(ctx context.Context) ([]Attempt, error) {
	return adapterCall[[]Attempt](ctx, c, "list_attempts", struct{}{})
}

// CreateTask calls the adapter's create_task operation.
func (c *Command) CreateTask(ctx context.Context, title string, labels []string) (Issue, error) {
	return adapterIssueCall(ctx, c, "create_task", struct {
		Title  string   `json:"title"`
		Labels []string `json:"labels"`
	}{title, labels})
}

// AddWorkflowLabelWithReceipt calls the adapter's add_workflow_label operation.
func (c *Command) AddWorkflowLabelWithReceipt(ctx context.Context, id, label, receipt string) error {
	return adapterWrite(ctx, c, "add_workflow_label", struct {
		ID      string `json:"id"`
		Label   string `json:"label"`
		Receipt string `json:"receipt"`
	}{id, label, receipt})
}

// HasEnqueueReceipt calls the adapter's has_enqueue_receipt operation.
func (c *Command) HasEnqueueReceipt(ctx context.Context, id, receipt string) (bool, error) {
	return adapterCall[bool](ctx, c, "has_enqueue_receipt", struct {
		ID      string `json:"id"`
		Receipt string `json:"receipt"`
	}{id, receipt})
}

// Comment calls the adapter's comment operation.
func (c *Command) Comment(ctx context.Context, issue, body string) error {
	return adapterWrite(ctx, c, "comment", struct {
		ID   string `json:"id"`
		Body string `json:"body"`
	}{issue, body})
}

// Close calls the adapter's close operation.
func (c *Command) Close(ctx context.Context, issue, ifAssignee, reason string) error {
	return adapterWrite(ctx, c, "close", struct {
		ID         string `json:"id"`
		IfAssignee string `json:"if_assignee"`
		Reason     string `json:"reason"`
	}{issue, ifAssignee, reason})
}

// NeedsHuman calls the adapter's needs_human operation.
func (c *Command) NeedsHuman(ctx context.Context, issue, reason, lastGateOutput string) error {
	return adapterWrite(ctx, c, "needs_human", struct {
		ID             string `json:"id"`
		Reason         string `json:"reason"`
		LastGateOutput string `json:"last_gate_output"`
	}{issue, reason, lastGateOutput})
}

// Tombstone calls the adapter's tombstone operation.
func (c *Command) Tombstone(ctx context.Context, issue string) error {
	return adapterWrite(ctx, c, "tombstone", struct {
		ID string `json:"id"`
	}{issue})
}

// IsTombstoned calls the adapter's is_tombstoned operation.
func (c *Command) IsTombstoned(ctx context.Context, issue string) (bool, error) {
	return adapterCall[bool](ctx, c, "is_tombstoned", struct {
		ID string `json:"id"`
	}{issue})
}

// IssueStatus calls the adapter's issue_status operation.
func (c *Command) IssueStatus(ctx context.Context, issue string) (Status, error) {
	return adapterCall[Status](ctx, c, "issue_status", struct {
		ID string `json:"id"`
	}{issue})
}

// Get calls the adapter's get_metadata operation.
func (c *Command) Get(ctx context.Context, issue, key string) (string, error) {
	return adapterCall[string](ctx, c, "get_metadata", struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}{issue, key})
}

// Put calls the adapter's put_metadata operation.
func (c *Command) Put(ctx context.Context, issue, key, value string) error {
	return adapterWrite(ctx, c, "put_metadata", struct {
		ID    string `json:"id"`
		Key   string `json:"key"`
		Value string `json:"value"`
	}{issue, key, value})
}

// MaterializeFormula calls the adapter's materialize_formula operation.
func (c *Command) MaterializeFormula(ctx context.Context, name, path string) error {
	return adapterWrite(ctx, c, "materialize_formula", struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}{name, path})
}
