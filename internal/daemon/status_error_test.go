// SPDX-License-Identifier: GPL-3.0-or-later

package daemon

import (
	"strings"
	"testing"
)

func TestRenderReportShowsLastError(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	rep := Report{Active: []ActiveRun{{Issue: "i-1", Session: "i-1", Attempt: 2, LastError: "turn failed: 403 model not allowed"}}}
	if err := RenderReport(&b, rep); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); !strings.Contains(got, "403 model not allowed") || strings.Contains(got, "unknown") {
		t.Fatalf("report = %s", got)
	}
}
