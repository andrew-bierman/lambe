package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/andrew-bierman/lambe/internal/config"
)

// Disk headroom thresholds. Only a nearly full disk fails, so a small but
// working machine stays green.
const (
	diskFailBytes   = 256 << 20 // free space below this fails
	diskWarnBytes   = 2 << 30   // free space below this warns
	diskWarnDivisor = 10        // free space below 1/10 of the filesystem warns
	// daemonLogWarnBytes is the launchd log size that warns.
	daemonLogWarnBytes = 256 << 20
)

// checkDisk reports the free space behind the state directory and the local
// workspaces, and the size of the launchd log, which nothing rotates. All of
// them grow while the daemon works, and a full disk stops every run.
func checkDisk(ctx context.Context, e doctorEnv, cfg *config.Config) []checkResult {
	if e.diskFree == nil {
		return nil
	}
	type place struct{ name, path string }
	places := []place{{"state", e.stateDir}}
	if runsLocally(cfg) {
		places = append(places, place{"workspaces", cmp.Or(cfg.WorkspaceRoot, filepath.Join(e.stateDir, "workspaces"))})
	}

	// Places on one filesystem read the same, so they share an entry.
	type volume struct {
		names                []string
		status, detail, path string
	}
	var volumes []volume
	for _, p := range places {
		v := volume{names: []string{p.name}, path: existingAncestor(p.path)}
		free, total, err := e.diskFree(v.path)
		if err == nil && total == 0 {
			err = errors.New("the filesystem reports no size") // some virtual filesystems
		}
		if err != nil {
			v.status, v.detail = statusSkip, fmt.Sprintf("free space unknown (%v)", err)
		} else {
			v.status = diskStatus(free, total)
			v.detail = fmt.Sprintf("%s free of %s", formatSize(free), formatSize(total))
		}
		same := slices.IndexFunc(volumes, func(o volume) bool { return o.status == v.status && o.detail == v.detail })
		if same >= 0 {
			volumes[same].names = append(volumes[same].names, p.name)
			continue
		}
		volumes = append(volumes, v)
	}

	r := checkResult{Name: "disk", Status: statusSkip}
	var details, fixes []string
	for _, v := range volumes {
		r.Status = worseStatus(r.Status, v.status)
		details = append(details, strings.Join(v.names, " and ")+" "+v.detail)
		if v.status == statusWarn || v.status == statusFail {
			fixes = append(fixes, "free space on the filesystem holding "+v.path)
		}
	}
	if size := launchdLogSize(ctx, e); size > daemonLogWarnBytes {
		path := e.sys.logPath()
		r.Status = worseStatus(r.Status, statusWarn)
		details = append(details, fmt.Sprintf("daemon log %s is %s", path, formatSize(size)))
		fixes = append(fixes, fmt.Sprintf("truncate %s or add a newsyslog rule; launchd does not rotate it", path))
	}
	r.Detail, r.Fix = strings.Join(details, "; "), strings.Join(fixes, "; ")
	return []checkResult{r}
}

// diskStatus grades one filesystem's free space.
func diskStatus(free, total uint64) string {
	switch {
	case free < diskFailBytes:
		return statusFail
	case free < diskWarnBytes, free < total/diskWarnDivisor:
		return statusWarn
	default:
		return statusOK
	}
}

// worseStatus returns the more serious of two check outcomes.
func worseStatus(a, b string) string {
	order := []string{statusSkip, statusOK, statusWarn, statusFail}
	if slices.Index(order, b) > slices.Index(order, a) {
		return b
	}
	return a
}

// launchdLogSize returns the size of the log an installed launchd service
// writes, or zero when there is none. The systemd journal limits itself.
func launchdLogSize(ctx context.Context, e doctorEnv) uint64 {
	if e.sys.GOOS != "darwin" || !queryService(ctx, e.sys, "launchd", "", false).Installed {
		return 0
	}
	info, err := os.Stat(e.sys.logPath())
	if err != nil {
		return 0
	}
	return uint64(max(info.Size(), 0)) // #nosec G115 -- clamped to be non-negative
}

// existingAncestor returns path, or its nearest parent that exists: the state
// and workspace directories are created by the first run.
func existingAncestor(path string) string {
	for {
		if _, err := os.Stat(path); err == nil {
			return path
		}
		parent := filepath.Dir(path)
		if parent == path {
			return path
		}
		path = parent
	}
}

// formatSize renders a byte count in MiB or GiB, with a decimal for the small
// GiB values where it matters.
func formatSize(n uint64) string {
	switch {
	case n >= 10<<30:
		return fmt.Sprintf("%d GiB", n>>30)
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	default:
		return fmt.Sprintf("%d MiB", n>>20)
	}
}
