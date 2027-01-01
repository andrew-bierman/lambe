// SPDX-License-Identifier: GPL-3.0-or-later

package harness

import "regexp"

// permanentPhrases match provider refusals that the same request can never
// get past: a model or key the gateway rejects. A bare status code is not
// enough; each names what was refused.
var permanentPhrases = regexp.MustCompile(`(?i)\bmodel\b[^\n]{0,80}\b(?:is not allowed|not allowed for|does not exist|not found)\b` +
	`|\bunknown model\b` +
	`|\b(?:invalid|incorrect|revoked)[ _-](?:x-)?api[ _-]?key\b` +
	`|\b(?:authentication_error|permission_error|invalid_api_key|model_not_found)\b`)

// PermanentFailure reports whether a failed turn's error text is a refusal
// that retrying cannot fix. Check provider limits first: those clear.
func PermanentFailure(reason string) bool {
	return permanentPhrases.MatchString(reason)
}
