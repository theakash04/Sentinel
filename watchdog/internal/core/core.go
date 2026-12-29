// Package core holds the watchdog's pure decision logic: heartbeat ingestion,
// anomaly rules, the dead-man timer with escalating reminders, the weekly
// digest, and the outbox that alerts wait in until Telegram has them. It has no
// I/O so the TypeScript version can mirror it exactly; both are tested against
// the vectors in watchdog/testdata.
//
// This file has the rules for one machine; state.go has the whole document.
package core

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/sentinel-backup/sentinel/internal/hb"
)

// Tunables shared with the Worker implementation.
const (
	HistoryMax         = 500
	HistoryMaxAge      = 8 * 24 * 3600 // seconds
	SpikeMinHistory    = 3
	SpikeWindow        = 20
	SpikeFactor        = 5
	SpikeFloorBytes    = 1 << 30 // 1 GiB
	SnapDropMinPrev    = 5
	SnapDropRatio      = 0.8 // alert if count < 80% of previous
	RepoShrinkMinBytes = 100 << 20
	RepoShrinkRatio    = 0.7 // alert if size < 70% of previous
	DefaultGraceS      = 1800
)

// Escalation is the delay before each successive dead-man reminder; the last
// value repeats forever.
var Escalation = []int64{3600, 4 * 3600, 12 * 3600, 24 * 3600}

// Alert kinds.
const (
	KindOverdue       = "overdue"
	KindReminder      = "reminder"
	KindRecovered     = "recovered"
	KindFailures      = "failures"
	KindSpike         = "spike"
	KindSnapshotsDrop = "snapshots_drop"
	KindRepoShrink    = "repo_shrink"
	KindDrillFailed   = "drill_failed"
	KindCheckFailed   = "check_failed"
	KindPaused        = "paused"
	KindNeverReported = "never_reported"
	KindDigest        = "digest"
	KindOutage        = "outage"  // the watchdog itself was offline
	KindStarted       = "started" // there was no saved state
)

// Alert is a message the watchdog should send.
type Alert struct {
	Machine  string `json:"machine"`
	Kind     string `json:"kind"`
	Critical bool   `json:"critical"`
	Text     string `json:"text"`
}

// Entry is one remembered heartbeat.
type Entry struct {
	Seen          int64  `json:"seen"`
	Status        string `json:"status"`
	BytesAdded    int64  `json:"bytes_added"`
	SnapshotCount int    `json:"snapshot_count"`
	RepoSize      int64  `json:"repo_size"`
}

// MachineConfig is static per-machine configuration.
type MachineConfig struct {
	ID        string `json:"id" toml:"id"`
	Secret    string `json:"secret" toml:"secret"`
	IntervalS int64  `json:"interval_s" toml:"interval_s,omitzero"`
	GraceS    int64  `json:"grace_s" toml:"grace_s,omitzero"`
}

// MachineState is the persisted state for one machine.
type MachineState struct {
	ID                  string      `json:"id"`
	LastTS              int64       `json:"last_ts"`
	LastSeen            int64       `json:"last_seen"`
	Last                *hb.Payload `json:"last,omitempty"`
	History             []Entry     `json:"history"`
	PausedUntil         int64       `json:"paused_until"`
	Overdue             bool        `json:"overdue"`
	OverdueSince        int64       `json:"overdue_since"`
	AlertsSent          int         `json:"alerts_sent"`
	NextAlertAt         int64       `json:"next_alert_at"`
	ConsecutiveFailures int         `json:"consecutive_failures"`
	LastDrillOK         *bool       `json:"last_drill_ok,omitempty"`
	LastCheckOK         *bool       `json:"last_check_ok,omitempty"`
	RunningSince        int64       `json:"running_since,omitempty"` // a long backup is in progress
	Since               int64       `json:"since,omitempty"`         // first seen in the config, if it never reported
	NotBefore           int64       `json:"not_before,omitempty"`    // earliest deadline, after the watchdog was offline
}

