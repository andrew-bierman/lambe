// SPDX-License-Identifier: GPL-3.0-or-later

package harness_test

import (
	"testing"

	"github.com/andrew-bierman/lambe/internal/harness"
)

func TestIsOutageText(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{
		`500 {"type":"error","error":{"type":"api_error","message":"Internal server error"}}`: true,
		"529 overloaded":                            true,
		"502 status code (no body)":                 true,
		"API Error: 503 upstream connect error":     true,
		"API Error (HTTP 504)":                      true,
		"unexpected status 502 Bad Gateway":         true,
		"HTTP/1.1 503":                              true,
		"request failed: 503 Service Unavailable":   true,
		"API Error: Connection error.":              true,
		"Connection error.":                         true,
		"API Error: 400 bad tool schema":            false,
		"401 unauthorized":                          false,
		"501 not implemented":                       false,
		"command exited with status 500":            false,
		"exit status 503":                           false,
		"500 tests failed":                          false,
		"dial tcp 127.0.0.1:5432: connection error": false,
		"wrote 502 files":                           false,
	} {
		if got := harness.IsOutageText(text); got != want {
			t.Errorf("IsOutageText(%q) = %t, want %t", text, got, want)
		}
	}
}
