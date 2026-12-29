// Package service is the watchdog without its host: it applies heartbeats, runs
// the checks and delivers the alerts. Everything it knows is in the store, and
// everything it does is finished when a call returns, so it works the same in a
// process that runs for months and in one that is frozen after every request.
package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/sentinel-backup/sentinel/internal/hb"
	"github.com/sentinel-backup/sentinel/internal/telegram"
	"github.com/sentinel-backup/sentinel/watchdog/internal/config"
	"github.com/sentinel-backup/sentinel/watchdog/internal/core"
	"github.com/sentinel-backup/sentinel/watchdog/internal/store"
)

const (
	sendBudget  = 8 * time.Second  // for all messages of one call; agents wait 15 s for an answer
	saveBudget  = 10 * time.Second // for recording what was sent
	maxAttempts = 8                // when other instances keep saving first
)

// Service is the watchdog.
type Service struct {
	cfg   *config.Source
	store store.Store
	log   *slog.Logger
	now   func() time.Time

	mu sync.Mutex // one change at a time per process: fewer conflicts to retry

	checkMu   sync.Mutex
	lastCheck time.Time
}

// New returns a watchdog that keeps its state in st.
func New(cfg *config.Source, st store.Store, log *slog.Logger) *Service {
	return &Service{cfg: cfg, store: st, log: log, now: time.Now}
}

// SetClock overrides the clock (tests).
func (s *Service) SetClock(f func() time.Time) { s.now = f }

// Heartbeat verifies and applies a heartbeat. Its errors are those of package hb
// or, if the state can't be saved, a storage error.
func (s *Service) Heartbeat(ctx context.Context, id string, body []byte, sig string) error {
	cfg := s.cfg.Get()
	mc := cfg.Machine(id)
	if mc == nil {
		return hb.ErrBadSignature // don't reveal which ids exist
	}
	// everything but the replay check first: strangers never reach the storage
	p, err := hb.Verify(body, mc.Secret, sig, s.now(), 0)
	if err != nil {
		return err
	}
	err = s.run(ctx, cfg, func(st *core.State, now int64) ([]core.Alert, error) {
		if p.TS <= st.LastTS(id) {
			return nil, hb.ErrReplay
		}
		return st.Heartbeat(*mc, p, now), nil
	})
	if err != nil {
		return err
	}
	s.log.Info("heartbeat", "machine", id, "status", p.Status, "bytes_added", p.BytesAdded, "snapshots", p.SnapshotCount)
	return nil
}

// Check runs the dead-man timers and the digest, and sends alerts that are
// waiting to be sent.
func (s *Service) Check(ctx context.Context) error {
	return s.run(ctx, s.cfg.Get(), func(*core.State, int64) ([]core.Alert, error) { return nil, nil })
}

// CheckIfDue is Check at most once a minute, so that anyone may trigger it.
func (s *Service) CheckIfDue(ctx context.Context) error {
	every := min(time.Minute, time.Duration(s.cfg.Get().CheckEveryS)*time.Second)
	s.checkMu.Lock()
	due := s.lastCheck.IsZero() || s.now().Sub(s.lastCheck) >= every
	s.checkMu.Unlock()
	if !due {
		return nil
	}
	return s.Check(ctx)
}

// run changes the state, checks every machine, and sends what is due.
func (s *Service) run(ctx context.Context, cfg *config.Config, change func(st *core.State, now int64) ([]core.Alert, error)) error {
	s.checkMu.Lock()
	s.lastCheck = s.now()
	s.checkMu.Unlock()
	// a process that is frozen now would wake up with dead connections
	defer http.DefaultClient.CloseIdleConnections()

	rules := cfg.Rules()
	var alerts []core.Alert
	var due []core.Message
	var expired int
	err := s.update(ctx, rules, func(st *core.State, now int64) (err error) {
		if alerts, err = change(st, now); err != nil {
			return err
		}
		alerts = append(alerts, st.Check(rules, now)...)
		st.Queue(rules, alerts, now)
		due, expired = st.Claim(now)
		return nil
	})
	if err != nil {
		return err
	}
	s.logAlerts(alerts)
	if expired > 0 {
		s.log.Error("alerts dropped: Telegram did not take them for a day", "count", expired)
	}
	s.deliver(ctx, cfg, due)
	return nil
}

