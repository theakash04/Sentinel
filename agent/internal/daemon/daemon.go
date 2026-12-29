// Package daemon is the long-running agent: scheduler, job queue, Telegram
// bot, periodic verification and recovery-kit reminders.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/bot"
	"github.com/sentinel-backup/sentinel/agent/internal/runner"
	"github.com/sentinel-backup/sentinel/agent/internal/scheduler"
	"github.com/sentinel-backup/sentinel/agent/internal/state"
	"github.com/sentinel-backup/sentinel/agent/internal/verify"
)

// Daemon runs scheduled work and serves the bot.
type Daemon struct {
	a       *app.App
	started time.Time

	mu      sync.Mutex
	nextRun time.Time
	queued  map[string]bool
	jobs    chan bot.Job
	wake    chan struct{}
}

// New creates a Daemon.
func New(a *app.App) *Daemon {
	return &Daemon{a: a, started: time.Now(), queued: map[string]bool{}, jobs: make(chan bot.Job, 8), wake: make(chan struct{}, 1)}
}

// Submit enqueues a job; duplicates of an already-queued job are rejected.
func (d *Daemon) Submit(j bot.Job) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.queued[j.Name] {
		return fmt.Errorf("a %s is already queued or running", j.Name)
	}
	select {
	case d.jobs <- j:
		d.queued[j.Name] = true
		return nil
	default:
		return errors.New("job queue is full, try again later")
	}
}

// NextRun returns the next scheduled backup time.
func (d *Daemon) NextRun() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.nextRun
}

// StartedAt returns daemon start time.
func (d *Daemon) StartedAt() time.Time { return d.started }

// Wake nudges the scheduler to re-evaluate (after pause/resume).
func (d *Daemon) Wake() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

func (d *Daemon) setNext(t time.Time) {
	d.mu.Lock()
	d.nextRun = t
	d.mu.Unlock()
	_ = d.a.DB.SetTime(state.KeyNextRun, t)
}

// Run blocks until ctx is cancelled.
func (d *Daemon) Run(ctx context.Context) error {
	log := d.a.Log
	cfg := d.a.Cfg
	log.Info("sentinel daemon starting", "version", app.Version, "machine", cfg.Machine.ID,
		"interval", cfg.Interval(), "jitter", cfg.Jitter(), "repo", cfg.Repository())
	d.a.Audit("daemon", "start", app.Version, "ok")

	var wg sync.WaitGroup
	// job worker: everything that touches the repo runs here, one at a time
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case j := <-d.jobs:
				log.Info("job start", "job", j.Name, "source", j.Source)
				func() {
					defer func() {
						if r := recover(); r != nil {
							log.Error("job panic", "job", j.Name, "panic", r)
						}
					}()
					j.Fn(ctx)
				}()
				d.mu.Lock()
				delete(d.queued, j.Name)
				d.mu.Unlock()
				log.Info("job done", "job", j.Name)
			}
		}
	}()

	if b := bot.New(d.a, d); b != nil {
		wg.Add(1)
		go func() { defer wg.Done(); b.Run(ctx) }()
	} else {
		log.Warn("telegram not configured: bot commands disabled")
	}

	stored, _ := d.a.DB.GetTime(state.KeyNextRun)
	var lastStart time.Time
	if r, _ := d.a.DB.LastRun(); r != nil {
		lastStart = r.StartedAt
	}
	next := scheduler.Plan(time.Now(), stored, lastStart, cfg.Interval(), cfg.Jitter(), nil)
	if d.interrupted() {
		if soon := scheduler.CatchUp(time.Now(), nil); soon.Before(next) {
			next = soon
		}
	}
	d.setNext(next)
	log.Info("next backup", "at", d.NextRun().Format(time.RFC3339))

	housekeeping := time.NewTicker(10 * time.Minute)
	defer housekeeping.Stop()
	d.housekeeping(ctx)

	for {
		wait := time.Until(d.NextRun())
		if wait < 0 {
			wait = 0
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			log.Info("daemon stopping")
			d.a.Audit("daemon", "stop", "", "ok")
			wg.Wait()
			return nil
		case <-d.wake:
			timer.Stop()
			if d.a.PausedUntil().IsZero() && time.Until(d.NextRun()) > cfg.Interval()+cfg.Jitter() {
				d.setNext(scheduler.Next(time.Now(), cfg.Interval(), cfg.Jitter(), nil))
			}
		case <-housekeeping.C:
			timer.Stop()
			d.adoptNext()
			d.housekeeping(ctx)
		case <-timer.C:
			if p := d.a.PausedUntil(); !p.IsZero() {
				log.Info("backups paused", "until", p)
				d.setNext(p.Add(time.Minute))
				continue
			}
			// schedule the following run from the planned time, not from
			// completion, so long runs don't drift the cadence
			planned := d.NextRun()
			next := scheduler.Next(planned, cfg.Interval(), cfg.Jitter(), nil)
			if next.Before(time.Now()) {
				next = scheduler.Next(time.Now(), cfg.Interval(), cfg.Jitter(), nil)
			}
			d.setNext(next)
			if err := d.Submit(bot.Job{Name: "backup", Source: "schedule", Fn: func(ctx context.Context) {
				if _, err := runner.Run(ctx, d.a, runner.Options{Trigger: runner.TriggerSchedule}); err != nil {
					log.Warn("scheduled backup skipped", "err", err)
				}
			}}); err != nil {
				log.Warn("scheduled backup not queued", "err", err)
			}
			log.Info("next backup", "at", next.Format(time.RFC3339))
		}
	}
}

