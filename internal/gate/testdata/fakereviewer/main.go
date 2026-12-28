// Command fakereviewer is the test stub for the review gate runner. It is
// built into the user cache at test time (never /tmp), records the invocation
// when asked, reads the review prompt from stdin, and prints structured
// pass/fail JSON.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

type finding struct {
	Severity   string `json:"severity,omitempty"`
	File       string `json:"file,omitempty"`
	Line       int    `json:"line,omitempty"`
	Message    string `json:"message,omitempty"`
	Suggestion string `json:"suggestion,omitempty"`
}

type verdict struct {
	Verdict  string    `json:"verdict"`
	Summary  string    `json:"summary,omitempty"`
	Findings []finding `json:"findings,omitempty"`
}

type record struct {
	Argv   []string          `json:"argv"`
	Cwd    string            `json:"cwd"`
	Stdin  string            `json:"stdin"`
	Review map[string]string `json:"review_env"`
}

type findingFlags []string

func (f *findingFlags) String() string { return strings.Join(*f, ";") }
func (f *findingFlags) Set(v string) error {
	*f = append(*f, v)
	return nil
}

func main() {
	verdictFlag := flag.String("verdict", "pass", "pass or fail")
	summary := flag.String("summary", "review complete", "summary line")
	output := flag.String("output", "", "literal stdout output instead of generated JSON")
	recordPath := flag.String("record", "", "path to append an invocation record to")
	exitCode := flag.Int("exit-code", 0, "process exit code")
	var rawFindings findingFlags
	flag.Var(&rawFindings, "finding", "severity|file|line|message|suggestion")
	flag.Parse()

	prompt, _ := io.ReadAll(os.Stdin)
	if *recordPath != "" {
		env := map[string]string{}
		for _, entry := range os.Environ() {
			key, value, ok := strings.Cut(entry, "=")
			if ok && strings.HasPrefix(key, "LAMBE_REVIEW_") {
				env[key] = value
			}
		}
		cwd, _ := os.Getwd()
		rec := record{Argv: append([]string(nil), os.Args...), Cwd: cwd, Stdin: string(prompt), Review: env}
		data, err := json.Marshal(rec)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		file, err := os.OpenFile(*recordPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		_, writeErr := file.Write(append(data, '\n'))
		closeErr := file.Close()
		if writeErr != nil || closeErr != nil {
			fmt.Fprintln(os.Stderr, "write record failed")
			os.Exit(2)
		}
	}
	if *output != "" {
		fmt.Print(*output)
		os.Exit(*exitCode)
	}
	v := verdict{Verdict: *verdictFlag, Summary: *summary}
	for _, raw := range rawFindings {
		parts := strings.SplitN(raw, "|", 5)
		for len(parts) < 5 {
			parts = append(parts, "")
		}
		line, _ := strconv.Atoi(strings.TrimSpace(parts[2]))
		v.Findings = append(v.Findings, finding{
			Severity:   strings.TrimSpace(parts[0]),
			File:       strings.TrimSpace(parts[1]),
			Line:       line,
			Message:    strings.TrimSpace(parts[3]),
			Suggestion: strings.TrimSpace(parts[4]),
		})
	}
	data, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	fmt.Println(string(data))
	os.Exit(*exitCode)
}
