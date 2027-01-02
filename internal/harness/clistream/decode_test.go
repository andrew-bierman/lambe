// SPDX-License-Identifier: GPL-3.0-or-later

package clistream

import (
	"bufio"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
)

var testNow = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// decodeAll feeds newline-separated frames through a fresh dialect.
func decodeAll(t *testing.T, p Protocol, frames []byte) []update {
	t.Helper()
	d, err := newDialect(p)
	if err != nil {
		t.Fatal(err)
	}
	var out []update
	scanner := bufio.NewScanner(bytes.NewReader(frames))
	scanner.Buffer(nil, maxLine)
	for scanner.Scan() {
		up, err := d.decode(scanner.Bytes(), testNow)
		if err != nil {
			t.Fatalf("%v: %s", err, scanner.Text())
		}
		out = append(out, up)
	}
	return out
}

func lastResult(t *testing.T, ups []update) *turnResult {
	t.Helper()
	for i := len(ups) - 1; i >= 0; i-- {
		if ups[i].result != nil {
			return ups[i].result
		}
	}
	t.Fatal("no result")
	return nil
}

// TestCapturedLimits classifies frames captured from the real CLIs.
func TestCapturedLimits(t *testing.T) {
	for _, tt := range []struct {
		protocol   Protocol
		file       string
		confidence float64 // zero means the failure is not a limit
		session    bool    // the conversation is gone
	}{
		{ProtocolClaude, "limit_429.jsonl", confidenceStructured, false},
		{ProtocolClaude, "limit_429_headers.jsonl", confidenceStructured, false},
		{ProtocolClaude, "overloaded_529.jsonl", confidenceOverloaded, false},
		{ProtocolClaude, "billing.jsonl", confidenceBilling, false},
		{ProtocolClaude, "resume_missing.jsonl", 0, true},
		{ProtocolAgy, "resume_missing.jsonl", 0, true},
		{ProtocolAgy, "interrupt.jsonl", 0, false},
	} {
		t.Run(tt.protocol.String()+"/"+tt.file, func(t *testing.T) {
			frames, err := os.ReadFile(filepath.Join("testdata", tt.protocol.String(), tt.file))
			if err != nil {
				t.Fatal(err)
			}
			res := lastResult(t, decodeAll(t, tt.protocol, frames))
			if res.err == nil {
				t.Fatal("failed turn decoded as success")
			}
			if got := errors.Is(res.err, ErrSessionUnavailable); got != tt.session {
				t.Fatalf("session unavailable = %t: %v", got, res.err)
			}
			got := 0.0
			if res.limit != nil {
				got = res.limit.confidence
			}
			if got != tt.confidence {
				t.Fatalf("confidence %v, want %v (%v)", got, tt.confidence, res.err)
			}
		})
	}
}

