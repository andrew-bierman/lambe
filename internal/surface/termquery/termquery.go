// Package termquery keeps Bubble Tea from questioning the terminal while the
// program starts.
//
// Bubble Tea asks the terminal for its background color from an init function
// and waits up to five seconds for the answer. Every lambe command links it,
// so each one, not only the dashboard, would write escape sequences to the
// terminal and stall when nothing answers. Lip Gloss skips the question once
// a background is set, and the dashboard sets the real one before it draws.
//
// Import this package for its side effect. Go initializes packages that are
// ready in import path order, so this one, which needs only Lip Gloss, runs
// before Bubble Tea. It must not import anything else.
package termquery

import "github.com/charmbracelet/lipgloss"

func init() { lipgloss.SetHasDarkBackground(true) }
