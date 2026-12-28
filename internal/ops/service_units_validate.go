package ops

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// ValidateService validates content as the canonical user unit for host.
func ValidateService(host, content string) error {
	profile, err := LookupHostProfile(host)
	if err != nil {
		return err
	}
	if strings.TrimSpace(content) == "" {
		return fmt.Errorf("%s unit is empty", profile.Manager)
	}
	switch profile.Manager {
	case ManagerSystemd:
		return validateSystemdService(profile, content)
	case ManagerLaunchd:
		return validateLaunchdService(profile, content)
	default:
		return fmt.Errorf("unsupported service manager %q", profile.Manager)
	}
}

type systemdUnit struct {
	sections map[string]map[string][]string
}

func parseSystemdUnit(content string) (*systemdUnit, error) {
	unit := &systemdUnit{sections: make(map[string]map[string][]string)}
	section := ""
	for i, raw := range strings.Split(content, "\n") {
		lineNo := i + 1
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") {
			if !strings.HasSuffix(trimmed, "]") {
				return nil, fmt.Errorf("line %d: malformed section header %q", lineNo, trimmed)
			}
			section = strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			if section == "" {
				return nil, fmt.Errorf("line %d: empty section name", lineNo)
			}
			if _, ok := unit.sections[section]; !ok {
				unit.sections[section] = make(map[string][]string)
			}
			continue
		}
		if section == "" {
			return nil, fmt.Errorf("line %d: directive outside a section", lineNo)
		}
		if raw != trimmed && (strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\t")) {
			return nil, fmt.Errorf("line %d: continuation lines are not canonical", lineNo)
		}
		key, value, ok := strings.Cut(trimmed, "=")
		if !ok {
			return nil, fmt.Errorf("line %d: directive missing '=': %q", lineNo, trimmed)
		}
		key = strings.TrimSpace(key)
		if key == "" {
			return nil, fmt.Errorf("line %d: empty directive name", lineNo)
		}
		if err := validateSystemdPercent(key+"="+strings.TrimSpace(value), lineNo); err != nil {
			return nil, err
		}
		unit.sections[section][key] = append(unit.sections[section][key], strings.TrimSpace(value))
	}
	return unit, nil
}

func validateSystemdPercent(value string, lineNo int) error {
	for i := 0; i < len(value); i++ {
		if value[i] != '%' {
			continue
		}
		if i+1 >= len(value) {
			return fmt.Errorf("line %d: trailing %% in %q", lineNo, value)
		}
		next := value[i+1]
		if next != '%' && next != 'h' {
			return fmt.Errorf("line %d: unescaped systemd specifier %%%c (double %% for a literal percent)", lineNo, next)
		}
		i++
	}
	return nil
}

func validateSystemdService(profile HostServiceProfile, content string) error {
	unit, err := parseSystemdUnit(content)
	if err != nil {
		return err
	}
	for _, section := range []string{"Unit", "Service", "Install"} {
		if _, ok := unit.sections[section]; !ok {
			return fmt.Errorf("missing [%s] section", section)
		}
	}
	requireOne := func(section, key, want string) error {
		values := unit.sections[section][key]
		if len(values) != 1 {
			return fmt.Errorf("[%s] %s must appear once, got %d", section, key, len(values))
		}
		if values[0] != want {
			return fmt.Errorf("[%s] %s = %q, want %q", section, key, values[0], want)
		}
		return nil
	}
	checks := []struct{ section, key, want string }{
		{"Unit", "Description", "lambe supervisor daemon (" + profile.Host + ")"},
		{"Unit", "After", "network-online.target"},
		{"Service", "Type", "simple"},
		{"Service", "Nice", "10"},
		{"Service", "Restart", "on-failure"},
		{"Service", "RestartSec", "5"},
		{"Service", "TimeoutStopSec", "45"},
		{"Service", "SuccessExitStatus", "3"},
		{"Install", "WantedBy", "default.target"},
	}
	for _, c := range checks {
		if err := requireOne(c.section, c.key, c.want); err != nil {
			return err
		}
	}
	pre := unit.sections["Service"]["ExecStartPre"]
	if len(pre) != 1 || !strings.Contains(pre[0], "/usr/bin/mkdir -p") || !strings.Contains(pre[0], "%h/.cache/lambe/tmp") {
		return errors.New("[Service] ExecStartPre must create %h/.cache/lambe/tmp with /usr/bin/mkdir -p")
	}
	execStarts := unit.sections["Service"]["ExecStart"]
	if len(execStarts) != 1 {
		return fmt.Errorf("[Service] ExecStart must appear once, got %d", len(execStarts))
	}
	args, err := splitSystemdExecArgs(execStarts[0])
	if err != nil {
		return fmt.Errorf("[Service] ExecStart: %w", err)
	}
	if len(args) != 4 || args[1] != "run" || (args[2] != "--config" && args[2] != "-config") || args[0] == "" || args[3] == "" {
		return fmt.Errorf("[Service] ExecStart must be: BINARY run --config CONFIG")
	}
	env, err := parseSystemdEnvironment(unit.sections["Service"]["Environment"])
	if err != nil {
		return err
	}
	requiredEnv := map[string]string{
		"TMPDIR":                "%h/.cache/lambe/tmp",
		"LAMBE_STATEAPI_ENABLE": "true",
		"LAMBE_MACHINE":         profile.Machine,
	}
	for key, want := range requiredEnv {
		if got := env[key]; got != want {
			return fmt.Errorf("environment variable %s = %q, want %q", key, got, want)
		}
	}
	pathEnv := env["PATH"]
	if !strings.Contains(":"+pathEnv+":", ":%h/.local/bin:") {
		return errors.New("environment PATH must include %h/.local/bin")
	}
	if !strings.Contains(":"+pathEnv+":", ":%h/.local/share/mise/shims:") {
		return errors.New("environment PATH must include %h/.local/share/mise/shims")
	}
	if _, held := env["GC_MAC_XCODE_LOCK"]; held {
		return errors.New("systemd unit must not hold GC_MAC_XCODE_LOCK")
	}
	return nil
}

