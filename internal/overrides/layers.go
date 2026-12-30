package overrides

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/andrew-bierman/lambe/internal/symphony"
)

// File is a parsed overrides.yaml.
type File struct {
	Global   *Settings
	Projects map[string]*Scope
	Stores   map[string]*Scope
	Roles    map[string]*Settings
}

// Scope is the settings of one project or store, or of a whole
// .lambe.local.yaml, with optional settings per role inside it.
type Scope struct {
	Settings *Settings
	Roles    map[string]*Settings
}

// Target identifies what a run belongs to.
type Target struct {
	// Store is the tracker's configured name.
	Store string
	// Dir is the store's directory. A project is matched by this path or by
	// its last element.
	Dir string
	// Role is the named workflow that routed the task; empty without one.
	Role string
}

// Layer is one named source of settings.
type Layer struct {
	Name     string
	Settings *Settings
}

// Layers is an immutable snapshot of every override source.
type Layers struct {
	// Flags holds the `lambe run` override flags.
	Flags *Settings
	User  *File
	Local *Scope
}

// Stack returns the layers that apply to target, lowest precedence first.
// base holds the layers below every override: configuration and WORKFLOW.md.
func (l Layers) Stack(target Target, base ...Layer) []Layer {
	var out []Layer
	if len(base) > 0 {
		out = make([]Layer, len(base), len(base)+8)
		copy(out, base)
	}
	add := func(name string, s *Settings) {
		if s != nil {
			if out == nil {
				out = make([]Layer, 0, 8)
			}
			out = append(out, Layer{name, s})
		}
	}
	scope := func(name string, s *Scope, roles bool) {
		switch {
		case s == nil:
		case !roles:
			add(name, s.Settings)
		case target.Role != "":
			if rs := s.Roles[target.Role]; rs != nil {
				add(name+" roles."+target.Role, rs)
			}
		}
	}
	scope(LocalFileName, l.Local, false)
	scope(LocalFileName, l.Local, true)
	if f := l.User; f != nil {
		projectKey, project := matchProject(f.Projects, target.Dir)
		var projectName string
		if project != nil {
			projectName = "overrides.yaml projects." + projectKey
		}
		store := f.Stores[target.Store]
		var storeName string
		if store != nil {
			storeName = "overrides.yaml stores." + target.Store
		}
		add("overrides.yaml global", f.Global)
		scope(projectName, project, false)
		scope(storeName, store, false)
		if target.Role != "" {
			if rs := f.Roles[target.Role]; rs != nil {
				add("overrides.yaml roles."+target.Role, rs)
			}
		}
		scope(projectName, project, true)
		scope(storeName, store, true)
	}
	add("flags", l.Flags)
	return out
}

// matchProject finds the section for dir; a full path beats a bare name.
func matchProject(projects map[string]*Scope, dir string) (string, *Scope) {
	if dir == "" || len(projects) == 0 {
		return "", nil
	}
	var pathKeys []string
	for key := range projects {
		if strings.ContainsRune(key, filepath.Separator) {
			pathKeys = append(pathKeys, key)
		}
	}
	abs, absErr := filepath.Abs(dir)
	if len(pathKeys) == 0 {
		// Fast path: no full-path project entries exist, so check the lexical
		// basename first without paying an EvalSymlinks syscall.
		if absErr == nil {
			if name := filepath.Base(abs); projects[name] != nil {
				return name, projects[name]
			}
		}
		resolved := evalCanonical(dir, abs, absErr)
		name := filepath.Base(resolved)
		return name, projects[name]
	}
	slices.Sort(pathKeys)
	resolved := evalCanonical(dir, abs, absErr)
	for _, key := range pathKeys {
		if path, err := expandHome(key); err == nil && canonical(path) == resolved {
			return key, projects[key]
		}
	}
	// The configured name comes first: behind a symlink the resolved path can
	// end in a name the operator never wrote.
	if absErr == nil {
		if name := filepath.Base(abs); projects[name] != nil {
			return name, projects[name]
		}
	}
	name := filepath.Base(resolved)
	return name, projects[name]
}

func evalCanonical(dir, abs string, absErr error) string {
	base := dir
	if absErr == nil {
		base = abs
	}
	if resolved, err := filepath.EvalSymlinks(base); err == nil {
		return resolved
	}
	return base
}

func canonical(path string) string {
	abs, err := filepath.Abs(path)
	return evalCanonical(path, abs, err)
}

