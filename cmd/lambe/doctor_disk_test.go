package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	mib = uint64(1) << 20
	gib = uint64(1) << 30
)

func TestDiskStatusBoundaries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		free, total uint64
		want        string
	}{
		{"empty", 0, 100 * gib, statusFail},
		{"just below the failure floor", 256*mib - 1, 100 * gib, statusFail},
		{"at the failure floor", 256 * mib, 100 * gib, statusWarn},
		{"just below 2 GiB", 2*gib - 1, 10 * gib, statusWarn},
		{"at 2 GiB on a small disk", 2 * gib, 10 * gib, statusOK},
		{"just below a tenth", 10*gib - 1, 100 * gib, statusWarn},
		{"at a tenth", 10 * gib, 100 * gib, statusOK},
		{"plenty", 90 * gib, 100 * gib, statusOK},
	} {
		if got := diskStatus(tc.free, tc.total); got != tc.want {
			t.Errorf("%s: %d of %d = %s, want %s", tc.name, tc.free, tc.total, got, tc.want)
		}
	}
}

func TestFormatSize(t *testing.T) {
	t.Parallel()
	for n, want := range map[uint64]string{
		0: "0 MiB", 255 * mib: "255 MiB", gib: "1.0 GiB", 3 * gib / 2: "1.5 GiB", 10 * gib: "10 GiB", 460*gib + mib: "460 GiB",
	} {
		if got := formatSize(n); got != want {
			t.Errorf("formatSize(%d) = %q, want %q", n, got, want)
		}
	}
}

// diskFixture has a state directory and a separate workspace root, so the two
// can sit on different fake filesystems.
func diskFixture(t *testing.T) (f *doctorFixture, workspaces string) {
	t.Helper()
	workspaces = t.TempDir()
	f = newDoctorFixture(t, "workspace:\n  root: "+workspaces+"\n")
	must(t, os.MkdirAll(f.env.stateDir, 0o750))
	return f, workspaces
}

func TestCheckDisk(t *testing.T) {
	t.Parallel()
	type reading struct {
		free, total uint64
		err         error
	}
	for name, tc := range map[string]struct {
		state, workspaces reading
		status, detail    string
		// low names the places the fix must mention.
		low []string
	}{
		"same filesystem": {
			state: reading{free: 41 * gib, total: 460 * gib}, workspaces: reading{free: 41 * gib, total: 460 * gib},
			status: statusWarn, detail: "state and workspaces 41 GiB free of 460 GiB", low: []string{"state"},
		},
		"same filesystem while a run writes": {
			state: reading{free: 90 * gib, total: 460 * gib}, workspaces: reading{free: 90*gib + 5*mib, total: 460 * gib},
			status: statusOK, detail: "state and workspaces 90 GiB free of 460 GiB",
		},
		"separate filesystems": {
			state: reading{free: 41 * gib, total: 100 * gib}, workspaces: reading{free: 700 * gib, total: 900 * gib},
			status: statusOK, detail: "state 41 GiB free of 100 GiB; workspaces 700 GiB free of 900 GiB",
		},
		"workspaces low": {
			state: reading{free: 41 * gib, total: 100 * gib}, workspaces: reading{free: gib, total: 5 * gib},
			status: statusWarn, detail: "workspaces 1.0 GiB free of 5.0 GiB", low: []string{"workspaces"},
		},
		"the worst place decides": {
			state: reading{free: 100 * mib, total: 100 * gib}, workspaces: reading{free: gib, total: 5 * gib},
			status: statusFail, detail: "state 100 MiB free of 100 GiB", low: []string{"state", "workspaces"},
		},
		"one place unreadable": {
			state: reading{free: 41 * gib, total: 100 * gib}, workspaces: reading{err: errors.New("denied")},
			status: statusOK, detail: "workspaces free space unknown (denied)",
		},
		"nothing readable": {
			state: reading{err: errors.ErrUnsupported}, workspaces: reading{err: errors.ErrUnsupported},
			status: statusSkip, detail: "state and workspaces free space unknown",
		},
		"filesystem without a size": {
			status: statusSkip, detail: "free space unknown",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, workspaces := diskFixture(t)
			paths := map[string]string{"state": f.env.stateDir, "workspaces": workspaces}
			f.env.diskFree = func(path string) (uint64, uint64, error) {
				switch path {
				case f.env.stateDir:
					return tc.state.free, tc.state.total, tc.state.err
				case workspaces:
					return tc.workspaces.free, tc.workspaces.total, tc.workspaces.err
				}
				t.Errorf("measured unexpected path %s", path)
				return 0, 0, errors.New("unexpected path")
			}
			got := checkDisk(t.Context(), f.env, f.cfg)
			if len(got) != 1 || got[0].Name != "disk" || got[0].Status != tc.status || !strings.Contains(got[0].Detail, tc.detail) {
				t.Fatalf("disk = %+v, want %s with %q", got, tc.status, tc.detail)
			}
			if len(tc.low) == 0 && got[0].Fix != "" {
				t.Errorf("fix %q for a disk with room", got[0].Fix)
			}
			for _, place := range tc.low {
				if !strings.Contains(got[0].Fix, paths[place]) {
					t.Errorf("fix %q does not name %s", got[0].Fix, paths[place])
				}
			}
		})
	}
}

