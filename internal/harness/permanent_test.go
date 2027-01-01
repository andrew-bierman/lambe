// SPDX-License-Identifier: GPL-3.0-or-later

package harness

import "testing"

func TestPermanentFailure(t *testing.T) {
	t.Parallel()
	for reason, want := range map[string]bool{
		`403: {"message":"Model 'claude-sonnet-5' is not allowed for virtual key 'pi'"}`: true,
		`401 {"type":"authentication_error","message":"invalid x-api-key"}`:              true,
		`404: model_not_found`:               true,
		`429 rate_limit_error`:               false,
		`503 service unavailable`:            false,
		`open /tmp/x: permission denied`:     false,
		`file not found`:                     false,
		`403 from the project's test server`: false,
	} {
		if got := PermanentFailure(reason); got != want {
			t.Errorf("PermanentFailure(%q) = %v, want %v", reason, got, want)
		}
	}
}
