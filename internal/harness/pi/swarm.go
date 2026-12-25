package pi

import (
	"regexp"
	"strings"
	"time"
)

// Supervision of the pi-swarm extension.
//
// Pi reports ctx.hasUI as true in RPC mode, so pi-swarm takes its interactive
// path: the coordinator's turn ends right after the swarm starts, and the
// members keep working in the background. Pi's agent_settled then means only
// that the coordinator is idle. pi-swarm says whether the swarm is still going
// through a footer status, which reaches the driver as a setStatus request.
const (
	// swarmStatusKey is the footer status pi-swarm publishes under.
	swarmStatusKey = "swarm"
	// defaultSwarmGrace is how long the session must stay idle after the
	// swarm ends before a held turn completes: a last board post can still
	// start a coordinator turn.
	defaultSwarmGrace = time.Second
	// defaultSwarmStale is how old the last live status may be before a held
	// turn counts as silent. pi-swarm republishes the status on every member
	// event and at least once per monitor tick, which is every 30 seconds;
	// this allows for missing two ticks in a row.
	defaultSwarmStale = 90 * time.Second
)

// ansiSequence matches the CSI and OSC escape sequences a themed status
// carries.
var ansiSequence = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

// swarmLive reports whether a pi-swarm status describes a swarm that is still
// going. The text is "⬡ <plan id> <state>": only the state's last word is
// compared, because a plan id may itself contain "done" or "stopped". An empty
// status means that no swarm is shown.
func swarmLive(status string) bool {
	words := strings.Fields(ansiSequence.ReplaceAllString(status, ""))
	if len(words) == 0 {
		return false
	}
	last := words[len(words)-1]
	return last != "done" && last != "stopped"
}
