package stateapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/andrew-bierman/lambe/internal/httpstate"
)

const maxConcurrentPeers = 12

// Peer is a remote stateapi endpoint queried by `lambe global`.
type Peer struct {
	Name  string
	URL   string
	Token string
}

// PeerStatusResult is the outcome of querying one remote Peer.
type PeerStatusResult struct {
	Peer   Peer
	Status httpstate.StatusResponse
	Err    error
	Kind   string
}

// ParsePeerSpec parses a CLI --peer value in either URL form
// ("http://nzxt:8080") or NAME=URL form ("nzxt=http://100.64.0.1:8080").
func ParsePeerSpec(spec string) (Peer, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return Peer{}, errors.New("peer must not be empty")
	}
	var name, rawURL string
	if left, right, ok := strings.Cut(spec, "="); ok && !strings.Contains(left, "://") {
		name = strings.TrimSpace(left)
		rawURL = strings.TrimSpace(right)
		if name == "" {
			return Peer{}, fmt.Errorf("peer %q: name before '=' must not be empty", spec)
		}
		if strings.ContainsAny(name, "\x00\r\n") {
			return Peer{}, fmt.Errorf("peer %q: name must not contain control characters", spec)
		}
	} else {
		rawURL = spec
	}
	if _, err := PeerStatusURL(rawURL); err != nil {
		return Peer{}, fmt.Errorf("peer %q: %w", spec, err)
	}
	return Peer{Name: name, URL: rawURL}, nil
}

// PeerStatusURL normalizes a peer base URL to its /api/v1/status endpoint.
func PeerStatusURL(rawURL string) (string, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", errors.New("url is required")
	}
	if strings.ContainsAny(rawURL, "\x00\r\n") {
		return "", errors.New("url must not contain control characters")
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("url must be an http(s):// URL with a host, got %q", rawURL)
	}
	p := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(p, "/api/v1/status") {
		p += "/api/v1/status"
	}
	u.Path = p
	return u.String(), nil
}

// PeerDisplayName returns the best human-readable host label for a peer.
func PeerDisplayName(p Peer, status httpstate.StatusResponse) string {
	if p.Name != "" {
		return p.Name
	}
	if status.Daemon.Machine != "" {
		return status.Daemon.Machine
	}
	if u, err := url.Parse(p.URL); err == nil && u.Host != "" {
		return u.Host
	}
	return p.URL
}

// QueryPeers queries every peer's GET /api/v1/status endpoint concurrently
// with a bounded per-peer timeout. A failed or offline peer never fails the
// whole batch; its error and classification are recorded in its result.
func QueryPeers(ctx context.Context, peers []Peer, timeout time.Duration) []PeerStatusResult {
	if len(peers) == 0 {
		return nil
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	client := &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return ErrRedirectRefused
		},
	}
	results := make([]PeerStatusResult, len(peers))
	var group errgroup.Group
	group.SetLimit(maxConcurrentPeers)
	for i, peer := range peers {
		group.Go(func() error {
			results[i] = queryPeer(ctx, client, peer, timeout)
			return nil
		})
	}
	_ = group.Wait()
	return results
}

func queryPeer(ctx context.Context, client *http.Client, peer Peer, timeout time.Duration) PeerStatusResult {
	targetURL, err := PeerStatusURL(peer.URL)
	if err != nil {
		return PeerStatusResult{Peer: peer, Err: err, Kind: "failed"}
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return PeerStatusResult{Peer: peer, Err: &TransportError{Route: "status", Err: err}, Kind: "failed"}
	}
	if peer.Token != "" {
		req.Header.Set("Authorization", "Bearer "+peer.Token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return PeerStatusResult{
			Peer: peer,
			Err:  &TransportError{Route: "status", Err: err},
			Kind: classifyPeerTransportError(reqCtx, err),
		}
	}

	limit := maxBodyBytes
	if resp.StatusCode != http.StatusOK {
		limit = maxErrorBodyBytes
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	_ = resp.Body.Close()
	if readErr != nil {
		return PeerStatusResult{
			Peer: peer,
			Err:  &TransportError{Route: "status", Err: readErr},
			Kind: classifyPeerTransportError(reqCtx, readErr),
		}
	}
	if len(body) > limit {
		return PeerStatusResult{
			Peer: peer,
			Err:  &TransportError{Route: "status", Err: fmt.Errorf("%w: %d bytes exceeds %d", ErrBodyTooLarge, len(body), limit)},
			Kind: "incompatible",
		}
	}
	if resp.StatusCode != http.StatusOK {
		var env httpstate.ErrorResponse
		_ = json.Unmarshal(body, &env)
		kind := "failed"
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			kind = "unauthorized"
		}
		return PeerStatusResult{
			Peer: peer,
			Err:  &StatusError{Code: resp.StatusCode, Envelope: env},
			Kind: kind,
		}
	}

	var status httpstate.StatusResponse
	if err := json.Unmarshal(body, &status); err != nil {
		return PeerStatusResult{
			Peer: peer,
			Err:  &DecodeError{Route: "status", Err: err},
			Kind: "incompatible",
		}
	}
	if status.SchemaVersion != httpstate.SchemaVersion {
		return PeerStatusResult{
			Peer: peer,
			Err:  fmt.Errorf("stateapi: status: unsupported schema_version %d", status.SchemaVersion),
			Kind: "incompatible",
		}
	}
	if status.Rows == nil {
		status.Rows = []httpstate.QueueRowDTO{}
	}
	return PeerStatusResult{Peer: peer, Status: status}
}

func classifyPeerTransportError(ctx context.Context, err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	return "offline"
}
