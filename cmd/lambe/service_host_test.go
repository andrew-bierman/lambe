package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServiceRenderHostProfiles(t *testing.T) {
	t.Parallel()
	cases := []struct {
		host string
		goos string
		want []string
		bad  []string
	}{
		{
			host: "nucbox",
			goos: "linux",
			want: []string{
				"host nucbox",
				"Restart=on-failure",
				"Nice=10",
				`Environment="TMPDIR=%h/.cache/lambe/tmp"`,
				`Environment="LAMBE_STATEAPI_ENABLE=true"`,
				`Environment="LAMBE_MACHINE=nucbox"`,
				`ExecStart="/opt/lambe" run --config "/etc/lambe/config.yaml"`,
			},
		},
		{
			host: "nzxt",
			goos: "linux",
			want: []string{
				"host nzxt",
				"Restart=on-failure",
				"Nice=10",
				`Environment="TMPDIR=%h/.cache/lambe/tmp"`,
				`Environment="LAMBE_STATEAPI_ENABLE=true"`,
				`Environment="LAMBE_MACHINE=nzxt"`,
			},
		},
		{
			host: "macmini-andrew",
			goos: "darwin",
			want: []string{
				"host macmini-andrew",
				"<key>KeepAlive</key>",
				"<key>Nice</key>",
				"<integer>10</integer>",
				"<string>true</string>",
				"gh-runner-slot-lock.sh",
				"xcode-run",
				"mac-xcode",
				`<string>/opt/lambe</string>`,
				`<string>/etc/lambe/config.yaml</string>`,
			},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.host, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			f := &fakeSys{}
			var out bytes.Buffer
			err := runService([]string{
				"render", "--host", tc.host, "--home", home,
				"--binary", "/opt/lambe", "--config", "/etc/lambe/config.yaml",
				"--path", "/opt/custom/bin",
			}, f.env(tc.goos, home), &out)
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("rendered unit missing %q:\n%s", want, out.String())
				}
			}
			if !strings.Contains(out.String(), "/opt/custom/bin") {
				t.Errorf("--path not included:\n%s", out.String())
			}
			for _, bad := range tc.bad {
				if strings.Contains(out.String(), bad) {
					t.Errorf("rendered unit unexpectedly contains %q", bad)
				}
			}
			if len(f.calls) != 0 {
				t.Errorf("render called service manager: %v", f.calls)
			}
			if entries, _ := os.ReadDir(home); len(entries) != 0 {
				t.Errorf("render without --output wrote into home: %v", entries)
			}
		})
	}
}

func TestServiceRenderOutputFileMode(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	f := &fakeSys{}
	outPath := filepath.Join(home, "nested", "lambe.service")
	var out bytes.Buffer
	if err := runService([]string{"render", "--host", "nucbox", "--home", home, "--output", outPath}, f.env("linux", home), &out); err != nil {
		t.Fatalf("render --output: %v", err)
	}
	info, err := os.Stat(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("output mode = %#o, want 0o600", got)
	}
	parent, err := os.Stat(filepath.Dir(outPath))
	if err != nil {
		t.Fatal(err)
	}
	if got := parent.Mode().Perm(); got != 0o750 {
		t.Errorf("parent dir mode = %#o, want 0o750", got)
	}
	content, err := os.ReadFile(outPath) // #nosec G304 -- test temp file
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "LAMBE_MACHINE=nucbox") {
		t.Errorf("output file content unexpected:\n%s", content)
	}
	if !strings.Contains(out.String(), "wrote "+outPath) {
		t.Errorf("stdout = %q", out.String())
	}
}

