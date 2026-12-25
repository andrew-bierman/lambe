// SPDX-License-Identifier: GPL-3.0-or-later

package appserver

import (
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
)

// TestServerExitDuringTurnReportsItsStatus pins that a turn cut short by the
// server's exit says how it exited, although stdout always closes before the
// process can be reaped.
func TestServerExitDuringTurnReportsItsStatus(t *testing.T) {
	t.Parallel()
	d := fakeDriver(t, Options{Argv: []string{"/bin/sh", "-c", `
read -r init; echo '{"id":1,"result":{}}'
read -r initialized; read -r thread; echo '{"id":2,"result":{"thread":{"id":"thread"}}}'
read -r turn; echo '{"id":3,"result":{"turn":{"id":"turn","status":"inProgress"}}}'
exec >&-; sleep 0.05; exit 7`}, Dir: t.TempDir(), ReadTimeout: 20 * time.Second})
	out, err := d.Run(t.Context(), "go")
	if err == nil || out.Kind != harness.OutcomeProcessExited || !strings.Contains(out.Err.Error(), "exit status 7") {
		t.Fatalf("outcome = %+v, %v; want a process exit with status 7", out, err)
	}
}
