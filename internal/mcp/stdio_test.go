package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// blockingControl holds ListRuns until its call is canceled.
type blockingControl struct {
	*fakeControl
	entered chan struct{}
}

func (b *blockingControl) ListRuns(ctx context.Context) ([]RunInfo, error) {
	close(b.entered)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(10 * time.Second):
		return nil, errors.New("call was never canceled")
	}
}

// TestServeStdioEndsWithCallInFlight pins that neither a signal nor a client
// disconnect waits for a slow tool call.
func TestServeStdioEndsWithCallInFlight(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{{"signal", context.Canceled}, {"client disconnect", nil}} {
		t.Run(tc.name, func(t *testing.T) {
			control := &blockingControl{fakeControl: newFakeControl(), entered: make(chan struct{})}
			in, client := io.Pipe()
			defer func() { _ = client.Close() }()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			served := make(chan error, 1)
			go func() { served <- New(control, Options{Env: []string{}}).ServeStdio(ctx, in, io.Discard) }()
			for _, line := range []string{
				`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"1"}}}`,
				`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
				`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"lambe_list","arguments":{}}}`,
			} {
				if _, err := io.WriteString(client, line+"\n"); err != nil {
					t.Fatal(err)
				}
			}
			<-control.entered
			if tc.want != nil {
				cancel()
			} else {
				_ = client.Close()
			}
			select {
			case err := <-served:
				if !errors.Is(err, tc.want) {
					t.Fatalf("ServeStdio = %v, want %v", err, tc.want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("ServeStdio waited for the call in flight")
			}
		})
	}
}

// TestServeStdioSurvivesBadMessages pins that a line the server cannot accept
// is answered with a JSON-RPC error and costs the client nothing else.
func TestServeStdioSurvivesBadMessages(t *testing.T) {
	const list = `{"jsonrpc":"2.0","id":"list","method":"tools/call","params":{"name":"lambe_list","arguments":{}}}`
	for _, tc := range []struct {
		name, version, line string
		code                int64
		id                  string
	}{
		{"not json", "2025-06-18", `{nope`, -32700, "null"},
		{"two messages on a line", "2025-06-18", list + list, -32700, "null"},
		{"not an object", "2025-06-18", `42`, -32600, "null"},
		{"no method", "2025-06-18", `{"jsonrpc":"2.0"}`, -32600, "null"},
		{"wrong version keeps the id", "2025-06-18", `{"jsonrpc":"1.0","id":7,"method":"ping"}`, -32600, "7"},
		{"batch after they were removed", "2025-06-18", `[` + list + `]`, -32600, "null"},
		{"empty batch", "2025-03-26", `[]`, -32600, "null"},
		{"duplicate id in batch", "2025-03-26", `[` + list + `,` + list + `]`, -32600, "null"},
		{"bad member in batch", "2025-03-26", `[` + list + `,1]`, -32600, "null"},
		{"oversized", "2025-06-18", `"` + strings.Repeat("x", 17<<20) + `"`, -32600, "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, client := io.Pipe()
			replies, out := io.Pipe()
			served := make(chan error, 1)
			go func() {
				err := New(newFakeControl(), Options{Env: []string{}}).ServeStdio(t.Context(), in, out)
				_ = out.CloseWithError(io.EOF)
				served <- err
			}()
			type reply struct {
				ID    json.RawMessage `json:"id"`
				Error struct {
					Code int64 `json:"code"`
				} `json:"error"`
			}
			dec := json.NewDecoder(replies)
			// next returns the reply to one line.
			next := func(line string) (r reply) {
				t.Helper()
				go func() { _, _ = io.WriteString(client, line+"\n") }()
				if err := dec.Decode(&r); err != nil {
					t.Fatalf("no reply: %v (server: %v)", err, <-served)
				}
				return r
			}
			next(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + tc.version + `","capabilities":{},"clientInfo":{"name":"x","version":"1"}}}`)
			if r := next(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n\r\n" + tc.line); r.Error.Code != tc.code || string(r.ID) != tc.id {
				t.Fatalf("reply = id %s code %d, want id %s code %d", r.ID, r.Error.Code, tc.id, tc.code)
			}
			if r := next(list); string(r.ID) != `"list"` || r.Error.Code != 0 {
				t.Fatalf("next call = %+v, want a result", r)
			}
			_ = client.Close()
			if err := <-served; err != nil {
				t.Fatalf("ServeStdio = %v after a clean disconnect", err)
			}
		})
	}
}

// TestSpawnRefusesAnIDItsHandleCannotCarry pins that spawn never registers a
// run that lambe_status and lambe_cancel would then refuse to name.
func TestSpawnRefusesAnIDItsHandleCannotCarry(t *testing.T) {
	h := newHarness(t, Options{Env: []string{}})
	for _, id := range []string{"my issue", "a\nb", " "} {
		if res := h.call(ToolSpawn, map[string]any{"issue_id": id, "prompt": "p"}, nil); !res.IsError {
			t.Errorf("spawn accepted issue_id %q", id)
		}
	}
	if len(h.fc.spawned) != 0 {
		t.Errorf("registered %+v", h.fc.spawned)
	}
}