func TestServiceValidateAcceptsRenderedAndRejectsTampered(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		host        string
		goos        string
		tamperOld   string
		tamperNew   string
		wantInvalid string
	}{
		{
			name:        "systemd",
			host:        "nucbox",
			goos:        "linux",
			tamperOld:   "\nNice=10\n",
			tamperNew:   "\nNice=0\n",
			wantInvalid: "Nice",
		},
		{
			name:        "launchd",
			host:        "macmini-andrew",
			goos:        "darwin",
			tamperOld:   "<key>Nice</key>\n    <integer>10</integer>",
			tamperNew:   "<key>Nice</key>\n    <integer>0</integer>",
			wantInvalid: "Nice",
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			path := filepath.Join(t.TempDir(), "unit")
			f := &fakeSys{}
			var out bytes.Buffer
			if err := runService([]string{"render", "--host", tc.host, "--home", home, "--output", path}, f.env(tc.goos, home), &out); err != nil {
				t.Fatalf("render: %v", err)
			}
			out.Reset()
			if err := runService([]string{"validate", "--host", tc.host, "--file", path}, f.env(tc.goos, home), &out); err != nil {
				t.Fatalf("validate fresh unit: %v", err)
			}
			if !strings.Contains(out.String(), "valid") || !strings.Contains(out.String(), path) {
				t.Errorf("validate stdout = %q", out.String())
			}
			data, err := os.ReadFile(path) // #nosec G304 -- test temp file
			if err != nil {
				t.Fatal(err)
			}
			tampered := strings.Replace(string(data), tc.tamperOld, tc.tamperNew, 1)
			if tampered == string(data) {
				t.Fatalf("tamper pattern %q not found", tc.tamperOld)
			}
			// #nosec G703 -- test temp file.
			if err := os.WriteFile(path, []byte(tampered), 0o600); err != nil {
				t.Fatal(err)
			}
			err = runService([]string{"validate", "--host", tc.host, "--file", path}, f.env(tc.goos, home), &out)
			if err == nil || !strings.Contains(err.Error(), tc.wantInvalid) {
				t.Errorf("tampered validate = %v, want containing %q", err, tc.wantInvalid)
			}
		})
	}
}

func TestServiceValidateRendersWhenNoFile(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	var out bytes.Buffer
	if err := runService([]string{"validate", "--host", "nzxt", "--home", home}, (&fakeSys{}).env("linux", home), &out); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if !strings.Contains(out.String(), "valid systemd unit for host nzxt") {
		t.Errorf("stdout = %q", out.String())
	}
	missing := filepath.Join(t.TempDir(), "missing.unit")
	err := runService([]string{"validate", "--host", "nzxt", "--file", missing}, (&fakeSys{}).env("linux", home), &out)
	if err == nil || !strings.Contains(err.Error(), "read ") {
		t.Errorf("missing file validate = %v", err)
	}
}

func TestServiceInstallHostDryRunWritesNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		host string
		goos string
		want []string
	}{
		{host: "nucbox", goos: "linux", want: []string{".config/systemd/user/lambe.service", "Restart=on-failure", "LAMBE_MACHINE=nucbox", `run --config "%h/.config/lambe/config.yaml"`}},
		{host: "nzxt", goos: "linux", want: []string{".config/systemd/user/lambe.service", "LAMBE_MACHINE=nzxt"}},
		{host: "macmini-andrew", goos: "darwin", want: []string{"Library/LaunchAgents/com.lambe.daemon.plist", "KeepAlive", "<string>macmini-andrew</string>"}},
		// Previewing a cross-host unit is allowed without touching that host's manager.
		{host: "macmini-andrew", goos: "linux", want: []string{"Library/LaunchAgents/com.lambe.daemon.plist", "KeepAlive"}},
	} {
		tc := tc
		t.Run(tc.host+"/"+tc.goos, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			f := &fakeSys{}
			var out bytes.Buffer
			if err := runService([]string{"install", "--host", tc.host, "--dry-run"}, f.env(tc.goos, home), &out); err != nil {
				t.Fatalf("dry-run: %v", err)
			}
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("dry-run output missing %q:\n%s", want, out.String())
				}
			}
			if !strings.HasPrefix(out.String(), "# would write ") {
				t.Errorf("dry-run output missing prefix: %q", out.String())
			}
			if len(f.calls) != 0 {
				t.Errorf("dry-run called service manager: %v", f.calls)
			}
			if entries, _ := os.ReadDir(home); len(entries) != 0 {
				t.Errorf("dry-run wrote into home: %v", entries)
			}
		})
	}
}

