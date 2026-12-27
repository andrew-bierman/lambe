// SPDX-License-Identifier: GPL-3.0-or-later

package config

import (
	"slices"
	"strings"
)

// DriverKind identifies the underlying protocol driver for a built-in harness.
type DriverKind string

// Built-in harness driver protocols.
const (
	DriverPi             DriverKind = "pi"
	DriverACP            DriverKind = "acp"
	DriverCodexAppServer DriverKind = "codex-app-server"
	DriverClaude         DriverKind = "claude"
	DriverAgy            DriverKind = "agy"
)

// HarnessPreset describes one built-in first-class harness.
type HarnessPreset struct {
	Name          string
	Driver        DriverKind
	Command       []string
	SupportsModel bool
	InstallHint   string
}

// builtinPresets is the single source of truth for first-class harnesses,
// ordered for help text and selection menus.
var builtinPresets = []HarnessPreset{
	{Name: "pi", Driver: DriverPi, Command: []string{"pi"}, SupportsModel: true, InstallHint: "npm install -g @earendil-works/pi-coding-agent"},
	{Name: "codex", Driver: DriverACP, Command: []string{"codex-acp"}, InstallHint: "npm install -g @agentclientprotocol/codex-acp"},
	{Name: "acp", Driver: DriverACP},
	{Name: "codex-app-server", Driver: DriverCodexAppServer, Command: []string{"codex", "app-server"}, SupportsModel: true, InstallHint: "npm install -g @openai/codex"},
	{Name: "claude", Driver: DriverClaude, Command: []string{"claude"}, SupportsModel: true, InstallHint: "curl -fsSL https://claude.ai/install.sh | bash"},
	{Name: "agy", Driver: DriverAgy, Command: []string{"agy"}, SupportsModel: true, InstallHint: "curl -fsSL https://antigravity.google/cli/install.sh | bash"},
	{Name: "opencode", Driver: DriverACP, Command: []string{"opencode", "acp"}, InstallHint: "npm install -g opencode-ai"},
	{Name: "grok", Driver: DriverACP, Command: []string{"grok", "--acp"}},
	{Name: "amp", Driver: DriverACP, Command: []string{"amp", "--acp"}},
	{Name: "kiro", Driver: DriverACP, Command: []string{"kiro-cli", "acp"}},
}

var presetIndex = func() map[string]HarnessPreset {
	m := make(map[string]HarnessPreset, len(builtinPresets))
	for _, p := range builtinPresets {
		m[p.Name] = p
	}
	return m
}()

// BuiltinPresets returns a copy of the built-in harness preset table.
func BuiltinPresets() []HarnessPreset {
	out := make([]HarnessPreset, len(builtinPresets))
	for i, p := range builtinPresets {
		p.Command = slices.Clone(p.Command)
		out[i] = p
	}
	return out
}

// BuiltinHarnessNames returns the ordered list of built-in harness names.
func BuiltinHarnessNames() []string {
	names := make([]string, len(builtinPresets))
	for i, p := range builtinPresets {
		names[i] = p.Name
	}
	return names
}

// LookupPreset returns the built-in preset for name, if any.
func LookupPreset(name string) (HarnessPreset, bool) {
	p, ok := presetIndex[name]
	if !ok {
		return HarnessPreset{}, false
	}
	p.Command = slices.Clone(p.Command)
	return p, true
}

// PresetCommand returns a copy of the default launch argv for a built-in harness.
func PresetCommand(name string) ([]string, bool) {
	p, ok := presetIndex[name]
	if !ok || len(p.Command) == 0 {
		return nil, false
	}
	return slices.Clone(p.Command), true
}

// PresetSupportsModel reports whether a built-in harness or driver accepts a
// model override directly.
func PresetSupportsModel(driver string) bool {
	p, ok := presetIndex[driver]
	return ok && p.SupportsModel
}

// formatHarnessList formats built-in harness names for error messages.
func formatHarnessList(conjunction string) string {
	names := BuiltinHarnessNames()
	if len(names) <= 1 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + ", " + conjunction + " " + names[len(names)-1]
}
