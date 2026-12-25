// SPDX-License-Identifier: GPL-3.0-or-later

package clistream

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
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

// limitPhrases match provider error text. They are applied only to a failed
// turn's error, never to what the agent wrote. Each names the provider side
// of the limit so local failures ("disk quota exceeded") do not match.
var limitPhrases = []struct {
	re         *regexp.Regexp
	confidence float64
}{
	{regexp.MustCompile(`RESOURCE_EXHAUSTED|NON_RETRYABLE_QUOTA_EXCEEDED|rate_limit_error`), 0.95},
	{regexp.MustCompile(`(?i)\brate[ -]?limit`), 0.9},
	{regexp.MustCompile(`(?i)\b(?:usage|session|weekly|spend|fast) limit\b`), 0.9},
	{regexp.MustCompile(`(?i)\b(?:hit|reached) your (?:\S+ ){0,3}limit\b`), 0.9},
	{regexp.MustCompile(`(?i)\b(?:individual|third-party|model|current|daily|weekly|api) quota\b|\bquota limit\b|\bout of quota\b`), 0.9},
	{regexp.MustCompile(`(?i)\bcredits? balance is too low\b|\bout of (?:AI |usage )?credits\b|\bprepaid credits\b|\bspend cap\b`), 0.85},
	{regexp.MustCompile(`(?i)(?:\bHTTP |\bstatus |\bcode |\berror |\()429\b`), 0.8},
	{regexp.MustCompile(`(?i)\boverloaded(?:_error)?\b|\bmodel (?:is )?(?:at |out of )?capacity\b`), 0.6},
}

// classifyText recognizes a provider limit in a failed turn's error text.
func classifyText(text string, now time.Time) *limit {
	for _, p := range limitPhrases {
		if p.re.MatchString(text) {
			return &limit{confidence: p.confidence, wakeAt: resetFromText(text, now), reason: text}
		}
	}
	return nil
}

var (
	resetStamp = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:\d\d)`)
	resetUnix  = regexp.MustCompile(`(?i)limit reached\|(\d{10})\b`)
	resetDelay = regexp.MustCompile(`(?i)(?:retry(?:ing)?[ _-]?(?:after|in|delay)|try again in|resets? (?:in|after)|refresh(?:es)? in)["':= ]*((?:\d+(?:\.\d+)?\s*(?:months?|weeks?|days?|hours?|hrs?|milliseconds?|minutes?|mins?|seconds?|secs?|ms|[wdhms])?[\s,]*(?:and )?)+)`)
	// delayIsClock matches what follows the first number of a date or a clock
	// time, which resetDelay would otherwise read as a count of seconds.
	delayIsClock = regexp.MustCompile(`^[-:]\d`)
	delayPart    = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(months?|weeks?|days?|hours?|hrs?|milliseconds?|minutes?|mins?|seconds?|secs?|ms|[wdhms])?`)
)

// resetFromText extracts an absolute or relative reset time, or zero.
func resetFromText(text string, now time.Time) time.Time {
	if m := resetUnix.FindStringSubmatch(text); m != nil {
		if sec, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			return futureReset(time.Unix(sec, 0), now)
		}
	}
	if m := resetDelay.FindStringSubmatchIndex(text); m != nil && !delayIsClock.MatchString(text[m[1]:]) {
		var total time.Duration
		for _, part := range delayPart.FindAllStringSubmatch(text[m[2]:m[3]], -1) {
			n, err := strconv.ParseFloat(part[1], 64)
			if err != nil || n > maxWake.Seconds() {
				return time.Time{}
			}
			total += time.Duration(n * float64(delayUnit(part[2])))
		}
		return futureReset(now.Add(total), now)
	}
	if stamp := resetStamp.FindString(text); stamp != "" {
		if at, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
			return futureReset(at, now)
		}
	}
	return time.Time{}
}

func delayUnit(unit string) time.Duration {
	switch unit = strings.ToLower(unit); {
	case unit == "ms" || strings.HasPrefix(unit, "milli"):
		return time.Millisecond
	case strings.HasPrefix(unit, "month"):
		return 30 * 24 * time.Hour
	case strings.HasPrefix(unit, "w"):
		return 7 * 24 * time.Hour
	case strings.HasPrefix(unit, "d"):
		return 24 * time.Hour
	case strings.HasPrefix(unit, "h"):
		return time.Hour
	case strings.HasPrefix(unit, "m"):
		return time.Minute
	default: // a bare number is seconds, as in Retry-After
		return time.Second
	}
}

// futureReset drops reset times that already passed or cannot be real.
func futureReset(at, now time.Time) time.Time {
	if !at.After(now) || at.Sub(now) > maxWake {
		return time.Time{}
	}
	return at.UTC()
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
