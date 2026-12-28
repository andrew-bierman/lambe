package ops

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestHostProfiles(t *testing.T) {
	t.Parallel()
	want := []HostServiceProfile{
		{Host: "nucbox", Machine: "nucbox", Manager: ManagerSystemd, UnitName: "lambe.service"},
		{Host: "nzxt", Machine: "nzxt", Manager: ManagerSystemd, UnitName: "lambe.service"},
		{Host: "macmini-andrew", Machine: "macmini-andrew", Manager: ManagerLaunchd, UnitName: "com.lambe.daemon"},
	}
	got := HostProfiles()
	if len(got) != len(want) {
		t.Fatalf("HostProfiles() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("HostProfiles()[%d] = %+v, want %+v", i, got[i], want[i])
		}
		profile, err := LookupHostProfile(want[i].Host)
		if err != nil || profile != want[i] {
			t.Errorf("LookupHostProfile(%q) = %+v, %v; want %+v", want[i].Host, profile, err, want[i])
		}
	}
	// Callers get a copy, not the package table.
	got[0].Host = "mutated"
	if HostProfiles()[0].Host != "nucbox" {
		t.Error("HostProfiles returned mutable backing storage")
	}
}

func TestLookupHostProfileErrors(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"", "  ", "mini", "omarchy", "macmini"} {
		_, err := LookupHostProfile(host)
		if err == nil {
			t.Errorf("LookupHostProfile(%q) succeeded", host)
			continue
		}
		for _, name := range []string{"nucbox", "nzxt", "macmini-andrew"} {
			if !strings.Contains(err.Error(), name) {
				t.Errorf("LookupHostProfile(%q) error %q does not name %s", host, err, name)
			}
		}
	}
}

func TestHostProfilePaths(t *testing.T) {
	t.Parallel()
	home := "/Users/tester"
	nucbox, _ := LookupHostProfile("nucbox")
	if got, want := nucbox.UnitPath(home), filepath.Join(home, ".config", "systemd", "user", "lambe.service"); got != want {
		t.Errorf("nucbox UnitPath = %q, want %q", got, want)
	}
	if got, want := nucbox.DefaultConfigPath(home), filepath.Join(home, ".config", "lambe", "config.yaml"); got != want {
		t.Errorf("nucbox DefaultConfigPath = %q, want %q", got, want)
	}
	mac, _ := LookupHostProfile("macmini-andrew")
	if got, want := mac.UnitPath(home), filepath.Join(home, "Library", "LaunchAgents", "com.lambe.daemon.plist"); got != want {
		t.Errorf("macmini UnitPath = %q, want %q", got, want)
	}
	if got, want := mac.DefaultConfigPath(home), filepath.Join(home, "Library", "Application Support", "lambe", "config.yaml"); got != want {
		t.Errorf("macmini DefaultConfigPath = %q, want %q", got, want)
	}
}

func TestRenderSystemdHosts(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"nucbox", "nzxt"} {
		host := host
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			home := "/home/" + host
			rendered, err := RenderService(host, ServiceRenderOptions{Home: home})
			if err != nil {
				t.Fatalf("RenderService(%s): %v", host, err)
			}
			if rendered.Manager != ManagerSystemd {
				t.Errorf("Manager = %q", rendered.Manager)
			}
			if rendered.UnitName != "lambe.service" || rendered.UnitPath != filepath.Join(home, ".config", "systemd", "user", "lambe.service") {
				t.Errorf("unit = %q at %q", rendered.UnitName, rendered.UnitPath)
			}
			if err := rendered.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
			wants := []string{
				"host " + host,
				"[Unit]",
				"[Service]",
				"[Install]",
				"Nice=10",
				"Restart=on-failure",
				"TimeoutStopSec=45",
				"SuccessExitStatus=3",
				"WantedBy=default.target",
				`Environment="PATH=%h/.local/bin:`,
				`Environment="TMPDIR=%h/.cache/lambe/tmp"`,
				`Environment="LAMBE_STATEAPI_ENABLE=true"`,
				`Environment="LAMBE_MACHINE=` + host + `"`,
				`ExecStartPre=/usr/bin/mkdir -p "%h/.cache/lambe/tmp"`,
				`ExecStart="%h/.local/bin/lambe" run --config "%h/.config/lambe/config.yaml"`,
			}
			for _, want := range wants {
				if !strings.Contains(rendered.Content, want) {
					t.Errorf("systemd unit missing %q:\n%s", want, rendered.Content)
				}
			}
			if strings.Contains(rendered.Content, "GC_MAC_XCODE_LOCK") {
				t.Error("systemd unit references GC_MAC_XCODE_LOCK")
			}
		})
	}
}