// update loads the state, applies change and saves the result. If another
// instance saved in the meantime, it starts over with the newer state.
func (s *Service) update(ctx context.Context, rules *core.Config, change func(st *core.State, now int64) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for attempt := 1; ; attempt++ {
		data, version, err := s.store.Load(ctx)
		if err != nil {
			return fmt.Errorf("load state: %w", err)
		}
		now := s.now().Unix()
		st, first := core.LoadState(data, rules, now)
		before, err := st.Encode()
		if err != nil {
			return err
		}
		st.Queue(rules, first, now)
		if err := change(st, now); err != nil {
			return err
		}
		after, err := st.Encode()
		if err != nil {
			return err
		}
		if bytes.Equal(before, after) {
			return nil
		}
		err = s.store.Save(ctx, after, version)
		if err == nil {
			s.logAlerts(first)
			return nil
		}
		if !errors.Is(err, store.ErrConflict) || attempt == maxAttempts {
			return fmt.Errorf("save state: %w", err)
		}
		select {
		case <-time.After(time.Duration(rand.IntN(25<<attempt)) * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// deliver sends claimed messages and records the outcome. It runs before the
// response goes out, because serverless hosts freeze the process right after.
func (s *Service) deliver(ctx context.Context, cfg *config.Config, msgs []core.Message) {
	if len(msgs) == 0 {
		return
	}
	ctx = context.WithoutCancel(ctx) // an agent that hangs up must not stop the alert
	sendCtx, cancel := context.WithTimeout(ctx, sendBudget)
	defer cancel()
	bot := telegram.New(cfg.Telegram.Token)
	delivered := map[int64]bool{}
	for _, m := range msgs {
		if sendCtx.Err() != nil {
			break // the rest is tried again when its claim expires
		}
		_, err := bot.Send(sendCtx, m.Chat, m.Text, telegram.SendOptions{Silent: m.Silent, Plain: true})
		if err != nil {
			s.log.Error("telegram delivery failed, will retry", "chat", m.Chat, "failed_before", m.Attempts, "err", err)
		}
		delivered[m.ID] = err == nil
	}
	saveCtx, cancel := context.WithTimeout(ctx, saveBudget)
	defer cancel()
	err := s.update(saveCtx, cfg.Rules(), func(st *core.State, now int64) error {
		for id, ok := range delivered {
			st.Settle(id, ok, now)
		}
		return nil
	})
	if err != nil {
		s.log.Error("could not record sent alerts; they may arrive twice", "err", err)
	}
}

func (s *Service) logAlerts(alerts []core.Alert) {
	for _, a := range alerts {
		s.log.Warn("alert", "machine", a.Machine, "kind", a.Kind)
	}
}

// Overview is the state of every machine; T is how much detail it has.
type Overview[T any] struct {
	OK       bool  `json:"ok"` // nothing overdue or failing
	Now      int64 `json:"now"`
	Machines []T   `json:"machines"`
}

// Status is the public summary, Dashboard the full view.
type (
	Status    = Overview[core.MachineStatus]
	Dashboard = Overview[core.MachineView]
)

// Status returns the public summary.
func (s *Service) Status(ctx context.Context) (*Status, error) {
	return overview(ctx, s, core.Status)
}

// Dashboard returns the details for the web dashboard.
func (s *Service) Dashboard(ctx context.Context) (*Dashboard, error) {
	return overview(ctx, s, core.View)
}

func overview[T any](ctx context.Context, s *Service, row func(core.MachineConfig, *core.MachineState, int64) T) (*Overview[T], error) {
	data, _, err := s.store.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("load state: %w", err)
	}
	cfg := s.cfg.Get()
	now := s.now().Unix()
	st, _ := core.LoadState(data, cfg.Rules(), now)
	out := &Overview[T]{OK: true, Now: now, Machines: []T{}}
	for _, mc := range cfg.Machines {
		ms := st.Machines[mc.ID]
		if state := core.Status(mc, ms, now).State; state == "overdue" || state == "failing" {
			out.OK = false
		}
		out.Machines = append(out.Machines, row(mc, ms, now))
	}
	return out, nil
}
