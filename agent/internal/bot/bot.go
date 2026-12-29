// Package bot is Sentinel's Telegram control plane: it long-polls for owner
// commands, enforces the chat allowlist, requires inline confirmation (and
// optionally a PIN) for destructive actions, and audits everything.
package bot

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/config"
	"github.com/sentinel-backup/sentinel/agent/internal/engine"
	"github.com/sentinel-backup/sentinel/agent/internal/kit"
	"github.com/sentinel-backup/sentinel/agent/internal/notify"
	"github.com/sentinel-backup/sentinel/agent/internal/report"
	"github.com/sentinel-backup/sentinel/agent/internal/restore"
	"github.com/sentinel-backup/sentinel/agent/internal/runner"
	"github.com/sentinel-backup/sentinel/agent/internal/state"
	"github.com/sentinel-backup/sentinel/agent/internal/verify"
	"github.com/sentinel-backup/sentinel/internal/telegram"
)

// Job is work the bot hands to the daemon's serialized job queue.
type Job struct {
	Name   string
	Source string
	Fn     func(ctx context.Context)
}

// Controller is implemented by the daemon.
type Controller interface {
	Submit(Job) error
	NextRun() time.Time
	StartedAt() time.Time
	Wake()
}

// Tunables.
const (
	ConfirmTTL     = 5 * time.Minute
	SessionTTL     = 10 * time.Minute
	MaxMessageAge  = 5 * time.Minute
	MaxPause       = 7 * 24 * time.Hour
	MaxMute        = 30 * 24 * time.Hour
	MaxPINFailures = 3
	PINLockout     = 15 * time.Minute
)

// Commands shown in the Telegram menu.
var Commands = [][2]string{
	{"status", "Last run, next run, repo size, uptime"},
	{"snapshots", "Restore points"},
	{"run", "Back up now"},
	{"verify", "Integrity check now"},
	{"drill", "Restore drill now"},
	{"restore", "Restore files (guided)"},
	{"pause", "Pause backups, e.g. /pause 6h"},
	{"resume", "Resume backups"},
	{"report", "Digest of the last 7 days"},
	{"mute", "Silence non-critical alerts, e.g. /mute 12h"},
	{"unmute", "Unmute"},
	{"audit", "Recent command audit log"},
	{"help", "Command list"},
}

type pending struct {
	chat    int64
	action  string
	detail  string
	expires time.Time
	msgID   int64
	run     func(ctx context.Context) string // returns the result text
}

type session struct {
	step     int // 1 pick snapshot, 2 enter path, 3 pick target
	snap     string
	snapTime time.Time
	path     string
	isDir    bool
	expires  time.Time
}

// Bot handles Telegram updates.
type Bot struct {
	a       *app.App
	tg      *telegram.Bot
	ctl     Controller
	allowed map[int64]bool
	pinHash string
	now     func() time.Time

	mu          sync.Mutex
	pending     map[string]*pending
	sessions    map[int64]*session
	awaitingPIN map[int64]string
	pinFails    map[int64]int
	pinLock     map[int64]time.Time
	lastUnauth  map[int64]time.Time
}

// New creates a Bot. Returns nil if Telegram is not configured.
func New(a *app.App, ctl Controller) *Bot {
	if a.Cfg.Telegram.Token == "" {
		return nil
	}
	b := &Bot{
		a: a, tg: telegram.New(a.Cfg.Telegram.Token), ctl: ctl,
		allowed: map[int64]bool{}, pinHash: a.Cfg.Telegram.PinHash, now: time.Now,
		pending: map[string]*pending{}, sessions: map[int64]*session{},
		awaitingPIN: map[int64]string{}, pinFails: map[int64]int{}, pinLock: map[int64]time.Time{},
		lastUnauth: map[int64]time.Time{},
	}
	for _, id := range a.Cfg.Telegram.AllowedChatIDs {
		b.allowed[id] = true
	}
	return b
}

