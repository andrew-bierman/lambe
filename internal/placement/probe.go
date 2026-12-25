package placement

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/remote"
)

// Health is what one successful probe learned about a host.
type Health struct {
	// Load is the one-minute load average.
	Load float64
	// CPUs is the number of online processors. Zero means the load per CPU
	// is unknown, which never counts as overloaded.
	CPUs int
}

// Probe checks one host. Any error means the host is offline.
type Probe func(ctx context.Context, host config.Host) (Health, error)

// probeScript reports the CPU count and load average. Linux has
// /proc/loadavg; macOS has the vm.loadavg sysctl, whose directory is often
// missing from a non-login PATH. Markers keep shell startup noise apart.
const probeScript = `LC_ALL=C; export LC_ALL
PATH="$PATH:/usr/bin:/bin:/usr/sbin:/sbin"; export PATH
cpus=$(getconf _NPROCESSORS_ONLN 2>/dev/null || sysctl -n hw.ncpu 2>/dev/null)
load=$(cat /proc/loadavg 2>/dev/null || sysctl -n vm.loadavg 2>/dev/null || uptime 2>/dev/null)
printf '\nlambe-cpus=%s\nlambe-load=%s\n' "$cpus" "$load"
`

// SSHProbe returns a Probe that runs a small portable script over each host's
// transport. A host that answers with unusable numbers is online with unknown
// load.
func SSHProbe(transport func(host config.Host) (remote.Transport, error)) Probe {
	return func(ctx context.Context, host config.Host) (Health, error) {
		tr, err := transport(host)
		if err != nil {
			return Health{}, err
		}
		res, err := tr.Run(ctx, remote.Command{Script: probeScript})
		if err != nil {
			return Health{}, err
		}
		if res.ExitCode != 0 {
			// The script itself always succeeds, so the account's shell did
			// not run it and would not run an agent either.
			message := strings.Join(strings.Fields(string(res.Stdout)+" "+string(res.Stderr)), " ")
			return Health{}, fmt.Errorf("host cannot run commands: exit status %d: %.200q", res.ExitCode, message)
		}
		return parseHealth(string(res.Stdout)), nil
	}
}

func parseHealth(out string) Health {
	var cpus int
	load := math.NaN()
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		if value, ok := strings.CutPrefix(line, "lambe-cpus="); ok {
			cpus, _ = strconv.Atoi(strings.TrimSpace(value))
		} else if value, ok := strings.CutPrefix(line, "lambe-load="); ok {
			load = parseLoad(value)
		}
	}
	if cpus <= 0 || math.IsNaN(load) || math.IsInf(load, 0) || load < 0 {
		return Health{}
	}
	return Health{Load: load, CPUs: cpus}
}

// parseLoad reads the first load average from /proc/loadavg ("0.52 0.58 …"),
// vm.loadavg ("{ 1.23 1.20 1.10 }"), or uptime ("load average: 0.52, 0.58, …"
// on Linux, "load averages: 1.23 1.20 1.10" on macOS). Some systems ignore
// LC_ALL and print decimal commas. It returns NaN when there is none.
func parseLoad(text string) float64 {
	if _, after, ok := strings.Cut(text, "load average"); ok {
		_, text, _ = strings.Cut(after, ":")
	}
	fields := strings.Fields(strings.Trim(strings.TrimSpace(text), "{}"))
	if len(fields) == 0 {
		return math.NaN()
	}
	load, err := strconv.ParseFloat(strings.ReplaceAll(strings.TrimRight(fields[0], ","), ",", "."), 64)
	if err != nil {
		return math.NaN()
	}
	return load
}
