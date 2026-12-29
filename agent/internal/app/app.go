// Package app wires together configuration, state, the engine and the
// notifier. Every command and the daemon share one App.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/config"
	"github.com/sentinel-backup/sentinel/agent/internal/engine"
	"github.com/sentinel-backup/sentinel/agent/internal/heartbeat"
	"github.com/sentinel-backup/sentinel/agent/internal/notify"
	"github.com/sentinel-backup/sentinel/agent/internal/state"
)

// Version is set at build time via -ldflags "-X .../app.Version=v1.2.3".
var Version = "dev"

// InContainer reports whether this is Sentinel's container image, which sets
// SENTINEL_CONTAINER. (A system container such as LXC is an ordinary server.)
func InContainer() bool { return os.Getenv("SENTINEL_CONTAINER") != "" }

// App holds shared dependencies.
type App struct {
	Cfg    *config.Config
	DB     *state.DB
	Engine *engine.Engine
	Notify *notify.Notifier
	HB     *heartbeat.Client
	Log    *slog.Logger
}

// Open loads config and opens state.
func Open(cfgPath string, log *slog.Logger) (*App, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, err
	}
	return FromConfig(cfg, log)
}

// FromConfig builds an App from an already-loaded config.
func FromConfig(cfg *config.Config, log *slog.Logger) (*App, error) {
	if log == nil {
		log = slog.Default()
	}
	for _, d := range []string{cfg.State.Dir, cfg.TmpDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	db, err := state.Open(cfg.DBPath())
	if err != nil {
		return nil, err
	}
	a := &App{Cfg: cfg, DB: db, Log: log}
	a.Engine = engine.New(EngineOptions(cfg))
	a.Notify = notify.New(cfg, a.Muted, log)
	a.HB = heartbeat.New(cfg.Watchdog.URL, cfg.Machine.ID, cfg.Watchdog.Secret)
	return a, nil
}

// EngineOptions derives engine options from config. Upload settings that the
// config leaves at 0 are chosen by how much memory this machine has.
func EngineOptions(cfg *config.Config) engine.Options {
	tuning := engine.TuningFor(engine.AvailableMemory())
	if n := cfg.Engine.PackSizeMiB; n > 0 {
		tuning.PackSizeMiB = n
	}
	if n := cfg.Engine.Connections; n > 0 {
		tuning.Connections = n
	}
	return engine.Options{
		Restic:       cfg.Engine.Restic,
		Rclone:       cfg.Engine.Rclone,
		RcloneConfig: cfg.Engine.RcloneConfig,
		Repository:   cfg.Repository(),
		PasswordFile: cfg.Repo.PasswordFile,
		CacheDir:     cfg.Engine.CacheDir,
		Host:         cfg.Machine.ID,
		ExtraArgs:    cfg.Engine.ExtraArgs,
		TmpDir:       cfg.TmpDir(),
		Tuning:       tuning,
	}
}

// Close releases resources.
func (a *App) Close() error { return a.DB.Close() }

// Muted reports whether non-critical notifications are muted.
func (a *App) Muted() bool {
	t, err := a.DB.GetTime(state.KeyMutedUntil)
	return err == nil && time.Now().Before(t)
}

// PausedUntil returns the pause deadline (zero if not paused).
func (a *App) PausedUntil() time.Time {
	t, err := a.DB.GetTime(state.KeyPausedUntil)
	if err != nil || !time.Now().Before(t) {
		return time.Time{}
	}
	return t
}

// Lock is an exclusive repository operation lock shared by the CLI and the
// daemon, so a manual `sentinel run` never races a scheduled one.
type Lock struct{ f *os.File }

// ErrBusy is returned when another Sentinel operation holds the lock.
var ErrBusy = errors.New("another Sentinel operation is in progress")

// TryLock acquires the operation lock without blocking.
func (a *App) TryLock(op string) (*Lock, error) {
	p := a.Cfg.State.LockPath
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		holder, _ := os.ReadFile(p)
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			if len(holder) > 0 {
				return nil, fmt.Errorf("%w (%s)", ErrBusy, string(holder))
			}
			return nil, ErrBusy
		}
		return nil, err
	}
	_ = f.Truncate(0)
	fmt.Fprintf(f, "%s by pid %d since %s", op, os.Getpid(), time.Now().Format(time.RFC3339))
	return &Lock{f: f}, nil
}

// Unlock releases the lock.
func (l *Lock) Unlock() {
	if l == nil || l.f == nil {
		return
	}
	_ = l.f.Truncate(0)
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
}

// Audit records an action; errors are logged, not returned.
func (a *App) Audit(source, action, detail, outcome string) {
	if err := a.DB.Audit(source, action, detail, outcome); err != nil {
		a.Log.Warn("audit write failed", "err", err)
	}
}

// Ctx returns a context bounded by d.
func Ctx(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, d)
}
