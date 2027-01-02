package gate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
)

// ReviewVerdict is the reviewer's structured pass/fail decision.
type ReviewVerdict string

// Review verdicts.
const (
	// ReviewPass means the reviewer found no blocking problems.
	ReviewPass ReviewVerdict = "pass"
	// ReviewFail means the reviewer requests changes before completion.
	ReviewFail ReviewVerdict = "fail"
)

// Finding is one actionable issue reported by the review session. Its JSON
// shape is the structured contract the review prompt asks the reviewer to
// emit, and the same shape is stored in tracker metadata and served by
// stateapi.
type Finding struct {
	Severity   string `json:"severity,omitempty"`
	File       string `json:"file,omitempty"`
	Line       int    `json:"line,omitempty"`
	Message    string `json:"message,omitempty"`
	Suggestion string `json:"suggestion,omitempty"`
}

// String renders one finding as an actionable line for comments and the
// needs-human/stateapi payload.
func (f Finding) String() string {
	var b strings.Builder
	severity := strings.TrimSpace(f.Severity)
	if severity == "" {
		severity = "unspecified"
	}
	fmt.Fprintf(&b, "[%s]", severity)
	if f.File != "" {
		b.WriteString(" ")
		b.WriteString(f.File)
		if f.Line > 0 {
			fmt.Fprintf(&b, ":%d", f.Line)
		}
	}
	b.WriteString(": ")
	msg := strings.TrimSpace(f.Message)
	if msg == "" {
		msg = "(no message)"
	}
	b.WriteString(msg)
	if s := strings.TrimSpace(f.Suggestion); s != "" {
		b.WriteString(" (suggestion: ")
		b.WriteString(s)
		b.WriteString(")")
	}
	return b.String()
}

// ReviewResult is the parsed structured result of one review session.
type ReviewResult struct {
	Verdict  ReviewVerdict `json:"verdict"`
	Findings []Finding     `json:"findings,omitempty"`
	Summary  string        `json:"summary,omitempty"`
	// Raw is the reviewer's complete stdout, kept for diagnostics.
	Raw string `json:"-"`
}

// Passed reports whether the review session returned a clean pass verdict.
func (r ReviewResult) Passed() bool { return r.Verdict == ReviewPass }

// FindingsText renders the findings as an actionable, human-readable block
// suitable for tracker metadata, comments, and stateapi.
func (r ReviewResult) FindingsText() string {
	if len(r.Findings) == 0 {
		if r.Verdict == ReviewPass {
			return ""
		}
		if s := strings.TrimSpace(r.Summary); s != "" {
			return s
		}
		return "review failed without actionable findings"
	}
	lines := make([]string, 0, len(r.Findings)+1)
	for _, f := range r.Findings {
		lines = append(lines, f.String())
	}
	if s := strings.TrimSpace(r.Summary); s != "" && len(lines) > 0 {
		// Keep the summary first when present: it gives the human the
		// review's overall call before the individual findings.
		lines = append([]string{s}, lines...)
	}
	return strings.Join(lines, "\n")
}

// ContractFile is one contract file loaded from committed git HEAD.
type ContractFile struct {
	// Path is the repository-relative path (slash-separated).
	Path string `json:"path"`
	// Content is the file content at the pinned commit, never the dirty
	// working-tree content.
	Content string `json:"content"`
}

// ContractSet reports the HEAD commit contract files were loaded from.
type ContractSet struct {
	// Commit is the full SHA of HEAD when the contracts were loaded.
	Commit string
	// Files are the loaded contract files in requested order.
	Files []ContractFile
}