func parseSystemdEnvironment(lines []string) (map[string]string, error) {
	env := make(map[string]string)
	for _, raw := range lines {
		value, err := unquoteSystemdEnv(raw)
		if err != nil {
			return nil, err
		}
		key, val, ok := strings.Cut(value, "=")
		if !ok || key == "" {
			return nil, fmt.Errorf("malformed Environment entry %q", raw)
		}
		if _, dup := env[key]; dup {
			return nil, fmt.Errorf("duplicate Environment key %q", key)
		}
		env[key] = val
	}
	return env, nil
}

func unquoteSystemdEnv(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("empty Environment entry")
	}
	if raw[0] == '"' {
		if len(raw) < 2 || raw[len(raw)-1] != '"' {
			return "", fmt.Errorf("unterminated Environment quote in %q", raw)
		}
		inner := raw[1 : len(raw)-1]
		if strings.ContainsAny(inner, "\"\\") {
			return "", fmt.Errorf("unsupported quote or backslash in Environment %q", raw)
		}
		return inner, nil
	}
	if strings.ContainsAny(raw, " \t\"") {
		return "", fmt.Errorf("environment value with whitespace must be quoted: %q", raw)
	}
	return raw, nil
}

func splitSystemdExecArgs(line string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inQuote := false
	started := false
	for _, r := range line {
		switch r {
		case '"':
			if inQuote {
				inQuote = false
			} else {
				inQuote = true
				started = true
			}
		case ' ', '\t':
			if inQuote {
				cur.WriteRune(r)
				continue
			}
			if started {
				args = append(args, cur.String())
				cur.Reset()
				started = false
			}
		default:
			cur.WriteRune(r)
			started = true
		}
	}
	if inQuote {
		return nil, errors.New("unterminated quote")
	}
	if started {
		args = append(args, cur.String())
	}
	return args, nil
}

