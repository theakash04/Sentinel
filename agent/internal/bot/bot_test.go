package bot

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/config"
	"github.com/sentinel-backup/sentinel/agent/internal/state"
	"github.com/sentinel-backup/sentinel/internal/telegram"
)

type fakeTG struct {
	mu   sync.Mutex
	sent []string
	kbs  []string
}

func (f *fakeTG) handler(w http.ResponseWriter, r *http.Request) {
	var p map[string]any
	_ = json.NewDecoder(r.Body).Decode(&p)
	f.mu.Lock()
	if t, ok := p["text"].(string); ok {
		f.sent = append(f.sent, t)
	}
	if rm, ok := p["reply_markup"]; ok {
		b, _ := json.Marshal(rm)
		f.kbs = append(f.kbs, string(b))
	}
	f.mu.Unlock()
	io.WriteString(w, `{"ok":true,"result":{"message_id":7,"chat":{"id":1}}}`)
}

func (f *fakeTG) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sent) == 0 {
		return ""
	}
	return f.sent[len(f.sent)-1]
}

type fakeCtl struct{ jobs []Job }

func (c *fakeCtl) Submit(j Job) error   { c.jobs = append(c.jobs, j); return nil }
func (c *fakeCtl) NextRun() time.Time   { return time.Now().Add(time.Hour) }
func (c *fakeCtl) StartedAt() time.Time { return time.Now() }
func (c *fakeCtl) Wake()                {}

const owner = 1001