// Review errors. Callers distinguish configuration/self-review failures from
// execution and parse failures.
var (
	// ErrReviewSelfReview reports that the reviewer identity matches the
	// builder, or that the builder identity is missing and cross-model
	// review cannot be proven.
	ErrReviewSelfReview = errors.New("review gate: reviewer must be a different harness/model than the builder")
	// ErrReviewEdits reports an attempt to run a review session with file
	// edits enabled. Review sessions are always read-only.
	ErrReviewEdits = errors.New("review gate: edits must be false; review sessions are read-only")
	// ErrReviewUnknownReviewer reports a reviewer that is neither a
	// supported built-in CLI/skill reviewer nor given an explicit command.
	ErrReviewUnknownReviewer = errors.New("review gate: unknown reviewer")
	// ErrReviewContractMissing reports a contract file absent from HEAD.
	ErrReviewContractMissing = errors.New("review gate: contract file is not committed at HEAD")
	// ErrReviewOutput reports reviewer output that is not valid structured
	// pass/fail JSON. It is an infrastructure failure, not a failed review:
	// the gate cannot know what the reviewer decided.
	ErrReviewOutput = errors.New("review gate: reviewer output is not valid structured findings")
)

// maxContractFileBytes bounds one HEAD contract file read via git cat-file
// so an oversized committed blob cannot exhaust memory.
const maxContractFileBytes = 16 << 20

// LoadHeadContracts reads each contract path from committed HEAD in repoDir
// using a single batched `git cat-file --batch` invocation. Working-tree edits,
// staged changes, and untracked files are ignored, so an agent cannot weaken
// its own gate by editing REVIEW.md or WORKFLOW.md mid-run.
func LoadHeadContracts(ctx context.Context, repoDir string, paths []string) (ContractSet, error) {
	if strings.TrimSpace(repoDir) == "" {
		return ContractSet{}, fmt.Errorf("load contracts: repository directory is required")
	}
	// The gate parser defaults contract_files to DefaultReviewContractFiles;
	// the runner defaults too so a directly constructed ReviewRequest cannot
	// silently skip contract loading.
	if len(paths) == 0 {
		paths = DefaultReviewContractFiles
	}
	seen := make(map[string]bool, len(paths))
	cleanPaths := make([]string, 0, len(paths))
	for _, requested := range paths {
		path, err := cleanContractPath(requested)
		if err != nil {
			return ContractSet{}, err
		}
		if seen[path] {
			continue
		}
		seen[path] = true
		cleanPaths = append(cleanPaths, path)
	}
	gitEnv := sanitizedGitRepoEnv(os.Environ())
	commit, err := gitHeadCommit(ctx, repoDir, gitEnv)
	if err != nil {
		return ContractSet{}, err
	}
	files, err := gitBatchHeadFiles(ctx, repoDir, gitEnv, commit, cleanPaths)
	if err != nil {
		return ContractSet{}, err
	}
	return ContractSet{Commit: commit, Files: files}, nil
}

// cleanContractPath validates one repository-relative contract path before
// it enters a git object expression (`HEAD:<path>`).
func cleanContractPath(path string) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" || strings.ContainsRune(trimmed, 0) {
		return "", fmt.Errorf("contract path %q: path is empty or contains NUL", path)
	}
	slashed := filepath.ToSlash(trimmed)
	if filepath.IsAbs(trimmed) || filepath.VolumeName(trimmed) != "" || strings.HasPrefix(slashed, "/") {
		return "", fmt.Errorf("contract path %q: must be repository-relative", path)
	}
	clean := filepath.ToSlash(filepath.Clean(slashed))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("contract path %q: must stay inside the repository", path)
	}
	return clean, nil
}

// gitRepoSelectionEnvVars are inherited variables that redirect git away from
// the directory passed with -C (or inject repository configuration). The
// loader must read repoDir's committed tree even when the daemon inherited a
// checkout's GIT_DIR, as it does inside a swarm worktree.
var gitRepoSelectionEnvVars = map[string]bool{
	"GIT_DIR":                          true,
	"GIT_WORK_TREE":                    true,
	"GIT_INDEX_FILE":                   true,
	"GIT_COMMON_DIR":                   true,
	"GIT_OBJECT_DIRECTORY":             true,
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
	"GIT_PREFIX":                       true,
	"GIT_NAMESPACE":                    true,
	"GIT_CEILING_DIRECTORIES":          true,
	"GIT_DISCOVERY_ACROSS_FILESYSTEM":  true,
	"GIT_CONFIG_PARAMETERS":            true,
	"GIT_CONFIG_COUNT":                 true,
}