// Merge folds layers, lowest precedence first, into one Settings and names
// the layer that supplied each field.
func Merge(layers []Layer) (Settings, map[string]string) {
	var m Settings
	from := map[string]string{}
	for _, layer := range layers {
		s, name := layer.Settings, layer.Name
		if s == nil {
			continue
		}
		if s.Harness != nil && (m.Harness == nil || *m.Harness != *s.Harness) {
			// A model name belongs to the harness it was chosen for.
			m.Model = nil
			delete(from, "model")
		}
		set(&m.Harness, s.Harness, from, "harness", name)
		set(&m.Model, s.Model, from, "model", name)
		set(&m.Fallback, s.Fallback, from, "fallback_harness", name)
		set(&m.MaxTurns, s.MaxTurns, from, "max_turns", name)
		set(&m.MaxRetryBackoff, s.MaxRetryBackoff, from, "agent.max_retry_backoff_ms", name)
		set(&m.HookTimeout, s.HookTimeout, from, "hooks.timeout_ms", name)
		set(&m.GateCheckTimeout, s.GateCheckTimeout, from, "gates.check_timeout", name)
		set(&m.SilenceTimeout, s.SilenceTimeout, from, "supervisor.silence_timeout", name)
		set(&m.TurnTimeout, s.TurnTimeout, from, "supervisor.turn_timeout", name)
		set(&m.ProbeWindow, s.ProbeWindow, from, "supervisor.probe_window", name)
		set(&m.AttemptCap, s.AttemptCap, from, "supervisor.attempt_cap", name)
		if s.GateDir != nil || s.GateChecks != nil {
			m.GateDir, m.GateChecks = s.GateDir, s.GateChecks
			from["gates"] = name
		}
		for hook, command := range s.Hooks {
			if m.Hooks == nil {
				m.Hooks = map[symphony.HookName]string{}
			}
			m.Hooks[hook] = command
			from["hooks."+string(hook)] = name
		}
		for key, value := range s.Env {
			if m.Env == nil {
				m.Env = map[string]string{}
			}
			m.Env[key] = value
			from["env."+key] = name
		}
	}
	return m, from
}

func set[T any](dst **T, src *T, from map[string]string, field, layer string) {
	if src != nil {
		*dst = src
		from[field] = layer
	}
}

// Chain returns the primary harness and its fallbacks in order. Repeats are
// dropped, and a fallback that names the primary harness without a model is
// the primary itself.
func (s Settings) Chain() []symphony.HarnessChoice {
	var primary symphony.HarnessChoice
	if s.Harness != nil {
		primary.Name = *s.Harness
	}
	if s.Model != nil {
		primary.Model = *s.Model
	}
	chain := []symphony.HarnessChoice{primary}
	if s.Fallback == nil {
		return chain
	}
	for _, choice := range *s.Fallback {
		if (choice.Name == primary.Name && choice.Model == "") || slices.Contains(chain, choice) {
			continue
		}
		chain = append(chain, choice)
	}
	return chain
}

// ParseFile parses overrides.yaml content; dir anchors its relative paths.
func ParseFile(content []byte, dir string, env symphony.EnvLookup) (*File, error) {
	raw, err := parseYAML(content)
	if err != nil {
		return nil, err
	}
	d := decoder{dir: dir, env: env}
	f := &File{}
	for _, key := range slices.Sorted(maps.Keys(raw)) {
		value := raw[key]
		if value == nil {
			continue // a section with every entry commented out
		}
		switch key {
		case "global":
			section, ok := value.(fields)
			if !ok {
				return nil, errors.New("global must be a mapping")
			}
			f.Global, err = d.settings(key, section)
		case "projects":
			f.Projects, err = d.scopes(key, value)
		case "stores":
			f.Stores, err = d.scopes(key, value)
		case "roles":
			f.Roles, err = d.roles(key, value)
		default:
			err = unknown(key, "global", "projects", "stores", "roles")
		}
		if err != nil {
			return nil, err
		}
	}
	return f, nil
}

// ParseLocal parses .lambe.local.yaml content: settings at the top level for
// the whole repository, and an optional roles mapping.
func ParseLocal(content []byte, dir string, env symphony.EnvLookup) (*Scope, error) {
	raw, err := parseYAML(content)
	if err != nil {
		return nil, err
	}
	return decoder{dir: dir, env: env}.scope("", raw)
}

// FromWorkflow decodes the settings Lambe adds to WORKFLOW.md front matter.
func FromWorkflow(wf *symphony.Workflow, dir string) (*Settings, error) {
	s, err := decoder{dir: dir, expanded: true}.settings("", wf.Extensions)
	if err != nil {
		return nil, fmt.Errorf("WORKFLOW.md: %w", err)
	}
	return s, nil
}

