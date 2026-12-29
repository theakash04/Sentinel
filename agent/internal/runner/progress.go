package runner

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/engine"
	"github.com/sentinel-backup/sentinel/agent/internal/heartbeat"
	"github.com/sentinel-backup/sentinel/internal/hb"
)

// maxPingEvery is how often a long backup reports that it is still moving. A
// shorter backup interval lowers it, because the watchdog's deadline is counted
// in intervals.
var maxPingEvery = 30 * time.Minute

// pinger tells the watchdog that a long backup is alive, so that a first upload
// over a slow line isn't reported as a dead machine. It goes quiet when restic
// stops making progress: a backup that hangs must still raise the alarm.
type pinger struct {
	a       *app.App
	every   time.Duration
	started time.Time

	last time.Time     // of the last ping
	done engine.Status // progress at the last ping
	off  atomic.Bool   // this watchdog doesn't know the status
}

func newPinger(a *app.App, started time.Time) *pinger {
	return &pinger{a: a, every: min(maxPingEvery, a.Cfg.Interval()), started: started, last: started}
}

// observe is called with every restic progress message.
func (p *pinger) observe(s engine.Status) {
	moved := s.BytesDone != p.done.BytesDone || s.FilesDone != p.done.FilesDone
	if p.a.HB == nil || p.off.Load() || !moved || time.Since(p.last) < p.every {
		return
	}
	p.last, p.done = time.Now(), s
	go p.ping() // never hold up reading restic's output
}

func (p *pinger) ping() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	err := p.a.HB.Send(ctx, hb.Payload{
		Status:    hb.StatusRunning,
		DurationS: int64(time.Since(p.started).Seconds()),
		IntervalS: int64(p.a.Cfg.Interval().Seconds()),
		Version:   app.Version,
	})
	if errors.Is(err, heartbeat.ErrRejected) {
		p.off.Store(true)
		p.a.Log.Info("the watchdog doesn't accept progress reports; update it to avoid false alarms during long uploads", "err", err)
	} else if err != nil {
		p.a.Log.Warn("progress report", "err", err)
	}
}
