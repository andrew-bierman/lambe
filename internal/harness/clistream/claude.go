// SPDX-License-Identifier: GPL-3.0-or-later

package clistream

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
)

// claude is Claude Code's dialect. The driver chooses the session ID, so the
// ID can be saved before any prompt is sent. The "initialize" control request
// makes the CLI report readiness (or a missing conversation) without a prompt.
type claude struct {
	busy  activity
	tools map[string]string // tool_use ID -> name
	// resets holds the reset time of every window the provider is rejecting.
	resets map[string]time.Time
	// category is the structured error on the turn's last assistant message.
	category string
	model    string
}

type claudeInput struct {
	Type    string        `json:"type"`
	UUID    string        `json:"uuid"`
	Message claudeMessage `json:"message"`
	// ParentToolUseID is always null: the driver writes only top-level turns.
	ParentToolUseID *string `json:"parent_tool_use_id"`
}

type claudeMessage struct {
	Role    string        `json:"role"`
	Content []textContent `json:"content"`
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type claudeControl struct {
	Type      string               `json:"type"`
	RequestID string               `json:"request_id"`
	Request   claudeControlRequest `json:"request"`
}

type claudeControlRequest struct {
	Subtype      string `json:"subtype"`
	CancelQueued bool   `json:"cancel_queued,omitempty"`
}

type claudeControlReply struct {
	Type     string                 `json:"type"`
	Response claudeControlReplyBody `json:"response"`
}

type claudeControlReplyBody struct {
	Subtype   string            `json:"subtype"`
	RequestID string            `json:"request_id"`
	Error     string            `json:"error,omitempty"`
	Response  *claudePermission `json:"response,omitempty"`
}

type claudePermission struct {
	Behavior string `json:"behavior"`
	Message  string `json:"message"`
}

func (*claude) args(sessionID string, resume bool) []string {
	flag := "--session-id"
	if resume {
		flag = "--resume"
	}
	return []string{
		"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		// Partial messages keep long generations from looking like silence;
		// replayed messages say when a steering message was read.
		"--include-partial-messages", "--replay-user-messages",
		flag, sessionID,
	}
}

func (*claude) newSessionID() string { return newUUID() }

func (*claude) handshake() any {
	return claudeControl{Type: "control_request", RequestID: "initialize", Request: claudeControlRequest{Subtype: "initialize"}}
}

func (*claude) userMessage(id, text string) any {
	return claudeInput{Type: "user", UUID: id, Message: claudeMessage{Role: "user", Content: []textContent{{Type: "text", Text: text}}}}
}

func (*claude) interrupt() (interruptMode, any) {
	return interruptByMessage, claudeControl{
		Type: "control_request", RequestID: newUUID(),
		Request: claudeControlRequest{Subtype: "interrupt", CancelQueued: true},
	}
}

// claudeFrame is the union of the output fields the driver reads.
type claudeFrame struct {
	Type            string `json:"type"`
	Subtype         string `json:"subtype"`
	SessionID       string `json:"session_id"`
	UUID            string `json:"uuid"`
	Model           string `json:"model"`
	ParentToolUseID string `json:"parent_tool_use_id"`
	IsReplay        bool   `json:"isReplay"`

	// assistant and user
	Message json.RawMessage `json:"message"`
	Error   json.RawMessage `json:"error"`

	// control_request and control_response
	RequestID string `json:"request_id"`
	Request   struct {
		Subtype  string `json:"subtype"`
		ToolName string `json:"tool_name"`
	} `json:"request"`
	Response struct {
		Subtype   string `json:"subtype"`
		RequestID string `json:"request_id"`
		Error     string `json:"error"`
	} `json:"response"`

	// command_lifecycle
	CommandUUID string `json:"command_uuid"`
	State       string `json:"state"`

	// system/api_retry
	Attempt      int   `json:"attempt"`
	MaxRetries   int   `json:"max_retries"`
	RetryDelayMS int64 `json:"retry_delay_ms"`
	ErrorStatus  int   `json:"error_status"`
	UsageLimit   *struct {
		ResetsAt float64 `json:"resets_at"`
	} `json:"usage_limit"`

	RateLimit claudeRateLimit `json:"rate_limit_info"`

	// result
	IsError              bool                   `json:"is_error"`
	Result               string                 `json:"result"`
	StopReason           string                 `json:"stop_reason"`
	Errors               []string               `json:"errors"`
	APIErrorStatus       int                    `json:"api_error_status"`
	StartupFailureReason string                 `json:"startup_failure_reason"`
	UserMessageUUID      string                 `json:"user_message_uuid"`
	UserMessageUUIDs     []string               `json:"user_message_uuids"`
	TotalCostUSD         float64                `json:"total_cost_usd"`
	ModelUsage           map[string]claudeUsage `json:"modelUsage"`
	PermissionDenials    []struct {
		ToolName string `json:"tool_name"`
	} `json:"permission_denials"`
}

type claudeUsage struct {
	InputTokens              int64 `json:"inputTokens"`
	OutputTokens             int64 `json:"outputTokens"`
	CacheReadInputTokens     int64 `json:"cacheReadInputTokens"`
	CacheCreationInputTokens int64 `json:"cacheCreationInputTokens"`
	ContextWindow            int64 `json:"contextWindow"`
}

type claudeRateLimit struct {
	Status         string  `json:"status"`
	ResetsAt       float64 `json:"resetsAt"`
	Type           string  `json:"rateLimitType"`
	Utilization    float64 `json:"utilization"`
	IsUsingOverage bool    `json:"isUsingOverage"`
	Windows        map[string]struct {
		Utilization float64 `json:"utilization"`
		ResetsAt    float64 `json:"resetsAt"`
	} `json:"unifiedWindows"`
}

type claudeContent struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	ToolUseID string `json:"tool_use_id"`
	IsError   bool   `json:"is_error"`
}

