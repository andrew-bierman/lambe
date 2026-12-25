// SPDX-License-Identifier: GPL-3.0-or-later

// Package clistream drives coding agents whose command line speaks
// newline-delimited JSON on stdin and stdout: Claude Code
// (`claude -p --input-format stream-json --output-format stream-json`) and
// Antigravity (`agy --input-format stream-json --output-format stream-json`).
//
// Both keep one process open for a whole conversation, accept one JSON line
// per user message, and end every turn with a result line. One engine owns
// what they share (process, turns, watchdog, shutdown). A small dialect per
// CLI owns the wire format: flags, handshake, message encoding, and decoding.
//
// # Permissions
//
// The driver adds no permission flags. The agent's own settings decide what it
// may do, as with ACP agents, and a request that would need a person is denied
// because nobody is there to answer it. Widen or narrow that with flags in a
// profile command, for example `[claude, --permission-mode, auto]`.
package clistream