// Run long-polls until ctx is cancelled.
func (b *Bot) Run(ctx context.Context) {
	log := b.a.Log.With("component", "bot")
	if err := b.tg.SetCommands(ctx, Commands); err != nil {
		log.Warn("setMyCommands", "err", err)
	}
	offStr, _ := b.a.DB.Get(state.KeyTelegramOffset)
	offset, _ := strconv.ParseInt(offStr, 10, 64)
	backoff := time.Second
	for ctx.Err() == nil {
		ups, err := b.tg.GetUpdates(ctx, offset, 50)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Warn("getUpdates", "err", err, "retry_in", backoff)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return
			}
			backoff = min(backoff*2, 2*time.Minute)
			continue
		}
		backoff = time.Second
		for _, u := range ups {
			offset = u.UpdateID + 1
			b.handle(ctx, u)
		}
		if len(ups) > 0 {
			_ = b.a.DB.Set(state.KeyTelegramOffset, strconv.FormatInt(offset, 10))
		}
		b.gc()
	}
}

func (b *Bot) gc() {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	for k, p := range b.pending {
		if now.After(p.expires) {
			delete(b.pending, k)
		}
	}
	for k, s := range b.sessions {
		if now.After(s.expires) {
			delete(b.sessions, k)
		}
	}
}

// authorized implements the allowlist: the chat must be allowlisted, and in
// non-private chats the sender must be allowlisted too.
func (b *Bot) authorized(chatID, fromID int64) bool {
	if !b.allowed[chatID] {
		return false
	}
	return chatID == fromID || b.allowed[fromID]
}

func (b *Bot) handle(ctx context.Context, u telegram.Update) {
	defer func() {
		if r := recover(); r != nil {
			b.a.Log.Error("bot handler panic", "panic", r)
		}
	}()
	switch {
	case u.CallbackQuery != nil:
		cq := u.CallbackQuery
		if cq.Message == nil {
			return
		}
		if !b.authorized(cq.Message.Chat.ID, cq.From.ID) {
			b.unauthorized(cq.Message.Chat.ID, cq.From.ID, "callback")
			_ = b.tg.AnswerCallback(ctx, cq.ID, "Not authorized")
			return
		}
		b.onCallback(ctx, cq)
	case u.Message != nil:
		m := u.Message
		var from int64
		if m.From != nil {
			from = m.From.ID
		}
		if !b.authorized(m.Chat.ID, from) {
			b.unauthorized(m.Chat.ID, from, m.Text)
			return
		}
		if b.now().Sub(time.Unix(m.Date, 0)) > MaxMessageAge {
			return // stale command queued while the agent was down
		}
		b.onMessage(ctx, m)
	}
}

func (b *Bot) unauthorized(chat, from int64, what string) {
	b.mu.Lock()
	last := b.lastUnauth[chat]
	if b.now().Sub(last) < time.Hour {
		b.mu.Unlock()
		return
	}
	b.lastUnauth[chat] = b.now()
	b.mu.Unlock()
	b.a.Log.Warn("telegram: ignoring unauthorized chat", "chat", chat, "from", from)
	b.a.Audit(fmt.Sprintf("telegram:%d", chat), "unauthorized", engine.Tail(what, 80), "ignored")
}

func (b *Bot) reply(ctx context.Context, chat int64, html string, kb telegram.Keyboard) int64 {
	m, err := b.tg.Send(ctx, chat, html, telegram.SendOptions{Keyboard: kb})
	if err != nil {
		b.a.Log.Warn("telegram send", "err", err)
		return 0
	}
	return m.MessageID
}

func src(chat int64) string { return fmt.Sprintf("telegram:%d", chat) }