var streamEventValueBytes = []byte(`"stream_event"`)

// isClaudeStreamEvent reports whether line is a valid JSON object whose
// effective top-level "type" field equals "stream_event", avoiding reflective
// unmarshaling into the full claudeFrame struct for high-frequency streaming
// token deltas. Any malformed, escaped, or non-object input returns false so
// json.Unmarshal handles it with full fidelity.
func isClaudeStreamEvent(line []byte) bool {
	if !bytes.Contains(line, streamEventValueBytes) || !json.Valid(line) {
		return false
	}
	i := skipJSONSpace(line, 0)
	if i >= len(line) || line[i] != '{' {
		return false
	}
	i = skipJSONSpace(line, i+1)
	if i >= len(line) || line[i] == '}' {
		return false
	}
	matched := false
	for i < len(line) {
		if line[i] != '"' {
			return false
		}
		keyStart := i + 1
		keyEnd, escaped := scanJSONString(line, i)
		if keyEnd < 0 || escaped {
			return false
		}
		key := line[keyStart : keyEnd-1]
		i = skipJSONSpace(line, keyEnd)
		if i >= len(line) || line[i] != ':' {
			return false
		}
		i = skipJSONSpace(line, i+1)
		if i >= len(line) {
			return false
		}
		valStart := i
		valEnd := skipJSONValue(line, i)
		if valEnd < 0 {
			return false
		}
		if len(key) == 4 && strings.EqualFold(string(key), "type") {
			matched = bytes.Equal(line[valStart:valEnd], streamEventValueBytes)
		}
		i = skipJSONSpace(line, valEnd)
		if i >= len(line) {
			return false
		}
		if line[i] == '}' {
			return matched
		}
		if line[i] != ',' {
			return false
		}
		i = skipJSONSpace(line, i+1)
	}
	return false
}

func skipJSONSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
		i++
	}
	return i
}

func scanJSONString(b []byte, i int) (end int, escaped bool) {
	i++
	for i < len(b) {
		switch b[i] {
		case '\\':
			escaped = true
			i += 2
		case '"':
			return i + 1, escaped
		default:
			i++
		}
	}
	return -1, escaped
}