// TestCapturedInterrupt checks message accounting across a real interrupted
// turn: the queued message is reported cancelled and the next turn succeeds.
func TestCapturedInterrupt(t *testing.T) {
	frames, err := os.ReadFile(filepath.Join("testdata", "claude", "interrupt.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var consumed, cancelled, answered, failures []string
	tools := 0
	for _, up := range decodeAll(t, ProtocolClaude, frames) {
		consumed, cancelled = append(consumed, up.consumed...), append(cancelled, up.cancelled...)
		tools += len(up.toolsStarted) - len(up.toolsEnded)
		if up.result != nil {
			answered = append(answered, up.result.messages...)
			if up.result.err != nil {
				failures = append(failures, up.result.messages...)
			}
		}
	}
	first := func(ids []string) string {
		var b strings.Builder
		for _, id := range ids {
			b.WriteByte(id[0])
		}
		return b.String()
	}
	if first(consumed) != "ac" || first(cancelled) != "ba" || first(answered) != "ac" || first(failures) != "a" || tools != 0 {
		t.Fatalf("consumed %q cancelled %q answered %q failed %q open tools %d", first(consumed), first(cancelled), first(answered), first(failures), tools)
	}
}

func TestCapturedAgyTurn(t *testing.T) {
	frames, err := os.ReadFile(filepath.Join("testdata", "agy", "tool_turn.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	ups := decodeAll(t, ProtocolAgy, frames)
	if !ups[0].ready || ups[0].sessionID == "" {
		t.Fatalf("init frame decoded as %+v", ups[0])
	}
	var stats harness.SessionStats
	var messages []string
	var tools []string
	for _, up := range ups {
		if up.stats != nil {
			up.stats(&stats)
		}
		for _, ev := range up.events {
			switch e := ev.(type) {
			case harness.MessageCompletedEvent:
				messages = append(messages, e.Text)
			case harness.ToolExecutionEndedEvent:
				tools = append(tools, e.ToolName)
			}
		}
	}
	if len(messages) != 1 || messages[0] != "DONE" || len(tools) != 1 || tools[0] != "run_command" {
		t.Fatalf("messages %q tools %q", messages, tools)
	}
	if stats.TotalTokens != 29542 || stats.ContextTokens == nil || *stats.ContextTokens != 2354+15+24853 {
		t.Fatalf("stats %+v", stats)
	}
	if res := lastResult(t, ups); res.err != nil {
		t.Fatal(res.err)
	}
}

// TestLimitClassification covers shapes that could not be captured live.
func TestLimitClassification(t *testing.T) {
	reset := testNow.Add(3 * time.Hour)
	const rejected = `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","rateLimitType":"five_hour","resetsAt":1767333845}}` // testNow + 3h
	for _, tt := range []struct {
		name     string
		protocol Protocol
		frames   []string
		limited  bool
		wake     time.Time
	}{
		{"window reset time", ProtocolClaude, []string{
			rejected,
			`{"type":"result","is_error":true,"api_error_status":429,"result":"You've hit your limit"}`,
		}, true, reset},
		{"rejection cleared later", ProtocolClaude, []string{
			rejected,
			`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","rateLimitType":"five_hour","resetsAt":1767333845}}`,
			`{"type":"result","is_error":true,"api_error_status":429,"result":"429"}`,
		}, true, time.Time{}},
		{"text only", ProtocolClaude, []string{
			`{"type":"result","is_error":true,"result":"Usage limit reached|1767333845"}`,
		}, true, reset},
		{"other API error beats its text", ProtocolClaude, []string{
			`{"type":"result","is_error":true,"api_error_status":400,"result":"prompt mentions rate limit"}`,
		}, false, time.Time{}},
		{"agent prose in a success", ProtocolClaude, []string{
			`{"type":"assistant","message":{"content":[{"type":"text","text":"I added a rate limit; clients get 429 RESOURCE_EXHAUSTED"}]}}`,
			`{"type":"result","is_error":false,"result":"I added a rate limit; clients get 429 RESOURCE_EXHAUSTED"}`,
		}, false, time.Time{}},
		{"rejected window but the turn succeeded", ProtocolClaude, []string{
			rejected, `{"type":"result","is_error":false}`,
		}, false, time.Time{}},
		{"agent prose before an unrelated failure", ProtocolClaude, []string{
			`{"type":"assistant","message":{"content":[{"type":"text","text":"usage limit reached"}]}}`,
			`{"type":"result","subtype":"error_max_turns","is_error":true}`,
		}, false, time.Time{}},
		{"agy quota with delay", ProtocolAgy, []string{
			`{"event":"result","result":{"status":"ERROR","error":"Individual quota reached. Resets in 1h 30m."}}`,
		}, true, testNow.Add(90 * time.Minute)},
		{"agy status name", ProtocolAgy, []string{
			`{"event":"result","result":{"status":"ERROR","error":"RESOURCE_EXHAUSTED (code 429): retry after 30s"}}`,
		}, true, testNow.Add(30 * time.Second)},
		{"agy credits", ProtocolAgy, []string{
			`{"event":"result","result":{"status":"ERROR","error":"Your AI credits balance is too low to continue."}}`,
		}, true, time.Time{}},
		{"agy local failure", ProtocolAgy, []string{
			`{"event":"result","result":{"status":"ERROR","error":"write main.go:429: disk quota exceeded"}}`,
		}, false, time.Time{}},
		{"agy prose in a success", ProtocolAgy, []string{
			`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"model quota exhausted"}}`,
			`{"event":"result","result":{"status":"SUCCESS","response":"model quota exhausted"}}`,
		}, false, time.Time{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res := lastResult(t, decodeAll(t, tt.protocol, []byte(strings.Join(tt.frames, "\n"))))
			if (res.limit != nil) != tt.limited {
				t.Fatalf("limit %+v, want limited=%t (%v)", res.limit, tt.limited, res.err)
			}
			if tt.limited && !res.limit.wakeAt.Equal(tt.wake) {
				t.Fatalf("wake at %v, want %v", res.limit.wakeAt, tt.wake)
			}
		})
	}
}

func TestResetFromText(t *testing.T) {
	for text, want := range map[string]time.Duration{
		"Retry-After: 120":                 2 * time.Minute,
		"retry_delay: 45s":                 45 * time.Second,
		"try again in 2 hours, 5 minutes":  2*time.Hour + 5*time.Minute,
		"resets in 1d 2h":                  26 * time.Hour,
		"retry after 1500ms":               1500 * time.Millisecond,
		"resets 2026-01-02T04:04:05Z":      time.Hour,
		"resets 2020-01-02T04:04:05Z":      0, // already past
		"retry after 99999999999999999999": 0,
		"resets at 3am":                    0,         // no zone: not trusted
		"Retry after 2026-01-02T04:04:05Z": time.Hour, // a date, not 2026 seconds
		"quota resets in 2:30:00":          0,         // nor 2 seconds
		"Weekly limit: resets in 2 weeks":  14 * 24 * time.Hour,
		"spend limit resets in 1 month":    30 * 24 * time.Hour,
		"retry in 1500 milliseconds":       1500 * time.Millisecond,
		"":                                 0,
	} {
		got := resetFromText(text, testNow)
		if want == 0 && !got.IsZero() || want != 0 && !got.Equal(testNow.Add(want)) {
			t.Errorf("%q: %v, want now+%s", text, got, want)
		}
	}
}

// TestClaudeCutOffReplyIsAFailure pins that a turn whose last reply hit the
// output token limit fails without being taken for a provider limit.
func TestClaudeCutOffReplyIsAFailure(t *testing.T) {
	for _, tt := range []struct {
		name, frames string
		failed       bool
	}{
		{"stop reason", `{"type":"result","subtype":"success","is_error":false,"stop_reason":"max_tokens"}`, true},
		{"error category", `{"type":"assistant","error":"max_output_tokens","message":{"content":[]}}
{"type":"result","subtype":"success","is_error":false,"stop_reason":"stop_sequence"}`, true},
		{"continued", `{"type":"assistant","message":{"content":[],"stop_reason":"max_tokens"}}
{"type":"result","subtype":"success","is_error":false,"stop_reason":"end_turn"}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res := lastResult(t, decodeAll(t, ProtocolClaude, []byte(tt.frames)))
			if failed := res.err != nil; failed != tt.failed || res.limit != nil {
				t.Fatalf("result = %+v, want failed=%t and no provider limit", res, tt.failed)
			}
			if tt.failed && !strings.Contains(res.err.Error(), harness.ReasonOutputLimit) {
				t.Fatalf("error %q does not name the output limit", res.err)
			}
		})
	}
}

func TestClaudeSubagentTextIsNotTheAnswer(t *testing.T) {
	ups := decodeAll(t, ProtocolClaude, []byte(`{"type":"assistant","parent_tool_use_id":"t1","message":{"content":[{"type":"text","text":"inner"},{"type":"tool_use","id":"t2","name":"Read"}]}}`))
	if len(ups[0].events) != 1 || len(ups[0].toolsStarted) != 1 || ups[0].stats != nil {
		t.Fatalf("subagent frame decoded as %+v", ups[0])
	}
}

func TestClaudeStreamEventFastPathAndTextBlocks(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		line string
		want bool
	}{
		{"standard stream_event", `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"text":"hi"}}}`, true},
		{"reordered keys", `{"uuid":"u1","event":{"nested":"}"},"type":"stream_event"}`, true},
		{"case folded type key", `{"TYPE":"stream_event","event":{}}`, true},
		{"duplicate type overridden by result", `{"type":"stream_event","type":"result","is_error":false}`, false},
		{"nested stream_event under assistant", `{"type":"assistant","raw":{"type":"stream_event"}}`, false},
		{"escaped type key falls back", `{"\u0074ype":"stream_event"}`, false},
		{"malformed json falls back", `{"type":"stream_event"`, false},
		{"non-object json", `["stream_event"]`, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isClaudeStreamEvent([]byte(tc.line)); got != tc.want {
				t.Fatalf("isClaudeStreamEvent(%s) = %v, want %v", tc.line, got, tc.want)
			}
		})
	}

	// Verify decode handles fast-pathed stream_event, duplicate-key override,
	// escaped key fallback, multi-block assistant text, and plain-text user frame.
	frames := strings.Join([]string{
		`{"type":"stream_event","event":{"type":"content_block_delta"}}`,
		`{"\u0074ype":"stream_event"}`,
		`{"type":"user","message":{"content":"plain text user message"}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"hello "},{"type":"text","text":"world"}]}}`,
		`{"type":"stream_event","type":"result","is_error":false}`,
	}, "\n")
	ups := decodeAll(t, ProtocolClaude, []byte(frames))
	if len(ups) != 5 {
		t.Fatalf("decoded %d frames, want 5", len(ups))
	}
	var gotText string
	for _, ev := range ups[3].events {
		if m, ok := ev.(harness.MessageCompletedEvent); ok {
			gotText = m.Text
		}
	}
	if gotText != "hello world" {
		t.Fatalf("multi-block assistant text = %q, want %q", gotText, "hello world")
	}
	if ups[4].result == nil || ups[4].result.err != nil {
		t.Fatalf("duplicate-key result override = %+v, want clean result", ups[4].result)
	}
}

// FuzzDecode feeds arbitrary lines to both dialects. Decoding must not panic,
// and whatever it reports must keep the engine's invariants.
func FuzzDecode(f *testing.F) {
	files, err := filepath.Glob("testdata/*/*.jsonl")
	if err != nil || len(files) == 0 {
		f.Fatal("no fixtures", err)
	}
	for _, file := range files {
		frames, err := os.ReadFile(file) // #nosec G304 -- test fixture
		if err != nil {
			f.Fatal(err)
		}
		f.Add(frames)
	}
	f.Add([]byte(`{"type":"control_request","request_id":"x","request":{"subtype":"can_use_tool"}}`))
	f.Add([]byte(`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1e300}}`))
	f.Add([]byte(`{"event":"result","result":{"status":"ERROR","error":"rate limit, retry after 9e99 days"}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, p := range []Protocol{ProtocolClaude, ProtocolAgy} {
			d, err := newDialect(p)
			if err != nil {
				t.Fatal(err)
			}
			for line := range bytes.Lines(data) {
				up, err := d.decode(line, testNow)
				if err != nil {
					continue
				}
				if up.stats != nil {
					up.stats(&harness.SessionStats{})
				}
				limits := []*limit{up.limit}
				if up.result != nil {
					limits = append(limits, up.result.limit)
					if up.result.limit != nil && up.result.err == nil {
						t.Fatalf("limit without a failure: %s", line)
					}
				}
				for _, l := range limits {
					if l == nil {
						continue
					}
					if l.confidence <= 0 || l.confidence > 1 {
						t.Fatalf("confidence %v: %s", l.confidence, line)
					}
					if !l.wakeAt.IsZero() && (!l.wakeAt.After(testNow) || l.wakeAt.After(testNow.Add(maxWake))) {
						t.Fatalf("wake at %v: %s", l.wakeAt, line)
					}
				}
			}
		}
	})
}