func (b *Bot) onMessage(ctx context.Context, m *telegram.Message) {
	chat := m.Chat.ID
	text := strings.TrimSpace(m.Text)

	b.mu.Lock()
	nonce, wantPIN := b.awaitingPIN[chat]
	sess := b.sessions[chat]
	b.mu.Unlock()

	if wantPIN && !strings.HasPrefix(text, "/") {
		_ = b.tg.DeleteMessage(ctx, chat, m.MessageID) // don't leave the PIN in chat history
		b.onPIN(ctx, chat, nonce, text)
		return
	}
	if sess != nil && sess.step == 2 && !strings.HasPrefix(text, "/") {
		b.restorePath(ctx, chat, text)
		return
	}
	if !strings.HasPrefix(text, "/") {
		b.reply(ctx, chat, "Send /help for commands.", nil)
		return
	}

	cmd, args, _ := strings.Cut(text, " ")
	cmd, _, _ = strings.Cut(strings.TrimPrefix(cmd, "/"), "@")
	args = strings.TrimSpace(args)
	b.a.Audit(src(chat), "/"+cmd, args, "received")

	switch strings.ToLower(cmd) {
	case "start", "help":
		b.reply(ctx, chat, helpText(), nil)
	case "status":
		b.reply(ctx, chat, report.Status(b.a, report.StatusInfo{NextRun: b.ctl.NextRun(), DaemonSince: b.ctl.StartedAt(), DaemonActive: true}), nil)
	case "snapshots":
		b.snapshots(ctx, chat)
	case "run":
		b.submit(ctx, chat, "backup", func(ctx context.Context) {
			if _, err := runner.Run(ctx, b.a, runner.Options{Trigger: runner.TriggerTelegram}); err != nil {
				b.reply(ctx, chat, "⚠️ "+notify.E(err.Error()), nil)
			}
		})
	case "verify":
		b.submit(ctx, chat, "integrity check", func(ctx context.Context) {
			if _, err := verify.Check(ctx, b.a, src(chat)); err != nil {
				b.reply(ctx, chat, "⚠️ "+notify.E(err.Error()), nil)
			}
		})
	case "drill":
		b.submit(ctx, chat, "restore drill", func(ctx context.Context) {
			if _, _, err := verify.Drill(ctx, b.a, src(chat)); err != nil {
				b.reply(ctx, chat, "⚠️ "+notify.E(err.Error()), nil)
			}
		})
	case "restore":
		b.restoreStart(ctx, chat, "")
	case "pause":
		b.pause(ctx, chat, args)
	case "resume":
		b.resume(ctx, chat)
	case "report":
		b.reply(ctx, chat, report.Digest(b.a, 7), nil)
	case "mute":
		b.mute(ctx, chat, args)
	case "unmute":
		_ = b.a.DB.Delete(state.KeyMutedUntil)
		b.a.Audit(src(chat), "/unmute", "", "ok")
		b.reply(ctx, chat, "🔔 Unmuted.", nil)
	case "audit":
		b.audit(ctx, chat)
	case "cancel":
		b.mu.Lock()
		delete(b.sessions, chat)
		delete(b.awaitingPIN, chat)
		b.mu.Unlock()
		b.reply(ctx, chat, "Cancelled.", nil)
	default:
		b.reply(ctx, chat, "Unknown command. Send /help.", nil)
	}
}

func helpText() string {
	var s strings.Builder
	s.WriteString("🛡 <b>Sentinel commands</b>\n")
	for _, c := range Commands {
		fmt.Fprintf(&s, "/%s — %s\n", c[0], notify.E(c[1]))
	}
	s.WriteString("\nRestore and pause ask for confirmation. Everything is audited (/audit).")
	return s.String()
}

func (b *Bot) submit(ctx context.Context, chat int64, name string, fn func(context.Context)) {
	err := b.ctl.Submit(Job{Name: name, Source: src(chat), Fn: fn})
	if err != nil {
		b.reply(ctx, chat, "⏳ "+notify.E(err.Error()), nil)
		b.a.Audit(src(chat), name, "", "rejected: "+err.Error())
		return
	}
	b.a.Audit(src(chat), name, "", "queued")
	b.reply(ctx, chat, "▶️ "+notify.E(name)+" queued — you'll get a message when it finishes.", nil)
}

func (b *Bot) snapshots(ctx context.Context, chat int64) {
	sctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	snaps, err := b.a.Engine.Snapshots(sctx, false)
	if err != nil {
		b.reply(ctx, chat, "⚠️ "+notify.E(engine.Tail(err.Error(), 800)), nil)
		return
	}
	if len(snaps) == 0 {
		b.reply(ctx, chat, "No snapshots yet. /run to take one.", nil)
		return
	}
	var s strings.Builder
	fmt.Fprintf(&s, "🗂 <b>%d restore points</b> (newest first)\n", len(snaps))
	var kb telegram.Keyboard
	var row []telegram.InlineButton
	for i, n := len(snaps)-1, 0; i >= 0 && n < 10; i, n = i-1, n+1 {
		sn := snaps[i]
		fmt.Fprintf(&s, "<code>%s</code> %s", sn.Short(), sn.Time.Local().Format("Jan 02 15:04"))
		if sn.Summary != nil {
			fmt.Fprintf(&s, " · +%s", notify.Bytes(sn.Summary.DataAdded))
		}
		s.WriteString("\n")
		row = append(row, telegram.InlineButton{Text: "♻️ " + sn.Short(), CallbackData: "rs:" + sn.Short()})
		if len(row) == 2 {
			kb = append(kb, row)
			row = nil
		}
	}
	if len(row) > 0 {
		kb = append(kb, row)
	}
	s.WriteString("Tap one to start a restore.")
	b.reply(ctx, chat, s.String(), kb)
}

