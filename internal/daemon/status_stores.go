package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/httpstate"
)

// statusConcurrency bounds stores read at once by `lambe status`. A report
// takes several bd calls, which the process-wide tracker limits cap further.
const statusConcurrency = 4

// maxListedNames bounds how many store names one line spells out.
const maxListedNames = 8

// NameList joins store names for one line of output, counting the ones past
// the first few.
func NameList(names []string) string {
	if extra := len(names) - maxListedNames; extra > 0 {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:maxListedNames], ", "), extra)
	}
	return strings.Join(names, ", ")
}

// StoresStatus is `lambe status` over every store of a multiplexed
// configuration. Like Status it takes no lock and contacts no daemon.
type StoresStatus struct {
	// Stores holds one narrowed configuration per store.
	Stores []*config.Config
	// Check, when set, vets a store before its tracker is opened.
	Check func(*config.Config) error
}

// StoresSnapshot is the `lambe status --json` document of a multiplexed
// configuration.
type StoresSnapshot struct {
	// SchemaVersion is the state API schema version of the snapshots.
	SchemaVersion int `json:"schema_version"`
	// Stores has one entry per configured store, in file order.
	Stores []StoreSnapshot `json:"stores"`
}

// StoreSnapshot is one store's entry: exactly one of Error and Snapshot is
// set.
type StoreSnapshot struct {
	// Name is the tracker name.
	Name string `json:"name"`
	// Path is the store's directory.
	Path string `json:"path,omitempty"`
	// Error is why the store could not be read.
	Error string `json:"error,omitempty"`
	// Snapshot is the document `lambe status --store NAME --json` prints.
	Snapshot *httpstate.SnapshotResponse `json:"snapshot,omitempty"`
}

// storeResult is what reading one store produced.
type storeResult[T any] struct {
	value T
	err   error
}

// readStores reads every store with bounded concurrency and calls use in
// file order, each as soon as its result and those before it are in. It
// stops early when use fails, and otherwise reports the unreadable stores.
func readStores[T any](s StoresStatus, read func(context.Context, *config.Config) (T, error), use func(*config.Config, T, error) error) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slots := make(chan struct{}, statusConcurrency)
	results := make([]chan storeResult[T], len(s.Stores))
	for i := range results {
		results[i] = make(chan storeResult[T], 1)
	}
	go func() {
		for i, cfg := range s.Stores {
			slots <- struct{}{}
			go func() {
				defer func() { <-slots }()
				var res storeResult[T]
				if res.err = ctx.Err(); res.err == nil && s.Check != nil {
					res.err = s.Check(cfg)
				}
				if res.err == nil {
					res.value, res.err = read(ctx, cfg)
				}
				results[i] <- res
			}()
		}
	}()
	var failed []string
	for i, cfg := range s.Stores {
		res := <-results[i]
		if res.err != nil {
			failed = append(failed, cfg.Store)
		}
		if err := use(cfg, res.value, res.err); err != nil {
			return err
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("%d of %d stores could not be read: %s", len(failed), len(s.Stores), NameList(failed))
	}
	return nil
}

// Text writes one morning report per store that has something to report.
// Empty stores share one closing line, and a store that cannot be read is
// reported in its place; the returned error then names it.
func (s StoresStatus) Text(w io.Writer, machine string) error {
	var empty []string
	readErr := readStores(s,
		func(ctx context.Context, cfg *config.Config) (Report, error) { return readReport(ctx, cfg, machine) },
		func(cfg *config.Config, rep Report, err error) error {
			if err == nil && rep.empty() {
				empty = append(empty, cfg.Store)
				return nil
			}
			if werr := reportf(w, "== %s (%s)", cfg.Store, cfg.Trackers[0].Path); werr != nil {
				return errors.Join(errReportWrite, werr)
			}
			if err != nil {
				err = reportf(w, "error: %s\n", err)
			} else if err = renderReport(w, rep, cfg.Store); err == nil {
				err = reportf(w, "")
			}
			if err != nil {
				return errors.Join(errReportWrite, err)
			}
			return nil
		})
	if errors.Is(readErr, errReportWrite) || len(empty) == 0 {
		return readErr
	}
	if err := reportf(w, "nothing to report in %d of %d stores: %s", len(empty), len(s.Stores), NameList(empty)); err != nil {
		return err
	}
	return readErr
}

// errReportWrite marks a failed write of the report itself, after which
// nothing more is printed.
var errReportWrite = errors.New("write report")

// JSON writes the StoresSnapshot document. The document is complete even
// when some stores could not be read; the returned error then names them.
func (s StoresStatus) JSON(w io.Writer, id httpstate.Daemon, now time.Time) error {
	doc := StoresSnapshot{SchemaVersion: httpstate.SchemaVersion, Stores: []StoreSnapshot{}}
	readErr := readStores(s,
		func(ctx context.Context, cfg *config.Config) (httpstate.SnapshotResponse, error) {
			one := id
			one.Actor = cfg.Actor
			return statusDocument(ctx, cfg, one, now)
		},
		func(cfg *config.Config, snap httpstate.SnapshotResponse, err error) error {
			entry := StoreSnapshot{Name: cfg.Store, Path: cfg.Trackers[0].Path}
			if err != nil {
				entry.Error = err.Error()
			} else {
				entry.Snapshot = &snap
			}
			doc.Stores = append(doc.Stores, entry)
			return nil
		})
	if err := encodeStatus(w, doc); err != nil {
		return err
	}
	return readErr
}

// empty reports whether the report has nothing for an operator to read.
func (r Report) empty() bool {
	return len(r.Active)+len(r.Deferred)+len(r.NeedsHuman)+len(r.Orphaned)+len(r.GateRejections) == 0 &&
		r.OrphanedError == "" && r.GateRejectionsKnown
}