func TestRenderSystemdEscapesAndOverrides(t *testing.T) {
	t.Parallel()
	home := "/home/tester"
	rendered, err := RenderService("nucbox", ServiceRenderOptions{
		Home:      home,
		Binary:    `/opt/lambe tools/100% lambe`,
		Config:    `/cfg/a$b 100%.yaml`,
		ExtraPath: "/opt/custom/bin:/opt/custom/bin",
		StateDir:  `/state/100% lame`,
	})
	if err != nil {
		t.Fatalf("RenderService: %v", err)
	}
	content := rendered.Content
	for _, want := range []string{
		`ExecStart="/opt/lambe tools/100%% lambe" run --config "/cfg/a$$b 100%%.yaml"`,
		`Environment="PATH=%h/.local/bin:`,
		`/opt/custom/bin`,
		`Environment="LAMBE_STATE_DIR=/state/100%% lame"`,
	} {
		if !strings.Contains(content, want) {
			t.Errorf("unit missing %q:\n%s", want, content)
		}
	}
	if strings.Count(content, "/opt/custom/bin") != 1 {
		t.Errorf("extra path was not deduplicated:\n%s", content)
	}
	if err := rendered.Validate(); err != nil {
		t.Fatalf("Validate escaped unit: %v", err)
	}
}

func TestRenderSystemdPathOverride(t *testing.T) {
	t.Parallel()
	path := "%h/.local/bin:%h/.local/share/mise/shims:/custom/bin"
	rendered, err := RenderService("nzxt", ServiceRenderOptions{Home: "/home/nzxt", Path: path})
	if err != nil {
		t.Fatalf("RenderService: %v", err)
	}
	if !strings.Contains(rendered.Content, `Environment="PATH=`+path+`"`) {
		t.Errorf("PATH override missing:\n%s", rendered.Content)
	}
	rendered, err = RenderService("nzxt", ServiceRenderOptions{Home: "/home/nzxt", Path: path, ExtraPath: "/extra/bin"})
	if err != nil {
		t.Fatalf("RenderService with extra path: %v", err)
	}
	if !strings.Contains(rendered.Content, `/custom/bin:/extra/bin`) {
		t.Errorf("extra path not appended:\n%s", rendered.Content)
	}
	if _, err := RenderService("nzxt", ServiceRenderOptions{Home: "/home/nzxt", Path: "/custom/bin"}); err == nil {
		t.Error("RenderService accepted a PATH without %h/.local/bin and mise shims")
	}
}

