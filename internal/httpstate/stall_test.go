package httpstate

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// enqueueFunc adds the enqueue action to a fakeSource.
type enqueueFunc struct {
	*fakeSource
	fn func(context.Context) error
}

func (e enqueueFunc) Enqueue(ctx context.Context, _ EnqueueRequest, _ string) (EnqueueResponse, error) {
	return EnqueueResponse{}, e.fn(ctx)
}

// startStallServer serves src behind bearer auth with short bounds.
func startStallServer(t *testing.T, src StateSource) *Server {
	t.Helper()
	srv := New(src, mustListen(t))
	srv.bodyTimeout, srv.drain = 200*time.Millisecond, 200*time.Millisecond
	srv.Wrap(BearerAuth("tok", "127.0.0.1"))
	go func() { _ = srv.Start() }()
	t.Cleanup(func() { _ = srv.http.Close() })
	return srv
}

// stalledPost sends headers announcing a body that never arrives.
func stalledPost(t *testing.T, srv *Server, token string) net.Conn {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_, err = fmt.Fprintf(conn, "POST /api/v1/enqueue HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer %s\r\nContent-Length: 64\r\n\r\n{", token)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// TestStalledBodyIsAnswered pins the request body bound, with and without a
// valid token: net/http drains an unread body before sending the 401.
func TestStalledBodyIsAnswered(t *testing.T) {
	for token, want := range map[string]int{"tok": http.StatusBadRequest, "wrong": http.StatusUnauthorized} {
		t.Run(token, func(t *testing.T) {
			srv := startStallServer(t, enqueueFunc{&fakeSource{}, func(context.Context) error { return nil }})
			conn := stalledPost(t, srv, token)
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatalf("stalled request was never answered: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, want)
			}
		})
	}
}

// TestSlowEnqueueOutlivesTheBodyBound pins that the body bound covers only
// the body: tracker work that takes longer keeps a live context.
func TestSlowEnqueueOutlivesTheBodyBound(t *testing.T) {
	srv := startStallServer(t, enqueueFunc{&fakeSource{}, func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(700 * time.Millisecond):
			return nil
		}
	}})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+srv.Addr().String()+"/api/v1/enqueue",
		strings.NewReader(`{"issue":"T-1","workflow":"w"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
}

// TestShutdownDoesNotWaitOutAStuckRequest pins the drain bound: the caller's
// budget also has to stop the agents, and the stuck request is canceled.
func TestShutdownDoesNotWaitOutAStuckRequest(t *testing.T) {
	entered, canceled := make(chan struct{}), make(chan struct{})
	srv := startStallServer(t, enqueueFunc{&fakeSource{}, func(ctx context.Context) error {
		close(entered)
		<-ctx.Done()
		close(canceled)
		return ctx.Err()
	}})
	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+srv.Addr().String()+"/api/v1/enqueue",
			strings.NewReader(`{"issue":"T-1","workflow":"w"}`))
		if err != nil {
			return
		}
		req.Header.Set("Authorization", "Bearer tok")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-entered
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := srv.Shutdown(ctx)
	if err == nil {
		t.Error("an incomplete drain must be reported")
	}
	if ctx.Err() != nil {
		t.Fatal("shutdown used up the caller's whole budget")
	}
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("the stuck request kept running after shutdown")
	}
}