func setup(t *testing.T, pin string) (*Bot, *fakeTG, *fakeCtl, *app.App) {
	t.Helper()
	tg := &fakeTG{}
	srv := httptest.NewServer(http.HandlerFunc(tg.handler))
	t.Cleanup(srv.Close)
	telegram.API = srv.URL
	cfg := &config.Config{}
	cfg.Machine.ID = "test"
	cfg.Telegram.Token = "T"
	cfg.Telegram.AllowedChatIDs = []int64{owner}
	cfg.State.Dir = t.TempDir()
	cfg.State.LockPath = filepath.Join(cfg.State.Dir, "lock")
	cfg.Repo.Repository = "/nonexistent"
	cfg.ApplyDefaults()
	if pin != "" {
		h, err := HashPIN(pin)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Telegram.PinHash = h
	}
	a, err := app.FromConfig(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	ctl := &fakeCtl{}
	return New(a, ctl), tg, ctl, a
}

func msg(chat, from int64, text string) telegram.Update {
	return telegram.Update{Message: &telegram.Message{MessageID: 5, Chat: telegram.Chat{ID: chat, Type: "private"}, From: &telegram.User{ID: from}, Date: time.Now().Unix(), Text: text}}
}

func cb(chat int64, data string) telegram.Update {
	return telegram.Update{CallbackQuery: &telegram.CallbackQuery{ID: "q", From: telegram.User{ID: chat}, Data: data, Message: &telegram.Message{MessageID: 7, Chat: telegram.Chat{ID: chat}}}}
}

func TestAllowlist(t *testing.T) {
	b, tg, ctl, a := setup(t, "")
	ctx := context.Background()
	b.handle(ctx, msg(666, 666, "/run"))
	if len(ctl.jobs) != 0 || len(tg.sent) != 0 {
		t.Fatal("stranger was able to run a command")
	}
	// group chat that is allowlisted, but sender is not
	b.allowed[-500] = true
	b.handle(ctx, msg(-500, 777, "/run"))
	if len(ctl.jobs) != 0 {
		t.Fatal("non-owner in group ran a command")
	}
	es, _ := a.DB.RecentAudit(10)
	if len(es) == 0 || es[len(es)-1].Action != "unauthorized" {
		t.Fatalf("unauthorized access not audited: %+v", es)
	}
	b.handle(ctx, msg(owner, owner, "/run"))
	if len(ctl.jobs) != 1 || ctl.jobs[0].Name != "backup" {
		t.Fatalf("owner /run not queued: %+v", ctl.jobs)
	}
}

func TestStaleMessagesIgnored(t *testing.T) {
	b, _, ctl, _ := setup(t, "")
	u := msg(owner, owner, "/run")
	u.Message.Date = time.Now().Add(-time.Hour).Unix()
	b.handle(context.Background(), u)
	if len(ctl.jobs) != 0 {
		t.Fatal("stale command executed")
	}
}

func pendingNonce(t *testing.T, b *Bot) string {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	for k := range b.pending {
		return k
	}
	t.Fatal("no pending confirmation")
	return ""
}

func TestPauseRequiresConfirmation(t *testing.T) {
	b, tg, _, a := setup(t, "")
	ctx := context.Background()
	b.handle(ctx, msg(owner, owner, "/pause 2h"))
	if !a.PausedUntil().IsZero() {
		t.Fatal("paused without confirmation")
	}
	if !strings.Contains(tg.last(), "Confirm pause") {
		t.Fatalf("no confirmation prompt: %q", tg.last())
	}
	nonce := pendingNonce(t, b)
	// a different chat can't confirm
	b.handle(ctx, cb(999, "ok:"+nonce))
	if !a.PausedUntil().IsZero() {
		t.Fatal("foreign chat confirmed")
	}
	b.handle(ctx, cb(owner, "ok:"+nonce))
	if p := a.PausedUntil(); p.IsZero() || time.Until(p) > 2*time.Hour+time.Minute {
		t.Fatalf("pause not applied: %v", p)
	}
	// nonce is single-use
	_ = a.DB.Delete(state.KeyPausedUntil)
	b.handle(ctx, cb(owner, "ok:"+nonce))
	if !a.PausedUntil().IsZero() {
		t.Fatal("nonce reused")
	}
}

func TestConfirmationExpires(t *testing.T) {
	b, _, _, a := setup(t, "")
	ctx := context.Background()
	b.handle(ctx, msg(owner, owner, "/pause 1h"))
	nonce := pendingNonce(t, b)
	b.now = func() time.Time { return time.Now().Add(ConfirmTTL + time.Second) }
	b.handle(ctx, cb(owner, "ok:"+nonce))
	if !a.PausedUntil().IsZero() {
		t.Fatal("expired confirmation accepted")
	}
}

func TestPINFlow(t *testing.T) {
	b, _, _, a := setup(t, "4321")
	ctx := context.Background()
	b.handle(ctx, msg(owner, owner, "/pause 1h"))
	nonce := pendingNonce(t, b)
	b.handle(ctx, cb(owner, "ok:"+nonce))
	if !a.PausedUntil().IsZero() {
		t.Fatal("PIN skipped")
	}
	b.handle(ctx, msg(owner, owner, "0000"))
	if !a.PausedUntil().IsZero() {
		t.Fatal("wrong PIN accepted")
	}
	b.handle(ctx, msg(owner, owner, "4321"))
	if a.PausedUntil().IsZero() {
		t.Fatal("correct PIN rejected")
	}
}

func TestPINLockout(t *testing.T) {
	b, _, _, a := setup(t, "4321")
	ctx := context.Background()
	b.handle(ctx, msg(owner, owner, "/pause 1h"))
	nonce := pendingNonce(t, b)
	b.handle(ctx, cb(owner, "ok:"+nonce))
	for i := 0; i < MaxPINFailures; i++ {
		b.handle(ctx, msg(owner, owner, "9999"))
	}
	// locked: even the right PIN for a fresh request is refused
	b.handle(ctx, msg(owner, owner, "/pause 1h"))
	n2 := pendingNonce(t, b)
	b.handle(ctx, cb(owner, "ok:"+n2))
	b.handle(ctx, msg(owner, owner, "4321"))
	if !a.PausedUntil().IsZero() {
		t.Fatal("lockout bypassed")
	}
}

func TestMuteAndKitAck(t *testing.T) {
	b, _, _, a := setup(t, "")
	ctx := context.Background()
	b.handle(ctx, msg(owner, owner, "/mute 3h"))
	if !a.Muted() {
		t.Fatal("not muted")
	}
	b.handle(ctx, msg(owner, owner, "/unmute"))
	if a.Muted() {
		t.Fatal("still muted")
	}
	b.handle(ctx, cb(owner, "kit:stored"))
	if acked, _ := a.DB.GetTime(state.KeyKitAcked); acked.IsZero() {
		t.Fatal("kit ack not stored")
	}
}

func TestPINHash(t *testing.T) {
	h, err := HashPIN("123456")
	if err != nil {
		t.Fatal(err)
	}
	if !CheckPIN(h, "123456") || CheckPIN(h, "123457") || CheckPIN("garbage", "123456") {
		t.Fatal("PIN check wrong")
	}
	if _, err := HashPIN("12"); err == nil {
		t.Fatal("short PIN accepted")
	}
}
