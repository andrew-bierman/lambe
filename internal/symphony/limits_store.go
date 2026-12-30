package symphony

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

const (
	limitsFileVersion = 1
	// maxLimitsBytes guards against a runaway file; a real one holds a few
	// hundred bytes per limited harness.
	maxLimitsBytes = 1 << 20
)

// limitsFile is the saved form of HarnessLimits. The probe schedule is left
// out, because a restart begins a new one.
type limitsFile struct {
	Version int          `json:"version"`
	Limits  []savedLimit `json:"limits"`
}

type savedLimit struct {
	Host string `json:"host,omitempty"`
	// Env is a digest: the settings it stands for can hold credentials.
	Env     string        `json:"env,omitempty"`
	Harness HarnessChoice `json:"harness"`
	Until   time.Time     `json:"until"`
}

// Persist loads the limits that an earlier process saved at path, and saves
// every later change there. Each loaded limit can be probed at once, so if it
// was lifted while the daemon was down, or the restart was meant to clear it,
// one task finds out without the whole queue starting on a limited harness.
//
// The file only spares wasted starts. One that cannot be read or written is
// logged, and the limits are then kept in memory alone. Call Persist before
// the value is shared, from the only process that uses path.
func (h *HarnessLimits) Persist(path string, log *slog.Logger) {
	saved, err := readLimits(path)
	if err != nil {
		log.Warn("saved provider limits unusable; starting without them", "path", path, "error", err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.path, h.log = path, log
	now := time.Now()
	for _, s := range saved {
		if s.Harness.Name == "" || !s.Until.After(now) {
			continue
		}
		if h.limits == nil {
			h.limits = map[limitKey]*harnessLimit{}
		}
		h.limits[limitKey{host: s.Host, env: s.Env, choice: s.Harness}] = &harnessLimit{
			since: now, until: s.Until, probeAt: now, step: firstLimitProbe,
		}
		log.Info("harness still limited since before the restart; one task will try it first",
			"harness", s.Harness.String(), "host", hostName(s.Host), "limited_until", s.Until.UTC().Format(time.RFC3339))
	}
}

// save writes the live limits. The caller holds mu, which keeps writes in the
// order of the changes; limits change rarely, and the file is small.
func (h *HarnessLimits) save(now time.Time) {
	if h.path == "" {
		return
	}
	file := limitsFile{Version: limitsFileVersion, Limits: []savedLimit{}}
	for key, limit := range h.limits {
		if limit.until.After(now) {
			file.Limits = append(file.Limits, savedLimit{Host: key.host, Env: key.env, Harness: key.choice, Until: limit.until})
		}
	}
	if err := writeLimits(h.path, file); err != nil {
		h.log.Warn("provider limits not saved; a restart may not know them", "path", h.path, "error", err)
	}
}

func readLimits(path string) ([]savedLimit, error) {
	f, err := os.Open(path) // #nosec G304 -- a private file under the configured state directory
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var file limitsFile
	if err := json.NewDecoder(io.LimitReader(f, maxLimitsBytes)).Decode(&file); err != nil {
		return nil, err
	}
	if file.Version != limitsFileVersion {
		return nil, fmt.Errorf("unsupported version %d", file.Version)
	}
	return file.Limits, nil
}

// writeLimits replaces the file at path in one step.
func writeLimits(path string, file limitsFile) error {
	data, err := json.Marshal(file)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".limits-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(data)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
