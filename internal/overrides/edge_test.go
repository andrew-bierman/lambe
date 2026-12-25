package overrides

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/symphony"
)

func TestDocumentShapes(t *testing.T) {
	t.Parallel()
	seven := 7
	for name, tc := range map[string]struct {
		content string
		want    *Settings // the global section; nil when absent
		wantErr string
	}{
		"empty":                       {content: ""},
		"comments only":               {content: "# global:\n#   harness: pi\n"},
		"null document":               {content: "null\n"},
		"document marker only":        {content: "---\n"},
		"every section commented out": {content: "global:\nprojects:\n  # x: {}\nstores:\nroles:\n"},
		"empty section":               {content: "global: {}", want: &Settings{}},
		"byte order mark":             {content: "\ufeffglobal: {max_turns: 7}\n", want: &Settings{MaxTurns: &seven}},
		"CRLF":                        {content: "global:\r\n  max_turns: 7\r\n", want: &Settings{MaxTurns: &seven}},
		"closed by a marker":          {content: "---\nglobal: {max_turns: 7}\n---\n# nothing more\n", want: &Settings{MaxTurns: &seven}},
		"alias and merge key":         {content: "projects: {a: &a {max_turns: 7}}\nglobal: {<<: *a}", want: &Settings{MaxTurns: &seven}},

		"second document":         {content: "global: {max_turns: 7}\n---\nglobal: {harness: pi}\n", wantErr: "more than one YAML document"},
		"second document invalid": {content: "global: {max_turns: 7}\n---\nglobal: [\n", wantErr: "yaml"},
		"duplicate section":       {content: "global: {max_turns: 7}\nglobal: {harness: pi}\n", wantErr: "already defined"},
		"duplicate setting":       {content: "global: {max_turns: 7, max_turns: 8}", wantErr: "already defined"},
		"undefined alias":         {content: "global: *missing", wantErr: "unknown anchor"},
		"list document":           {content: "- global", wantErr: "cannot unmarshal"},
		"text document":           {content: "global", wantErr: "cannot unmarshal"},
		"section is a list":       {content: "global: [pi]", wantErr: "global must be a mapping"},
		"projects is a list":      {content: "projects: [a]", wantErr: "projects must be a mapping"},
		"project is text":         {content: "projects: {a: pi}", wantErr: "projects.a must be a mapping"},
		"role is text":            {content: "stores: {a: {roles: {r: pi}}}", wantErr: "stores.a.roles.r must be a mapping"},
		"roles inside a role":     {content: "roles: {r: {roles: {}}}", wantErr: `unknown key "roles.r.roles"`},
		"roles inside global":     {content: "global: {roles: {}}", wantErr: `unknown key "global.roles"`},
		"too large":               {content: "#" + strings.Repeat("x", symphony.MaxWorkflowBytes), wantErr: "larger than"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, err := ParseFile([]byte(tc.content), "/cfg", testEnv)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(f.Global, tc.want) {
				t.Errorf("global = %+v, want %+v", f.Global, tc.want)
			}
		})
	}
}

func TestLocalDocumentShapes(t *testing.T) {
	t.Parallel()
	for _, content := range []string{"", "# harness: pi", "null", "roles:"} {
		s, err := ParseLocal([]byte(content), "/repo", testEnv)
		if err != nil || !reflect.DeepEqual(s, &Scope{Settings: &Settings{}}) {
			t.Errorf("%q = %+v, %v; want no settings", content, s, err)
		}
	}
	for content, want := range map[string]string{
		"global: {harness: pi}":          `unknown key "global"`,
		"harness: pi\n---\nharness: agy": "more than one YAML document",
	} {
		if _, err := ParseLocal([]byte(content), "/repo", testEnv); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %v, want %q", content, err, want)
		}
	}
}

