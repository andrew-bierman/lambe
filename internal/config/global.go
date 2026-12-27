package config

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/knadh/koanf/v2"
)

// Global configures multi-host `lambe global` aggregation.
type Global struct {
	// Peers lists remote stateapi endpoints queried by `lambe global`.
	Peers []Peer
}

// Peer is a remote lambe stateapi endpoint.
type Peer struct {
	// Name is the optional display label for this peer; when empty,
	// `lambe global` falls back to the remote daemon's machine name or
	// URL host.
	Name string
	// URL is the peer's http(s):// base URL (or full /api/v1/status URL).
	URL string
	// Token is an optional bearer token sent in Authorization: Bearer.
	Token string
}

func loadGlobalPeers(k *koanf.Koanf) ([]Peer, error) {
	raw := k.Get("global.peers")
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("global.peers must be a YAML list of peer mappings or URLs")
	}
	peers := make([]Peer, 0, len(items))
	for i, item := range items {
		switch v := item.(type) {
		case string:
			peers = append(peers, Peer{URL: strings.TrimSpace(v)})
		case map[string]any:
			var p Peer
			for _, field := range []struct {
				name string
				dest *string
			}{
				{"name", &p.Name},
				{"url", &p.URL},
				{"token", &p.Token},
			} {
				val, exists := v[field.name]
				if !exists || val == nil {
					continue
				}
				text, ok := val.(string)
				if !ok {
					return nil, fmt.Errorf("global.peers[%d].%s must be a string", i, field.name)
				}
				*field.dest = strings.TrimSpace(text)
			}
			peers = append(peers, p)
		default:
			return nil, fmt.Errorf("global.peers[%d] must be a mapping or URL string", i)
		}
	}
	return peers, nil
}

func validateGlobalPeers(cfg *Config) []error {
	var errs []error
	for i, p := range cfg.Global.Peers {
		prefix := fmt.Sprintf("global.peers[%d]", i)
		if p.URL == "" {
			errs = append(errs, fmt.Errorf("%s.url is required", prefix))
			continue
		}
		if strings.ContainsAny(p.URL, "\x00\r\n") {
			errs = append(errs, fmt.Errorf("%s.url must not contain control characters", prefix))
			continue
		}
		u, err := url.Parse(p.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Errorf("%s.url must be an http(s):// URL with a host, got %q", prefix, p.URL))
		}
		if strings.ContainsAny(p.Name, "\x00\r\n") {
			errs = append(errs, fmt.Errorf("%s.name must not contain control characters", prefix))
		}
		if strings.ContainsAny(p.Token, "\x00\r\n") {
			errs = append(errs, fmt.Errorf("%s.token must not contain control characters", prefix))
		}
	}
	return errs
}
