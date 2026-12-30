// SPDX-License-Identifier: GPL-3.0-or-later

package harness

import "regexp"

// outagePhrases match error text that blames the provider's servers or the
// connection to them. Like limitPhrases they are applied only to a failed
// turn's error. A bare number is not enough: "exit status 500" is not HTTP.
var outagePhrases = []*regexp.Regexp{
	// The SDKs of Anthropic and OpenAI start their messages with the status.
	regexp.MustCompile(`(?i)^\s*5(?:0[0234]|2\d)(?:\s*$|:|\s+(?:\{|status code|overloaded|internal server error|bad gateway|service unavailable|gateway time-?out))`),
	regexp.MustCompile(`(?i)(?:\bHTTP(?:/[\d.]+)?|\bAPI error|\bstatus code|\bunexpected status)[ :=(]*5(?:0[0234]|2\d)\b`),
	regexp.MustCompile(`(?i)\b(?:500 internal server error|502 bad gateway|503 service (?:temporarily )?unavailable|504 gateway time-?out)\b`),
	regexp.MustCompile(`\b(?:overloaded_error|internal_server_error|service_unavailable_error)\b|"type":\s*"(?:api_error|server_error)"`),
	regexp.MustCompile(`(?i)\bAPI error: (?:connection error|unable to connect)|^\s*connection error\.?\s*$`),
}

// IsOutageText reports whether a failed turn's error text says that the
// provider was down or could not be reached. Check ClassifyLimitText first: a
// limit says more about when to come back.
func IsOutageText(text string) bool {
	for _, re := range outagePhrases {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

// IsOutageStatus reports whether an HTTP status blames the provider rather
// than the request.
func IsOutageStatus(status int) bool {
	return status == 500 || (status >= 502 && status <= 504) || (status >= 520 && status <= 529)
}

// ProviderDown is the outcome of a turn that a provider outage ended.
func ProviderDown(err error) Outcome {
	return Outcome{Kind: OutcomeProviderDown, Retryable: true, Err: err}
}