func TestProjectKeyMatching(t *testing.T) {
	t.Parallel()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip(err)
	}
	root := t.TempDir()
	checkout, link := filepath.Join(root, "checkout-1234"), filepath.Join(root, "api")
	if err := os.Mkdir(checkout, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(checkout, link); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		keys []string
		dir  string
		want string // the key whose section applies
	}{
		"home prefix":                     {[]string{"~/no-such-dir/shop"}, home + "/no-such-dir/shop", "~/no-such-dir/shop"},
		"trailing slash on the key":       {[]string{"/work/shop/"}, "/work/shop", "/work/shop/"},
		"trailing slash on the store":     {[]string{"/work/shop"}, "/work/shop/", "/work/shop"},
		"unclean store path, by name":     {[]string{"shop"}, "/work/x/../shop/", "shop"},
		"case differs in a name":          {[]string{"Shop"}, "/work/shop", ""},
		"parent directory":                {[]string{"/work", "work"}, "/work/shop", ""},
		"store without a directory":       {[]string{"shop", "/"}, "", ""},
		"key through a symlink":           {[]string{link}, checkout, link},
		"store through a symlink":         {[]string{checkout}, link, checkout},
		"configured name of a symlink":    {[]string{"api"}, link, "api"},
		"target name of a symlink":        {[]string{"checkout-1234"}, link, "checkout-1234"},
		"configured name before target":   {[]string{"api", "checkout-1234"}, link, "api"},
		"path before the configured name": {[]string{"api", checkout}, link, checkout},
		// Sorted order, so the choice does not change between claims.
		"two spellings of one path": {[]string{"/work/shop/", "/work/shop"}, "/work/shop", "/work/shop"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := &File{Projects: map[string]*Scope{}}
			for _, key := range tc.keys {
				model := key
				f.Projects[key] = &Scope{Settings: &Settings{Model: &model}}
			}
			m, from := Merge(Layers{User: f}.Stack(Target{Dir: tc.dir}))
			got := ""
			if m.Model != nil {
				got = *m.Model
			}
			if got != tc.want || (got != "" && from["model"] != "overrides.yaml projects."+got) {
				t.Errorf("section %q applied as %q, want %q", got, from["model"], tc.want)
			}
		})
	}
}

func TestNumberAndDurationBounds(t *testing.T) {
	t.Parallel()
	for setting, want := range map[string]string{
		"max_turns: -1":                                            "positive integer",
		"max_turns: 1.5":                                           "positive integer",
		"max_turns: true":                                          "positive integer",
		"max_turns: null":                                          "positive integer",
		"max_turns: 9223372036854775808":                           "positive integer",
		"max_turns: .inf":                                          "positive integer",
		"max_turns: [1]":                                           "positive integer",
		"max_turns: many, agent: {max_turns: 3}":                   "global.max_turns must be a positive integer",
		"agent: {max_retry_backoff_ms: 9223372036855}":             "too large",
		"agent: {max_retry_backoff_ms: 9223372036854775807}":       "too large",
		"hooks: {timeout_ms: 0}":                                   "positive integer",
		"hooks: {before_run: null}":                                `use "" to disable`,
		"hooks: {before_run: [make]}":                              "must be a string",
		"supervisor: {attempt_cap: 101}":                           "<= 100",
		"supervisor: {attempt_cap: 0}":                             "positive integer",
		"supervisor: {silence_timeout: 0s}":                        "positive duration",
		"supervisor: {silence_timeout: -1m}":                       "positive duration",
		"supervisor: {silence_timeout: ''}":                        "positive duration",
		"supervisor: {turn_timeout: 2562048h}":                     "positive duration",
		"supervisor: {probe_window: 30 s}":                         "positive duration",
		"harness: 5":                                               "global.harness must be a non-empty string",
		"model: ' '":                                               "global.model must be a non-empty string",
		"gates: {checks: {type: shell}}":                           "non-empty list",
		"gates: {checks: [{type: shell, command: x, timeout: 5}]}": "unknown key",
		"gates: {checks: [{command: x}]}":                          "type is required",
	} {
		if _, err := ParseFile([]byte("global: {"+setting+"}"), "/", testEnv); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v, want %q", setting, err, want)
		}
	}
	s := mustFile(t, `global: {max_turns: "4", agent: {max_retry_backoff_ms: 9223372036854}, supervisor: {attempt_cap: 100, turn_timeout: 2562047h}}`).Global
	if *s.MaxTurns != 4 || *s.MaxRetryBackoff != 9223372036854*time.Millisecond || *s.AttemptCap != 100 || *s.TurnTimeout != 2562047*time.Hour {
		t.Errorf("largest accepted values: %+v", s)
	}
}

