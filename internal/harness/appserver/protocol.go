// SPDX-License-Identifier: GPL-3.0-or-later

package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
)

// The field shapes below match the app-server protocol schema in rust-v0.169.1;
// additional response and notification fields are ignored.
type clientInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Version string `json:"version"`
}

type startThreadParams struct {
	ThreadID       string          `json:"threadId,omitempty"`
	CWD            string          `json:"cwd"`
	ApprovalPolicy json.RawMessage `json:"approvalPolicy"`
	Sandbox        string          `json:"sandbox"`
	Model          string          `json:"model,omitempty"`
}

type turnIdentity struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
}

type textInput struct {
	Type         string      `json:"type"`
	Text         string      `json:"text"`
	TextElements [0]struct{} `json:"text_elements"`
}

func userText(text string) []textInput { return []textInput{{Type: "text", Text: text}} }

type steerParams struct {
	ThreadID       string      `json:"threadId"`
	ExpectedTurnID string      `json:"expectedTurnId"`
	Input          []textInput `json:"input"`
}

type workspaceSandbox struct {
	Type                string   `json:"type"`
	WritableRoots       []string `json:"writableRoots"`
	ExcludeSlashTmp     bool     `json:"excludeSlashTmp"`
	ExcludeTmpdirEnvVar bool     `json:"excludeTmpdirEnvVar"`
}

type startTurnParams struct {
	ThreadID       string          `json:"threadId"`
	CWD            string          `json:"cwd"`
	Input          []textInput     `json:"input"`
	ApprovalPolicy json.RawMessage `json:"approvalPolicy"`
	Sandbox        json.RawMessage `json:"sandboxPolicy,omitempty"`
}

type turnStatus struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  *struct {
		Message        string          `json:"message"`
		CodexErrorInfo json.RawMessage `json:"codexErrorInfo"`
	} `json:"error"`
}

type turnResult struct {
	Turn turnStatus `json:"turn"`
}

type threadResult struct {
	Thread struct {
		ID string `json:"id"`
	} `json:"thread"`
}

type usage struct {
	Input      int64 `json:"inputTokens"`
	Output     int64 `json:"outputTokens"`
	Total      int64 `json:"totalTokens"`
	CacheRead  int64 `json:"cachedInputTokens"`
	CacheWrite int64 `json:"cacheWriteInputTokens"`
}

