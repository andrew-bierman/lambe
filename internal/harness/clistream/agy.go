// SPDX-License-Identifier: GPL-3.0-or-later

package clistream

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
)

// agy is the Antigravity CLI's dialect. The CLI announces its conversation ID
// as soon as it starts, before any prompt, so no handshake is needed. It has
// no interrupt message, and a message sent mid-turn waits for its own turn.
type agy struct {
	busy      activity
	sessionID string
	// text accumulates a response step's deltas; its last line completes it.
	text     strings.Builder
	textStep int
}

type agyInput struct {
	Event   string        `json:"event"`
	Message claudeMessage `json:"message"`
}

func (*agy) args(sessionID string, resume bool) []string {
	args := []string{"--input-format", "stream-json", "--output-format", "stream-json"}
	if resume {
		args = append(args, "--conversation", sessionID)
	}
	return args
}

func (*agy) newSessionID() string { return "" }

func (*agy) handshake() any { return nil }

func (*agy) userMessage(_, text string) any {
	return agyInput{Event: "user", Message: claudeMessage{Role: "user", Content: []textContent{{Type: "text", Text: text}}}}
}

func (*agy) interrupt() (interruptMode, any) { return interruptBySignal, nil }

type agyFrame struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	Step           struct {
		ConversationID string    `json:"conversation_id"`
		Index          int       `json:"step_index"`
		State          string    `json:"state"`
		Type           string    `json:"step_type"`
		TextDelta      string    `json:"text_delta"`
		ToolName       string    `json:"tool_name"`
		Usage          *agyUsage `json:"usage"`
	} `json:"step_update"`
	Result struct {
		ConversationID string   `json:"conversation_id"`
		Status         string   `json:"status"`
		Response       string   `json:"response"`
		Error          string   `json:"error"`
		Usage          agyUsage `json:"usage"`
	} `json:"result"`
}

type agyUsage struct {
	Input     int64 `json:"input_tokens"`
	Output    int64 `json:"output_tokens"`
	CacheRead int64 `json:"cache_read_tokens"`
	Total     int64 `json:"total_tokens"`
}

func (a *agy) decode(line []byte, now time.Time) (update, error) {
	var f agyFrame
	if err := json.Unmarshal(line, &f); err != nil {
		return update{}, err
	}
	switch f.Event {
	case "":
		return update{}, errors.New("agy output line has no event")
	case "init":
		if f.ConversationID == "" {
			return update{}, errors.New("agy started without a conversation ID")
		}
		a.sessionID = f.ConversationID
		return update{ready: true, sessionID: f.ConversationID}, nil
	case "step_update":
		return a.step(f, now), nil
	case "result":
		return a.result(f, now), nil
	default:
		return update{events: unknown(f.Event, line)}, nil
	}
}

func (a *agy) step(f agyFrame, now time.Time) update {
	step := f.Step
	if step.ConversationID != "" && step.ConversationID != a.sessionID {
		return update{events: a.busy.event("subagent", now)}
	}
	running := step.State == "ACTIVE"
	var up update
	switch step.Type {
	case "agent_response":
		if step.Index != a.textStep {
			a.text.Reset()
			a.textStep = step.Index
		}
		a.text.WriteString(step.TextDelta)
		if running {
			up.events = a.busy.event(step.Type, now)
			break
		}
		if text := strings.TrimSpace(a.text.String()); text != "" {
			up.events = append(up.events, harness.MessageCompletedEvent{Role: "assistant", Text: text})
		}
		a.text.Reset()
	case "tool":
		id := strconv.Itoa(step.Index)
		if running {
			up.toolsStarted = []string{id}
			up.events = append(up.events, harness.ToolExecutionStartedEvent{ToolName: step.ToolName})
		} else {
			up.toolsEnded = []string{id}
			up.events = append(up.events, harness.ToolExecutionEndedEvent{ToolName: step.ToolName, IsError: step.State != "DONE"})
		}
	default:
		up.events = a.busy.event(step.Type, now)
	}
	if u := step.Usage; u != nil {
		up.stats = func(s *harness.SessionStats) { setContext(s, u.Input+u.CacheRead+u.Output) }
	}
	return up
}

func (a *agy) result(f agyFrame, now time.Time) update {
	r := f.Result
	a.text.Reset()
	res := &turnResult{oldest: true}
	up := update{result: res, stats: func(s *harness.SessionStats) {
		if r.Usage.Total == 0 {
			return
		}
		s.InputTokens, s.OutputTokens = r.Usage.Input, r.Usage.Output
		s.CacheReadTokens, s.TotalTokens = r.Usage.CacheRead, r.Usage.Total
	}}
	if r.Status == "SUCCESS" {
		return up
	}
	detail := cmp.Or(r.Error, r.Status, "no status reported")
	if strings.HasPrefix(detail, "conversation ") && strings.HasSuffix(detail, " not found") {
		res.err = fmt.Errorf("%w: %s", ErrSessionUnavailable, detail)
		return up
	}
	res.err = fmt.Errorf("agy turn failed: %s", detail)
	res.limit = classifyText(detail, now)
	res.outage = res.limit == nil && harness.IsOutageText(detail)
	return up
}
