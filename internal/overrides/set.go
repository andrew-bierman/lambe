package overrides

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

// UserFileName and LocalFileName are the override file names, in the Lambe
// user config directory and in a repository respectively.
const (
	UserFileName  = "overrides.yaml"
	LocalFileName = ".lambe.local.yaml"
)

// settleDelay is how long a changed file must stay the same before it is
// used, so a half-written save is never applied.
const settleDelay = 100 * time.Millisecond

// UserPath returns the default overrides.yaml, beside the user config file.
func UserPath() string {
	return filepath.Join(filepath.Dir(config.DefaultPath()), UserFileName)
}

// Options locates the override sources. An empty path disables that file.
type Options struct {
	UserPath string
	// RepoDir is the directory searched for .lambe.local.yaml.
	RepoDir string
	// Flags holds KEY=VALUE pairs from the command line.
	Flags []string
	// Env resolves $VAR in env values; nil uses the process environment.
	Env symphony.EnvLookup
	Log *slog.Logger
}

// Set serves the last-good Layers and re-reads the files on Refresh. A
// missing file is an empty layer, so creating or deleting one also applies.
type Set struct {
	log  *slog.Logger
	user source[File]
	repo source[Scope]

	refreshMu sync.Mutex
	validate  func(Layers) error
	mu        sync.RWMutex
	layers    Layers
}

type source[T any] struct {
	path  string
	check func(path string) error
	parse func([]byte, string, symphony.EnvLookup) (*T, error)
	env   symphony.EnvLookup
	// seen is the last content considered, good or bad, so one edit is
	// parsed and reported once.
	seen    []byte
	seenErr string
	// rejected is why the validator refused seen. Another source or the
	// workflow can change and make it valid, so it is tried again.
	rejected string
}

// Load reads every source. An invalid file is an error here: there is no
// last-good copy to serve yet.
func Load(opts Options) (*Set, error) {
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	flags, err := FromFlags(opts.Flags, cwd, opts.Env)
	if err != nil {
		return nil, err
	}
	s := &Set{
		log:    log,
		user:   source[File]{path: opts.UserPath, parse: ParseFile, env: opts.Env},
		layers: Layers{Flags: flags},
	}
	s.repo = source[Scope]{parse: ParseLocal, env: opts.Env, check: config.CheckProjectFile}
	if opts.RepoDir != "" {
		s.repo.path = filepath.Join(opts.RepoDir, LocalFileName)
	}
	if s.layers.User, err = s.user.load(); err != nil {
		return nil, err
	}
	if s.layers.Local, err = s.repo.load(); err != nil {
		return nil, err
	}
	return s, nil
}

// Layers returns the last-good snapshot; callers must not modify it.
func (s *Set) Layers() Layers {
	if s == nil {
		return Layers{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.layers
}

// SetValidator installs a check every new snapshot must pass before it is
// served. The current snapshot must pass it too.
func (s *Set) SetValidator(validate func(Layers) error) error {
	if s == nil {
		return validate(Layers{})
	}
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	if err := validate(s.Layers()); err != nil {
		return err
	}
	s.validate = validate
	return nil
}

// SetLog replaces the logger, so reload messages carry the daemon's context.
func (s *Set) SetLog(log *slog.Logger) {
	if s == nil || log == nil {
		return
	}
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.log = log
}

// Refresh applies edits made since the last call. An invalid file is logged
// once and its last-good content stays in force.
func (s *Set) Refresh() {
	if s == nil {
		return
	}
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	refresh(s, &s.user, func(l *Layers, f *File) { l.User = f })
	refresh(s, &s.repo, func(l *Layers, f *Scope) { l.Local = f })
}

func refresh[T any](s *Set, src *source[T], assign func(*Layers, *T)) {
	changed := src.changed()
	if !changed && src.rejected == "" {
		return
	}
	previous := src.rejected
	src.rejected = ""
	value, err := src.load()
	next := s.Layers()
	assign(&next, value)
	if err == nil && s.validate != nil {
		if err = s.validate(next); err != nil {
			err = fmt.Errorf("%s: %w", src.path, err)
			src.rejected = err.Error()
		}
	}
	if err != nil {
		if !changed && src.rejected == previous {
			return // already reported
		}
		s.log.Error("overrides reload rejected, keeping last-good", "path", src.path, "error", err)
		return
	}
	s.mu.Lock()
	s.layers = next
	s.mu.Unlock()
	s.log.Info("overrides reloaded", "path", src.path, "present", value != nil)
}

// read returns the file content, or nil when there is no file.
func (s *source[T]) read() ([]byte, error) {
	if s.path == "" {
		return nil, nil
	}
	// Check first: opening something like a named pipe could block.
	var err error
	if s.check != nil {
		err = s.check(s.path)
	}
	var content []byte
	if err == nil {
		content, err = os.ReadFile(s.path) // #nosec G304 -- operator configuration
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err == nil && content == nil {
		content = []byte{}
	}
	return content, err
}

// changed reports a new, settled state of the file.
func (s *source[T]) changed() bool {
	content, err := s.read()
	if s.same(content, err) {
		return false
	}
	time.Sleep(settleDelay)
	again, againErr := s.read()
	return errText(err) == errText(againErr) && (content == nil) == (again == nil) && bytes.Equal(content, again)
}

func (s *source[T]) same(content []byte, err error) bool {
	return errText(err) == s.seenErr && (content == nil) == (s.seen == nil) && bytes.Equal(content, s.seen)
}

func (s *source[T]) load() (*T, error) {
	content, err := s.read()
	s.seen, s.seenErr = content, errText(err)
	if err != nil {
		return nil, fmt.Errorf("read overrides: %w", err)
	}
	if content == nil {
		return nil, nil
	}
	value, err := s.parse(content, filepath.Dir(s.path), s.env)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s.path, err)
	}
	return value, nil
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