type update struct {
	turnIdentity
	Turn turnStatus `json:"turn"`
	Item struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"item"`
	TokenUsage struct {
		Total        usage `json:"total"`
		Last         usage `json:"last"`
		ModelContext int64 `json:"modelContextWindow"`
	} `json:"tokenUsage"`
}

func (d *Driver) initialize(ctx context.Context, c *client) (string, error) {
	init := struct {
		ClientInfo clientInfo `json:"clientInfo"`
	}{ClientInfo: clientInfo{Name: "lambe", Title: "Lambe", Version: "1"}}
	requestCtx, cancel := context.WithTimeout(ctx, d.opts.ReadTimeout)
	initErr := call(requestCtx, c, "initialize", init, &struct{}{})
	cancel()
	if initErr != nil {
		return "", initErr
	}
	requestCtx, cancel = context.WithTimeout(ctx, d.opts.ReadTimeout)
	notifyErr := writeMessage(requestCtx, c, request[struct{}]{Method: "initialized"})
	cancel()
	if notifyErr != nil {
		return "", fmt.Errorf("send initialized: %w", notifyErr)
	}

	method := "thread/start"
	if d.opts.ThreadID != "" {
		method = "thread/resume"
	}
	requestCtx, cancel = context.WithTimeout(ctx, d.opts.ReadTimeout)
	defer cancel()
	params := startThreadParams{ThreadID: d.opts.ThreadID, CWD: d.opts.CWD, ApprovalPolicy: d.opts.ApprovalPolicy, Sandbox: d.opts.ThreadSandbox, Model: d.opts.Model}
	var result threadResult
	if err := call(requestCtx, c, method, params, &result); err != nil {
		var rpcErr *rpcError
		if method == "thread/resume" && errors.As(err, &rpcErr) {
			reason := strings.ToLower(rpcErr.Message)
			if strings.Contains(reason, "not found") || strings.Contains(reason, "no rollout") || strings.Contains(reason, "no state found") {
				return "", errors.Join(ErrThreadUnavailable, err)
			}
		}
		return "", err
	}
	if result.Thread.ID == "" || (d.opts.ThreadID != "" && result.Thread.ID != d.opts.ThreadID) {
		return "", errors.New("app-server returned invalid thread identity")
	}
	return result.Thread.ID, nil
}

func (d *Driver) onMessage(c *client, msg frame) error {
	d.consumeMu.Lock()
	defer d.consumeMu.Unlock()
	if len(msg.ID) > 0 {
		return d.serverRequest(c, msg)
	}
	return d.queueUpdate(c, msg)
}

// The caller owns consumeMu so buffered updates can be replayed in order
// once the turn/start response establishes the authoritative turn ID.
func (d *Driver) queueUpdate(c *client, msg frame) error {
	d.mu.Lock()
	t := d.active
	if d.client != c {
		d.mu.Unlock()
		return nil
	}
	if t == nil || t.finished {
		d.mu.Unlock()
		if msg.Method == "account/rateLimits/updated" {
			if err := d.observeLimits(c, msg.Params); err != nil {
				return fmt.Errorf("decode %s: %w", msg.Method, err)
			}
		}
		return nil
	}
	if !t.ready {
		t.queuedBytes += len(msg.Params)
		if len(t.queued) == 256 || t.queuedBytes > 10<<20 {
			d.mu.Unlock()
			return errors.New("too many app-server updates before turn/start response")
		}
		t.queued = append(t.queued, msg)
		d.mu.Unlock()
		return nil
	}
	d.mu.Unlock()
	return d.onUpdate(c, msg)
}

func (d *Driver) onUpdate(c *client, msg frame) error {
	if msg.Method == "account/rateLimits/updated" {
		if err := d.observeLimits(c, msg.Params); err != nil {
			return fmt.Errorf("decode %s: %w", msg.Method, err)
		}
		return nil
	}
	var n update
	if len(msg.Params) > 0 {
		if err := json.Unmarshal(msg.Params, &n); err != nil {
			return fmt.Errorf("decode %s: %w", msg.Method, err)
		}
	}
	turnID := n.TurnID
	if turnID == "" {
		turnID = n.Turn.ID
	}
	d.mu.Lock()
	t := d.active
	if d.client != c || t == nil || t.finished {
		d.mu.Unlock()
		return nil
	}
	matchesTurn := n.ThreadID == d.stats.SessionID && turnID != "" && turnID == t.id
	if t.watchdog != nil && matchesTurn {
		t.watchdog.FrameSeen()
	}
	if matchesTurn && isTool(n.Item.Type) {
		switch msg.Method {
		case "item/started":
			t.tools[n.Item.ID] = struct{}{}
		case "item/completed":
			delete(t.tools, n.Item.ID)
		}
	}
	usageUpdated := msg.Method == "thread/tokenUsage/updated" && matchesTurn
	if usageUpdated {
		total := n.TokenUsage.Total
		d.stats.InputTokens, d.stats.OutputTokens, d.stats.TotalTokens = total.Input, total.Output, total.Total
		d.stats.CacheReadTokens, d.stats.CacheWriteTokens = total.CacheRead, total.CacheWrite
		if n.TokenUsage.ModelContext > 0 {
			used := n.TokenUsage.Last.Total
			pct := min(max(float64(used)/float64(n.TokenUsage.ModelContext)*100, 0), 100)
			d.stats.ContextTokens, d.stats.ContextWindow, d.stats.ContextPercent = &used, n.TokenUsage.ModelContext, &pct
		}
	}
	stats := d.stats
	d.mu.Unlock()

	if usageUpdated {
		d.emit(c, harness.TokenUsageEvent{Stats: stats})
		return nil
	}
	switch msg.Method {
	case "item/tool/requestUserInput", "item/permissions/requestApproval", "mcpServer/elicitation/request":
		if matchesTurn {
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.active == t {
				d.finish(t, d.runFailure(fmt.Errorf("%s: Lambe cannot provide interactive input", msg.Method)))
			}
		}
	case "turn/completed":
		if matchesTurn {
			d.complete(c, t, n.Turn)
		}
	case "item/started", "item/completed":
		if matchesTurn {
			d.item(c, msg.Method, n)
		}
	case "turn/started":
	default:
		if matchesTurn || (n.ThreadID == "" && turnID == "") {
			d.emit(c, harness.UnknownEvent{Type: msg.Method})
		}
	}
	return nil
}

func (d *Driver) complete(c *client, t *turn, status turnStatus) {
	d.emit(c, harness.AgentEndedEvent{})
	var out harness.Outcome
	switch status.Status {
	case "completed":
		out = harness.Outcome{Kind: harness.OutcomeSettled, AttemptConsumed: true}
		d.emit(c, harness.AgentSettledEvent{})
	case "failed", "interrupted":
		detail := ""
		if status.Error != nil {
			detail = ": " + status.Error.Message
		}
		err := fmt.Errorf("app-server turn %s%s", status.Status, detail)
		out = d.runFailure(err)
		if status.Status == "failed" && status.Error != nil && rateLimited(status.Error.CodexErrorInfo) {
			out = harness.Outcome{
				Kind: harness.OutcomeLimitSuspected, Retryable: true,
				Confidence: 1, WakeAt: c.limitReset(time.Now()), Err: err,
			}
		} else if status.Status == "failed" && status.Error != nil && providerDown(status.Error.CodexErrorInfo) {
			out = harness.ProviderDown(err)
		}
	default:
		out = d.runFailure(fmt.Errorf("invalid Codex app-server terminal turn status %q", status.Status))
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.active == t {
		d.finish(t, out)
	}
}

// isTool reports whether a thread item of this type is a tool call.
func isTool(itemType string) bool {
	switch itemType {
	case "commandExecution", "fileChange", "mcpToolCall", "dynamicToolCall", "webSearch":
		return true
	default:
		return false
	}
}

func (d *Driver) item(c *client, method string, n update) {
	switch {
	case n.Item.Type == "agentMessage":
		if method == "item/completed" {
			d.emit(c, harness.MessageCompletedEvent{Role: "assistant", Text: n.Item.Text})
		}
	case isTool(n.Item.Type):
		if method == "item/started" {
			d.emit(c, harness.ToolExecutionStartedEvent{ToolName: n.Item.Type})
		} else {
			d.emit(c, harness.ToolExecutionEndedEvent{ToolName: n.Item.Type})
		}
	}
}

func (d *Driver) serverRequest(c *client, msg frame) error {
	// Protocol requests carry opaque integer or string IDs, preserved byte-for-byte.
	reply := frame{ID: msg.ID}
	interactive := false
	switch msg.Method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		reply.Result = json.RawMessage(`{"decision":"decline"}`)
	case "item/tool/call":
		reply.Result = json.RawMessage(`{"success":false,"contentItems":[{"type":"inputText","text":"Unsupported Lambe client tool"}]}`)
	case "item/tool/requestUserInput", "item/permissions/requestApproval", "mcpServer/elicitation/request":
		interactive = true
		reply.Error = &rpcError{Code: -32601, Message: "Lambe cannot provide interactive input"}
	default:
		reply.Error = &rpcError{Code: -32601, Message: "Unsupported Lambe client request"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), d.opts.ReadTimeout)
	defer cancel()
	if err := writeMessage(ctx, c, reply); err != nil {
		return err
	}
	if reply.Error == nil {
		return nil
	}
	d.emit(c, harness.DiagnosticEvent{Message: msg.Method + ": " + reply.Error.Message})
	if !interactive {
		return nil
	}
	return d.queueUpdate(c, msg)
}