func TestServiceInstallHostRootWritesAndValidates(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		host     string
		goos     string
		unitRel  string
		want     []string
		wantTmp  bool
		wantLogs bool
	}{
		{
			name:     "systemd",
			host:     "nucbox",
			goos:     "linux",
			unitRel:  filepath.Join(".config", "systemd", "user", "lambe.service"),
			want:     []string{"Restart=on-failure", "Nice=10", `Environment="LAMBE_STATEAPI_ENABLE=true"`, `Environment="LAMBE_STATE_DIR=`},
			wantTmp:  true,
			wantLogs: false,
		},
		{
			name:     "launchd",
			host:     "macmini-andrew",
			goos:     "darwin",
			unitRel:  filepath.Join("Library", "LaunchAgents", "com.lambe.daemon.plist"),
			want:     []string{"<key>KeepAlive</key>", "<key>Nice</key>", "<string>true</string>", `LAMBE_STATE_DIR`},
			wantTmp:  true,
			wantLogs: true,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home, root := t.TempDir(), t.TempDir()
			cfg := writeConfig(t)
			stateDir := filepath.Join(t.TempDir(), "state")
			f := &fakeSys{}
			var out bytes.Buffer
			err := runService([]string{
				"install", "--host", tc.host, "--root", root, "--config", cfg, "--state-dir", stateDir,
			}, f.env(tc.goos, home), &out)
			if err != nil {
				t.Fatalf("install --root: %v", err)
			}
			unitPath := filepath.Join(root, tc.unitRel)
			data, err := os.ReadFile(unitPath) // #nosec G304 -- test temp file
			if err != nil {
				t.Fatalf("read installed unit: %v", err)
			}
			for _, want := range tc.want {
				if !strings.Contains(string(data), want) {
					t.Errorf("installed unit missing %q:\n%s", want, data)
				}
			}
			if !strings.Contains(string(data), stateDir) {
				t.Errorf("state dir %q missing from unit:\n%s", stateDir, data)
			}
			if tc.wantTmp {
				info, err := os.Stat(filepath.Join(home, ".cache", "lambe", "tmp"))
				if err != nil {
					t.Errorf("TMPDIR directory not created: %v", err)
				} else if info.Mode().Perm() != 0o750 {
					t.Errorf("TMPDIR mode = %#o, want 0o750", info.Mode().Perm())
				}
			}
			if tc.wantLogs {
				if _, err := os.Stat(filepath.Join(home, "Library", "Logs", "lambe")); err != nil {
					t.Errorf("launchd log directory not created: %v", err)
				}
			}
			if len(f.calls) != 0 {
				t.Errorf("root install called service manager: %v", f.calls)
			}
			// Round-trip through the validate subcommand.
			out.Reset()
			if err := runService([]string{"validate", "--host", tc.host, "--file", unitPath}, f.env(tc.goos, home), &out); err != nil {
				t.Fatalf("validate installed unit: %v", err)
			}
			// Reinstalling identical content works; changed content requires --force.
			if err := runService([]string{"install", "--host", tc.host, "--root", root, "--config", cfg, "--state-dir", stateDir}, f.env(tc.goos, home), &out); err != nil {
				t.Fatalf("reinstall identical: %v", err)
			}
			otherState := filepath.Join(t.TempDir(), "other-state")
			err = runService([]string{"install", "--host", tc.host, "--root", root, "--config", cfg, "--state-dir", otherState}, f.env(tc.goos, home), &out)
			if err == nil || !strings.Contains(err.Error(), "--force") {
				t.Errorf("different content reinstall = %v, want --force", err)
			}
		})
	}
}