func skipJSONValue(b []byte, i int) int {
	if i >= len(b) {
		return -1
	}
	switch b[i] {
	case '"':
		end, _ := scanJSONString(b, i)
		return end
	case '{', '[':
		depth := 0
		for i < len(b) {
			switch b[i] {
			case '"':
				end, _ := scanJSONString(b, i)
				if end < 0 {
					return -1
				}
				i = end
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
			i++
		}
		return -1
	default:
		for i < len(b) {
			switch b[i] {
			case ',', '}', ']', ' ', '\t', '\r', '\n':
				return i
			}
			i++
		}
		return i
	}
}

func firstJSONByte(b []byte) byte {
	if i := skipJSONSpace(b, 0); i < len(b) {
		return b[i]
	}
	return 0
}

func (c *claude) decode(line []byte, now time.Time) (update, error) {
	if isClaudeStreamEvent(line) {
		return update{events: c.busy.event("stream_event", now)}, nil
	}
	var f claudeFrame
	if err := json.Unmarshal(line, &f); err != nil {
		return update{}, err
	}
	switch f.Type {
	case "":
		return update{}, errors.New("claude output line has no type")
	case "stream_event":
		return update{events: c.busy.event(f.Type, now)}, nil
	case "system":
		return c.system(f, line, now), nil
	case "assistant":
		return c.assistant(f)
	case "user":
		return c.user(f)
	case "command_lifecycle":
		up := update{}
		if f.State == "cancelled" {
			up.cancelled = []string{f.CommandUUID}
		}
		return up, nil
	case "rate_limit_event":
		return c.rateLimit(f.RateLimit, now), nil
	case "control_request":
		return c.controlRequest(f), nil
	case "control_response":
		if f.Response.RequestID != "initialize" {
			return update{}, nil
		}
		if f.Response.Subtype != "success" {
			return update{result: &turnResult{err: fmt.Errorf("claude rejected initialization: %s", f.Response.Error)}}, nil
		}
		return update{ready: true}, nil
	case "result":
		return c.result(f, now), nil
	default:
		return update{events: unknown(f.Type, line)}, nil
	}
}

func (c *claude) system(f claudeFrame, line []byte, now time.Time) update {
	switch f.Subtype {
	case "init":
		c.model, c.category = f.Model, ""
		return update{sessionID: f.SessionID}
	case "api_retry":
		category := rawString(f.Error)
		up := update{events: []harness.Event{harness.AutoRetryScheduledEvent{
			Attempt: f.Attempt, MaxAttempts: f.MaxRetries,
			Delay:        time.Duration(f.RetryDelayMS) * time.Millisecond,
			ErrorMessage: strings.TrimSpace(fmt.Sprintf("%s (HTTP %d)", category, f.ErrorStatus)),
		}}}
		// An ordinary retry is the CLI's business. One that waits for a usage
		// window to reset could take hours, so hand the wait to the scheduler.
		if f.UsageLimit != nil {
			up.limit = &limit{confidence: confidenceStructured, wakeAt: unixReset(f.UsageLimit.ResetsAt, now), reason: "usage limit"}
		}
		return up
	default:
		return update{events: unknown("system:"+f.Subtype, line)}
	}
}

func (c *claude) assistant(f claudeFrame) (update, error) {
	var msg struct {
		Model      string          `json:"model"`
		Content    []claudeContent `json:"content"`
		StopReason string          `json:"stop_reason"`
		Usage      struct {
			Input         int64 `json:"input_tokens"`
			Output        int64 `json:"output_tokens"`
			CacheRead     int64 `json:"cache_read_input_tokens"`
			CacheCreation int64 `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(f.Message, &msg); err != nil {
		return update{}, fmt.Errorf("claude assistant message: %w", err)
	}
	var up update
	var firstText string
	var extraText strings.Builder
	textCount := 0
	for _, block := range msg.Content {
		switch block.Type {
		case "text":
			if block.Text == "" {
				continue
			}
			if textCount == 0 {
				firstText = block.Text
			} else {
				if textCount == 1 {
					extraText.WriteString(firstText)
				}
				extraText.WriteString(block.Text)
			}
			textCount++
		case "tool_use":
			if c.tools == nil {
				c.tools = make(map[string]string)
			}
			c.tools[block.ID] = block.Name
			up.toolsStarted = append(up.toolsStarted, block.ID)
			up.events = append(up.events, harness.ToolExecutionStartedEvent{ToolName: block.Name})
		}
	}
	if f.ParentToolUseID != "" {
		// A subagent's words are not the agent's answer.
		return up, nil
	}
	category := rawString(f.Error)
	c.category = category
	stop := msg.StopReason
	if category != "" {
		stop = "error"
	}
	joined := firstText
	if textCount > 1 {
		joined = extraText.String()
	}
	if joined != "" {
		up.events = append(up.events, harness.MessageCompletedEvent{Role: "assistant", Text: joined, StopReason: stop})
	}
	u := msg.Usage
	up.stats = func(s *harness.SessionStats) { setContext(s, u.Input+u.CacheRead+u.CacheCreation+u.Output) }
	return up, nil
}

func (c *claude) user(f claudeFrame) (update, error) {
	if f.IsReplay {
		return update{consumed: []string{f.UUID}}, nil
	}
	var msg struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(f.Message, &msg); err != nil {
		return update{}, fmt.Errorf("claude user message: %w", err)
	}
	if firstJSONByte(msg.Content) != '[' {
		return update{}, nil // plain text carries no tool result
	}
	var blocks []claudeContent
	if json.Unmarshal(msg.Content, &blocks) != nil {
		return update{}, nil // malformed content array carries no tool result
	}
	var up update
	for _, block := range blocks {
		if block.Type != "tool_result" {
			continue
		}
		name := c.tools[block.ToolUseID]
		delete(c.tools, block.ToolUseID)
		up.toolsEnded = append(up.toolsEnded, block.ToolUseID)
		up.events = append(up.events, harness.ToolExecutionEndedEvent{ToolName: name, IsError: block.IsError})
	}
	return up, nil
}

func (c *claude) rateLimit(info claudeRateLimit, now time.Time) update {
	key := cmp.Or(info.Type, "default")
	reached := ""
	if info.Status == "rejected" && !info.IsUsingOverage {
		reached = "rate_limit_reached"
		if c.resets == nil {
			c.resets = make(map[string]time.Time)
		}
		c.resets[key] = unixReset(info.ResetsAt, now)
	} else {
		delete(c.resets, key)
	}
	snapshot := harness.RateLimitSnapshot{ID: key, ReachedType: reached}
	window := func(name string, length time.Duration) *harness.RateLimitWindow {
		w, ok := info.Windows[name]
		if !ok {
			return nil
		}
		return &harness.RateLimitWindow{UsedPercent: percent(w.Utilization), Duration: length, ResetsAt: unixTime(w.ResetsAt)}
	}
	snapshot.Primary = window("five_hour", 5*time.Hour)
	snapshot.Secondary = window("seven_day", 7*24*time.Hour)
	if snapshot.Primary == nil && snapshot.Secondary == nil && info.ResetsAt > 0 {
		snapshot.Primary = &harness.RateLimitWindow{UsedPercent: percent(info.Utilization), ResetsAt: unixTime(info.ResetsAt)}
	}
	return update{events: []harness.Event{harness.RateLimitsEvent{Snapshot: snapshot}}}
}

// controlRequest answers a CLI that asks its host a question. That happens
// only when a profile command opts into host-answered permissions.
func (c *claude) controlRequest(f claudeFrame) update {
	body := claudeControlReplyBody{Subtype: "error", RequestID: f.RequestID, Error: "unsupported by lambe"}
	var events []harness.Event
	if f.Request.Subtype == "can_use_tool" {
		body = claudeControlReplyBody{
			Subtype: "success", RequestID: f.RequestID,
			Response: &claudePermission{Behavior: "deny", Message: "Lambe runs unattended, so nobody can approve this. Continue without it."},
		}
		events = append(events, permissionDenied(f.Request.ToolName))
	}
	return update{events: events, reply: claudeControlReply{Type: "control_response", Response: body}}
}

func (c *claude) result(f claudeFrame, now time.Time) update {
	res := &turnResult{messages: f.UserMessageUUIDs}
	if f.UserMessageUUID != "" && !slices.Contains(res.messages, f.UserMessageUUID) {
		res.messages = append(res.messages, f.UserMessageUUID)
	}
	up := update{result: res, stats: c.resultStats(f)}
	for _, denied := range f.PermissionDenials {
		up.events = append(up.events, permissionDenied(denied.ToolName))
	}
	category := c.category
	c.category, c.tools = "", nil
	if !f.IsError {
		if f.StopReason == "max_tokens" || category == "max_output_tokens" {
			res.err = fmt.Errorf("claude turn failed: %s", harness.ReasonOutputLimit)
		}
		return up
	}
	detail := strings.Join(f.Errors, "; ")
	detail = cmp.Or(detail, f.Result, f.Subtype)
	res.err = fmt.Errorf("claude turn failed: %s", detail)
	if f.StartupFailureReason == "resume_target_not_found" || strings.Contains(detail, "No conversation found with session ID") {
		res.err = fmt.Errorf("%w: %s", ErrSessionUnavailable, detail)
		return up
	}
	l, known := classifyStatus(f.APIErrorStatus, category)
	if l == nil && !known {
		l = classifyText(detail, now)
	}
	if l != nil {
		l.reason = detail
		if l.wakeAt.IsZero() {
			l.wakeAt = cmp.Or(c.standingReset(now), resetFromText(detail, now))
		}
		res.limit = l
	}
	return up
}

// standingReset is the latest reset among windows the provider is rejecting.
func (c *claude) standingReset(now time.Time) time.Time {
	var latest time.Time
	for _, at := range c.resets {
		if at.After(now) && at.After(latest) {
			latest = at
		}
	}
	return latest
}

// resultStats reads the session totals. modelUsage and total_cost_usd are
// cumulative across the conversation; the result's own usage is one turn's.
func (c *claude) resultStats(f claudeFrame) func(*harness.SessionStats) {
	model := c.model
	return func(s *harness.SessionStats) {
		if len(f.ModelUsage) == 0 {
			return
		}
		s.InputTokens, s.OutputTokens, s.CacheReadTokens, s.CacheWriteTokens = 0, 0, 0, 0
		var widest int64
		for _, u := range f.ModelUsage {
			s.InputTokens += u.InputTokens
			s.OutputTokens += u.OutputTokens
			s.CacheReadTokens += u.CacheReadInputTokens
			s.CacheWriteTokens += u.CacheCreationInputTokens
			widest = max(widest, u.ContextWindow)
		}
		s.TotalTokens = s.InputTokens + s.OutputTokens + s.CacheReadTokens + s.CacheWriteTokens
		s.CostUSD = f.TotalCostUSD
		s.ContextWindow = cmp.Or(f.ModelUsage[model].ContextWindow, widest)
		if s.ContextTokens != nil {
			setContext(s, *s.ContextTokens)
		}
	}
}

func permissionDenied(tool string) harness.Event {
	return harness.DiagnosticEvent{Message: "permission auto-denied: " + tool}
}

// rawString reads a JSON string, treating any other shape as absent.
func rawString(raw json.RawMessage) string {
	if firstJSONByte(raw) != '"' {
		return ""
	}
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

func percent(fraction float64) int { return int(min(max(fraction, 0), 10) * 100) }

func unixTime(sec float64) time.Time {
	if sec <= 0 || sec > 1<<40 {
		return time.Time{}
	}
	return time.Unix(int64(sec), 0).UTC()
}

func unixReset(sec float64, now time.Time) time.Time { return futureReset(unixTime(sec), now) }
