// SPDX-License-Identifier: GPL-3.0-or-later

package daemon

import (
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// The loop can only park a refused run if the wrapper gives up the tracker.
func TestFilteredTrackerUnwrapsToParker(t *testing.T) {
	var wrapped tracker.Tracker = &FilteredTracker{Tracker: &tracker.Local{}}
	u, ok := wrapped.(interface{ Unwrap() tracker.Tracker })
	if !ok {
		t.Fatal("FilteredTracker does not unwrap")
	}
	if _, ok := u.Unwrap().(tracker.Parker); !ok {
		t.Fatal("unwrapped tracker cannot park")
	}
}