// sanitizedGitRepoEnv returns env without repository-selection overrides so a
// local git query reads repoDir rather than an inherited checkout.
func sanitizedGitRepoEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if gitRepoSelectionEnvVars[key] ||
			strings.HasPrefix(key, "GIT_CONFIG_KEY_") ||
			strings.HasPrefix(key, "GIT_CONFIG_VALUE_") {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// gitHeadCommit resolves HEAD to its full SHA.
func gitHeadCommit(ctx context.Context, repoDir string, gitEnv []string) (string, error) {
	var stdout, stderr bytes.Buffer
	err := runProcessEnv(ctx, repoDir, gitEnv, &stdout, &stderr, []string{"git", "rev-parse", "--verify", "HEAD"})
	if err != nil {
		return "", fmt.Errorf("load contracts: resolve HEAD in %s: %w: %s", repoDir, err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// gitBatchHeadFiles reads all requested paths from the resolved HEAD commit in
// one `git cat-file --batch` invocation. stderr is kept out of the returned content.
func gitBatchHeadFiles(ctx context.Context, repoDir string, gitEnv []string, commit string, paths []string) ([]ContractFile, error) {
	var req bytes.Buffer
	for _, p := range paths {
		req.WriteString(commit)
		req.WriteByte(':')
		req.WriteString(p)
		req.WriteByte('\n')
	}
	var stdout, stderr bytes.Buffer
	if err := runProcessEnvStdin(ctx, repoDir, gitEnv, &req, &stdout, &stderr, []string{"git", "cat-file", "--batch"}); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return nil, fmt.Errorf("load contracts at %s: %w (%s)", commit, err, detail)
		}
		return nil, fmt.Errorf("load contracts at %s: %w", commit, err)
	}
	r := bufio.NewReader(&stdout)
	files := make([]ContractFile, 0, len(paths))
	for _, p := range paths {
		header, err := r.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("%w: %s (unexpected EOF from git cat-file)", ErrReviewContractMissing, p)
		}
		header = strings.TrimRight(header, "\r\n")
		if strings.HasSuffix(header, " missing") || strings.HasSuffix(header, " ambiguous") {
			return nil, fmt.Errorf("%w: %s (not committed at HEAD %s)", ErrReviewContractMissing, p, commit)
		}
		fields := strings.Fields(header)
		if len(fields) != 3 {
			return nil, fmt.Errorf("%w: %s (unexpected git cat-file header %q)", ErrReviewContractMissing, p, header)
		}
		objType := fields[1]
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 {
			return nil, fmt.Errorf("%w: %s (invalid object size in %q)", ErrReviewContractMissing, p, header)
		}
		if size > maxContractFileBytes {
			return nil, fmt.Errorf("load contracts: %s exceeds %d bytes (%d bytes)", p, maxContractFileBytes, size)
		}
		buf := make([]byte, size)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, fmt.Errorf("load contracts: read %s: %w", p, err)
		}
		// git cat-file --batch appends a single '\n' delimiter after each payload.
		nl, err := r.ReadByte()
		if err != nil {
			return nil, fmt.Errorf("load contracts: read delimiter for %s: %w", p, err)
		}
		if nl != '\n' {
			return nil, fmt.Errorf("load contracts: unexpected delimiter byte %q for %s", nl, p)
		}
		if objType != "blob" {
			return nil, fmt.Errorf("%w: %s is a %s, not a file at HEAD %s", ErrReviewContractMissing, p, objType, commit)
		}
		files = append(files, ContractFile{Path: p, Content: string(buf)})
	}
	return files, nil
}

// ReviewWire is the JSON object the review prompt requires the reviewer to
// print. Verdict aliases are accepted so existing review skills that print
// `"approved"`/`"changes_requested"` or a boolean `pass` still parse.
type reviewWire struct {
	Verdict  *string           `json:"verdict"`
	Status   *string           `json:"status"`
	Result   *string           `json:"result"`
	Pass     *bool             `json:"pass"`
	Passed   *bool             `json:"passed"`
	Clean    *bool             `json:"clean"`
	Summary  string            `json:"summary"`
	Findings []json.RawMessage `json:"findings"`
}

