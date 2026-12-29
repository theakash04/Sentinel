// Package runner performs one complete backup run:
// lock → pre-hooks → restic backup → post-hooks → retention (and prune when
// due) → stats → record → notify → heartbeat.
package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/config"
	"github.com/sentinel-backup/sentinel/agent/internal/engine"
	"github.com/sentinel-backup/sentinel/agent/internal/hooks"
	"github.com/sentinel-backup/sentinel/agent/internal/notify"
	"github.com/sentinel-backup/sentinel/agent/internal/state"
	"github.com/sentinel-backup/sentinel/internal/hb"
)

// Triggers.
const (
	TriggerSchedule = "schedule"
	TriggerCLI      = "cli"
	TriggerTelegram = "telegram"
)

// Options tune a run.
type Options struct {
	Trigger  string
	Progress func(engine.Status)
	// Quiet suppresses the Telegram result message (heartbeat still sent).
	Quiet bool
}

// Result is the outcome of a run.
type Result struct {
	Run      *state.Run
	Warnings []string
}

// Run executes one backup. The returned error is non-nil only when the run
// could not start (e.g. lock held); a failed backup is reported in
// Result.Run.Status == "failed" and Result.Run.Error.
func Run(ctx context.Context, a *app.App, o Options) (*Result, error) {
	lock, err := a.TryLock("backup")
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()

	r := &state.Run{StartedAt: time.Now(), Trigger: o.Trigger}
	res := &Result{Run: r}
	a.Log.Info("backup starting", "trigger", o.Trigger)
	// The daemon finds this marker after a crash or power cut and starts over.
	_ = a.DB.SetTime(state.KeyActiveRun, r.StartedAt)

	runErr := backup(ctx, a, o, res)
	r.FinishedAt = time.Now()
	if runErr != nil {
		r.Status = hb.StatusFailed
		r.Error = runErr.Error()
		a.Log.Error("backup failed", "err", runErr)
	} else {
		a.Log.Info("backup finished", "status", r.Status, "snapshot", r.SnapshotID, "bytes_added", r.BytesAdded, "duration", r.Duration())
	}

	// Stats are best-effort and run even after failures so the watchdog sees
	// repo shrinkage (tampering) as early as possible.
	collectStats(ctx, a, r, res)

	if err := a.DB.InsertRun(r); err != nil {
		a.Log.Error("record run", "err", err)
	}
	if !o.Quiet || r.Status == hb.StatusFailed {
		lvl, msg := FormatRun(a.Cfg, r, res.Warnings)
		if err := a.Notify.Send(ctx, lvl, msg); err != nil {
			a.Log.Warn("notify", "err", err)
		}
	}
	if err := SendHeartbeat(ctx, a, r); err != nil {
		a.Log.Warn("heartbeat", "err", err)
		res.Warnings = append(res.Warnings, "heartbeat: "+err.Error())
	}
	// A shutdown leaves the marker for the next start. Ctrl-C on a manual run
	// is a decision, not an interruption.
	if ctx.Err() == nil || o.Trigger == TriggerCLI {
		_ = a.DB.Delete(state.KeyActiveRun)
		_ = a.DB.Delete(state.KeyInterruptedRuns)
	}
	return res, nil
}

