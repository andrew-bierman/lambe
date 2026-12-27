// SPDX-License-Identifier: GPL-3.0-or-later

package harness

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DefaultLimitHorizon is the suggested wait after a provider limit that
// came without a reset time.
const DefaultLimitHorizon = 15 * time.Minute

// maxLimitWake bounds a reset time parsed from provider text. The longest
// known window is a week; anything past this is a parsing mistake.
const maxLimitWake = 32 * 24 * time.Hour

// LimitMatch describes a provider rate-limit or quota-exhaustion match
// extracted from a failed turn's error text.
type LimitMatch struct {
	Confidence float64
	WakeAt     time.Time
	Reason     string
}

// limitPhrases match provider error text. They are applied only to a failed
// turn's error, never to what the agent wrote. Each names the provider side
// of the limit so local failures ("disk quota exceeded") do not match.
var limitPhrases = []struct {
	re         *regexp.Regexp
	confidence float64
}{
	{regexp.MustCompile(`RESOURCE_EXHAUSTED|NON_RETRYABLE_QUOTA_EXCEEDED|rate_limit_error|rate_limit_exceeded|insufficient_quota|quota_exceeded`), 0.95},
	{regexp.MustCompile(`(?i)\brate[ -]?limit`), 0.9},
	{regexp.MustCompile(`(?i)\b(?:usage|session|weekly|daily|monthly|spend|fast) limit\b`), 0.9},
	{regexp.MustCompile(`(?i)\b(?:hit|reached) your (?:\S+ ){0,3}limit\b`), 0.9},
	{regexp.MustCompile(`(?i)\b(?:individual|third-party|model|current|daily|weekly|api) quota\b|\bquota limit\b|\bout of quota\b|\bexceeded (?:your )?(?:current )?quota\b`), 0.9},
	{regexp.MustCompile(`(?i)\bcredits? balance is too low\b|\bout of (?:AI |usage )?credits\b|\bprepaid credits\b|\bspend cap\b`), 0.85},
	{regexp.MustCompile(`(?i)(?:\bHTTP |\bstatus |\bcode |\berror |\()429\b|\btoo many requests\b`), 0.8},
	{regexp.MustCompile(`(?i)\boverloaded(?:_error)?\b|\bmodel (?:is )?(?:at |out of )?capacity\b`), 0.6},
}

// ClassifyLimitText recognizes a provider limit in a failed turn's error text.
func ClassifyLimitText(text string, now time.Time) *LimitMatch {
	for _, p := range limitPhrases {
		if p.re.MatchString(text) {
			return &LimitMatch{
				Confidence: p.confidence,
				WakeAt:     ParseLimitReset(text, now),
				Reason:     text,
			}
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

// ParseLimitReset extracts an absolute or relative reset time from error text, or zero.
func ParseLimitReset(text string, now time.Time) time.Time {
	if m := resetUnix.FindStringSubmatch(text); m != nil {
		if sec, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			return FutureLimitReset(time.Unix(sec, 0), now)
		}
	}
	if m := resetDelay.FindStringSubmatchIndex(text); m != nil && !delayIsClock.MatchString(text[m[1]:]) {
		var total time.Duration
		for _, part := range delayPart.FindAllStringSubmatch(text[m[2]:m[3]], -1) {
			n, err := strconv.ParseFloat(part[1], 64)
			if err != nil || n > maxLimitWake.Seconds() {
				return time.Time{}
			}
			total += time.Duration(n * float64(delayUnit(part[2])))
		}
		return FutureLimitReset(now.Add(total), now)
	}
	if stamp := resetStamp.FindString(text); stamp != "" {
		if at, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
			return FutureLimitReset(at, now)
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

// FutureLimitReset drops reset times that already passed or cannot be real.
func FutureLimitReset(at, now time.Time) time.Time {
	if !at.After(now) || at.Sub(now) > maxLimitWake {
		return time.Time{}
	}
	return at.UTC()
}