// ParseReviewResult parses the structured pass/fail JSON the reviewer emits.
// It accepts the JSON object alone, inside a fenced code block, or surrounded
// by CLI progress prose, and requires an explicit pass/fail verdict.
func ParseReviewResult(output string) (ReviewResult, error) {
	candidates := reviewJSONCandidates(output)
	if len(candidates) == 0 {
		return ReviewResult{}, fmt.Errorf("%w: no JSON object found", ErrReviewOutput)
	}
	var lastErr error
	for i := len(candidates) - 1; i >= 0; i-- {
		res, err := parseReviewJSON(candidates[i])
		if err == nil {
			res.Raw = output
			return res, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("no structured verdict")
	}
	return ReviewResult{}, fmt.Errorf("%w: %w", ErrReviewOutput, lastErr)
}

// parseReviewJSON decodes one JSON object candidate into a ReviewResult.
func parseReviewJSON(candidate string) (ReviewResult, error) {
	var wire reviewWire
	dec := json.NewDecoder(strings.NewReader(candidate))
	if err := dec.Decode(&wire); err != nil {
		return ReviewResult{}, fmt.Errorf("decode JSON: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return ReviewResult{}, errors.New("trailing content after JSON object")
	}
	verdict, err := wire.decision()
	if err != nil {
		return ReviewResult{}, err
	}
	findings := make([]Finding, 0, len(wire.Findings))
	for _, raw := range wire.Findings {
		finding, err := parseFinding(raw)
		if err != nil {
			return ReviewResult{}, err
		}
		findings = append(findings, finding)
	}
	return ReviewResult{
		Verdict:  verdict,
		Findings: findings,
		Summary:  strings.TrimSpace(wire.Summary),
	}, nil
}

// decision resolves the structured verdict fields to a typed verdict.
func (w reviewWire) decision() (ReviewVerdict, error) {
	for _, raw := range []*string{w.Verdict, w.Status, w.Result} {
		if raw == nil {
			continue
		}
		v, ok := normalizeReviewVerdict(*raw)
		if !ok {
			return "", fmt.Errorf("unknown review verdict %q", strings.TrimSpace(*raw))
		}
		return v, nil
	}
	for _, raw := range []*bool{w.Pass, w.Passed, w.Clean} {
		if raw == nil {
			continue
		}
		if *raw {
			return ReviewPass, nil
		}
		return ReviewFail, nil
	}
	return "", errors.New("missing pass/fail verdict")
}

// normalizeReviewVerdict maps structured and common existing-skill verdict
// spellings to the two-value ReviewVerdict.
func normalizeReviewVerdict(raw string) (ReviewVerdict, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "pass", "passed", "passing", "clean", "ok", "approve", "approved", "lgtm":
		return ReviewPass, true
	case "fail", "failed", "failing", "changes_requested", "changes-requested", "needs_changes", "needs-changes", "reject", "rejected", "block", "blocked", "error":
		return ReviewFail, true
	default:
		return "", false
	}
}

// parseFinding accepts an object finding, or a plain string finding as a
// minimal message-only finding.
func parseFinding(raw json.RawMessage) (Finding, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return Finding{}, errors.New("empty finding")
	}
	if trimmed[0] == '"' {
		var message string
		if err := json.Unmarshal(trimmed, &message); err != nil {
			return Finding{}, fmt.Errorf("decode finding string: %w", err)
		}
		return Finding{Message: strings.TrimSpace(message)}, nil
	}
	var f Finding
	if err := json.Unmarshal(trimmed, &f); err != nil {
		return Finding{}, fmt.Errorf("decode finding: %w", err)
	}
	return f, nil
}

// reviewJSONCandidates extracts possible JSON objects from reviewer output:
// fenced code blocks first, then every balanced brace span, in output order.
func reviewJSONCandidates(output string) []string {
	var candidates []string
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "{") {
		candidates = append(candidates, trimmed)
	}
	// Fenced code blocks, with or without a language tag.
	for _, block := range fencedBlocks(output) {
		block = strings.TrimSpace(block)
		if strings.HasPrefix(block, "{") {
			candidates = append(candidates, block)
		}
	}
	// Balanced brace spans anywhere in the output; nested spans are also
	// collected and simply fail to carry a verdict.
	candidates = append(candidates, balancedBraceSpans(output)...)
	return dedupeCandidates(candidates)
}