// maxRestarts is how many interrupted backups in a row are started over at
// once. After that the normal schedule decides, because the backup itself may
// be what brings the machine down (a weak power supply, too little memory).
const maxRestarts = 3

// interrupted reports whether a power cut, crash or reboot ended the last
// backup, so that it should start over now instead of an interval later.
func (d *Daemon) interrupted() bool {
	lock, err := d.a.TryLock("daemon start")
	if err != nil {
		return false // a manual run is in progress; the marker is its own
	}
	defer lock.Unlock()

	verify.RemoveLeftovers(d.a) // while the lock proves that no drill is running

	started, _ := d.a.DB.GetTime(state.KeyActiveRun)
	if started.IsZero() {
		return false
	}
	_ = d.a.DB.Delete(state.KeyActiveRun)
	v, _ := d.a.DB.Get(state.KeyInterruptedRuns)
	n, _ := strconv.Atoi(v)
	n++
	_ = d.a.DB.Set(state.KeyInterruptedRuns, strconv.Itoa(n))
	d.a.Log.Warn("the last backup was interrupted", "started", started.Format(time.RFC3339), "in_a_row", n, "restart_now", n <= maxRestarts)
	return n <= maxRestarts
}

// adoptNext takes over an earlier start time that another process stored:
// `sentinel resume` runs outside the daemon.
func (d *Daemon) adoptNext() {
	if t, _ := d.a.DB.GetTime(state.KeyNextRun); !t.IsZero() && t.Before(d.NextRun()) {
		d.setNext(t)
	}
}

// housekeeping enqueues due integrity checks / drills and kit reminders.
func (d *Daemon) housekeeping(ctx context.Context) {
	cfg := d.a.Cfg
	now := time.Now()
	if !d.a.PausedUntil().IsZero() {
		return
	}
	first, _ := d.firstSuccess()
	if first.IsZero() {
		return // nothing to verify yet
	}
	if c, _ := d.a.DB.LastCheck(state.KindCheck); scheduler.Due(now, startOf(c), first, cfg.Verify.CheckEvery.Duration) {
		_ = d.Submit(bot.Job{Name: "integrity check", Source: "schedule", Fn: func(ctx context.Context) {
			if _, err := verify.Check(ctx, d.a, "daemon"); err != nil {
				d.a.Log.Warn("check", "err", err)
			}
		}})
	}
	// the first drill happens a day after the first backup, then monthly
	drillPeriod := cfg.Verify.DrillEvery.Duration
	c, _ := d.a.DB.LastCheck(state.KindDrill)
	if c == nil && drillPeriod > 24*time.Hour {
		drillPeriod = 24 * time.Hour
	}
	if scheduler.Due(now, startOf(c), first, drillPeriod) {
		_ = d.Submit(bot.Job{Name: "restore drill", Source: "schedule", Fn: func(ctx context.Context) {
			if _, _, err := verify.Drill(ctx, d.a, "daemon"); err != nil {
				d.a.Log.Warn("drill", "err", err)
			}
		}})
	}
	bot.SendKitIfDue(ctx, d.a)
}

func (d *Daemon) firstSuccess() (time.Time, error) {
	runs, err := d.a.DB.RunsSince(time.Time{})
	if err != nil {
		return time.Time{}, err
	}
	for _, r := range runs {
		if r.Status != "failed" {
			return r.StartedAt, nil
		}
	}
	return time.Time{}, nil
}

func startOf(c *state.Check) time.Time {
	if c == nil {
		return time.Time{}
	}
	return c.StartedAt
}
