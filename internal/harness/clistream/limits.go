// SPDX-License-Identifier: GPL-3.0-or-later

package clistream

import (
	"net/http"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
)

// Classifier confidence by evidence. Structured fields identify a limit
// exactly; message text is a guess.
const (
	confidenceStructured = 1.0
	confidenceBilling    = 0.9
	confidenceOverloaded = 0.7
)

// statusOverloaded is Anthropic's "overloaded" HTTP status.
const statusOverloaded = 529

// maxWake bounds a reset time parsed from provider data. The longest known
// window is a week; anything past this is a parsing mistake.
const maxWake = 32 * 24 * time.Hour

// classifyText recognizes a provider limit in a failed turn's error text.
func classifyText(text string, now time.Time) *limit {
	m := harness.ClassifyLimitText(text, now)
	if m == nil {
		return nil
	}
	return &limit{confidence: m.Confidence, wakeAt: m.WakeAt, reason: m.Reason}
}

// resetFromText extracts an absolute or relative reset time, or zero.
func resetFromText(text string, now time.Time) time.Time {
	return harness.ParseLimitReset(text, now)
}

func futureReset(at, now time.Time) time.Time {
	return harness.FutureLimitReset(at, now)
}

// classifyStatus maps an HTTP status or a Claude error category to a limit.
// known reports that the evidence settles the question either way, so text
// matching must not second-guess it.
func classifyStatus(status int, category string) (l *limit, known bool) {
	switch {
	case status == http.StatusTooManyRequests || category == "rate_limit":
		return &limit{confidence: confidenceStructured, reason: "rate limited"}, true
	case status == http.StatusPaymentRequired || category == "billing_error":
		return &limit{confidence: confidenceBilling, reason: "billing limit"}, true
	case status == statusOverloaded || category == "overloaded":
		return &limit{confidence: confidenceOverloaded, reason: "provider overloaded"}, true
	default:
		return nil, status != 0 || (category != "" && category != "unknown")
	}
}