func TestServiceInstallHostLiveOSMismatch(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	f := &fakeSys{}
	var out bytes.Buffer
	err := runService([]string{"install", "--host", "macmini-andrew", "--config", writeConfig(t)}, f.env("linux", home), &out)
	if err == nil || !strings.Contains(err.Error(), "darwin") {
		t.Fatalf("err = %v, want darwin mismatch", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("mismatched install called service manager: %v", f.calls)
	}
	err = runService([]string{"install", "--host", "nucbox", "--dry-run"}, f.env("darwin", home), &out)
	if err != nil {
		t.Errorf("cross-host dry-run failed: %v", err)
	}
}

func TestServiceHostRejectsConflicts(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		args []string
		want string
	}{
		{name: "unknown host render", args: []string{"render", "--host", "mini"}, want: "unknown host"},
		{name: "unknown host install", args: []string{"install", "--host", "mini"}, want: "unknown host"},
		{name: "missing host render", args: []string{"render"}, want: "--host is required"},
		{name: "missing host validate", args: []string{"validate"}, want: "--host is required"},
		{name: "label with host", args: []string{"install", "--host", "nucbox", "--label", "x"}, want: "--label cannot be combined with --host"},
		{name: "label render", args: []string{"render", "--host", "nucbox", "--label", "x"}, want: "--label is not supported"},
		{name: "manager conflict", args: []string{"render", "--host", "nucbox", "--manager", "launchd"}, want: "host nucbox uses systemd"},
		{name: "render file", args: []string{"render", "--host", "nucbox", "--file", "x"}, want: "--file is only supported"},
		{name: "validate output", args: []string{"validate", "--host", "nucbox", "--output", "x"}, want: "--output is only supported"},
		{name: "install binary", args: []string{"install", "--host", "nucbox", "--binary", "/x"}, want: "only supported on `lambe service render`"},
		{name: "status state dir", args: []string{"status", "--state-dir", "/x"}, want: "not supported on `lambe service status`"},
		{name: "render relative home", args: []string{"render", "--host", "nucbox", "--home", "rel"}, want: "--home must be an absolute path"},
		{name: "bad label", args: []string{"install", "--label", "bad label"}, want: "invalid --label"},
		{name: "json render", args: []string{"render", "--host", "nucbox", "--json"}, want: "--json is only supported"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			err := runService(tc.args, (&fakeSys{}).env("linux", home), &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("runService(%v) = %v, want containing %q", tc.args, err, tc.want)
			}
		})
	}
}

func TestServiceInstallHostDefaultPathsUseHomeSpecifier(t *testing.T) {
	t.Parallel()
	home, root := t.TempDir(), t.TempDir()
	cfgPath := filepath.Join(home, ".config", "lambe", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("harness: pi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &fakeSys{}
	var out bytes.Buffer
	if err := runService([]string{"install", "--host", "nucbox", "--root", root}, f.env("linux", home), &out); err != nil {
		t.Fatalf("install with default config: %v", err)
	}
	unitPath := filepath.Join(root, ".config", "systemd", "user", "lambe.service")
	// #nosec G304 -- test temp file.
	data, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `run --config "%h/.config/lambe/config.yaml"`) {
		t.Errorf("default config path not home-relative:\n%s", data)
	}
	// Explicit default config path normalizes the same way; explicit custom stays absolute.
	out.Reset()
	if err := runService([]string{"install", "--host", "nucbox", "--root", root, "--config", cfgPath}, f.env("linux", home), &out); err != nil {
		t.Fatalf("reinstall with explicit default config: %v", err)
	}
	// Rendering with explicit default path keeps %h too.
	out.Reset()
	if err := runService([]string{"render", "--host", "nucbox", "--home", home, "--config", cfgPath}, f.env("linux", home), &out); err != nil {
		t.Fatalf("render explicit default config: %v", err)
	}
	if !strings.Contains(out.String(), `run --config "%h/.config/lambe/config.yaml"`) {
		t.Errorf("render did not normalize default config:\n%s", out.String())
	}
}

func TestServiceHostStatusUsesHostManager(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	home := t.TempDir()
	f := &fakeSys{}
	var out bytes.Buffer
	if err := runService([]string{"install", "-root", root, "-config", writeConfig(t)}, f.env("linux", home), &out); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err := runService([]string{"status", "--host", "nucbox", "--root", root}, f.env("linux", home), &out)
	if err != nil {
		t.Fatalf("status with host: %v", err)
	}
	if !strings.Contains(out.String(), "manager: systemd") || !strings.Contains(out.String(), filepath.Join(root, ".config", "systemd", "user", "lambe.service")) {
		t.Errorf("status output = %q", out.String())
	}
}