func TestCheckDiskSkipsWithoutSeam(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "")
	if got := checkDisk(t.Context(), f.env, f.cfg); got != nil {
		t.Errorf("no disk seam must skip the check, got %+v", got)
	}
}

// Before the first run neither directory exists; the check measures the
// filesystem they would be created on.
func TestDoctorDiskBeforeFirstRun(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "")
	parent := filepath.Dir(f.env.stateDir)
	f.env.diskFree = func(path string) (uint64, uint64, error) {
		if path != parent {
			t.Errorf("measured %s, want the existing parent %s", path, parent)
		}
		return 50 * gib, 100 * gib, nil
	}
	r := doctorResult(t, diagnose(t.Context(), f.env, f.configPath), "disk")
	if r.Status != statusOK || !strings.HasPrefix(r.Detail, "state and workspaces 50 GiB free") {
		t.Errorf("disk = %+v", r)
	}
}

func TestCheckDiskIgnoresWorkspacesOnWorkerHosts(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "worker: {local: false}\nhosts:\n  - {name: box, transport: ssh, worker: true}\n")
	f.env.diskFree = func(string) (uint64, uint64, error) { return 50 * gib, 100 * gib, nil }
	got := checkDisk(t.Context(), f.env, f.cfg)
	if len(got) != 1 || got[0].Detail != "state 50 GiB free of 100 GiB" {
		t.Errorf("disk = %+v, want the state directory only", got)
	}
}

func TestCheckDiskWarnsOnLargeLaunchdLog(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		goos      string
		installed bool
		size      int64
		want      string
	}{
		{"large", "darwin", true, 256<<20 + 1, statusWarn},
		{"at the limit", "darwin", true, 256 << 20, statusOK},
		{"no log yet", "darwin", true, -1, statusOK},
		{"service not installed", "darwin", false, 256<<20 + 1, statusOK},
		{"not launchd", "linux", true, 256<<20 + 1, statusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newDoctorFixture(t, "")
			f.env.sys.GOOS = tc.goos
			f.env.diskFree = func(string) (uint64, uint64, error) { return 50 * gib, 100 * gib, nil }
			if tc.installed {
				unit := f.env.sys.unitPath("launchd", "")
				must(t, os.MkdirAll(filepath.Dir(unit), 0o750))
				must(t, os.WriteFile(unit, []byte("<plist/>"), 0o600))
			}
			log := f.env.sys.logPath()
			if tc.size >= 0 {
				must(t, os.MkdirAll(filepath.Dir(log), 0o750))
				must(t, os.WriteFile(log, nil, 0o600))
				must(t, os.Truncate(log, tc.size)) // sparse: takes no real space
			}
			got := checkDisk(t.Context(), f.env, f.cfg)
			if len(got) != 1 || got[0].Status != tc.want {
				t.Fatalf("disk = %+v, want %s", got, tc.want)
			}
			if tc.want == statusWarn && (!strings.Contains(got[0].Detail, "daemon log "+log+" is 256 MiB") || !strings.Contains(got[0].Fix, "newsyslog")) {
				t.Errorf("disk = %+v, want the log and a rotation hint", got[0])
			}
		})
	}
}

// The real probe must answer for a directory that exists.
func TestDiskFreeSpace(t *testing.T) {
	t.Parallel()
	free, total, err := diskFreeSpace(t.TempDir())
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skip("no free space probe on this platform")
	}
	must(t, err)
	if total == 0 || free > total {
		t.Errorf("free %d of %d", free, total)
	}
}