func backup(ctx context.Context, a *app.App, o Options, res *Result) error {
	r := res.Run
	cfg := a.Cfg
	env := []string{
		"SENTINEL_MACHINE_ID=" + cfg.Machine.ID,
		"SENTINEL_DUMP_DIR=" + cfg.Backup.DumpDir,
		"SENTINEL_TRIGGER=" + o.Trigger,
	}

	// clear stale restic locks left by a crash; harmless if none
	uctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	if err := a.Engine.Unlock(uctx); err != nil {
		a.Log.Warn("restic unlock", "err", err)
	}
	cancel()

	pre := cfg.Hooks.Pre
	if *cfg.Backup.PackageList {
		pre = append([]config.Hook{hooks.PackageListHook(cfg.Backup.DumpDir)}, pre...)
	}
	_, preErr := hooks.RunAll(ctx, pre, env)

	var sum *engine.Summary
	var backupErr error
	if preErr == nil {
		ping := newPinger(a, r.StartedAt)
		sum, backupErr = a.Engine.Backup(ctx, engine.BackupOptions{
			Paths:         cfg.BackupPaths(),
			Excludes:      cfg.Excludes(),
			ExcludeFile:   cfg.Backup.ExcludeFile,
			OneFileSystem: cfg.Backup.OneFileSystem,
			Tags:          []string{"sentinel", o.Trigger},
			Progress: func(s engine.Status) {
				ping.observe(s)
				if o.Progress != nil {
					o.Progress(s)
				}
			},
		})
	}

	// post-hooks always run (they typically thaw what pre-hooks froze)
	status := "ok"
	if preErr != nil || backupErr != nil {
		status = "failed"
	}
	if len(cfg.Hooks.Post) > 0 {
		if _, err := hooks.RunAll(ctx, cfg.Hooks.Post, append(env, "SENTINEL_STATUS="+status)); err != nil {
			res.Warnings = append(res.Warnings, err.Error())
		}
	}

	if preErr != nil {
		return preErr
	}
	if backupErr != nil {
		return backupErr
	}

	r.SnapshotID = sum.SnapshotID
	r.BytesAdded = sum.DataAddedPacked
	if r.BytesAdded == 0 {
		r.BytesAdded = sum.DataAdded
	}
	r.FilesNew, r.FilesChanged = sum.FilesNew, sum.FilesChanged
	r.FilesTotal, r.BytesTotal = sum.TotalFilesProcessed, sum.TotalBytesProcessed
	if sum.Changed() {
		r.Status = hb.StatusOK
	} else {
		r.Status = hb.StatusNoChange
	}
	if n := len(sum.Warnings); n > 0 {
		res.Warnings = append(res.Warnings, fmt.Sprintf("%d file(s) could not be read, e.g. %s", n, sum.Warnings[0]))
	}

	// A failure in retention does not lose data, so it is a warning rather than
	// a failed run.
	fctx, cancel := context.WithTimeout(ctx, 6*time.Hour)
	defer cancel()
	rt := cfg.Retention
	if err := a.Engine.Forget(fctx, engine.Retention{Hourly: rt.Hourly, Daily: rt.Daily, Weekly: rt.Weekly, Monthly: rt.Monthly, Yearly: rt.Yearly}); err != nil {
		res.Warnings = append(res.Warnings, "retention: "+err.Error())
	} else if err := pruneIfDue(fctx, a); err != nil {
		res.Warnings = append(res.Warnings, "prune: "+err.Error())
	}
	return nil
}

// pruneIfDue frees the space of dropped snapshots every retention.prune_every.
// Pruning downloads and rewrites data on the remote, so doing it after every
// run keeps a small machine busy for little gain. The first run only starts
// the clock; a failed prune is retried by the next run.
func pruneIfDue(ctx context.Context, a *app.App) error {
	last, err := a.DB.GetTime(state.KeyLastPrune)
	if err != nil {
		return err
	}
	if !last.IsZero() {
		if since := time.Since(last); since >= 0 && since < a.Cfg.Retention.PruneEvery.Duration {
			return nil
		}
		a.Log.Info("pruning")
		if err := a.Engine.Prune(ctx); err != nil {
			return err
		}
	}
	return a.DB.SetTime(state.KeyLastPrune, time.Now())
}

func collectStats(ctx context.Context, a *app.App, r *state.Run, res *Result) {
	sctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	if snaps, err := a.Engine.Snapshots(sctx, false); err == nil {
		r.SnapshotCount = len(snaps)
		if r.SnapshotID == "" && len(snaps) > 0 {
			// no-change run: report the snapshot that is current
			r.SnapshotID = snaps[len(snaps)-1].ID
		}
	} else if r.Status != hb.StatusFailed {
		res.Warnings = append(res.Warnings, "snapshots: "+err.Error())
	}
	if st, err := a.Engine.Stats(sctx); err == nil {
		r.RepoSize = st.TotalSize
	} else if r.Status != hb.StatusFailed {
		res.Warnings = append(res.Warnings, "stats: "+err.Error())
	}
}

