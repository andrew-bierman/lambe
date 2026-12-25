// SPDX-License-Identifier: GPL-3.0-or-later

package proc

import "errors"

// AgentRunEnv names the environment variable that carries the random marker
// of the supervised run an agent was spawned for. Its descendants inherit it,
// which lets crash recovery recognize them after the group leader exited.
// Treat the value as private: never log it.
const AgentRunEnv = "LAMBE_AGENT_RUN"

// ErrGroupUnverified means a process group has a live member that could not be
// proven to belong to the given run, so that member was not signaled.
var ErrGroupUnverified = errors.New("process group membership cannot be verified")
