package acp_test

import (
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/harness/acp"
)

// TestUpdateBurstKeepsTheConnection pins that an agent may send updates faster
// than they are handled, in a turn or while replaying a long history on
// session/load. The SDK drops the connection when 1024 of them are waiting.
func TestUpdateBurstKeepsTheConnection(t *testing.T) {
	for _, tt := range []struct {
		behavior, session, want string
	}{
		{"burst", "", strings.Repeat("x", 20000)},
		{"resume-burst", "saved", "work finished"},
	} {
		t.Run(tt.behavior, func(t *testing.T) {
			drv, events := newDriver(t, tt.behavior, func(o *acp.Options) {
				o.SessionID, o.CallTimeout, o.SilenceAfter = tt.session, 60*time.Second, 60*time.Second
			})
			out, err := drv.Run(t.Context(), "go")
			if err != nil || out.Kind != harness.OutcomeSettled {
				t.Fatalf("outcome = %+v, %v, want settled", out, err)
			}
			got := waitEvent(t, events, 30*time.Second, func(e harness.Event) bool {
				_, ok := e.(harness.MessageCompletedEvent)
				return ok
			}).(harness.MessageCompletedEvent).Text
			if got != tt.want {
				t.Fatalf("message has %d bytes, want %d", len(got), len(tt.want))
			}
		})
	}
}
