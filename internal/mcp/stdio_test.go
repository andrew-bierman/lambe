package mcp

import (
	"context"
	"errors"
	"io"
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