// SendHeartbeat sends a heartbeat describing run r (plus latest verification results).
func SendHeartbeat(ctx context.Context, a *app.App, r *state.Run) error {
	if a.HB == nil {
		return nil
	}
	p := hb.Payload{
		Status:        r.Status,
		BytesAdded:    r.BytesAdded,
		SnapshotID:    short(r.SnapshotID),
		SnapshotCount: r.SnapshotCount,
		RepoSize:      r.RepoSize,
		DurationS:     int64(r.Duration().Seconds()),
		IntervalS:     int64(a.Cfg.Interval().Seconds()),
		Version:       app.Version,
	}
	if r.Status == hb.StatusFailed {
		p.Error = engine.Tail(r.Error, 300)
	}
	AttachVerification(a, &p)
	hctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return a.HB.Send(hctx, p)
}

// AttachVerification adds the latest check/drill results to p.
func AttachVerification(a *app.App, p *hb.Payload) {
	if c, err := a.DB.LastCheck(state.KindCheck); err == nil && c != nil {
		ok := c.OK
		p.CheckOK = &ok
	}
	if c, err := a.DB.LastCheck(state.KindDrill); err == nil && c != nil {
		ok := c.OK
		p.DrillOK = &ok
	}
}

// SendPausedHeartbeat tells the watchdog that silence until `until` is expected.
func SendPausedHeartbeat(ctx context.Context, a *app.App, until time.Time) error {
	if a.HB == nil {
		return nil
	}
	p := hb.Payload{Status: hb.StatusPaused, PausedUntil: until.Unix(), IntervalS: int64(a.Cfg.Interval().Seconds()), Version: app.Version}
	if last, err := a.DB.LastRun(); err == nil && last != nil {
		p.SnapshotCount, p.RepoSize, p.SnapshotID = last.SnapshotCount, last.RepoSize, short(last.SnapshotID)
	}
	hctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return a.HB.Send(hctx, p)
}

// FormatRun renders the Telegram message for a run.
func FormatRun(cfg *config.Config, r *state.Run, warnings []string) (notify.Level, string) {
	host := notify.E(cfg.Machine.ID)
	var b strings.Builder
	var lvl notify.Level
	switch r.Status {
	case hb.StatusOK:
		lvl = notify.LevelNotice
		fmt.Fprintf(&b, "✅ <b>%s</b> — backup OK\n", host)
		fmt.Fprintf(&b, "+%s uploaded · %s · snapshot <code>%s</code>\n", notify.Bytes(r.BytesAdded), notify.Dur(r.Duration()), short(r.SnapshotID))
		fmt.Fprintf(&b, "%d new · %d changed files\n", r.FilesNew, r.FilesChanged)
	case hb.StatusNoChange:
		lvl = notify.LevelInfo
		if !*cfg.Notify.NotifyNoChange {
			lvl = notify.LevelNone
		}
		fmt.Fprintf(&b, "🟢 <b>%s</b> — no changes · %s · alive\n", host, notify.Dur(r.Duration()))
	default:
		lvl = notify.LevelCritical
		fmt.Fprintf(&b, "🔴 <b>%s</b> — BACKUP FAILED after %s\n", host, notify.Dur(r.Duration()))
		fmt.Fprintf(&b, "<pre>%s</pre>\n", notify.E(engine.Tail(r.Error, 1500)))
		b.WriteString("Run <code>sentinel doctor</code> on the server, or /run to retry.\n")
	}
	if r.RepoSize > 0 || r.SnapshotCount > 0 {
		fmt.Fprintf(&b, "Repo %s · %d snapshots\n", notify.Bytes(r.RepoSize), r.SnapshotCount)
	}
	for _, w := range warnings {
		fmt.Fprintf(&b, "⚠️ %s\n", notify.E(engine.Tail(w, 400)))
	}
	if len(warnings) > 0 && lvl < notify.LevelNotice {
		lvl = notify.LevelNotice
	}
	return lvl, strings.TrimSpace(b.String())
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// IsBusy reports whether err means another operation holds the lock.
func IsBusy(err error) bool { return errors.Is(err, app.ErrBusy) }
