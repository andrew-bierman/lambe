package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/harness/acp"
)

// initHarnessNames lists the choices in the order they are preferred.
func initHarnessNames() []string {
	names := acp.Agents()
	slices.Sort(names)
	return append(append([]string{"pi"}, names...), "codex-app-server", "claude", "agy")
}

// detectInitHarnesses returns the choices whose executable is on PATH.
func detectInitHarnesses() ([]string, error) {
	var detected []string
	for _, name := range initHarnessNames() {
		harness, opts := initHarnessChoice(name)
		argv, err := daemon.HarnessCommand(&config.Config{Harness: harness, ACP: opts})
		if err != nil {
			return nil, err
		}
		if _, err := exec.LookPath(argv[0]); err == nil {
			detected = append(detected, name)
		}
	}
	return detected, nil
}

func chooseInitHarness(detected []string, in *bufio.Reader, out io.Writer) (string, config.ACP, error) {
	names := initHarnessNames()
	fallback := "pi"
	if len(detected) == 0 {
		say(out, "No known agent executables found on PATH. Choose one, and init prints how to install it.\n")
	} else {
		say(out, "Detected agent harnesses: %s\n", strings.Join(detected, ", "))
		fallback = detected[0]
	}
	say(out, "Choose a harness (%s, or custom ACP via 'custom') [%s]: ", strings.Join(names, ", "), fallback)
	choice := initAnswer(in, fallback)
	if choice == "custom" {
		say(out, "ACP command as a JSON array of strings: ")
		argv, err := initCommand(initAnswer(in, ""))
		return "acp", config.ACP{Command: argv}, err
	}
	if !slices.Contains(names, choice) {
		return "", config.ACP{}, fmt.Errorf("unknown harness choice %q", choice)
	}
	harness, opts := initHarnessChoice(choice)
	return harness, opts, nil
}

func initHarnessChoice(name string) (string, config.ACP) {
	switch name {
	case "pi", "codex", "codex-app-server", "claude", "agy":
		return name, config.ACP{}
	default:
		return "acp", config.ACP{Agent: name}
	}
}

func chooseInitTracker(cwd string, in *bufio.Reader, out io.Writer) ([]string, error) {
	switch {
	case hasBeadsDir(cwd):
		say(out, "Found a .beads directory in %s.\n", cwd)
	default:
		if _, err := exec.LookPath("bd"); err == nil {
			say(out, "Found the Beads executable (bd) on PATH.\n")
		} else {
			say(out, "Beads executable (bd) was not found on PATH.\n")
		}
	}
	say(out, "Choose a task store (beads or command) [beads]: ")
	switch answer := initAnswer(in, "beads"); answer {
	case "beads":
		return nil, nil
	case "command":
		say(out, "Task-store adapter command as a JSON array of strings: ")
		return initCommand(initAnswer(in, ""))
	default:
		return nil, fmt.Errorf("unknown task store choice %q", answer)
	}
}

// chooseInitOverrides asks whether to write a starter overrides.yaml.
func chooseInitOverrides(path string, in *bufio.Reader, out io.Writer) bool {
	say(out, "Write a starter %s for personal settings such as fallback harnesses? [y/N] ", path)
	answer := strings.ToLower(initAnswer(in, "n"))
	return answer == "y" || answer == "yes"
}

func initAnswer(in *bufio.Reader, fallback string) string {
	line, _ := in.ReadString('\n')
	if answer := strings.TrimSpace(line); answer != "" {
		return answer
	}
	return fallback
}

func initCommand(value string) ([]string, error) {
	var words []*string
	if err := json.Unmarshal([]byte(value), &words); err != nil || len(words) == 0 || words[0] == nil || strings.TrimSpace(*words[0]) == "" {
		return nil, fmt.Errorf("command must be a JSON array of strings starting with an executable")
	}
	argv := make([]string, len(words))
	for i, arg := range words {
		if arg == nil {
			return nil, fmt.Errorf("command argument %d must be a string", i+1)
		}
		if strings.ContainsRune(*arg, 0) {
			return nil, fmt.Errorf("command argument contains a NUL byte")
		}
		argv[i] = *arg
	}
	return argv, nil
}

// Executable paths entered during setup are relative to the project, even
// when init writes the config outside it.
func resolveInitExecutable(cwd string, argv []string) {
	if len(argv) != 0 && strings.ContainsRune(argv[0], filepath.Separator) && !filepath.IsAbs(argv[0]) {
		argv[0] = filepath.Join(cwd, argv[0])
	}
}
