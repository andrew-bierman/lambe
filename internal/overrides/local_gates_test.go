package overrides

import (
	"testing"

	"github.com/andrew-bierman/lambe/internal/symphony"
)

// A WORKFLOW.local.md that sets gates.dir or gates.checks replaces the base
// gate source, as it does in every other override layer; it must not combine
// with the base's other source into a mapping that sets both.
func TestLocalWorkflowGateSourceReplacesBase(t *testing.T) {
	t.Parallel()
	const check = "gates:\n  checks:\n    - {name: quick, type: shell, command: go vet ./...}\n"
	for name, tc := range map[string]struct {
		base, local string
		wantDir     bool
		wantTimeout bool
	}{
		"local checks replace base dir": {
			base:  "---\ngates:\n  dir: formulas\n---\nbody\n",
			local: "---\n" + check + "---\n",
		},
		"local dir replaces base checks": {
			base:    "---\n" + check + "---\nbody\n",
			local:   "---\ngates:\n  dir: other\n---\n",
			wantDir: true,
		},
		"base timeout survives a replaced source": {
			base:        "---\ngates:\n  dir: formulas\n  check_timeout: 5m\n---\nbody\n",
			local:       "---\n" + check + "---\n",
			wantTimeout: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			merged, err := symphony.MergeLocalWorkflow([]byte(tc.base), []byte(tc.local))
			if err != nil {
				t.Fatal(err)
			}
			wf, err := symphony.ParseWorkflow(merged, nil)
			if err != nil {
				t.Fatal(err)
			}
			s, err := FromWorkflow(wf, t.TempDir())
			if err != nil {
				t.Fatalf("merged workflow rejected: %v", err)
			}
			if got := s.GateDir != nil; got != tc.wantDir {
				t.Errorf("gate dir set = %v, want %v", got, tc.wantDir)
			}
			if got := s.GateChecks != nil; got == tc.wantDir {
				t.Errorf("gate checks set = %v, want %v", got, !tc.wantDir)
			}
			if got := s.GateCheckTimeout != nil; got != tc.wantTimeout {
				t.Errorf("gate check_timeout set = %v, want %v", got, tc.wantTimeout)
			}
		})
	}
}
