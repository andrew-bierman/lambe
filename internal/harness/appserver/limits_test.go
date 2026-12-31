// SPDX-License-Identifier: GPL-3.0-or-later

package appserver

import (
	"encoding/json"
	"testing"
)

func TestRateLimited(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
		want bool
	}{
		{"usage limit string", `"usageLimitExceeded"`, true},
		{"rate limit string", `"rateLimitExceeded"`, true},
		{"whitespace prefixed string", `  "rateLimitExceeded"`, true},
		{"other string code", `"internalError"`, false},
		{"http 429 in connection failure", `{"httpConnectionFailed":{"httpStatusCode":429}}`, true},
		{"http 429 in stream failure", `{"responseStreamConnectionFailed":{"httpStatusCode":429}}`, true},
		{"http 429 in stream disconnect", `{"responseStreamDisconnected":{"httpStatusCode":429}}`, true},
		{"http 429 in too many attempts", `{"responseTooManyFailedAttempts":{"httpStatusCode":429}}`, true},
		{"http 500 not rate limited", `{"httpConnectionFailed":{"httpStatusCode":500}}`, false},
		{"unknown object kind with 429", `{"otherError":{"httpStatusCode":429}}`, false},
		{"null", `null`, false},
		{"empty", ``, false},
		{"array", `[429]`, false},
		{"malformed json", `{bad`, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := rateLimited(json.RawMessage(tc.raw)); got != tc.want {
				t.Fatalf("rateLimited(%s) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}