func TestEnvExpansion(t *testing.T) {
	t.Parallel()
	env := func(name string) (string, bool) {
		value, ok := map[string]string{"SET": "v", "EMPTY": "", "NESTED": "$SET", "NUL": "a\x00b"}[name]
		return value, ok
	}
	for raw, want := range map[string]string{
		"$SET/x":               "v/x",
		"${SET}${SET}":         "vv",
		"${UNSET:-a b}":        "a b",
		"${UNSET:-}":           "",
		"${EMPTY:-d}":          "", // set but empty is still set
		"${NESTED}":            "$SET",
		"cost $5, 100$, $$":    "cost $5, 100$, $$",
		"":                     "",
		"${UNSET:-http://h:1}": "http://h:1",
	} {
		f, err := ParseFile([]byte("global: {env: {A: '"+raw+"'}}"), "/", env)
		if err != nil {
			t.Errorf("%q: %v", raw, err)
		} else if got, set := f.Global.Env["A"]; got != want || !set {
			t.Errorf("%q = %q, want %q", raw, got, want)
		}
	}
	for raw, want := range map[string]string{"$UNSET": "global.env.A: unset environment variable", "${UNSET}": "UNSET", "${NUL}": "must not contain NUL"} {
		if _, err := ParseFile([]byte("global: {env: {A: '"+raw+"'}}"), "/", env); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %v, want %q", raw, err, want)
		}
	}
	// Shell text and names keep their references: only env values expand.
	f, err := ParseFile([]byte("global: {model: $UNSET, hooks: {before_run: echo $UNSET}}"), "/", env)
	if err != nil {
		t.Fatal(err)
	}
	if *f.Global.Model != "$UNSET" || f.Global.Hooks[symphony.HookBeforeRun] != "echo $UNSET" {
		t.Errorf("expanded outside env: %+v", f.Global)
	}
}

func TestFallbackAcrossLayers(t *testing.T) {
	t.Parallel()
	type choices = []symphony.HarnessChoice
	low := "harness: claude, model: opus, fallback_harness: [agy, pi]"
	for name, tc := range map[string]struct {
		high string
		want choices
	}{
		"unset inherits":             {"max_turns: 1", choices{{Name: "claude", Model: "opus"}, {Name: "agy"}, {Name: "pi"}}},
		"empty list disables":        {"fallback_harness: []", choices{{Name: "claude", Model: "opus"}}},
		"empty string disables":      {"fallback_harness: ''", choices{{Name: "claude", Model: "opus"}}},
		"replaced whole":             {"fallback_harness: pi", choices{{Name: "claude", Model: "opus"}, {Name: "pi"}}},
		"repeats dropped":            {"fallback_harness: [pi, pi, {harness: pi, model: m}, {harness: pi, model: m}]", choices{{Name: "claude", Model: "opus"}, {Name: "pi"}, {Name: "pi", Model: "m"}}},
		"primary dropped":            {"fallback_harness: [claude, {harness: claude, model: opus}]", choices{{Name: "claude", Model: "opus"}}},
		"primary with another model": {"fallback_harness: [{harness: claude, model: haiku}]", choices{{Name: "claude", Model: "opus"}, {Name: "claude", Model: "haiku"}}},
		// The inherited list now names the primary, and the old primary is gone.
		"primary from the list": {"harness: agy", choices{{Name: "agy"}, {Name: "pi"}}},
		"harness and model":     {"harness: pi, model: m", choices{{Name: "pi", Model: "m"}, {Name: "agy"}}},
		"model alone":           {"model: haiku", choices{{Name: "claude", Model: "haiku"}, {Name: "agy"}, {Name: "pi"}}},
	} {
		m, _ := Merge([]Layer{{"low", mustFile(t, "global: {"+low+"}").Global}, {"high", mustFile(t, "global: {"+tc.high+"}").Global}})
		if got := m.Chain(); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: chain %v, want %v", name, got, tc.want)
		}
	}
	for _, bad := range []string{"null", "{harness: pi}", "5", "[null]", "[[pi]]", "['']", "[{harness: pi, modl: x}]", "[{harness: pi, model: ''}]", "'pi ->'"} {
		if _, err := ParseFile([]byte("global: {fallback_harness: "+bad+"}"), "/", testEnv); err == nil || !strings.Contains(err.Error(), "global.fallback_harness") {
			t.Errorf("%s: error %v, want one naming the key", bad, err)
		}
	}
}

