// SPDX-License-Identifier: GPL-3.0-or-later

package appserver

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
)

type rateLimitUpdate struct {
	RateLimits struct {
		ID          string           `json:"limitId"`
		Name        string           `json:"limitName"`
		ReachedType string           `json:"rateLimitReachedType"`
		Primary     *rateLimitWindow `json:"primary"`
		Secondary   *rateLimitWindow `json:"secondary"`
	} `json:"rateLimits"`
}

type rateLimitWindow struct {
	UsedPercent       int   `json:"usedPercent"`
	ResetsAt          int64 `json:"resetsAt"`
	WindowDurationMin int64 `json:"windowDurationMins"`
}

func (w *rateLimitWindow) snapshot() *harness.RateLimitWindow {
	if w == nil {
		return nil
	}
	window := &harness.RateLimitWindow{UsedPercent: w.UsedPercent}
	if w.ResetsAt > 0 {
		window.ResetsAt = time.Unix(w.ResetsAt, 0).UTC()
	}
	if w.WindowDurationMin > 0 && w.WindowDurationMin <= int64(time.Duration(1<<63-1)/time.Minute) {
		window.Duration = time.Duration(w.WindowDurationMin) * time.Minute
	}
	return window
}

func (d *Driver) observeLimits(c *client, raw json.RawMessage) error {
	var update rateLimitUpdate
	if err := json.Unmarshal(raw, &update); err != nil {
		return err
	}
	r := update.RateLimits
	snapshot := harness.RateLimitSnapshot{
		ID: r.ID, Name: r.Name, ReachedType: r.ReachedType,
		Primary: r.Primary.snapshot(), Secondary: r.Secondary.snapshot(),
	}

	// A turn's error doesn't name the bucket. Use exhausted standard Codex
	// account windows and explicitly reached named buckets. A merely full
	// named model window might be unrelated to the current turn.
	key := r.ID
	if key == "" {
		key = "codex"
	}
	var reset time.Time
	if key == "codex" || r.ReachedType == "rate_limit_reached" {
		for _, window := range []*harness.RateLimitWindow{snapshot.Primary, snapshot.Secondary} {
			if window != nil && window.UsedPercent >= 100 && window.ResetsAt.After(reset) {
				reset = window.ResetsAt
			}
		}
	}
	c.mu.Lock()
	if reset.IsZero() {
		delete(c.limitResets, key)
	} else {
		c.limitResets[key] = reset
	}
	c.mu.Unlock()
	d.emit(c, harness.RateLimitsEvent{Snapshot: snapshot})
	return nil
}

func (c *client) limitReset(now time.Time) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	var reset time.Time
	for key, candidate := range c.limitResets {
		if !candidate.After(now) {
			delete(c.limitResets, key)
		} else if candidate.After(reset) {
			reset = candidate
		}
	}
	return reset
}

var rateLimitedErrorKinds = [...]string{
	"httpConnectionFailed",
	"responseStreamConnectionFailed",
	"responseStreamDisconnected",
	"responseTooManyFailedAttempts",
}

func firstJSONByte(b []byte) byte {
	for _, c := range b {
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			return c
		}
	}
	return 0
}

func rateLimited(info json.RawMessage) bool {
	switch firstJSONByte(info) {
	case '"':
		var code string
		if json.Unmarshal(info, &code) != nil {
			return false
		}
		return code == "usageLimitExceeded" || code == "rateLimitExceeded"
	case '{':
		var codes map[string]struct {
			HTTPStatus int `json:"httpStatusCode"`
		}
		if json.Unmarshal(info, &codes) != nil {
			return false
		}
		for _, kind := range rateLimitedErrorKinds {
			if codes[kind].HTTPStatus == http.StatusTooManyRequests {
				return true
			}
		}
		return false
	default:
		return false
	}
}
