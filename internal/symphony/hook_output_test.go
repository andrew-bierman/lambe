// SPDX-License-Identifier: GPL-3.0-or-later

package symphony

import (
	"path/filepath"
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

// TestTriggerFloodIsDiscarded pins that a formula trigger's output, which
// nothing reads, is not held in memory.
func TestTriggerFloodIsDiscarded(t *testing.T) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fired, err := TriggerFired(t.Context(), Formula{
		Name: "noisy", Path: filepath.Join(t.TempDir(), "noisy.formula.toml"), Command: "head -c 64000000 /dev/zero; exit 3",
	})
	runtime.ReadMemStats(&after)
	if err != nil || !fired {
		t.Errorf("TriggerFired = %v, %v, want fired", fired, err)
	}
	if spent := after.TotalAlloc - before.TotalAlloc; spent > 32<<20 {
		t.Errorf("the trigger's output allocated %d MiB", spent>>20)
	}
}