// A model survives only until some layer picks a different harness, even when
// a later layer returns to the first one.
func TestModelIsDroppedByAnInterveningHarness(t *testing.T) {
	t.Parallel()
	f := mustFile(t, "global: {harness: claude, model: opus}\nprojects: {a: {harness: agy}}\nstores: {a: {harness: claude}}")
	m, from := Merge(Layers{User: f}.Stack(Target{Store: "a", Dir: "/a"}))
	if *m.Harness != "claude" || m.Model != nil || from["model"] != "" {
		t.Fatalf("model %v from %q, want none", m.Model, from["model"])
	}
}

func TestGatesReplaceAcrossLayers(t *testing.T) {
	t.Parallel()
	const checks = "gates: {checks: [{type: shell, command: make}]}"
	local, err := ParseLocal([]byte("gates: {dir: ci, check_timeout: 4m}"), "/repo", nil)
	if err != nil {
		t.Fatal(err)
	}
	f := mustFile(t, "global: {"+checks+"}\nprojects: {a: {gates: {dir: ./own/../ci}}}\nroles: {r: {"+checks+"}}\nstores: {quick: {gates: {check_timeout: 1m}}}")
	for _, tc := range []struct {
		target Target
		user   *File
		dir    string
		checks int
		from   string
	}{
		{Target{}, nil, "/repo/ci", 0, ".lambe.local.yaml"},
		{Target{}, f, "", 1, "overrides.yaml global"},
		{Target{Dir: "/a"}, f, "/cfg/ci", 0, "overrides.yaml projects.a"},
		{Target{Dir: "/a", Role: "r"}, f, "", 1, "overrides.yaml roles.r"},
		// A time limit alone does not choose the gates.
		{Target{Dir: "/a", Store: "quick"}, f, "/cfg/ci", 0, "overrides.yaml projects.a"},
	} {
		m, from := Merge(Layers{User: tc.user, Local: local}.Stack(tc.target))
		dir := ""
		if m.GateDir != nil {
			dir = *m.GateDir
		}
		if dir != tc.dir || len(m.GateChecks) != tc.checks || from["gates"] != tc.from {
			t.Errorf("%+v: dir %q, %d checks from %q; want %+v", tc.target, dir, len(m.GateChecks), from["gates"], tc)
		}
		want := 4 * time.Minute
		if tc.target.Store == "quick" {
			want = time.Minute
		}
		if *m.GateCheckTimeout != want {
			t.Errorf("%+v: check timeout %s, want %s", tc.target, *m.GateCheckTimeout, want)
		}
	}
}

// Runs merge the same shared layers, so one result must not reach another
// through a map.
func TestMergeResultsAreIndependent(t *testing.T) {
	t.Parallel()
	layers := Layers{User: mustFile(t, "global: {env: {A: '1'}, hooks: {before_run: a}, fallback_harness: [agy, pi]}")}
	first, _ := Merge(layers.Stack(Target{}))
	first.Env["A"], first.Env["B"] = "changed", "added"
	first.Hooks[symphony.HookBeforeRun] = "changed"
	first.Chain()[1].Name = "changed"
	second, _ := Merge(layers.Stack(Target{}))
	if !reflect.DeepEqual(second.Env, map[string]string{"A": "1"}) || second.Hooks[symphony.HookBeforeRun] != "a" || second.Chain()[1].Name != "agy" {
		t.Fatalf("a caller's change leaked into the layers: %+v", second)
	}
}

type reloadFixture struct {
	t    *testing.T
	path string
	set  *Set
	logs *bytes.Buffer
}

