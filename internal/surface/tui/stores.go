package tui

import (
	"fmt"
	"strings"

	"github.com/andrew-bierman/lambe/internal/daemon"
)

// maxBannerStores bounds how many unavailable stores the banner explains.
const maxBannerStores = 3

// combined reports whether the snapshot spans several task stores, in which
// case issue IDs are "<store>/<issue>" and no task action is offered.
func (m *Model) combined() bool { return len(m.snapshot.Stores) > 0 }

// troubledStores lists the stores that are down or whose last scan failed.
func (m *Model) troubledStores() (stores []daemon.LiveStore, down, failing int) {
	for _, s := range m.snapshot.Stores {
		if s.State == daemon.StoreDown {
			down++
			stores = append(stores, s)
		}
		if s.State == daemon.StoreFailing {
			failing++
			stores = append(stores, s)
		}
	}
	return stores, down, failing
}

// storesLabel is the header segment for a combined snapshot: how many stores
// it spans, how many wait for a worker slot, and how many are unavailable.
func (m *Model) storesLabel() string {
	waiting := 0
	for _, s := range m.snapshot.Stores {
		if s.State == daemon.StoreWaiting {
			waiting++
		}
	}
	parts := []string{fmt.Sprintf("%d stores", len(m.snapshot.Stores))}
	if waiting > 0 {
		parts = append(parts, fmt.Sprintf("%d waiting for a slot", waiting))
	}
	if trouble := m.storeTrouble(); trouble != "" {
		parts = append(parts, trouble)
	}
	return strings.Join(parts, " · ")
}

// storeTrouble counts the unavailable stores in words, or is empty.
func (m *Model) storeTrouble() string {
	_, down, failing := m.troubledStores()
	var parts []string
	if down > 0 {
		parts = append(parts, fmt.Sprintf("%d down", down))
	}
	if failing > 0 {
		parts = append(parts, fmt.Sprintf("%d failing", failing))
	}
	return strings.Join(parts, ", ")
}

// storeBanner explains the unavailable stores of an otherwise healthy daemon.
func (m *Model) storeBanner() []fitSegment {
	stores, _, _ := m.troubledStores()
	segs := []fitSegment{{"▲ stores: " + m.storeTrouble(), 0}}
	for i, s := range stores {
		if i == maxBannerStores {
			segs = append(segs, fitSegment{fmt.Sprintf("%d more", len(stores)-i), i + 1})
			break
		}
		segs = append(segs, fitSegment{oneLine(s.Name) + ": " + truncate(oneLine(s.Error), 48), i + 1})
	}
	return segs
}