// Ingest applies an authenticated heartbeat to st and returns alerts.
func Ingest(cfg MachineConfig, st *MachineState, p *hb.Payload, now int64) []Alert {
	var alerts []Alert
	id := cfg.ID
	add := func(kind string, critical bool, f string, a ...any) {
		alerts = append(alerts, Alert{Machine: id, Kind: kind, Critical: critical, Text: fmt.Sprintf(f, a...)})
	}

	if st.Overdue {
		add(KindRecovered, false, "🟢 %s is back — heartbeat received after %s of silence.", id, human(now-st.LastSeen))
	}
	st.Overdue, st.OverdueSince, st.AlertsSent, st.NextAlertAt = false, 0, 0, 0
	st.Since, st.NotBefore = 0, 0

	if p.Status == hb.StatusRunning {
		// Proof of life, not a result: it moves the deadline, but leaves the
		// history, the failure count and a pause alone.
		st.LastTS, st.LastSeen, st.RunningSince = p.TS, now, now-p.DurationS
		if st.Last == nil {
			first := *p
			st.Last = &first
		} else if p.IntervalS > 0 {
			st.Last.IntervalS = p.IntervalS
		}
		return alerts
	}
	st.RunningSince = 0

	prev := lastHealthy(st.History)

	switch p.Status {
	case hb.StatusPaused:
		if p.PausedUntil > now && p.PausedUntil != st.PausedUntil {
			add(KindPaused, false, "⏸ %s paused backups for %s. Dead-man alerts are suspended until then.", id, human(p.PausedUntil-now))
		}
		st.PausedUntil = p.PausedUntil
	case hb.StatusFailed:
		st.PausedUntil = 0
		st.ConsecutiveFailures++
		if n := st.ConsecutiveFailures; n == 2 || (n > 2 && n%6 == 0) {
			msg := ""
			if p.Error != "" {
				msg = "\nLast error: " + truncate(p.Error, 300)
			}
			add(KindFailures, true, "🔴 %s: %d backup runs in a row have FAILED.%s", id, n, msg)
		}
	default: // ok, nochange
		st.PausedUntil = 0
		st.ConsecutiveFailures = 0
		if p.Status == hb.StatusOK && len(okEntries(st.History)) >= SpikeMinHistory {
			median := medianBytes(st.History)
			threshold := max(int64(SpikeFactor)*median, SpikeFloorBytes)
			if p.BytesAdded > threshold {
				add(KindSpike, true, "⚠️ %s: unusual data growth — %s added this run (typical %s). Mass file changes can be a ransomware signature; check the server.",
					id, bytesH(p.BytesAdded), bytesH(median))
			}
		}
		if prev != nil {
			if prev.SnapshotCount >= SnapDropMinPrev && float64(p.SnapshotCount) < float64(prev.SnapshotCount)*SnapDropRatio {
				add(KindSnapshotsDrop, true, "🚨 %s: snapshot count dropped from %d to %d. Someone may be deleting backups — check the server and Drive trash.",
					id, prev.SnapshotCount, p.SnapshotCount)
			}
			if prev.RepoSize >= RepoShrinkMinBytes && float64(p.RepoSize) < float64(prev.RepoSize)*RepoShrinkRatio {
				add(KindRepoShrink, true, "🚨 %s: repository shrank from %s to %s. Possible tampering — Drive keeps deleted files in trash for 30 days.",
					id, bytesH(prev.RepoSize), bytesH(p.RepoSize))
			}
		}
	}

	if p.DrillOK != nil {
		if !*p.DrillOK && (st.LastDrillOK == nil || *st.LastDrillOK) {
			add(KindDrillFailed, true, "🧪 %s: the latest restore drill FAILED.", id)
		}
		v := *p.DrillOK
		st.LastDrillOK = &v
	}
	if p.CheckOK != nil {
		if !*p.CheckOK && (st.LastCheckOK == nil || *st.LastCheckOK) {
			add(KindCheckFailed, true, "🔍 %s: the latest repository integrity check FAILED.", id)
		}
		v := *p.CheckOK
		st.LastCheckOK = &v
	}

	st.LastTS, st.LastSeen = p.TS, now
	pc := *p
	st.Last = &pc
	st.History = append(st.History, Entry{Seen: now, Status: p.Status, BytesAdded: p.BytesAdded, SnapshotCount: p.SnapshotCount, RepoSize: p.RepoSize})
	st.History = trimHistory(st.History, now)
	return alerts
}

// Interval returns the effective backup interval for a machine.
func Interval(cfg MachineConfig, st *MachineState) int64 {
	if st != nil && st.Last != nil && st.Last.IntervalS > 0 {
		return st.Last.IntervalS
	}
	if cfg.IntervalS > 0 {
		return cfg.IntervalS
	}
	return 4 * 3600
}

func grace(cfg MachineConfig) int64 {
	if cfg.GraceS > 0 {
		return cfg.GraceS
	}
	return DefaultGraceS
}

// Deadline returns when the machine becomes overdue (0 if never seen).
func Deadline(cfg MachineConfig, st *MachineState) int64 {
	if st == nil || st.LastSeen == 0 {
		return 0
	}
	iv := Interval(cfg, st)
	d := max(st.LastSeen+2*iv+grace(cfg), st.NotBefore)
	if st.PausedUntil > 0 {
		d = max(d, st.PausedUntil+iv+grace(cfg))
	}
	return d
}

