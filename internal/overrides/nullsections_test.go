package overrides

import (
	"reflect"
	"strings"
	"testing"
)

// A section whose entries are all commented out parses as null. At the top
// level that already sets nothing; it must do the same one level down, or
// commenting out the last entry of a hooks or env block turns the whole file
// invalid.
func TestNullNestedSectionsSetNothing(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{
		"hooks":              "global:\n  hooks:\n    # after_run: make\n",
		"env":                "global:\n  env:\n    # A: b\n",
		"gates":              "global:\n  gates:\n",
		"agent":              "global:\n  agent:\n",
		"supervisor":         "global:\n  supervisor:\n",
		"project body":       "projects:\n  app:\n    # harness: pi\n",
		"store body":         "stores:\n  main:\n",
		"role body":          "roles:\n  review:\n",
		"project role body":  "projects:\n  app:\n    roles:\n      review:\n",
		"hooks in a project": "projects:\n  app:\n    hooks:\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, err := ParseFile([]byte(content), "/cfg", testEnv)
			if err != nil {
				t.Fatalf("commented-out section rejected: %v", err)
			}
			if f.Global != nil && !reflect.DeepEqual(f.Global, &Settings{}) {
				t.Errorf("global = %+v, want no settings", f.Global)
			}
		})
	}

	s, err := ParseLocal([]byte("hooks:\n  # after_run: make\nenv:\nmax_turns: 3\n"), "/repo", testEnv)
	if err != nil {
		t.Fatalf("local file with empty sections: %v", err)
	}
	if s.Settings.MaxTurns == nil || *s.Settings.MaxTurns != 3 || s.Settings.Hooks != nil || s.Settings.Env != nil {
		t.Errorf("local settings = %+v, want only max_turns 3", s.Settings)
	}
}

// Scalars stay strict: null is not a way to say "inherit" for a value.
func TestNullScalarsStillRejected(t *testing.T) {
	t.Parallel()
	for _, content := range []string{"global: {harness: null}", "global: {max_turns: null}", "global: {hooks: {before_run: null}}"} {
		if _, err := ParseFile([]byte(content), "/cfg", testEnv); err == nil || strings.Contains(err.Error(), "must be a mapping") {
			t.Errorf("%s: error %v, want a scalar error", content, err)
		}
	}
}