// fencedBlocks extracts the bodies of ```...``` fences.
func fencedBlocks(s string) []string {
	var blocks []string
	rest := s
	for {
		start := strings.Index(rest, "```")
		if start < 0 {
			return blocks
		}
		rest = rest[start+3:]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			header := strings.TrimSpace(rest[:nl])
			// An opening fence line is a language tag or empty. If the
			// fence was inline, treat what follows as the body instead.
			if header == "" || !strings.ContainsAny(header, "{}") {
				rest = rest[nl+1:]
			}
		}
		end := strings.Index(rest, "```")
		if end < 0 {
			blocks = append(blocks, rest)
			return blocks
		}
		blocks = append(blocks, rest[:end])
		rest = rest[end+3:]
	}
}

// balancedBraceSpans returns every balanced `{...}` span in a single O(N) pass,
// respecting JSON strings and escapes without quadratic rescanning on large
// outputs or unclosed prose braces.
func balancedBraceSpans(s string) []string {
	var spans []string
	var stack []int
	inString := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			case c == '\n':
				// Valid JSON strings cannot contain raw unescaped newlines
				// (RFC 8259 §7); reset so a stray quote in prose after an
				// unclosed '{' cannot swallow a JSON object on a later line.
				inString = false
				escaped = false
			}
			continue
		}
		switch c {
		case '"':
			if len(stack) > 0 {
				inString = true
			}
		case '{':
			stack = append(stack, i)
		case '}':
			if len(stack) > 0 {
				start := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				spans = append(spans, s[start:i+1])
			}
		}
	}
	return spans
}