// Tick evaluates the dead-man timer and returns alerts to send.
func Tick(cfg MachineConfig, st *MachineState, now int64) []Alert {
	if st == nil {
		return nil
	}
	if st.LastSeen == 0 {
		return tickNeverSeen(cfg, st, now)
	}
	if st.PausedUntil > now {
		return nil
	}
	deadline := Deadline(cfg, st)
	if now <= deadline {
		return nil
	}
	silent := human(now - st.LastSeen)
	if !st.Overdue {
		st.Overdue, st.OverdueSince, st.AlertsSent = true, deadline, 1
		st.NextAlertAt = now + Escalation[0]
		return []Alert{{Machine: cfg.ID, Kind: KindOverdue, Critical: true, Text: fmt.Sprintf(
			"🔴 DEAD-MAN ALERT: %s has not reported for %s (expected every %s).\nThe server may be down, the agent stopped, or backups are stuck. Check it now.",
			cfg.ID, silent, human(Interval(cfg, st)))}}
	}
	if now >= st.NextAlertAt {
		i := min(st.AlertsSent, len(Escalation)-1)
		st.AlertsSent++
		st.NextAlertAt = now + Escalation[i]
		return []Alert{{Machine: cfg.ID, Kind: KindReminder, Critical: true, Text: fmt.Sprintf(
			"🔴 Reminder #%d: %s still silent — no heartbeat for %s.", st.AlertsSent-1, cfg.ID, silent)}}
	}
	return nil
}

// tickNeverSeen mentions once that a registered machine isn't protected.
func tickNeverSeen(cfg MachineConfig, st *MachineState, now int64) []Alert {
	if st.Since == 0 {
		st.Since = now
	}
	if st.AlertsSent > 0 || now <= max(st.Since+2*Interval(cfg, st)+grace(cfg), st.NotBefore) {
		return nil
	}
	st.AlertsSent = 1
	return []Alert{{Machine: cfg.ID, Kind: KindNeverReported, Critical: true, Text: fmt.Sprintf(
		"🟠 %s was registered %s ago but has never reported, so nothing is watching it yet.\nOn that machine, run: sudo sentinel watchdog test",
		cfg.ID, human(now-st.Since))}}
}

// MachineStatus is one row of GET /status.
type MachineStatus struct {
	ID         string `json:"id"`
	State      string `json:"state"` // ok, overdue, paused, failing, unknown
	LastSeen   int64  `json:"last_seen"`
	LastStatus string `json:"last_status,omitempty"`
}

// Status summarises a machine for /status.
func Status(cfg MachineConfig, st *MachineState, now int64) MachineStatus {
	ms := MachineStatus{ID: cfg.ID, State: "unknown"}
	if st == nil || st.LastSeen == 0 {
		return ms
	}
	ms.LastSeen = st.LastSeen
	if st.Last != nil {
		ms.LastStatus = st.Last.Status
	}
	switch {
	case st.PausedUntil > now:
		ms.State = "paused"
	case st.Overdue || now > Deadline(cfg, st):
		ms.State = "overdue"
	case st.ConsecutiveFailures >= 2:
		ms.State = "failing"
	default:
		ms.State = "ok"
	}
	return ms
}

// Digest renders the weekly summary for one machine.
func Digest(cfg MachineConfig, st *MachineState, now int64) string {
	if st == nil || st.LastSeen == 0 {
		return fmt.Sprintf("📊 %s — no heartbeat ever received. Is the agent configured with this watchdog?", cfg.ID)
	}
	since := now - 7*24*3600
	var runs, changed, failed int
	var bytes int64
	for _, e := range st.History {
		if e.Seen < since || e.Status == hb.StatusPaused {
			continue
		}
		runs++
		switch e.Status {
		case hb.StatusOK:
			changed++
		case hb.StatusFailed:
			failed++
		}
		bytes += e.BytesAdded
	}
	var b strings.Builder
	fmt.Fprintf(&b, "📊 %s — weekly digest\n", cfg.ID)
	fmt.Fprintf(&b, "%d runs, %d with changes, %d failed · %s uploaded", runs, changed, failed, bytesH(bytes))
	if prev := lastHealthy(st.History); prev != nil {
		fmt.Fprintf(&b, " · repo %s, %d snapshots", bytesH(prev.RepoSize), prev.SnapshotCount)
	}
	b.WriteString("\n")
	if st.LastDrillOK != nil {
		fmt.Fprintf(&b, "Restore drill: %s\n", passFail(*st.LastDrillOK))
	}
	if st.LastCheckOK != nil {
		fmt.Fprintf(&b, "Integrity check: %s\n", passFail(*st.LastCheckOK))
	}
	fmt.Fprintf(&b, "Status: %s · last heartbeat %s ago", Status(cfg, st, now).State, human(now-st.LastSeen))
	return b.String()
}

