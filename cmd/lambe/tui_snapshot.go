package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/daemon"
)

const (
	maxTUISnapshotBytes = 4 << 20
	maxTUISnapshotRuns  = 1000
)

const snapshotDemoCommand = "curl -fsSL https://raw.githubusercontent.com/andrew-bierman/lambe/master/examples/demo/snapshot.json | lambe tui --snapshot -"

func readTUISnapshot(r io.Reader) (daemon.LiveSnapshot, bool, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxTUISnapshotBytes+1))
	if err != nil {
		return daemon.LiveSnapshot{}, false, fmt.Errorf("read snapshot: %w", err)
	}
	if len(data) > maxTUISnapshotBytes {
		return daemon.LiveSnapshot{}, false, errors.New("snapshot is larger than 4 MiB")
	}
	var input struct {
		Runs       json.RawMessage
		History    json.RawMessage
		UpdatedAt  time.Time
		TickAt     time.Time
		LoopLimits daemon.LoopLimits
		Alive      *bool
		Stores     []daemon.LiveStore
	}
	if err := json.Unmarshal(data, &input); err != nil {
		return daemon.LiveSnapshot{}, false, fmt.Errorf("decode snapshot: %w", err)
	}
	if len(input.Runs) == 0 && len(input.History) == 0 {
		return daemon.LiveSnapshot{}, false, errors.New("snapshot must contain Runs or History; use JSON from lambe logs --json")
	}
	runs, err := readTUISnapshotRuns(input.Runs, maxTUISnapshotRuns)
	if err != nil {
		return daemon.LiveSnapshot{}, false, fmt.Errorf("decode snapshot Runs: %w", err)
	}
	history, err := readTUISnapshotRuns(input.History, maxTUISnapshotRuns-len(runs))
	if err != nil {
		return daemon.LiveSnapshot{}, false, fmt.Errorf("decode snapshot History: %w", err)
	}
	return daemon.LiveSnapshot{Runs: runs, History: history, UpdatedAt: input.UpdatedAt, TickAt: input.TickAt, LoopLimits: input.LoopLimits, Stores: input.Stores}, input.Alive == nil || *input.Alive, nil
}

func readTUISnapshotRuns(raw json.RawMessage, remaining int) ([]daemon.LiveRun, error) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	token, err := d.Token()
	if err != nil || token != json.Delim('[') {
		return nil, errors.New("expected an array of runs")
	}
	var runs []daemon.LiveRun
	for d.More() {
		if len(runs) == remaining {
			return nil, fmt.Errorf("snapshot exceeds %d runs and history entries", maxTUISnapshotRuns)
		}
		var run daemon.LiveRun
		if err := d.Decode(&run); err != nil {
			return nil, err
		}
		if strings.TrimSpace(run.IssueID) == "" {
			return nil, fmt.Errorf("run %d must have an IssueID", len(runs)+1)
		}
		runs = append(runs, run)
	}
	return runs, nil
}