func newReloadFixture(t *testing.T, content string) *reloadFixture {
	t.Helper()
	f := &reloadFixture{t: t, path: filepath.Join(t.TempDir(), UserFileName), logs: &bytes.Buffer{}}
	f.write(content)
	set, err := Load(Options{UserPath: f.path, Env: testEnv, Log: slog.New(slog.NewTextHandler(f.logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	f.set = set
	return f
}

func (f *reloadFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *reloadFixture) write(content string) {
	f.t.Helper()
	f.must(os.WriteFile(f.path, []byte(content), 0o600))
}

// expect refreshes twice, so a problem reported on every scan shows up in the
// number of rejections logged so far.
func (f *reloadFixture) expect(turns, rejections int) {
	f.t.Helper()
	f.set.Refresh()
	f.set.Refresh()
	if got := servedTurns(f.set); got != turns {
		f.t.Fatalf("max_turns = %d, want %d\n%s", got, turns, f.logs)
	}
	if got := strings.Count(f.logs.String(), "keeping last-good"); got != rejections {
		f.t.Fatalf("%d rejections logged, want %d\n%s", got, rejections, f.logs)
	}
}

func servedTurns(set *Set) int {
	if m, _ := Merge(set.Layers().Stack(Target{})); m.MaxTurns != nil {
		return *m.MaxTurns
	}
	return 0
}

func TestReloadSeesEveryKindOfEdit(t *testing.T) {
	t.Parallel()
	f := newReloadFixture(t, "global: {max_turns: 1}")

	info, err := os.Stat(f.path)
	f.must(err)
	f.write("global: {max_turns: 2}")
	f.must(os.Chtimes(f.path, info.ModTime(), info.ModTime()))
	f.expect(2, 0) // same size and time

	next := f.path + ".tmp"
	f.must(os.WriteFile(next, []byte("global: {max_turns: 3}"), 0o600))
	f.must(os.Rename(next, f.path))
	f.expect(3, 0) // atomic replacement

	f.write("")
	f.expect(0, 0) // an empty file has no settings
	f.must(os.Remove(f.path))
	f.expect(0, 0)
	f.write("global: {max_turns: 4}")
	f.expect(4, 0) // created again

	f.write("global: {max_turns: 0}")
	f.expect(4, 1)
	f.write("global: {max_turns: 4}")
	f.expect(4, 1) // undone
	f.write("global: {max_turns: 0}")
	f.expect(4, 2) // the same mistake again is a new edit
	f.must(os.Remove(f.path))
	f.expect(0, 2)
}

func TestUnreadableFile(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		replace func(f *reloadFixture)
		want    string
	}{
		"directory": {func(f *reloadFixture) { f.must(os.Mkdir(f.path, 0o700)) }, "is a directory"},
		"too large": {func(f *reloadFixture) { f.write("#" + strings.Repeat("x", symphony.MaxWorkflowBytes)) }, "larger than"},
		"no permission": {func(f *reloadFixture) {
			if os.Geteuid() == 0 {
				f.t.Skip("root can read every file")
			}
			f.must(os.WriteFile(f.path, []byte("global: {max_turns: 9}"), 0o000))
		}, "permission denied"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newReloadFixture(t, "global: {max_turns: 1}")
			f.must(os.Remove(f.path))
			tc.replace(f)
			f.expect(1, 1)
			if !strings.Contains(f.logs.String(), tc.want) {
				t.Errorf("log does not say %q:\n%s", tc.want, f.logs)
			}
			if _, err := Load(Options{UserPath: f.path}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("startup error %v, want %q", err, tc.want)
			}
			f.must(os.Remove(f.path))
			f.write("global: {max_turns: 2}")
			f.expect(2, 1)
		})
	}
}

// Dotfiles are often symlinks, so overrides.yaml may be one. The repository
// file may not: it could point outside what the owner check covers.
func TestSymlinkedFiles(t *testing.T) {
	t.Parallel()
	f := newReloadFixture(t, "global: {max_turns: 1}")
	target := filepath.Join(t.TempDir(), "real.yaml")
	f.must(os.WriteFile(target, []byte("global: {max_turns: 2}"), 0o600))
	f.must(os.Remove(f.path))
	f.must(os.Symlink(target, f.path))
	f.expect(2, 0)
	f.must(os.WriteFile(target, []byte("global: {max_turns: 3}"), 0o600))
	f.expect(3, 0) // an edit behind the link

	repo := t.TempDir()
	f.must(os.WriteFile(target, []byte("max_turns: 5"), 0o600))
	f.must(os.Symlink(target, filepath.Join(repo, LocalFileName)))
	if _, err := Load(Options{RepoDir: repo}); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("symlinked %s: error %v", LocalFileName, err)
	}
}

// Editors truncate a file and then write it. The states below are what
// successive reads see; the empty one must never be applied.
func TestHalfWrittenSaveIsNotApplied(t *testing.T) {
	t.Parallel()
	const saved = "global: {max_turns: 2}"
	for name, tc := range map[string]struct {
		rejected bool // the last edit was refused by the validator
		reads    []string
		want     int
	}{
		"truncated between reads":       {false, []string{"", saved}, 1},
		"truncated once settled":        {false, []string{saved, saved, ""}, 2},
		"truncated while being retried": {true, []string{"", saved}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newReloadFixture(t, "global: {max_turns: 1}")
			f.must(f.set.SetValidator(func(l Layers) error {
				if m, _ := Merge(l.Stack(Target{})); m.MaxTurns != nil && *m.MaxTurns == 99 {
					return errors.New("refused")
				}
				return nil
			}))
			if tc.rejected {
				f.write("global: {max_turns: 99}")
				f.set.Refresh()
			}
			// The check runs before each read, which makes it the place to
			// put the file into its next state.
			reads := tc.reads
			f.set.user.check = func(string) error {
				if len(reads) > 0 {
					f.write(reads[0])
					reads = reads[1:]
				}
				return nil
			}
			f.set.Refresh()
			if got := servedTurns(f.set); got != tc.want {
				t.Fatalf("during the save max_turns = %d, want %d\n%s", got, tc.want, f.logs)
			}
			reads = nil
			f.write(saved)
			f.set.Refresh()
			if got := servedTurns(f.set); got != 2 {
				t.Fatalf("after the save max_turns = %d, want 2\n%s", got, f.logs)
			}
		})
	}
}