// FromStage decodes the gates mapping of one workflow stage, which has the same
// schema as the top-level gates. The result sets only gate settings, and either
// GateDir or GateChecks; it is empty for a stage without gates.
func FromStage(stage symphony.Stage, dir string) (*Settings, error) {
	s := &Settings{}
	if len(stage.Gates) == 0 {
		return s, nil
	}
	if err := (decoder{dir: dir, expanded: true}).gates(s, "gates", stage.Gates); err != nil {
		return nil, err
	}
	if s.GateDir == nil && s.GateChecks == nil {
		return nil, errors.New("gates needs dir or checks")
	}
	return s, nil
}

// FromFlags decodes KEY=VALUE pairs whose keys are dotted settings paths,
// such as "harness=claude" or "supervisor.turn_timeout=2h". A value that
// starts with [ or { is YAML; anything else is taken literally.
func FromFlags(pairs []string, dir string, env symphony.EnvLookup) (*Settings, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	root := fields{}
	for _, pair := range pairs {
		key, text, ok := strings.Cut(pair, "=")
		if !ok || key == "" {
			return nil, fmt.Errorf("override %q must be KEY=VALUE", pair)
		}
		var value any = text
		if strings.HasPrefix(text, "[") || strings.HasPrefix(text, "{") {
			parsed, err := parseYAML([]byte("value: " + text))
			if err != nil {
				return nil, fmt.Errorf("override %s: %w", key, err)
			}
			value = parsed["value"]
		}
		parts := strings.Split(key, ".")
		node := root
		for _, part := range parts[:len(parts)-1] {
			next, ok := node[part].(fields)
			if !ok {
				if _, taken := node[part]; taken {
					return nil, fmt.Errorf("override %s conflicts with an earlier override of %s", key, part)
				}
				next = fields{}
				node[part] = next
			}
			node = next
		}
		assign(node, parts[len(parts)-1], value)
	}
	s, err := decoder{dir: dir, env: env}.settings("", root)
	if err != nil {
		return nil, fmt.Errorf("override: %w", err)
	}
	return s, nil
}

// assign sets node[key]. A mapping merges into one that earlier flags built, so
// it replaces only the keys it names.
func assign(node fields, key string, value any) {
	section, isMapping := value.(fields)
	existing, merge := node[key].(fields)
	if !isMapping || !merge {
		node[key] = value
		return
	}
	for name, v := range section {
		assign(existing, name, v)
	}
}

func (d decoder) scopes(at string, value any) (map[string]*Scope, error) {
	out := map[string]*Scope{}
	err := each(at, value, func(key, where string, value any) error {
		section, ok := value.(fields)
		if value == nil {
			section, ok = fields{}, true // every entry commented out
		}
		if !ok {
			return fmt.Errorf("%s must be a mapping", where)
		}
		scope, err := d.scope(where, section)
		out[key] = scope
		return err
	})
	return out, err
}

func (d decoder) scope(at string, raw fields) (*Scope, error) {
	scope := &Scope{}
	own := maps.Clone(raw)
	if roles, ok := own["roles"]; ok {
		delete(own, "roles")
		if roles != nil {
			var err error
			if scope.Roles, err = d.roles(join(at, "roles"), roles); err != nil {
				return nil, err
			}
		}
	}
	var err error
	scope.Settings, err = d.settings(at, own)
	return scope, err
}

func (d decoder) roles(at string, value any) (map[string]*Settings, error) {
	out := map[string]*Settings{}
	err := each(at, value, func(key, where string, value any) error {
		section, ok := value.(fields)
		if value == nil {
			section, ok = fields{}, true // every entry commented out
		}
		if !ok {
			return fmt.Errorf("%s must be a mapping", where)
		}
		s, err := d.settings(where, section)
		out[key] = s
		return err
	})
	return out, err
}

func parseYAML(content []byte) (fields, error) {
	if len(content) > symphony.MaxWorkflowBytes {
		return nil, fmt.Errorf("file is larger than %d bytes", symphony.MaxWorkflowBytes)
	}
	var raw fields
	dec := yaml.NewDecoder(bytes.NewReader(content))
	if err := dec.Decode(&raw); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	// Settings after a second "---" would otherwise be dropped silently.
	for {
		var extra any
		switch err := dec.Decode(&extra); {
		case errors.Is(err, io.EOF):
			return raw, nil
		case err != nil:
			return nil, err
		case extra != nil:
			return nil, errors.New("file has more than one YAML document; merge them into one")
		}
	}
}

func expandHome(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, strings.TrimPrefix(path, "~")), nil
}
