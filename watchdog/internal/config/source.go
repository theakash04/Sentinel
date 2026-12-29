package config

import (
	"log/slog"
	"os"
	"sync"
	"time"
)

// Source hands out the current config and rereads the file when it changes, so
// that `machine add` works on a running container without a restart.
type Source struct {
	path     string
	required bool
	log      *slog.Logger

	mu    sync.Mutex
	cfg   *Config
	stamp stamp
}

type stamp struct {
	exists bool
	mod    time.Time
	size   int64
}

// NewSource loads the config once; see Load.
func NewSource(path string, required bool, log *slog.Logger) (*Source, error) {
	s := &Source{path: path, required: required, log: log, stamp: stampOf(path)}
	var err error
	s.cfg, err = Load(path, required)
	return s, err
}

// Static returns a source for a fixed config (tests).
func Static(c *Config) *Source { return &Source{cfg: c} }

// Get returns the current config. Treat it as read-only. If the changed file is
// invalid, the last good config stays in force.
func (s *Source) Get() *Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.path == "" {
		return s.cfg
	}
	now := stampOf(s.path)
	if now == s.stamp {
		return s.cfg
	}
	s.stamp = now
	c, err := Load(s.path, s.required)
	if err != nil {
		s.log.Error("config changed but is invalid; keeping the old one", "err", err)
		return s.cfg
	}
	s.log.Info("config reloaded", "machines", len(c.Machines))
	s.cfg = c
	return c
}

func stampOf(path string) stamp {
	fi, err := os.Stat(path)
	if err != nil {
		return stamp{}
	}
	return stamp{true, fi.ModTime(), fi.Size()}
}