// --- confirmations ------------------------------------------------------

func newNonce() string {
	buf := make([]byte, 8)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// confirm asks the owner to confirm a destructive action.
func (b *Bot) confirm(ctx context.Context, chat int64, action, detailHTML string, run func(ctx context.Context) string) {
	nonce := newNonce()
	p := &pending{chat: chat, action: action, detail: detailHTML, expires: b.now().Add(ConfirmTTL), run: run}
	extra := ""
	if b.pinHash != "" {
		extra = "\n🔐 PIN required after confirming."
	}
	kb := telegram.Keyboard{{
		{Text: "✅ Confirm", CallbackData: "ok:" + nonce},
		{Text: "✖ Cancel", CallbackData: "no:" + nonce},
	}}
	p.msgID = b.reply(ctx, chat, "⚠️ <b>Confirm "+notify.E(action)+"</b>\n"+detailHTML+"\n\nExpires in 5 minutes."+extra, kb)
	b.mu.Lock()
	b.pending[nonce] = p
	b.mu.Unlock()
}

func (b *Bot) takePending(nonce string, chat int64) (*pending, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	p, ok := b.pending[nonce]
	if !ok || p.chat != chat {
		return nil, errors.New("this confirmation is no longer valid")
	}
	if b.now().After(p.expires) {
		delete(b.pending, nonce)
		return nil, errors.New("this confirmation expired")
	}
	return p, nil
}

func (b *Bot) execute(ctx context.Context, chat int64, nonce string) {
	b.mu.Lock()
	p, ok := b.pending[nonce]
	delete(b.pending, nonce)
	delete(b.awaitingPIN, chat)
	b.mu.Unlock()
	if !ok {
		return
	}
	_ = b.tg.EditText(ctx, chat, p.msgID, "⏳ <b>"+notify.E(p.action)+"</b> confirmed\n"+p.detail, nil)
	b.a.Audit(src(chat), p.action, notify.StripHTML(p.detail), "confirmed")
	if msg := p.run(ctx); msg != "" {
		b.reply(ctx, chat, msg, nil)
	}
}

func (b *Bot) onPIN(ctx context.Context, chat int64, nonce, pin string) {
	b.mu.Lock()
	if until := b.pinLock[chat]; b.now().Before(until) {
		b.mu.Unlock()
		b.reply(ctx, chat, "🔒 Too many wrong PINs. Try again later.", nil)
		return
	}
	b.mu.Unlock()
	if _, err := b.takePending(nonce, chat); err != nil {
		b.mu.Lock()
		delete(b.awaitingPIN, chat)
		b.mu.Unlock()
		b.reply(ctx, chat, notify.E(err.Error()), nil)
		return
	}
	if !CheckPIN(b.pinHash, pin) {
		b.mu.Lock()
		b.pinFails[chat]++
		fails := b.pinFails[chat]
		if fails >= MaxPINFailures {
			b.pinLock[chat] = b.now().Add(PINLockout)
			b.pinFails[chat] = 0
			delete(b.awaitingPIN, chat)
			delete(b.pending, nonce)
		}
		b.mu.Unlock()
		b.a.Audit(src(chat), "pin", "", "wrong PIN")
		if fails >= MaxPINFailures {
			_ = b.a.Notify.Send(ctx, notify.LevelCritical, fmt.Sprintf("🚨 <b>%s</b> — %d wrong PINs from Telegram. Destructive commands locked for %s.",
				notify.E(b.a.Cfg.Machine.ID), MaxPINFailures, notify.Dur(PINLockout)))
			return
		}
		b.reply(ctx, chat, "❌ Wrong PIN. Reply with your PIN again or /cancel.", nil)
		return
	}
	b.mu.Lock()
	b.pinFails[chat] = 0
	b.mu.Unlock()
	b.execute(ctx, chat, nonce)
}

func (b *Bot) onCallback(ctx context.Context, cq *telegram.CallbackQuery) {
	chat := cq.Message.Chat.ID
	kind, arg, _ := strings.Cut(cq.Data, ":")
	answer := ""
	defer func() { _ = b.tg.AnswerCallback(ctx, cq.ID, answer) }()

	switch kind {
	case "ok":
		p, err := b.takePending(arg, chat)
		if err != nil {
			answer = err.Error()
			_ = b.tg.EditText(ctx, chat, cq.Message.MessageID, notify.E(err.Error()), nil)
			return
		}
		if b.pinHash != "" {
			b.mu.Lock()
			locked := b.now().Before(b.pinLock[chat])
			if !locked {
				b.awaitingPIN[chat] = arg
			}
			b.mu.Unlock()
			if locked {
				answer = "Locked: too many wrong PINs"
				return
			}
			_ = b.tg.EditText(ctx, chat, p.msgID, "🔐 <b>"+notify.E(p.action)+"</b>\n"+p.detail+"\n\nReply with your PIN (the message will be deleted).", nil)
			return
		}
		b.execute(ctx, chat, arg)
	case "no":
		b.mu.Lock()
		p, ok := b.pending[arg]
		delete(b.pending, arg)
		delete(b.awaitingPIN, chat)
		b.mu.Unlock()
		if ok {
			b.a.Audit(src(chat), p.action, notify.StripHTML(p.detail), "cancelled")
		}
		answer = "Cancelled"
		_ = b.tg.EditText(ctx, chat, cq.Message.MessageID, "✖ Cancelled.", nil)
	case "kit":
		if arg == "stored" {
			_ = b.a.DB.SetTime(state.KeyKitAcked, b.now())
			b.a.Audit(src(chat), "kit", "", "stored")
			answer = "Thanks — reminders stopped"
			_ = b.tg.EditText(ctx, chat, cq.Message.MessageID, "📦 Recovery kit marked as stored ✅ (message removed from this chat — keep your saved copy).", nil)
		}
	case "rs":
		b.restoreStart(ctx, chat, arg)
	case "rt":
		b.restoreTarget(ctx, chat, arg)
	case "rx":
		b.mu.Lock()
		delete(b.sessions, chat)
		b.mu.Unlock()
		answer = "Cancelled"
		_ = b.tg.EditText(ctx, chat, cq.Message.MessageID, "✖ Restore cancelled.", nil)
	}
}

// --- pause / resume / mute ------------------------------------------------

func (b *Bot) pause(ctx context.Context, chat int64, args string) {
	if args == "" {
		args = "6h"
	}
	d, err := config.ParseDuration(args)
	if err != nil || d <= 0 || d > MaxPause {
		b.reply(ctx, chat, "Usage: /pause 6h (max 7d)", nil)
		return
	}
	until := b.now().Add(d)
	detail := fmt.Sprintf("Pause backups for <b>%s</b> (until %s). The watchdog will be told, then auto-resume.", notify.E(config.FormatDuration(d)), until.Local().Format("Jan 2 15:04"))
	b.confirm(ctx, chat, "pause", detail, func(ctx context.Context) string {
		if err := b.a.DB.SetTime(state.KeyPausedUntil, until); err != nil {
			return "⚠️ " + notify.E(err.Error())
		}
		b.ctl.Wake()
		hbNote := ""
		if err := runner.SendPausedHeartbeat(ctx, b.a, until); err != nil {
			hbNote = "\n⚠️ Could not notify watchdog: " + notify.E(err.Error())
		}
		return fmt.Sprintf("⏸ Paused until %s.%s", until.Local().Format("Jan 2 15:04"), hbNote)
	})
}

func (b *Bot) resume(ctx context.Context, chat int64) {
	if b.a.PausedUntil().IsZero() {
		b.reply(ctx, chat, "Not paused.", nil)
		return
	}
	_ = b.a.DB.Delete(state.KeyPausedUntil)
	b.a.Audit(src(chat), "/resume", "", "ok")
	b.ctl.Wake()
	// a run right away re-arms the watchdog's dead-man timer
	b.submit(ctx, chat, "backup", func(ctx context.Context) {
		_, _ = runner.Run(ctx, b.a, runner.Options{Trigger: runner.TriggerTelegram})
	})
}

func (b *Bot) mute(ctx context.Context, chat int64, args string) {
	if args == "" {
		args = "12h"
	}
	d, err := config.ParseDuration(args)
	if err != nil || d <= 0 || d > MaxMute {
		b.reply(ctx, chat, "Usage: /mute 12h (max 30d). Failures and dead-man alerts are never muted.", nil)
		return
	}
	until := b.now().Add(d)
	_ = b.a.DB.SetTime(state.KeyMutedUntil, until)
	b.a.Audit(src(chat), "/mute", args, "ok")
	b.reply(ctx, chat, fmt.Sprintf("🔕 Non-critical messages muted until %s. Failures and alerts still come through. /unmute to undo.", until.Local().Format("Jan 2 15:04")), nil)
}

func (b *Bot) audit(ctx context.Context, chat int64) {
	es, err := b.a.DB.RecentAudit(15)
	if err != nil {
		b.reply(ctx, chat, notify.E(err.Error()), nil)
		return
	}
	var s strings.Builder
	s.WriteString("🧾 <b>Audit log</b> (newest first)\n")
	for _, e := range es {
		fmt.Fprintf(&s, "<code>%s</code> %s <b>%s</b> %s → %s\n", e.TS.Local().Format("01-02 15:04"), notify.E(e.Source),
			notify.E(e.Action), notify.E(engine.Tail(e.Detail, 60)), notify.E(engine.Tail(e.Outcome, 60)))
	}
	b.reply(ctx, chat, s.String(), nil)
}

// --- restore wizard -------------------------------------------------------

func (b *Bot) restoreStart(ctx context.Context, chat int64, snap string) {
	sctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	snaps, err := b.a.Engine.Snapshots(sctx, false)
	if err != nil {
		b.reply(ctx, chat, "⚠️ "+notify.E(engine.Tail(err.Error(), 800)), nil)
		return
	}
	if len(snaps) == 0 {
		b.reply(ctx, chat, "No snapshots to restore from.", nil)
		return
	}
	if snap == "" {
		var kb telegram.Keyboard
		for i, n := len(snaps)-1, 0; i >= 0 && n < 8; i, n = i-1, n+1 {
			sn := snaps[i]
			kb = append(kb, []telegram.InlineButton{{Text: sn.Short() + " · " + sn.Time.Local().Format("Jan 02 15:04"), CallbackData: "rs:" + sn.Short()}})
		}
		kb = append(kb, []telegram.InlineButton{{Text: "✖ Cancel", CallbackData: "rx"}})
		b.mu.Lock()
		b.sessions[chat] = &session{step: 1, expires: b.now().Add(SessionTTL)}
		b.mu.Unlock()
		b.reply(ctx, chat, "♻️ <b>Restore</b> — step 1/3: pick a restore point", kb)
		return
	}
	var found *engine.Snapshot
	for i := range snaps {
		if snaps[i].Short() == snap || strings.HasPrefix(snaps[i].ID, snap) {
			found = &snaps[i]
		}
	}
	if found == nil {
		b.reply(ctx, chat, "Snapshot not found.", nil)
		return
	}
	b.mu.Lock()
	b.sessions[chat] = &session{step: 2, snap: found.ID, snapTime: found.Time, expires: b.now().Add(SessionTTL)}
	b.mu.Unlock()
	b.reply(ctx, chat, fmt.Sprintf("♻️ <b>Restore</b> — step 2/3\nSnapshot <code>%s</code> (%s)\n\nReply with the <b>absolute path</b> to restore, e.g. <code>/var/www</code> or <code>/home/app/.env</code>. Reply <code>/</code> for everything. /cancel to stop.",
		found.Short(), found.Time.Local().Format("Jan 02 15:04")), nil)
}

func (b *Bot) restorePath(ctx context.Context, chat int64, text string) {
	p := path.Clean(strings.TrimSpace(text))
	if !path.IsAbs(p) {
		b.reply(ctx, chat, "Path must be absolute (start with /). Try again or /cancel.", nil)
		return
	}
	b.mu.Lock()
	s := b.sessions[chat]
	b.mu.Unlock()
	if s == nil {
		return
	}
	isDir := true
	if p != "/" {
		sctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		node, err := restore.Stat(sctx, b.a.Engine, s.snap, p)
		cancel()
		if err != nil {
			b.reply(ctx, chat, "❌ "+notify.E(err.Error())+"\nTry another path or /cancel.", nil)
			return
		}
		isDir = node.Type == "dir"
	}
	b.mu.Lock()
	s.path, s.isDir, s.step, s.expires = p, isDir, 3, b.now().Add(SessionTTL)
	b.mu.Unlock()
	kb := telegram.Keyboard{
		{{Text: "Original location (overwrite)", CallbackData: "rt:orig"}},
		{{Text: "Safe copy in " + b.a.Cfg.State.Dir + "/restore-…", CallbackData: "rt:safe"}},
		{{Text: "✖ Cancel", CallbackData: "rx"}},
	}
	b.reply(ctx, chat, fmt.Sprintf("♻️ <b>Restore</b> — step 3/3\n<code>%s</code> from <code>%s</code>\nWhere to?", notify.E(p), s.snap[:8]), kb)
}

func (b *Bot) restoreTarget(ctx context.Context, chat int64, which string) {
	b.mu.Lock()
	s := b.sessions[chat]
	delete(b.sessions, chat)
	b.mu.Unlock()
	if s == nil || s.step != 3 {
		b.reply(ctx, chat, "That restore session expired. /restore to start again.", nil)
		return
	}
	req := restore.Request{Snapshot: s.snap, Path: s.path, Verify: true, Source: src(chat)}
	if req.Path == "/" {
		req.Path = ""
	}
	if which == "safe" {
		base := path.Base(s.path)
		if base == "/" {
			base = "root"
		}
		req.To = path.Join(b.a.Cfg.State.Dir, "restore-"+b.now().Format("20060102-150405"), base)
	}
	if err := req.Resolve(); err != nil {
		b.reply(ctx, chat, notify.E(err.Error()), nil)
		return
	}
	warn := ""
	if which == "orig" {
		warn = "\n⚠️ Existing files at the destination will be <b>overwritten</b>."
	}
	detail := fmt.Sprintf("Snapshot <code>%s</code> (%s)\n<code>%s</code> → <code>%s</code>%s",
		s.snap[:8], s.snapTime.Local().Format("Jan 02 15:04"), notify.E(orAll(s.path)), notify.E(req.To), warn)
	b.confirm(ctx, chat, "restore", detail, func(ctx context.Context) string {
		err := b.ctl.Submit(Job{Name: "restore", Source: src(chat), Fn: func(ctx context.Context) {
			// restore.Run sends its own receipt / failure message
			_, _ = restore.Run(ctx, b.a, req)
		}})
		if err != nil {
			return "⏳ " + notify.E(err.Error())
		}
		return "♻️ Restore queued — you'll get a receipt when it's done."
	})
}

func orAll(p string) string {
	if p == "/" || p == "" {
		return "/ (everything)"
	}
	return p
}

// SendKitIfDue sends the monthly recovery-kit reminder when unacknowledged.
func SendKitIfDue(ctx context.Context, a *app.App) {
	if !kit.ReminderDue(a.DB, time.Now()) {
		return
	}
	k, err := KitFromConfig(a.Cfg)
	if err != nil {
		a.Log.Warn("kit reminder", "err", err)
		return
	}
	if err := kit.Send(ctx, a.Notify, a.DB, k, true); err != nil {
		a.Log.Warn("kit reminder", "err", err)
	}
}

// KitFromConfig assembles the recovery kit from config + password file.
func KitFromConfig(c *config.Config) (kit.Kit, error) {
	pw, err := readTrim(c.Repo.PasswordFile)
	if err != nil {
		return kit.Kit{}, err
	}
	return kit.Kit{Machine: c.Machine.ID, Repo: c.Repository(), Password: pw, Remote: c.Repo.Remote, Account: c.Repo.Account, Watchdog: c.Watchdog.URL}, nil
}
