// SPDX-License-Identifier: GPL-3.0-or-later

package symphony

import (
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestHookFloodStaysBounded pins that a hook which prints without limit costs
// a bounded amount of memory and still explains its failure.
func TestHookFloodStaysBounded(t *testing.T) {
	m := NewWorkspaceManager(t.TempDir(), nil)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := m.RunHook(t.Context(), HookBeforeRun, t.TempDir(), "head -c 64000000 /dev/zero; echo the reason; exit 3", time.Minute)
	runtime.ReadMemStats(&after)
	if err == nil || !strings.HasSuffix(err.Error(), "the reason") {
		t.Errorf("hook error lost its reason: %.100v", err)
	}
	if spent := after.TotalAlloc - before.TotalAlloc; spent > 32<<20 {
		t.Errorf("the hook's output allocated %d MiB", spent>>20)
	}
}
