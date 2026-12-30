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

// connectionErrors are the Codex error kinds for a failed model request that
// carry the HTTP status, when there was a response at all.
var connectionErrors = []string{"httpConnectionFailed", "responseStreamConnectionFailed", "responseStreamDisconnected", "responseTooManyFailedAttempts"}

// errorInfo reads a turn's codexErrorInfo, which is either a bare code or an
// object keyed by one. failed reports a connection error, with its status or 0.
func errorInfo(info json.RawMessage) (code string, status int, failed bool) {
	if json.Unmarshal(info, &code) == nil {
		return code, 0, false
	}
	var codes map[string]struct {
		HTTPStatus int `json:"httpStatusCode"`
	}
	if json.Unmarshal(info, &codes) != nil {
		return "", 0, false
	}
	for _, kind := range connectionErrors {
		if detail, ok := codes[kind]; ok {
			return "", detail.HTTPStatus, true
		}
	}
	return "", 0, false
}

func rateLimited(info json.RawMessage) bool {
	code, status, _ := errorInfo(info)
	return code == "usageLimitExceeded" || code == "rateLimitExceeded" || status == http.StatusTooManyRequests
}

// providerDown reports an error on the provider's side, or no response.
func providerDown(info json.RawMessage) bool {
	code, status, failed := errorInfo(info)
	return code == "serverOverloaded" || code == "internalServerError" || harness.IsOutageStatus(status) || (failed && status == 0)
}