// DigestDue reports whether this week's digest still has to be sent: from its
// scheduled hour (UTC) on, and up to a day late if nothing ran at that hour.
func DigestDue(now, lastSent int64, weekday time.Weekday, hourUTC int) bool {
	const day = 24 * 3600
	today := (now/day + 4) % 7 // 1970-01-01 was a Thursday
	scheduled := now - now%day - (today-int64(weekday)+7)%7*day + int64(hourUTC)*3600
	if scheduled > now {
		scheduled -= 7 * day
	}
	return lastSent < scheduled && now-scheduled < day
}

func passFail(ok bool) string {
	if ok {
		return "passed ✅"
	}
	return "FAILED ❌"
}

func okEntries(h []Entry) []Entry {
	var out []Entry
	for _, e := range h {
		if e.Status == hb.StatusOK || e.Status == hb.StatusNoChange {
			out = append(out, e)
		}
	}
	return out
}

func lastHealthy(h []Entry) *Entry {
	for i := len(h) - 1; i >= 0; i-- {
		if h[i].Status == hb.StatusOK || h[i].Status == hb.StatusNoChange {
			return &h[i]
		}
	}
	return nil
}

// medianBytes is the median bytes_added over the last SpikeWindow runs that
// uploaded something (status ok).
func medianBytes(h []Entry) int64 {
	var v []int64
	for i := len(h) - 1; i >= 0 && len(v) < SpikeWindow; i-- {
		if h[i].Status == hb.StatusOK {
			v = append(v, h[i].BytesAdded)
		}
	}
	if len(v) == 0 {
		return 0
	}
	sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
	n := len(v)
	if n%2 == 1 {
		return v[n/2]
	}
	return (v[n/2-1] + v[n/2]) / 2
}

func trimHistory(h []Entry, now int64) []Entry {
	cut := 0
	for cut < len(h) && now-h[cut].Seen > HistoryMaxAge {
		cut++
	}
	h = h[cut:]
	if len(h) > HistoryMax {
		h = h[len(h)-HistoryMax:]
	}
	return h
}

func human(s int64) string {
	if s < 0 {
		s = 0
	}
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm", s/60)
	case s < 48*3600:
		if m := (s % 3600) / 60; m > 0 {
			return fmt.Sprintf("%dh%02dm", s/3600, m)
		}
		return fmt.Sprintf("%dh", s/3600)
	default:
		return fmt.Sprintf("%dd%dh", s/86400, (s%86400)/3600)
	}
}

func bytesH(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	v, i := float64(n)/1024, 0
	for v >= 1024 && i < 5 {
		v /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %ciB", v, "KMGTPE"[i])
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// MachineView is the per-machine detail shown on the (authenticated) web
// dashboard. The TypeScript Worker builds the same shape; both are checked
// against watchdog/testdata/view-vector.json.
type MachineView struct {
	MachineStatus
	IntervalS           int64       `json:"interval_s"`
	Deadline            int64       `json:"deadline"`
	PausedUntil         int64       `json:"paused_until"`
	OverdueSince        int64       `json:"overdue_since"`
	ConsecutiveFailures int         `json:"consecutive_failures"`
	RunningSince        int64       `json:"running_since,omitempty"`
	LastDrillOK         *bool       `json:"last_drill_ok,omitempty"`
	LastCheckOK         *bool       `json:"last_check_ok,omitempty"`
	Last                *hb.Payload `json:"last,omitempty"`
	History             []Entry     `json:"history"`
}

// View returns the dashboard view of one machine.
func View(cfg MachineConfig, st *MachineState, now int64) MachineView {
	v := MachineView{MachineStatus: Status(cfg, st, now), IntervalS: Interval(cfg, st), Deadline: Deadline(cfg, st), History: []Entry{}}
	if st == nil {
		return v
	}
	v.PausedUntil, v.OverdueSince, v.ConsecutiveFailures, v.RunningSince = st.PausedUntil, st.OverdueSince, st.ConsecutiveFailures, st.RunningSince
	v.LastDrillOK, v.LastCheckOK, v.Last = st.LastDrillOK, st.LastCheckOK, st.Last
	if st.History != nil {
		v.History = st.History
	}
	return v
}
