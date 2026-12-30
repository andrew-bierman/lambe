// SPDX-License-Identifier: GPL-3.0-or-later

package clistream

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
)

// Protocol selects the command-line agent a Driver speaks to.
type Protocol int

const (
	// ProtocolClaude is Claude Code's stream-json protocol.
	ProtocolClaude Protocol = iota + 1
	// ProtocolAgy is the Antigravity CLI's stream-json protocol.
	ProtocolAgy
)

// String returns the agent's executable name.
func (p Protocol) String() string {
	switch p {
	case ProtocolClaude:
		return "claude"
	case ProtocolAgy:
		return "agy"
	default:
		return fmt.Sprintf("Protocol(%d)", int(p))
	}
}

// interruptMode says how a running turn is stopped.
type interruptMode int

const (
	// interruptByMessage writes the dialect's interrupt line; the process
	// survives and can take another turn.
	interruptByMessage interruptMode = iota
	// interruptBySignal sends SIGINT; the process reports the interruption
	// and exits, and the next turn resumes the conversation.
	interruptBySignal
)

// dialect is one CLI's wire format. A dialect belongs to one process: decode
// runs only on that process's reader goroutine and may keep state there.
type dialect interface {
	// args returns the protocol flags appended to the configured command.
	args(sessionID string, resume bool) []string
	// newSessionID chooses the ID of a new conversation, or returns "" when
	// the CLI announces its own.
	newSessionID() string
	// handshake returns the line that makes the CLI report readiness, or nil
	// when it does so unprompted.
	handshake() any
	// userMessage encodes one user message carrying the driver's message ID.
	userMessage(id, text string) any
	// interrupt returns how to stop a turn and the line to write, if any.
	interrupt() (interruptMode, any)
	// decode maps one stdout line onto driver updates.
	decode(line []byte, now time.Time) (update, error)
}

func newDialect(p Protocol) (dialect, error) {
	switch p {
	case ProtocolClaude:
		return &claude{}, nil
	case ProtocolAgy:
		return &agy{}, nil
	default:
		return nil, fmt.Errorf("unknown command-line agent protocol %d", int(p))
	}
}

// update is everything one output line tells the engine.
type update struct {
	// ready reports that the process finished starting.
	ready bool
	// sessionID is the conversation the line belongs to, when it says so.
	sessionID string
	events    []harness.Event
	// consumed lists messages the agent has started working on.
	consumed []string
	// cancelled lists queued messages the agent dropped.
	cancelled []string
	// toolsStarted and toolsEnded track tool calls in flight.
	toolsStarted, toolsEnded []string
	// stats, when set, updates the session's usage.
	stats func(*harness.SessionStats)
	// limit ends the turn at once: the CLI is waiting out a provider limit.
	limit *limit
	// reply is written back to the CLI.
	reply any
	// result ends one backend turn.
	result *turnResult
}

// turnResult is one terminal result line.
type turnResult struct {
	// messages lists the user messages the result answers. oldest means the
	// CLI does not say, but answers messages one result each, in order.
	messages []string
	oldest   bool
	// err is why the turn failed; nil for success.
	err error
	// limit is set when the failure is a provider limit.
	limit *limit
	// outage is set when the provider was down or unreachable.
	outage bool
}

// limit is a classified provider limit.
type limit struct {
	confidence float64
	// wakeAt is the provider's reset time; zero when it gave none.
	wakeAt time.Time
	reason string
}

// ErrSessionUnavailable reports that a saved conversation no longer exists.
var ErrSessionUnavailable = errors.New("saved agent conversation unavailable")

// activity reports stream progress without content. High-frequency lines use
// it at most once a second, which is enough for liveness displays.
type activity struct{ last time.Time }

func (a *activity) event(kind string, now time.Time) []harness.Event {
	if now.Sub(a.last) < time.Second {
		return nil
	}
	a.last = now
	return []harness.Event{harness.UnknownEvent{Type: kind}}
}

func unknown(kind string, line []byte) []harness.Event {
	return []harness.Event{harness.UnknownEvent{Type: kind, Data: append(json.RawMessage(nil), line...)}}
}

// setContext records a context-window estimate.
func setContext(s *harness.SessionStats, tokens int64) {
	if tokens <= 0 {
		return
	}
	s.ContextTokens = &tokens
	if s.ContextWindow > 0 {
		percent := min(100, 100*float64(tokens)/float64(s.ContextWindow))
		s.ContextPercent = &percent
	}
}