func TestRenderRejectsBadInputs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		host string
		opts ServiceRenderOptions
		want string
	}{
		{name: "unknown host", host: "mini", opts: ServiceRenderOptions{Home: "/home/x"}, want: "unknown host"},
		{name: "relative home", host: "nucbox", opts: ServiceRenderOptions{Home: "relative"}, want: "absolute"},
		{name: "empty home", host: "nucbox", opts: ServiceRenderOptions{}, want: "absolute"},
		{name: "systemd quote binary", host: "nucbox", opts: ServiceRenderOptions{Home: "/home/x", Binary: `/bin/"lambe"`}, want: "binary"},
		{name: "systemd backslash", host: "nucbox", opts: ServiceRenderOptions{Home: "/home/x", Config: `/cfg\a.yaml`}, want: "config"},
		{name: "newline binary", host: "nucbox", opts: ServiceRenderOptions{Home: "/home/x", Binary: "/bin/lambe\nx"}, want: "newlines"},
		{name: "newline config", host: "macmini-andrew", opts: ServiceRenderOptions{Home: "/Users/x", Config: "/cfg\nx"}, want: "newlines"},
		{name: "nul log", host: "macmini-andrew", opts: ServiceRenderOptions{Home: "/Users/x", Log: "/log\x00x"}, want: "NUL"},
		{name: "quote env state dir", host: "nucbox", opts: ServiceRenderOptions{Home: "/home/x", StateDir: `/state/"x`}, want: "LAMBE_STATE_DIR"},
		{name: "relative state dir", host: "nucbox", opts: ServiceRenderOptions{Home: "/home/x", StateDir: "state"}, want: "state dir must be an absolute path"},
		{name: "relative binary", host: "nucbox", opts: ServiceRenderOptions{Home: "/home/x", Binary: "bin/lambe"}, want: "binary must be an absolute path"},
		{name: "relative config launchd", host: "macmini-andrew", opts: ServiceRenderOptions{Home: "/Users/x", Config: "config.yaml"}, want: "config must be an absolute path"},
		{name: "relative log", host: "macmini-andrew", opts: ServiceRenderOptions{Home: "/Users/x", Log: "daemon.log"}, want: "log must be an absolute path"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := RenderService(tc.host, tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestRenderLaunchdMacmini(t *testing.T) {
	t.Parallel()
	home := "/Users/andrewbierman"
	rendered, err := RenderService("macmini-andrew", ServiceRenderOptions{Home: home, StateDir: "/Users/andrewbierman/.local/state/lambe"})
	if err != nil {
		t.Fatalf("RenderService: %v", err)
	}
	if rendered.Manager != ManagerLaunchd || rendered.UnitName != "com.lambe.daemon" {
		t.Errorf("manager/unit = %q / %q", rendered.Manager, rendered.UnitName)
	}
	if want := filepath.Join(home, "Library", "LaunchAgents", "com.lambe.daemon.plist"); rendered.UnitPath != want {
		t.Errorf("UnitPath = %q, want %q", rendered.UnitPath, want)
	}
	if err := rendered.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	wants := []string{
		`<?xml version="1.0" encoding="UTF-8"?>`,
		`<!DOCTYPE plist`,
		"host macmini-andrew",
		"xcode-run",
		"gh-runner-slot-lock.sh",
		"mac-xcode",
		`<key>Label</key>`,
		`<string>com.lambe.daemon</string>`,
		`<string>run</string>`,
		`<string>--config</string>`,
		`<key>KeepAlive</key>`,
		`<key>RunAtLoad</key>`,
		`<key>Nice</key>`,
		`<integer>10</integer>`,
		`<key>LowPriorityIO</key>`,
		`<key>ProcessType</key>`,
		`<string>Background</string>`,
		`<key>ExitTimeOut</key>`,
		`<integer>45</integer>`,
		`<key>ThrottleInterval</key>`,
		`<key>TMPDIR</key>`,
		`<string>` + filepath.Join(home, ".cache", "lambe", "tmp") + `</string>`,
		`<string>true</string>`,
		`<key>LAMBE_MACHINE</key>`,
		`<string>macmini-andrew</string>`,
		`<string>` + filepath.Join(home, ".local", "bin", "lambe") + `</string>`,
		`<string>` + filepath.Join(home, "Library", "Application Support", "lambe", "config.yaml") + `</string>`,
		`<string>` + filepath.Join(home, "Library", "Logs", "lambe", "daemon.log") + `</string>`,
		filepath.Join(home, "Code", "gascity-config", "runtime", "mac-tools", "bin"),
		filepath.Join(home, ".local", "share", "mise", "shims"),
		`<string>/Users/andrewbierman/.local/state/lambe</string>`,
	}
	for _, want := range wants {
		if !strings.Contains(rendered.Content, want) {
			t.Errorf("plist missing %q:\n%s", want, rendered.Content)
		}
	}
	if strings.Contains(rendered.Content, "<key>GC_MAC_XCODE_LOCK</key>") {
		t.Error("plist sets GC_MAC_XCODE_LOCK")
	}
}

func TestRenderLaunchdEscapesXML(t *testing.T) {
	t.Parallel()
	home := "/Users/a&b"
	rendered, err := RenderService("macmini-andrew", ServiceRenderOptions{
		Home:      home,
		Binary:    "/opt/lambe&tools/lambe",
		Config:    "/cfg/a&b<c>.yaml",
		StateDir:  "/state/a&b",
		ExtraPath: "/extra/<tools>",
	})
	if err != nil {
		t.Fatalf("RenderService: %v", err)
	}
	content := rendered.Content
	for _, want := range []string{
		`<string>/opt/lambe&amp;tools/lambe</string>`,
		`<string>/cfg/a&amp;b&lt;c&gt;.yaml</string>`,
		`<string>/state/a&amp;b</string>`,
		`/extra/&lt;tools&gt;`,
	} {
		if !strings.Contains(content, want) {
			t.Errorf("escaped plist missing %q:\n%s", want, content)
		}
	}
	if err := rendered.Validate(); err != nil {
		t.Fatalf("Validate escaped plist: %v", err)
	}
}

func TestRenderLaunchdPathOverride(t *testing.T) {
	t.Parallel()
	home := "/Users/tester"
	path := defaultLaunchdPath(home, "") + ":/custom/bin"
	rendered, err := RenderService("macmini-andrew", ServiceRenderOptions{Home: home, Path: path, ExtraPath: "/extra/bin"})
	if err != nil {
		t.Fatalf("RenderService: %v", err)
	}
	if !strings.Contains(rendered.Content, "<string>"+path+":/extra/bin</string>") {
		t.Errorf("PATH override missing:\n%s", rendered.Content)
	}
	if _, err := RenderService("macmini-andrew", ServiceRenderOptions{Home: home, Path: path, ExtraPath: "/extra/bin:/custom/bin"}); err != nil {
		t.Fatalf("duplicate extra path rejected: %v", err)
	}
	if _, err := RenderService("macmini-andrew", ServiceRenderOptions{Home: home, Path: "/custom/bin"}); err == nil {
		t.Error("RenderService accepted a PATH without the xcode guard and mise shims")
	}
}

func TestValidateSystemdRejectsTamperedUnits(t *testing.T) {
	t.Parallel()
	base, err := RenderService("nucbox", ServiceRenderOptions{Home: "/home/nucbox"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{name: "empty", content: "", want: "empty"},
		{name: "missing service section", content: strings.Replace(base.Content, "[Service]", "[Other]", 1), want: "[Service]"},
		{name: "wrong restart", content: strings.Replace(base.Content, "\nRestart=on-failure\n", "\nRestart=always\n", 1), want: "Restart"},
		{name: "wrong nice", content: strings.Replace(base.Content, "\nNice=10\n", "\nNice=0\n", 1), want: "Nice"},
		{name: "missing stateapi", content: strings.Replace(base.Content, "Environment=\"LAMBE_STATEAPI_ENABLE=true\"\n", "", 1), want: "LAMBE_STATEAPI_ENABLE"},
		{name: "wrong machine", content: strings.Replace(base.Content, "Environment=\"LAMBE_MACHINE=nucbox\"", "Environment=\"LAMBE_MACHINE=nzxt\"", 1), want: "LAMBE_MACHINE"},
		{name: "absolute tmpdir", content: strings.Replace(base.Content, "%h/.cache/lambe/tmp", "/home/nucbox/.cache/lambe/tmp", 1), want: "TMPDIR"},
		{name: "unescaped percent", content: strings.Replace(base.Content, "%h/.local/bin", "%h/.local/100%/bin", 1), want: "unescaped"},
		{name: "missing install", content: base.Content[:strings.Index(base.Content, "[Install]")], want: "[Install]"},
		{name: "malformed directive", content: base.Content + "\nnot a directive\n", want: "missing '='"},
		{name: "duplicate nice", content: strings.Replace(base.Content, "\nNice=10\n", "\nNice=10\nNice=10\n", 1), want: "Nice"},
		{name: "missing mkdir", content: strings.Replace(base.Content, `ExecStartPre=/usr/bin/mkdir -p "%h/.cache/lambe/tmp"`, "ExecStartPre=/bin/true", 1), want: "ExecStartPre"},
		{name: "bad execstart", content: strings.Replace(base.Content, "run --config", "run", 1), want: "ExecStart"},
		{name: "unterminated env quote", content: strings.Replace(base.Content, `Environment="PATH=%h/.local/bin:`, `Environment="PATH=%h/.local/bin`, 1), want: "environment"},
		{name: "duplicate env", content: strings.Replace(base.Content, `Environment="LAMBE_STATEAPI_ENABLE=true"`, "Environment=\"LAMBE_STATEAPI_ENABLE=true\"\nEnvironment=\"LAMBE_STATEAPI_ENABLE=true\"", 1), want: "duplicate"},
		{name: "xcode lock env", content: strings.Replace(base.Content, `Environment="LAMBE_STATEAPI_ENABLE=true"`, "Environment=\"GC_MAC_XCODE_LOCK=/tmp/l\"\nEnvironment=\"LAMBE_STATEAPI_ENABLE=true\"", 1), want: "GC_MAC_XCODE_LOCK"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateService("nucbox", tc.content)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ValidateService() = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestValidateLaunchdRejectsTamperedPlists(t *testing.T) {
	t.Parallel()
	home := "/Users/tester"
	base, err := RenderService("macmini-andrew", ServiceRenderOptions{Home: home})
	if err != nil {
		t.Fatal(err)
	}
	replace := func(old, replacement string) string {
		return strings.Replace(base.Content, old, replacement, 1)
	}
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{name: "empty", content: "", want: "empty"},
		{name: "malformed xml", content: strings.Replace(base.Content, "</dict>", "", 1), want: "plist"},
		{name: "not plist root", content: "<root><dict/></root>", want: "root element"},
		{name: "empty plist", content: "<plist version=\"1.0\"></plist>", want: "empty"},
		{name: "two values", content: strings.Replace(base.Content, "<dict>", "<dict><dict>", 1), want: "plist"},
		{name: "missing keepalive", content: replace("<key>KeepAlive</key>\n    <true/>\n", ""), want: "KeepAlive"},
		{name: "keepalive false", content: replace("<key>KeepAlive</key>\n    <true/>", "<key>KeepAlive</key>\n    <false/>"), want: "KeepAlive"},
		{name: "keepalive string", content: replace("<key>KeepAlive</key>\n    <true/>", "<key>KeepAlive</key>\n    <string>true</string>"), want: "KeepAlive"},
		{name: "wrong nice", content: replace("<key>Nice</key>\n    <integer>10</integer>", "<key>Nice</key>\n    <integer>0</integer>"), want: "Nice"},
		{name: "wrong label", content: replace("<string>com.lambe.daemon</string>", "<string>com.lambe.other</string>"), want: "Label"},
		{name: "wrong machine", content: replace("<string>macmini-andrew</string>", "<string>nucbox</string>"), want: "LAMBE_MACHINE"},
		{name: "stateapi off", content: replace("<string>true</string>", "<string>false</string>"), want: "LAMBE_STATEAPI_ENABLE"},
		{name: "tmpdir outside cache", content: replace(filepath.Join(home, ".cache", "lambe", "tmp"), "/tmp/lambe"), want: "TMPDIR"},
		{name: "tmpdir under different home", content: replace(filepath.Join(home, ".cache", "lambe", "tmp"), "/Users/other/.cache/lambe/tmp"), want: "TMPDIR"},
		{name: "missing guard path", content: replace(filepath.Join(home, "Code", "gascity-config", "runtime", "mac-tools", "bin")+":", ""), want: "PATH"},
		{name: "missing mise shims", content: replace(":"+filepath.Join(home, ".local", "share", "mise", "shims"), ""), want: "PATH"},
		{name: "lock held", content: replace("<key>EnvironmentVariables</key>\n    <dict>", "<key>EnvironmentVariables</key>\n    <dict>\n        <key>GC_MAC_XCODE_LOCK</key>\n        <string>/tmp/l</string>"), want: "GC_MAC_XCODE_LOCK"},
		{name: "lock wrapper arg", content: replace("<string>run</string>", "<string>gh-runner-slot-lock.sh</string>"), want: "slot lock"},
		{name: "mac-xcode arg", content: replace("<string>run</string>", "<string>mac-xcode</string>"), want: "slot lock"},
		{name: "log on external volume", content: replace(filepath.Join(home, "Library", "Logs", "lambe", "daemon.log"), "/Volumes/CrucialX10/lambe/daemon.log"), want: "boot volume"},
		{name: "log outside lambe dir", content: replace(filepath.Join(home, "Library", "Logs", "lambe", "daemon.log"), filepath.Join(home, "Library", "Logs", "other.log")), want: "StandardOutPath"},
		{name: "duplicate key", content: replace("<key>Nice</key>\n    <integer>10</integer>", "<key>Nice</key>\n    <integer>10</integer>\n    <key>Nice</key>\n    <integer>10</integer>"), want: "duplicate key"},
		{name: "duplicate env key", content: replace("<key>HOME</key>", "<key>HOME</key>\n        <string>/Users/tester</string>\n        <key>HOME</key>"), want: "duplicate key"},
		{name: "bad integer", content: replace("<integer>10</integer>", "<integer>ten</integer>"), want: "integer"},
		{name: "wrong arg count", content: replace("        <string>run</string>\n", ""), want: "ProgramArguments"},
		{name: "bad program", content: replace("<string>run</string>", "<string>status</string>"), want: "ProgramArguments"},
		{name: "relative home", content: replace("<string>"+home+"</string>", "<string>tester</string>"), want: "HOME"},
		{name: "bad env type", content: replace("<key>EnvironmentVariables</key>\n    <dict>", "<key>EnvironmentVariables</key>\n    <string>not-a-dict</string>\n    <key>Extra</key>\n    <dict>"), want: "EnvironmentVariables"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateService("macmini-andrew", tc.content)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ValidateService() = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestValidateServiceUnknownHost(t *testing.T) {
	t.Parallel()
	if err := ValidateService("bogus", "<plist/>"); err == nil || !strings.Contains(err.Error(), "unknown host") {
		t.Errorf("ValidateService unknown host = %v", err)
	}
}
