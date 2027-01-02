package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// A heartbeat is the one write the daemon repeats for as long as a task runs,
// and it changes nothing a report shows. It does change the store's
// fingerprint, so without the code below every tick would look like news.
//
// The fingerprint alone cannot tell whether somebody else wrote while the
// heartbeat ran. Dolt's journal can: it records every root the database had, in
// order. bd makes one new root for a heartbeat and at least two for a write
// that it commits. A heartbeat is discounted only when the journal shows
// nothing else between the two fingerprints. In every other case, including a
// journal that cannot be read, the write counts as a change.

const (
	// doltJournalName is the journal file beside a manifest.
	doltJournalName = "vvvvvvvvvvvvvvvvvvvvvvvvvvvvvvvv"
	// maxBeatJournalBytes bounds the journal read after heartbeats, which add
	// about 4 KB each.
	maxBeatJournalBytes = 1 << 20

	// A root record is a 4-byte length, the kind (tag 1), a timestamp (tag 4,
	// 8 bytes), the root's address (tag 2, 20 bytes) and a 4-byte checksum.
	// Dolt ends each update with one.
	rootRecordSize = 40
	rootRecordTags = "\x01\x01\x04"
	rootAddrStart  = 16
	rootAddrEnd    = 36
)

// doltHash is how a manifest spells an address.
var doltHash = base32.NewEncoding("0123456789abcdefghijklmnopqrstuv").WithPadding(base32.NoPadding)

// doltMark is an embedded store with a single database at one moment.
type doltMark struct {
	sum     [sha256.Size]byte // as storeFingerprint returns it
	root    string
	journal string
	size    int64 // of the journal, read after the manifest
}

// markDolt reads the store's current mark; ok is false when it has none.
func markDolt(t config.Tracker) (mark doltMark, ok bool) {
	if t.Type == "command" {
		return mark, false
	}
	manifests, ok := doltManifests(t)
	if !ok || len(manifests) != 1 {
		return mark, false
	}
	// storage version : dolt version : lock : root : ...
	fields := strings.Split(string(manifests[0].data), ":")
	if len(fields) < 4 {
		return mark, false
	}
	journal := filepath.Join(filepath.Dir(manifests[0].path), doltJournalName)
	info, err := os.Stat(journal)
	if err != nil {
		return mark, false
	}
	return doltMark{sum: manifestSum(manifests), root: fields[3], journal: journal, size: info.Size()}, true
}

// leadsTo reports whether exactly writes new roots separate m from after.
func (m doltMark) leadsTo(after doltMark, writes int) bool {
	// Start at the record that ended the journal at m. It must hold m's own
	// root: bd updates the manifest last, so another root there is a write
	// that m's fingerprint does not cover.
	roots, ok := journalRoots(m.journal, m.size-rootRecordSize)
	return ok && len(roots) == writes+1 && roots[0] == m.root && roots[writes] == after.root
}

// journalRoots lists the roots recorded from offset to the end of the journal.
// A root recorded twice in a row, as bd does when it opens a database for
// writing, counts once. ok is false unless whole records fill that range.
func journalRoots(path string, offset int64) (roots []string, ok bool) {
	if offset < 0 {
		return nil, false
	}
	f, err := os.Open(path) // #nosec G304 -- inside a configured tracker directory
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.NewSectionReader(f, offset, maxBeatJournalBytes+1))
	if err != nil || len(data) > maxBeatJournalBytes {
		return nil, false
	}
	for len(data) > 0 {
		if len(data) < rootRecordSize {
			return nil, false
		}
		size := int64(binary.BigEndian.Uint32(data))
		if size < rootRecordSize || size > int64(len(data)) {
			return nil, false
		}
		record := data[:size]
		data = data[size:]
		if size != rootRecordSize || string(record[4:4+len(rootRecordTags)]) != rootRecordTags {
			continue // a chunk
		}
		root := doltHash.EncodeToString(record[rootAddrStart:rootAddrEnd])
		if len(roots) == 0 || roots[len(roots)-1] != root {
			roots = append(roots, root)
		}
	}
	return roots, true
}

// beatWindow covers heartbeats that overlap, as those of several claims do.
type beatWindow struct {
	running int
	done    int // succeeded since the window opened
	before  doltMark
	marked  bool // before is set
}

// heartbeat runs beat, one of the daemon's own heartbeats, and keeps its write
// from counting as a change to the store.
func (s *muxStore) heartbeat(beat func() error) error {
	s.mu.Lock()
	if s.beats.running == 0 {
		s.beats = beatWindow{}
		s.beats.before, s.beats.marked = markDolt(s.cfg.Trackers[0])
	}
	s.beats.running++
	s.mu.Unlock()

	err := beat()

	s.mu.Lock()
	defer s.mu.Unlock()
	w := &s.beats
	w.running--
	if err == nil {
		w.done++
	}
	// A store that had already changed when the window opened stays changed.
	if w.running > 0 || !w.marked || !s.hasSeen || s.seen != w.before.sum {
		return err
	}
	if after, ok := markDolt(s.cfg.Trackers[0]); ok && w.before.leadsTo(after, w.done) {
		s.seen = after.sum
	}
	return err
}

// ownHeartbeats returns tr with its heartbeats going through s.heartbeat. A
// daemon outside a Mux has no store and keeps tr.
func (s *muxStore) ownHeartbeats(tr tracker.Tracker) tracker.Tracker {
	if s == nil {
		return tr
	}
	return &heartbeatTracker{Tracker: tr, store: s}
}

type heartbeatTracker struct {
	tracker.Tracker
	store *muxStore
}

// Heartbeat implements tracker.Tracker.
func (h *heartbeatTracker) Heartbeat(ctx context.Context, id string) error {
	return h.store.heartbeat(func() error { return h.Tracker.Heartbeat(ctx, id) })
}

// Unwrap returns the store's own tracker, for its optional interfaces. Callers
// unwrap once, so it also removes a wrapper inside this one.
func (h *heartbeatTracker) Unwrap() tracker.Tracker {
	if u, ok := h.Tracker.(interface{ Unwrap() tracker.Tracker }); ok {
		return u.Unwrap()
	}
	return h.Tracker
}
