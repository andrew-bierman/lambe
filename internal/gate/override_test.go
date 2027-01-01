package gate

import (
	"context"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/symphony"
)

func TestRequestCheckTimeoutOverridesTheRunner(t *testing.T) {
	t.Parallel()
	var left time.Duration
	r := &Runner{CheckTimeout: time.Hour, Exec: func(ctx context.Context, _ string, _ ...string) (string, error) {
		deadline, _ := ctx.Deadline()
		left = time.Until(deadline)
		return "", nil
	}}
	for _, tc := range []struct{ request, atMost, atLeast time.Duration }{
		{0, time.Hour, 50 * time.Minute},
		{time.Minute, time.Minute, 30 * time.Second},
	} {
		if _, _, _, _, err := r.evaluateSpec(t.Context(), Spec{Config: Config{Kind: KindShell, Command: "true"}}, symphony.GateRequest{CheckTimeout: tc.request}); err != nil {
			t.Fatal(err)
		}
		if left > tc.atMost || left < tc.atLeast {
			t.Errorf("request timeout %s left %s", tc.request, left)
		}
	}
}