// Claims read the layers while the daemon refreshes them. Run with -race.
func TestConcurrentRefreshAndMerge(t *testing.T) {
	t.Parallel()
	const content = "global: {max_turns: %d, env: {N: '%d'}}"
	f := newReloadFixture(t, fmt.Sprintf(content, 1, 1))
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				m, _ := Merge(f.set.Layers().Stack(Target{Dir: "/a"}))
				if fmt.Sprint(*m.MaxTurns) != m.Env["N"] {
					t.Errorf("mixed snapshot: max_turns %d, N=%s", *m.MaxTurns, m.Env["N"])
					return
				}
				m.Env["N"] = "changed"
			}
		})
	}
	for i := 2; i <= 4; i++ {
		f.write(fmt.Sprintf(content, i, i))
		var refreshers sync.WaitGroup
		for range 2 {
			refreshers.Go(f.set.Refresh)
		}
		refreshers.Wait()
		if got := servedTurns(f.set); got != i {
			t.Errorf("max_turns = %d, want %d", got, i)
		}
	}
	close(stop)
	readers.Wait()
}

// Any input either fails or yields settings that merge within their bounds.
func FuzzParseFile(f *testing.F) {
	for _, seed := range []string{
		"", "global: {harness: claude, model: opus, fallback_harness: 'agy -> pi'}",
		"projects: {~/a: {roles: {r: {max_turns: 5}}}}\n---\n",
		"global: {<<: &a {env: {A: '${B:-c}'}}, hooks: {after_run: ''}}",
		"stores: {s: {gates: {checks: [{type: shell, command: make}]}, supervisor: {turn_timeout: 2h}}}",
		"roles: {r: {fallback_harness: [{harness: pi, model: m}], agent: {max_retry_backoff_ms: 9223372036854}}}",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, content []byte) {
		file, err := ParseFile(content, "/cfg", testEnv)
		if err != nil {
			return
		}
		for name := range file.Stores {
			for _, role := range []string{"", "r"} {
				m, _ := Merge(Layers{User: file}.Stack(Target{Store: name, Dir: "/a", Role: role}))
				if (m.MaxTurns != nil && *m.MaxTurns < 1) || (m.TurnTimeout != nil && *m.TurnTimeout <= 0) || (m.MaxRetryBackoff != nil && *m.MaxRetryBackoff <= 0) {
					t.Fatalf("out of bounds: %+v", m)
				}
				if m.GateDir != nil && (m.GateChecks != nil || !filepath.IsAbs(*m.GateDir)) {
					t.Fatalf("gates: %+v", m)
				}
				for i, choice := range m.Chain() {
					if i > 0 && choice.Name == "" {
						t.Fatalf("unnamed fallback in %v", m.Chain())
					}
				}
			}
		}
	})
}
