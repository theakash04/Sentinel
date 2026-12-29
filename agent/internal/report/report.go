// Package report renders status and digest summaries from local state.
package report

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/notify"
	"github.com/sentinel-backup/sentinel/agent/internal/state"
)

// StatusInfo is extra live information only the daemon knows.
type StatusInfo struct {
	NextRun      time.Time
	DaemonSince  time.Time
	DaemonActive bool
}

// Status renders the /status message (Telegram HTML).
func Status(a *app.App, info StatusInfo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "🛡 <b>%s</b> — Sentinel %s\n", notify.E(a.Cfg.Machine.ID), notify.E(app.Version))
	last, _ := a.DB.LastRun()
	okRun, _ := a.DB.LastSuccessfulRun()
	if last == nil {
		b.WriteString("Last run: never\n")
	} else {
		icon := map[string]string{"ok": "✅", "nochange": "🟢", "failed": "🔴"}[last.Status]
		fmt.Fprintf(&b, "Last run: %s %s %s (%s, +%s)\n", icon, notify.E(last.Status), notify.Ago(last.StartedAt), notify.Dur(last.Duration()), notify.Bytes(last.BytesAdded))
		if last.Status == "failed" && okRun != nil {
			fmt.Fprintf(&b, "Last success: %s\n", notify.Ago(okRun.StartedAt))
		}
	}
	if t, _ := a.DB.GetTime(state.KeyActiveRun); !t.IsZero() {
		fmt.Fprintf(&b, "Backup in progress: started %s\n", notify.Ago(t))
	}
	in := time.Until(info.NextRun)
	if p := a.PausedUntil(); !p.IsZero() {
		fmt.Fprintf(&b, "⏸ Paused until %s (%s left)\n", p.Local().Format("Jan 2 15:04"), notify.Dur(time.Until(p)))
	} else if info.NextRun.IsZero() {
		if !info.DaemonActive {
			b.WriteString("Next run: daemon not running\n")
		}
	} else if in < -5*time.Minute { // the daemon always moves it into the future
		fmt.Fprintf(&b, "⚠️ Next run: overdue by %s. Is the agent running?\n", notify.Dur(-in))
	} else {
		fmt.Fprintf(&b, "Next run: %s (in %s)\n", info.NextRun.Local().Format("15:04"), notify.Dur(max(in, 0)))
	}
	ref := okRun
	if ref == nil {
		ref = last
	}
	if ref != nil {
		fmt.Fprintf(&b, "Repo: %s · %d snapshots\n", notify.Bytes(ref.RepoSize), ref.SnapshotCount)
	}
	if c, _ := a.DB.LastCheck(state.KindCheck); c != nil {
		fmt.Fprintf(&b, "Integrity check: %s %s\n", okIcon(c.OK), notify.Ago(c.StartedAt))
	}
	if c, _ := a.DB.LastCheck(state.KindDrill); c != nil {
		fmt.Fprintf(&b, "Restore drill: %s %s\n", okIcon(c.OK), notify.Ago(c.StartedAt))
	}
	if a.Muted() {
		t, _ := a.DB.GetTime(state.KeyMutedUntil)
		fmt.Fprintf(&b, "🔕 Muted until %s\n", t.Local().Format("Jan 2 15:04"))
	}
	if up := hostUptime(); up > 0 {
		fmt.Fprintf(&b, "Server uptime: %s", notify.Dur(up))
		if !info.DaemonSince.IsZero() {
			fmt.Fprintf(&b, " · agent up %s", notify.Dur(time.Since(info.DaemonSince)))
		}
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

// Digest renders a summary of the last `days` days.
func Digest(a *app.App, days int) string {
	since := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	runs, _ := a.DB.RunsSince(since)
	var ok, nochange, failed int
	var bytes int64
	var last *state.Run
	for _, r := range runs {
		switch r.Status {
		case "ok":
			ok++
		case "nochange":
			nochange++
		default:
			failed++
		}
		bytes += r.BytesAdded
		if r.Status != "failed" {
			last = r
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "📊 <b>%s</b> — last %d days\n", notify.E(a.Cfg.Machine.ID), days)
	fmt.Fprintf(&b, "%d runs: %d with changes, %d no-change, %d failed\n", len(runs), ok, nochange, failed)
	fmt.Fprintf(&b, "%s uploaded", notify.Bytes(bytes))
	if last != nil {
		fmt.Fprintf(&b, " · repo %s · %d snapshots", notify.Bytes(last.RepoSize), last.SnapshotCount)
	}
	b.WriteString("\n")
	if c, _ := a.DB.LastCheck(state.KindCheck); c != nil {
		fmt.Fprintf(&b, "Integrity check %s %s\n", okIcon(c.OK), c.StartedAt.Local().Format("Mon Jan 2"))
	}
	if c, _ := a.DB.LastCheck(state.KindDrill); c != nil {
		fmt.Fprintf(&b, "Restore drill %s %s\n", okIcon(c.OK), c.StartedAt.Local().Format("Mon Jan 2"))
	}
	if failed > 0 {
		b.WriteString("⚠️ Some runs failed — see /status and `sentinel doctor`.\n")
	}
	return strings.TrimSpace(b.String())
}

func okIcon(ok bool) string {
	if ok {
		return "✅ passed"
	}
	return "❌ FAILED"
}

func hostUptime() time.Duration {
	b, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0
	}
	s, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return 0
	}
	return time.Duration(s * float64(time.Second))
}