func validateLaunchdService(profile HostServiceProfile, content string) error {
	root, err := parsePlist(content)
	if err != nil {
		return fmt.Errorf("plist: %w", err)
	}
	dict, ok := root.asDict()
	if !ok {
		return errors.New("plist root must be a dict")
	}
	requireString := func(key, want string) error {
		value, ok := dict[key]
		if !ok {
			return fmt.Errorf("missing key %s", key)
		}
		got, ok := value.asString()
		if !ok {
			return fmt.Errorf("%s must be a string", key)
		}
		if want != "" && got != want {
			return fmt.Errorf("%s = %q, want %q", key, got, want)
		}
		return nil
	}
	requireInt := func(key string, want int64) error {
		value, ok := dict[key]
		if !ok {
			return fmt.Errorf("missing key %s", key)
		}
		got, ok := value.asInt()
		if !ok {
			return fmt.Errorf("%s must be an integer", key)
		}
		if got != want {
			return fmt.Errorf("%s = %d, want %d", key, got, want)
		}
		return nil
	}
	requireBool := func(key string, want bool) error {
		value, ok := dict[key]
		if !ok {
			return fmt.Errorf("missing key %s", key)
		}
		got, ok := value.asBool()
		if !ok {
			return fmt.Errorf("%s must be a boolean", key)
		}
		if got != want {
			return fmt.Errorf("%s = %t, want %t", key, got, want)
		}
		return nil
	}
	if err := requireString("Label", profile.UnitName); err != nil {
		return err
	}
	if err := requireBool("RunAtLoad", true); err != nil {
		return err
	}
	if err := requireBool("KeepAlive", true); err != nil {
		return err
	}
	if err := requireBool("LowPriorityIO", true); err != nil {
		return err
	}
	for key, want := range map[string]int64{"Nice": 10, "ThrottleInterval": 10, "ExitTimeOut": 45} {
		if err := requireInt(key, want); err != nil {
			return err
		}
	}
	if err := requireString("ProcessType", "Background"); err != nil {
		return err
	}

	argsValue, ok := dict["ProgramArguments"]
	if !ok {
		return errors.New("missing key ProgramArguments")
	}
	args, ok := argsValue.asStringArray()
	if !ok || len(args) != 4 {
		return errors.New("key ProgramArguments must be an array of four strings")
	}
	for _, arg := range args {
		if strings.Contains(arg, "gh-runner-slot-lock.sh") || strings.Contains(arg, "mac-xcode") {
			return errors.New("key ProgramArguments must not wrap the daemon in the runner/xcode slot lock")
		}
	}
	if args[0] == "" || args[1] != "run" || (args[2] != "--config" && args[2] != "-config") || args[3] == "" {
		return errors.New("key ProgramArguments must be: BINARY run --config CONFIG")
	}

	envValue, ok := dict["EnvironmentVariables"]
	if !ok {
		return errors.New("missing key EnvironmentVariables")
	}
	env, ok := envValue.asStringDict()
	if !ok {
		return errors.New("key EnvironmentVariables must be a dict of strings")
	}
	for key, value := range env {
		if err := checkNoControl("EnvironmentVariables "+key, value); err != nil {
			return err
		}
	}
	home := env["HOME"]
	if home == "" || !filepath.IsAbs(home) {
		return errors.New("environment variable HOME must be an absolute path")
	}
	home = filepath.Clean(home)
	wantTmp := filepath.Join(home, ".cache", "lambe", "tmp")
	if env["TMPDIR"] != wantTmp {
		return fmt.Errorf("environment variable TMPDIR = %q, want %q", env["TMPDIR"], wantTmp)
	}
	if env["LAMBE_STATEAPI_ENABLE"] != "true" {
		return fmt.Errorf("environment variable LAMBE_STATEAPI_ENABLE = %q, want \"true\"", env["LAMBE_STATEAPI_ENABLE"])
	}
	if env["LAMBE_MACHINE"] != profile.Machine {
		return fmt.Errorf("environment variable LAMBE_MACHINE = %q, want %q", env["LAMBE_MACHINE"], profile.Machine)
	}
	if _, held := env["GC_MAC_XCODE_LOCK"]; held {
		return errors.New("environment variables must not set GC_MAC_XCODE_LOCK for the long-lived daemon")
	}
	if err := validateLaunchdPath(env["PATH"], home); err != nil {
		return err
	}
	for _, key := range []string{"StandardOutPath", "StandardErrorPath"} {
		if err := requireString(key, ""); err != nil {
			return err
		}
		value, _ := dict[key].asString()
		if !filepath.IsAbs(value) {
			return fmt.Errorf("%s must be an absolute path", key)
		}
		if strings.HasPrefix(filepath.Clean(value), "/Volumes/") {
			return fmt.Errorf("%s must stay on the boot volume, not /Volumes", key)
		}
		wantDir := filepath.Join(home, "Library", "Logs", "lambe")
		if filepath.Dir(filepath.Clean(value)) != wantDir {
			return fmt.Errorf("%s = %q, want a file under %q", key, value, wantDir)
		}
	}
	return nil
}

func validateLaunchdPath(pathEnv, home string) error {
	seen := make(map[string]bool)
	for _, part := range strings.Split(pathEnv, ":") {
		if part != "" {
			seen[filepath.Clean(part)] = true
		}
	}
	required := []string{
		filepath.Join(home, "Code", "gascity-config", "runtime", "mac-tools", "bin"),
		filepath.Join(home, ".local", "bin"),
		filepath.Join(home, ".local", "share", "mise", "shims"),
		"/opt/homebrew/bin",
		"/usr/bin",
	}
	for _, want := range required {
		if !seen[want] {
			return fmt.Errorf("environment PATH must include %s", want)
		}
	}
	return nil
}