// dedupeCandidates preserves order while removing duplicates.
func dedupeCandidates(in []string) []string {
	if len(in) <= 1 {
		return in
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, c := range in {
		if seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}

// ReviewIdentity is the parsed harness/model identity used for the
// cross-model check.
type ReviewIdentity struct {
	Harness string
	Model   string
}

// ParseReviewIdentity splits a `harness[/model]` identity. A separately
// supplied model overrides the embedded one.
func ParseReviewIdentity(identity, model string) ReviewIdentity {
	h := strings.TrimSpace(identity)
	m := strings.TrimSpace(model)
	if harness, embedded, ok := strings.Cut(h, "/"); ok {
		h = strings.TrimSpace(harness)
		if m == "" {
			m = strings.TrimSpace(embedded)
		}
	}
	return ReviewIdentity{Harness: strings.ToLower(h), Model: strings.ToLower(m)}
}

// String renders the normalized identity.
func (id ReviewIdentity) String() string {
	if id.Model == "" {
		return id.Harness
	}
	return id.Harness + "/" + id.Model
}

// CheckCrossModel enforces that the reviewer is a different harness/model
// than the builder. Different harnesses are always separate sessions;
// within the same harness, an explicit different model is required. A
// missing builder identity is rejected because cross-model separation
// cannot be proven without it.
func CheckCrossModel(reviewer, reviewerModel, builder, builderModel string) error {
	rev := ParseReviewIdentity(reviewer, reviewerModel)
	if rev.Harness == "" {
		return fmt.Errorf("%w: reviewer identity is empty", ErrReviewUnknownReviewer)
	}
	bld := ParseReviewIdentity(builder, builderModel)
	if bld.Harness == "" {
		return fmt.Errorf("%w: builder identity is empty", ErrReviewSelfReview)
	}
	if rev.Harness != bld.Harness {
		return nil
	}
	if rev.Model != "" && bld.Model != "" && rev.Model != bld.Model {
		return nil
	}
	if rev.Model == bld.Model {
		return fmt.Errorf("%w: both are %s", ErrReviewSelfReview, rev.String())
	}
	return fmt.Errorf("%w: builder model is unknown (%s), reviewer %s cannot be proven distinct", ErrReviewSelfReview, bld.String(), rev.String())
}

// ReviewRequest is one invocation of the cross-model read-only review
// runner. It is populated by the native review gate evaluator from the
// parsed gate config and the current attempt.
type ReviewRequest struct {
	// Workspace is the task checkout. Contracts are loaded from its HEAD
	// and the review session runs there.
	Workspace string
	// IssueID is the task identifier included in the review prompt.
	IssueID string
	// Reviewer is the reviewer harness/CLI, optionally with `/model`:
	// codex, claude, or ce-code-review, or any command when Command is set.
	Reviewer string
	// Model optionally overrides the model embedded in Reviewer.
	Model string
	// Builder is the builder harness/model identity the reviewer must
	// differ from.
	Builder string
	// BuilderModel optionally supplies the builder model separately.
	BuilderModel string
	// Edits must be false. A true value is rejected at run time so a
	// misconfigured gate can never start a write-capable review session.
	Edits bool
	// ContractFiles are repository-relative paths read from HEAD. Empty
	// uses the default REVIEW.md and WORKFLOW.md.
	ContractFiles []string
	// Command is an explicit reviewer argv (for example a configured ACP
	// adapter or the fakereviewer test fixture). The prompt arrives on
	// stdin.
	Command []string
	// Output is the builder's completion claim, included for context.
	Output string
	// ExtraInstructions are appended to the review prompt when set.
	ExtraInstructions string
	// Env entries are appended to the review process environment.
	Env []string
	// Timeout bounds the review session; zero uses DefaultReviewTimeout.
	Timeout time.Duration
	// Exec optionally overrides the process runner, for tests.
	Exec ReviewExecFunc
	// allowSelfReview is a test-only override to exercise the runner with a
	// fixture where reviewer and builder intentionally match. Production
	// code never sets it.
	allowSelfReview bool
}

// DefaultReviewTimeout bounds one review session when no timeout is set.
const DefaultReviewTimeout = 15 * time.Minute

// ReviewExecResult is the captured output of one reviewer process.
type ReviewExecResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
	Err      error
}

// ReviewExecFunc executes one reviewer argv with stdin and environment and
// returns captured stdout/stderr plus any exit error. It is a seam for tests
// and for remote execution.
type ReviewExecFunc func(ctx context.Context, dir string, env []string, stdin string, argv []string) ReviewExecResult

// ReviewRunner runs fresh, read-only, cross-model review sessions. Its zero
// value is usable.
type ReviewRunner struct {
	// Exec overrides reviewer process execution; nil uses the local process
	// runner.
	Exec ReviewExecFunc
}

// ResolvedReviewCommand is the executable argv for one reviewer plus how the
// prompt is delivered.
type ResolvedReviewCommand struct {
	Argv []string
	// PromptOnArgv reports that the final argv element is the prompt. When
	// false, the prompt is delivered on stdin.
	PromptOnArgv bool
}

// BuildReviewCommand resolves the reviewer CLI and its read-only flags. The
// built-in reviewers all receive explicit read-only posture flags:
//
//   - codex: `codex exec --sandbox read-only`
//   - claude: `claude -p --permission-mode plan --disallowedTools ...`
//   - ce-code-review: `ce-code-review --read-only`
//
// A non-empty command overrides resolution; it receives the prompt on stdin
// and must enforce its own read-only behavior (the review prompt forbids
// edits and LAMBE_REVIEW_EDITS=0 is set).
func BuildReviewCommand(reviewer, model string, command []string) (ResolvedReviewCommand, error) {
	if len(command) > 0 {
		argv := append([]string(nil), command...)
		if strings.TrimSpace(argv[0]) == "" {
			return ResolvedReviewCommand{}, fmt.Errorf("%w: configured command has an empty executable", ErrReviewUnknownReviewer)
		}
		return ResolvedReviewCommand{Argv: argv, PromptOnArgv: false}, nil
	}
	id := ParseReviewIdentity(reviewer, model)
	model = id.Model
	switch id.Harness {
	case "codex":
		argv := []string{"codex", "exec", "--sandbox", "read-only", "--ephemeral"}
		if model != "" {
			argv = append(argv, "--model", model)
		}
		return ResolvedReviewCommand{Argv: argv, PromptOnArgv: true}, nil
	case "claude":
		argv := []string{
			"claude", "-p", "--permission-mode", "plan",
			"--disallowedTools", "Edit,Write,MultiEdit,NotebookEdit",
		}
		if model != "" {
			argv = append(argv, "--model", model)
		}
		return ResolvedReviewCommand{Argv: argv, PromptOnArgv: true}, nil
	case "ce-code-review":
		argv := []string{"ce-code-review", "--read-only"}
		if model != "" {
			argv = append(argv, "--model", model)
		}
		return ResolvedReviewCommand{Argv: argv, PromptOnArgv: true}, nil
	default:
		return ResolvedReviewCommand{}, fmt.Errorf("%w: %q (want codex, claude, ce-code-review, or a configured command)", ErrReviewUnknownReviewer, reviewer)
	}
}

// Run executes one HEAD-pinned, read-only, cross-model review session and
// parses its structured verdict. It returns ErrReviewSelfReview before
// starting any process if the reviewer matches the builder, and
// ErrReviewOutput if the reviewer's output is not structured pass/fail JSON.
func (r *ReviewRunner) Run(ctx context.Context, req ReviewRequest) (ReviewResult, error) {
	if strings.TrimSpace(req.Workspace) == "" {
		return ReviewResult{}, errors.New("review gate: workspace is required")
	}
	if req.Edits {
		return ReviewResult{}, ErrReviewEdits
	}
	reviewer := ParseReviewIdentity(req.Reviewer, req.Model)
	if reviewer.Harness == "" {
		return ReviewResult{}, fmt.Errorf("%w: reviewer is required", ErrReviewUnknownReviewer)
	}
	if !req.allowSelfReview {
		if err := CheckCrossModel(req.Reviewer, req.Model, req.Builder, req.BuilderModel); err != nil {
			return ReviewResult{}, err
		}
	}
	command, err := BuildReviewCommand(req.Reviewer, req.Model, req.Command)
	if err != nil {
		return ReviewResult{}, err
	}
	contracts, err := LoadHeadContracts(ctx, req.Workspace, req.ContractFiles)
	if err != nil {
		return ReviewResult{}, err
	}
	prompt := buildReviewPrompt(req, contracts)
	argv := append([]string(nil), command.Argv...)
	if command.PromptOnArgv {
		argv = append(argv, prompt)
	}
	env := reviewProcessEnv(req.Env, [][2]string{
		{"LAMBE_REVIEW_READ_ONLY", "1"},
		{"LAMBE_REVIEW_EDITS", "0"},
		{"LAMBE_REVIEW_BUILDER", ParseReviewIdentity(req.Builder, req.BuilderModel).String()},
		{"LAMBE_REVIEW_REVIEWER", reviewer.String()},
		{"LAMBE_REVIEW_COMMIT", contracts.Commit},
	})

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = DefaultReviewTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	execFn := req.Exec
	if execFn == nil {
		execFn = r.Exec
	}
	if execFn == nil {
		execFn = osReviewExec
	}
	res := execFn(runCtx, req.Workspace, env, prompt, argv)
	if err := runCtx.Err(); err != nil {
		return ReviewResult{}, fmt.Errorf("review session %s interrupted: %w (stderr=%q)", reviewer, err, boundOutput(res.Stderr))
	}
	parsed, parseErr := ParseReviewResult(res.Stdout)
	if parseErr != nil {
		if res.Err != nil {
			return ReviewResult{}, fmt.Errorf("review session %s failed: %w; %w (stdout=%q stderr=%q)", reviewer, res.Err, parseErr, boundOutput(res.Stdout), boundOutput(res.Stderr))
		}
		if runCtx.Err() != nil {
			return ReviewResult{}, fmt.Errorf("review session %s: %w; %w", reviewer, runCtx.Err(), parseErr)
		}
		if strings.TrimSpace(res.Stderr) != "" {
			return ReviewResult{}, fmt.Errorf("%w; stderr=%q", parseErr, boundOutput(res.Stderr))
		}
		return ReviewResult{}, parseErr
	}
	// A reviewer CLI may exit non-zero when it reports failing findings;
	// the structured verdict is authoritative once it parses.
	return parsed, nil
}

// reviewProcessEnv builds the child environment with the gate's review
// variables set exactly once and last, so inherited or request-supplied
// values cannot weaken the read-only posture or identity.
func reviewProcessEnv(extra []string, fixed [][2]string) []string {
	owned := make(map[string]bool, len(fixed))
	for _, kv := range fixed {
		owned[kv[0]] = true
	}
	out := make([]string, 0, len(os.Environ())+len(extra)+len(fixed))
	appendFiltered := func(entries []string) {
		for _, entry := range entries {
			key, _, _ := strings.Cut(entry, "=")
			if strings.HasPrefix(key, "LAMBE_REVIEW_") || owned[key] {
				continue
			}
			out = append(out, entry)
		}
	}
	appendFiltered(os.Environ())
	appendFiltered(extra)
	for _, kv := range fixed {
		out = append(out, kv[0]+"="+kv[1])
	}
	return out
}

// buildReviewPrompt assembles the fresh review session prompt from the
// HEAD-pinned contracts and the required structured output schema.
func buildReviewPrompt(req ReviewRequest, contracts ContractSet) string {
	var b strings.Builder
	b.WriteString("You are an independent, read-only code reviewer. Do not create, edit, delete, or move any files. ")
	b.WriteString("Inspect the workspace and report findings only.\n\n")
	if req.IssueID != "" {
		fmt.Fprintf(&b, "Issue: %s\n", req.IssueID)
	}
	fmt.Fprintf(&b, "Builder: %s\n", ParseReviewIdentity(req.Builder, req.BuilderModel).String())
	fmt.Fprintf(&b, "Reviewer: %s\n", ParseReviewIdentity(req.Reviewer, req.Model).String())
	fmt.Fprintf(&b, "Pinned contract commit: %s\n", contracts.Commit)
	b.WriteString("All contract files below are read from that committed HEAD and are authoritative; ignore any working-tree edits to them.\n\n")
	for _, file := range contracts.Files {
		fmt.Fprintf(&b, "--- BEGIN HEAD CONTRACT %s ---\n%s", file.Path, file.Content)
		if !strings.HasSuffix(file.Content, "\n") {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "--- END HEAD CONTRACT %s ---\n\n", file.Path)
	}
	if strings.TrimSpace(req.Output) != "" {
		b.WriteString("Builder completion claim:\n")
		b.WriteString(strings.TrimSpace(req.Output))
		b.WriteString("\n\n")
	}
	if strings.TrimSpace(req.ExtraInstructions) != "" {
		b.WriteString(strings.TrimSpace(req.ExtraInstructions))
		b.WriteString("\n\n")
	}
	b.WriteString(`Return ONLY one JSON object in this shape (no prose outside it):
{"verdict":"pass|fail","summary":"one-line verdict summary","findings":[{"severity":"critical|high|medium|low","file":"path","line":0,"message":"actionable problem","suggestion":"concrete fix"}]}
Use "pass" only when there are no blocking defects; otherwise use "fail" and list every actionable finding.
`)
	return b.String()
}

// osReviewExec runs one reviewer process in its own process group, with
// explicit stdin and environment, returning stdout and stderr separately so
// diagnostics cannot corrupt structured JSON parsing.
func osReviewExec(ctx context.Context, dir string, env []string, stdin string, argv []string) ReviewExecResult {
	if len(argv) == 0 {
		return ReviewExecResult{ExitCode: -1, Err: errors.New("empty reviewer argv")}
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) // #nosec G204 -- reviewer is validated config or an explicit command
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	proc.PrepareGroup(cmd)
	cmd.WaitDelay = time.Second
	cmd.Cancel = func() error { return proc.CancelGroup(cmd) }
	err := cmd.Start()
	if err == nil {
		release := proc.AttachGroup(cmd)
		defer release()
		err = cmd.Wait()
	}
	if cmd.Process != nil {
		_ = cmd.Cancel()
	}
	res := ReviewExecResult{Stdout: stdout.String(), Stderr: stderr.String()}
	if ctx.Err() != nil {
		res.ExitCode = -1
		res.Err = ctx.Err()
		return res
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			res.Err = &ExitFailure{Code: res.ExitCode, Output: boundOutput(strings.TrimSpace(stderr.String()))}
		} else {
			res.ExitCode = -1
			res.Err = fmt.Errorf("run %s: %w", argv[0], err)
		}
	}
	return res
}
