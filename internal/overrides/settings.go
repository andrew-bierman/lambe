// Package overrides layers sparse run settings over WORKFLOW.md: the
// operator's overrides.yaml, a repository's .lambe.local.yaml, and `lambe run`
// flags. Each source decodes to the same Settings schema, and Layers merges
// the ones that apply to a run in precedence order.
package overrides

import (
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

// Settings is one sparse set of run settings. A nil field is not set and
// inherits from the layer below.
type Settings struct {
	Harness *string
	Model   *string
	// Fallback is the ordered failover list; an empty list disables failover.
	Fallback *[]symphony.HarnessChoice
	MaxTurns *int
	// MaxRetryBackoff caps the failure backoff.
	MaxRetryBackoff *time.Duration
	// Hooks merges per hook; an empty command disables an inherited hook.
	Hooks       map[symphony.HookName]string
	HookTimeout *time.Duration
	// GateDir and GateChecks both replace the completion gates; the layer
	// that sets either one decides which is used.
	GateDir          *string
	GateChecks       []gate.Spec
	GateCheckTimeout *time.Duration
	// Env merges per variable.
	Env            map[string]string
	SilenceTimeout *time.Duration
	TurnTimeout    *time.Duration
	ProbeWindow    *time.Duration
	AttemptCap     *int
}

// decoder reads one settings mapping. Relative paths resolve against dir.
type decoder struct {
	dir string
	env symphony.EnvLookup
	// expanded says string values already had $VAR references resolved.
	expanded bool
}

type fields = map[string]any

// settingKeys lists the keys of a settings mapping, for error messages.
var settingKeys = []string{"harness", "model", "fallback_harness", "max_turns", "agent", "hooks", "gates", "env", "supervisor"}

// sectionKeys are the settings that hold a mapping of their own.
var sectionKeys = []string{"agent", "hooks", "gates", "env", "supervisor"}

func (d decoder) settings(at string, raw fields) (*Settings, error) {
	s := &Settings{}
	for _, key := range slices.Sorted(maps.Keys(raw)) {
		value, where := raw[key], join(at, key)
		if value == nil && slices.Contains(sectionKeys, key) {
			continue // a section with every entry commented out sets nothing
		}
		var err error
		switch key {
		case "harness":
			s.Harness, err = nonEmpty(where, value)
		case "model":
			s.Model, err = nonEmpty(where, value)
		case "fallback_harness":
			s.Fallback, err = fallback(where, value)
		case "max_turns":
			// agent.max_turns is the preferred spelling and wins, as in WORKFLOW.md.
			var turns *int
			if turns, err = positiveInt(where, value); err == nil && s.MaxTurns == nil {
				s.MaxTurns = turns
			}
		case "agent":
			err = each(where, value, func(key, where string, value any) (err error) {
				switch key {
				case "max_turns":
					s.MaxTurns, err = positiveInt(where, value)
				case "max_retry_backoff_ms":
					s.MaxRetryBackoff, err = milliseconds(where, value)
				default:
					err = unknown(where, "max_turns", "max_retry_backoff_ms")
				}
				return err
			})
		case "hooks":
			err = d.hooks(s, where, value)
		case "gates":
			err = d.gates(s, where, value)
		case "env":
			err = d.environment(s, where, value)
		case "supervisor":
			err = each(where, value, func(key, where string, value any) (err error) {
				switch key {
				case "silence_timeout":
					s.SilenceTimeout, err = duration(where, value)
				case "turn_timeout":
					s.TurnTimeout, err = duration(where, value)
				case "probe_window":
					s.ProbeWindow, err = duration(where, value)
				case "attempt_cap":
					s.AttemptCap, err = positiveInt(where, value)
					if err == nil && *s.AttemptCap > 100 {
						err = fmt.Errorf("%s must be <= 100, got %d", where, *s.AttemptCap)
					}
				default:
					err = unknown(where, "silence_timeout", "turn_timeout", "probe_window", "attempt_cap")
				}
				return err
			})
		default:
			err = unknown(where, settingKeys...)
		}
		if err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (d decoder) hooks(s *Settings, at string, value any) error {
	names := []string{string(symphony.HookAfterCreate), string(symphony.HookBeforeRun), string(symphony.HookAfterRun), string(symphony.HookBeforeRemove)}
	return each(at, value, func(key, where string, value any) (err error) {
		if key == "timeout_ms" {
			s.HookTimeout, err = milliseconds(where, value)
			return err
		}
		if !slices.Contains(names, key) {
			return unknown(where, append(names, "timeout_ms")...)
		}
		command, ok := value.(string)
		if !ok {
			return fmt.Errorf("%s must be a string; use \"\" to disable an inherited hook", where)
		}
		if s.Hooks == nil {
			s.Hooks = map[symphony.HookName]string{}
		}
		s.Hooks[symphony.HookName(key)] = command
		return nil
	})
}

func (d decoder) gates(s *Settings, at string, value any) error {
	err := each(at, value, func(key, where string, value any) (err error) {
		switch key {
		case "dir":
			if s.GateDir, err = nonEmpty(where, value); err == nil {
				*s.GateDir, err = resolvePath(d.dir, *s.GateDir)
			}
		case "check_timeout":
			s.GateCheckTimeout, err = duration(where, value)
		case "checks":
			s.GateChecks, err = gateChecks(where, value)
		default:
			err = unknown(where, "dir", "check_timeout", "checks")
		}
		return err
	})
	if err == nil && s.GateDir != nil && s.GateChecks != nil {
		err = fmt.Errorf("%s: set dir or checks, not both", at)
	}
	return err
}

func gateChecks(at string, value any) ([]gate.Spec, error) {
	items, ok := value.([]any)
	if !ok || len(items) == 0 {
		// Without a gate no completion can be verified, so gates can be
		// replaced but never removed.
		return nil, fmt.Errorf("%s must be a non-empty list of gates", at)
	}
	specs := make([]gate.Spec, 0, len(items))
	common := []string{"name", "type", "command", "ref", "pr"}
	valid := append(slices.Clone(common), gate.ReviewKeys()...)
	for i, item := range items {
		where := fmt.Sprintf("%s[%d]", at, i)
		text := map[string]string{}
		review := map[string]any{}
		err := each(where, item, func(key, where string, value any) error {
			if gate.IsReviewKey(key) {
				review[key] = value
				return nil
			}
			if !slices.Contains(common, key) {
				return unknown(where, valid...)
			}
			s, err := scalar(where, value)
			text[key] = s
			return err
		})
		if err != nil {
			return nil, err
		}
		if text["type"] == "" {
			return nil, fmt.Errorf("%s.type is required", where)
		}
		kind, err := gate.ParseKind(text["type"])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", where, err)
		}
		var cfg gate.Config
		if kind == gate.KindReview {
			cfg, err = gate.ParseReviewGate(review)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", where, err)
			}
			cfg.Command = text["command"]
		} else {
			if len(review) > 0 {
				return nil, fmt.Errorf("%s: review fields are only valid for type review", where)
			}
			cfg = gate.Config{Kind: kind, Command: text["command"], Ref: text["ref"], PR: text["pr"]}
		}
		spec := gate.Spec{Name: text["name"], Config: cfg}
		if spec.Name == "" {
			spec.Name = "check-" + strconv.Itoa(i+1)
		}
		if err := spec.Config.Validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", where, err)
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (d decoder) environment(s *Settings, at string, value any) error {
	s.Env = map[string]string{}
	return each(at, value, func(key, where string, value any) error {
		if !envName.MatchString(key) {
			return fmt.Errorf("%s: %q is not an environment variable name", at, key)
		}
		text, err := scalar(where, value)
		if err != nil {
			return err
		}
		if !d.expanded {
			if text, err = symphony.ExpandEnv(text, d.env); err != nil {
				return fmt.Errorf("%s: %w", where, err)
			}
		}
		if strings.ContainsRune(text, 0) {
			return fmt.Errorf("%s must not contain NUL", where)
		}
		s.Env[key] = text
		return nil
	})
}

// fallback accepts a list of names or {harness, model} mappings, or one
// string such as "agy -> claude -> pi".
func fallback(at string, value any) (*[]symphony.HarnessChoice, error) {
	choices := []symphony.HarnessChoice{}
	if text, ok := value.(string); ok {
		if strings.TrimSpace(text) == "" {
			return &choices, nil
		}
		for _, name := range strings.Split(strings.NewReplacer("->", ",", "→", ",").Replace(text), ",") {
			if name = strings.TrimSpace(name); name == "" {
				return nil, fmt.Errorf("%s: empty harness name in %q", at, text)
			}
			choices = append(choices, symphony.HarnessChoice{Name: name})
		}
		return &choices, nil
	}
	items, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("%s must be a list of harnesses or a string such as \"agy -> claude -> pi\"", at)
	}
	for i, item := range items {
		where := fmt.Sprintf("%s[%d]", at, i)
		var name, model *string
		var err error
		if _, ok := item.(string); ok {
			name, err = nonEmpty(where, item)
		} else {
			err = each(where, item, func(key, where string, value any) (err error) {
				switch key {
				case "harness":
					name, err = nonEmpty(where, value)
				case "model":
					model, err = nonEmpty(where, value)
				default:
					err = unknown(where, "harness", "model")
				}
				return err
			})
		}
		if err != nil {
			return nil, err
		}
		if name == nil {
			return nil, fmt.Errorf("%s.harness is required", where)
		}
		choice := symphony.HarnessChoice{Name: *name}
		if model != nil {
			choice.Model = *model
		}
		choices = append(choices, choice)
	}
	return &choices, nil
}

func join(at, key string) string {
	if at == "" {
		return key
	}
	return at + "." + key
}

func unknown(at string, valid ...string) error {
	return fmt.Errorf("unknown key %q (valid here: %s)", at, strings.Join(valid, ", "))
}

// each visits a mapping's entries in key order.
func each(at string, value any, visit func(key, where string, value any) error) error {
	m, ok := value.(fields)
	if !ok {
		return fmt.Errorf("%s must be a mapping", at)
	}
	for _, key := range slices.Sorted(maps.Keys(m)) {
		if err := visit(key, join(at, key), m[key]); err != nil {
			return err
		}
	}
	return nil
}

func scalar(at string, value any) (string, error) {
	switch value.(type) {
	case string, bool, int, int64, uint64, float64:
		return fmt.Sprint(value), nil
	default:
		return "", fmt.Errorf("%s must be a string", at)
	}
}

func nonEmpty(at string, value any) (*string, error) {
	s, ok := value.(string)
	if s = strings.TrimSpace(s); !ok || s == "" {
		return nil, fmt.Errorf("%s must be a non-empty string", at)
	}
	return &s, nil
}

func positiveInt(at string, value any) (*int, error) {
	text, err := scalar(at, value)
	n, convErr := strconv.Atoi(text)
	if err != nil || convErr != nil || n < 1 {
		return nil, fmt.Errorf("%s must be a positive integer, got %v", at, value)
	}
	return &n, nil
}

func milliseconds(at string, value any) (*time.Duration, error) {
	n, err := positiveInt(at, value)
	if err != nil {
		return nil, err
	}
	d := time.Duration(*n) * time.Millisecond
	if d/time.Millisecond != time.Duration(*n) {
		return nil, fmt.Errorf("%s is too large, got %d", at, *n)
	}
	return &d, nil
}

func duration(at string, value any) (*time.Duration, error) {
	text, ok := value.(string)
	d, err := time.ParseDuration(text)
	if !ok || err != nil || d <= 0 {
		return nil, fmt.Errorf("%s must be a positive duration such as 30m, got %v", at, value)
	}
	return &d, nil
}

func resolvePath(dir, path string) (string, error) {
	path, err := expandHome(path)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	return filepath.Abs(path)
}
