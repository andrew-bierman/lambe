package overrides

import (
	"testing"
	"time"
)

// A mapping given after a dotted key of the same section used to replace the
// section, so the earlier flag was ignored.
func TestFromFlagsMergesMappingsInAnyOrder(t *testing.T) {
	for _, pairs := range [][]string{
		{"supervisor.turn_timeout=2h", "supervisor={attempt_cap: 3}"},
		{"supervisor={attempt_cap: 3}", "supervisor.turn_timeout=2h"},
	} {
		s, err := FromFlags(pairs, "", nil)
		if err != nil {
			t.Fatalf("%q: %v", pairs, err)
		}
		if s.TurnTimeout == nil || *s.TurnTimeout != 2*time.Hour || s.AttemptCap == nil || *s.AttemptCap != 3 {
			t.Errorf("%q: turn timeout %v, attempt cap %v; want both flags applied", pairs, s.TurnTimeout, s.AttemptCap)
		}
	}
	s, err := FromFlags([]string{"env.A=1", "env={A: 2, B: 3}"}, "", nil)
	if err != nil || s.Env["A"] != "2" || s.Env["B"] != "3" {
		t.Errorf("env = %v (%v), want the later flag to win per key", s, err)
	}
}
