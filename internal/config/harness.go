package config

import (
	"fmt"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/knadh/koanf/v2"
)

// HarnessProfile configures one named instance of a supported agent protocol.
type HarnessProfile struct {
	Driver  string
	Command []string
	Env     []string
}

// Profile resolves a named profile or the corresponding built-in defaults.
func (c *Config) Profile(name string) HarnessProfile {
	if c != nil {
		if profile, ok := c.HarnessProfiles[name]; ok {
			return profile
		}
		if name == "acp" {
			return HarnessProfile{Driver: name, Command: c.ACP.Command}
		}
	}
	if name == "" {
		name = "pi"
	}
	return HarnessProfile{Driver: name}
}

// HasHarness reports whether name is a built-in harness or a named profile.
func (c *Config) HasHarness(name string) bool {
	_, named := c.HarnessProfiles[name]
	return named || validHarness(name)
}

func loadHarnessProfiles(k *koanf.Koanf, configFile string) (map[string]HarnessProfile, error) {
	raw := k.Get("harnesses")
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	profiles := k.Slices("harnesses")
	if !ok || len(items) != len(profiles) {
		return nil, fmt.Errorf("harnesses must be a YAML list of profile mappings")
	}
	out := make(map[string]HarnessProfile, len(profiles))
	for i, item := range profiles {
		name, nameOK := item.Get("name").(string)
		driver, driverOK := item.Get("driver").(string)
		if !nameOK || strings.TrimSpace(name) == "" || strings.ContainsFunc(name, unicode.IsSpace) ||
			strings.ContainsFunc(name, unicode.IsControl) || validHarness(name) {
			return nil, fmt.Errorf("harnesses[%d].name must be a non-empty name distinct from pi, codex, acp, codex-app-server, claude, and agy", i)
		}
		if _, exists := out[name]; exists {
			return nil, fmt.Errorf("duplicate harness profile %q", name)
		}
		if !driverOK || !validHarness(driver) {
			return nil, fmt.Errorf("harness %q: driver must be pi, codex, acp, codex-app-server, claude, or agy", name)
		}
		p := HarnessProfile{Driver: driver}
		if raw := item.Get("command"); raw != nil {
			var err error
			p.Command, err = commandArgs(fmt.Sprintf("harnesses[%d].command", i), raw, configFile)
			if err != nil {
				return nil, err
			}
		}
		if raw := item.Get("env"); raw != nil {
			entries, ok := raw.([]any)
			if !ok {
				return nil, fmt.Errorf("harness %q: env must be a YAML list of KEY=value strings", name)
			}
			for j, rawEntry := range entries {
				entry, ok := rawEntry.(string)
				key, _, assigned := strings.Cut(entry, "=")
				if !ok || !assigned || key == "" || strings.ContainsFunc(key, unicode.IsSpace) ||
					strings.ContainsFunc(key, unicode.IsControl) || strings.ContainsRune(entry, 0) {
					return nil, fmt.Errorf("harness %q: env[%d] must be a KEY=value string without NUL", name, j)
				}
				p.Env = append(p.Env, entry)
			}
		}
		out[name] = p
	}
	return out, nil
}

func commandArgs(key string, raw any, configFile string) ([]string, error) {
	items, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%s must be a YAML list of arguments", key)
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("%s must contain an executable", key)
	}
	argv := make([]string, 0, len(items))
	for i, item := range items {
		arg, ok := item.(string)
		if !ok || strings.ContainsRune(arg, 0) || (i == 0 && strings.TrimSpace(arg) == "") {
			return nil, fmt.Errorf("%s[%d] must be a string without NUL (executable must not be empty)", key, i)
		}
		argv = append(argv, arg)
	}
	if strings.ContainsRune(argv[0], filepath.Separator) && !filepath.IsAbs(argv[0]) {
		absolute, err := filepath.Abs(filepath.Join(filepath.Dir(configFile), argv[0]))
		if err != nil {
			return nil, err
		}
		argv[0] = absolute
	}
	return argv, nil
}
