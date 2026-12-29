// Package notify sends messages to the owner: Telegram first, optional SMTP
// fallback.
package notify

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/smtp"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/config"
	"github.com/sentinel-backup/sentinel/internal/telegram"
)

// Level classifies a message. Muting only suppresses LevelInfo.
type Level int

const (
	LevelNone     Level = iota - 1 // do not send at all
	LevelInfo                      // routine: no-change runs, digests
	LevelNotice                    // successful run with changes, drill passed
	LevelCritical                  // failures, anomalies — never muted
)

// MuteChecker reports whether non-critical messages are muted right now.
type MuteChecker func() bool

// Notifier delivers messages to the owner.
type Notifier struct {
	bot    *telegram.Bot
	chats  []int64
	email  emailCfg
	muted  MuteChecker
	stdout io.Writer // dry-run sink (SENTINEL_NOTIFY=stdout)
	log    *slog.Logger
}

type emailCfg struct {
	enabled              bool
	host                 string
	port                 int
	user, pass, from, to string
}

// New builds a Notifier from config. If SENTINEL_NOTIFY=stdout is set,
// messages are printed instead of sent (testing / dry runs).
func New(c *config.Config, muted MuteChecker, log *slog.Logger) *Notifier {
	n := &Notifier{chats: c.Telegram.AllowedChatIDs, muted: muted, log: log}
	if c.Telegram.Token != "" {
		n.bot = telegram.New(c.Telegram.Token)
		n.bot.Client.Timeout = 20 * time.Second
	}
	e := c.Notify.Email
	n.email = emailCfg{e.Enabled, e.Host, e.Port, e.Username, e.Password, e.From, e.To}
	if os.Getenv("SENTINEL_NOTIFY") == "stdout" {
		n.stdout = os.Stdout
	}
	if n.log == nil {
		n.log = slog.Default()
	}
	return n
}

// Bot exposes the underlying Telegram client (nil if not configured).
func (n *Notifier) Bot() *telegram.Bot { return n.bot }

// Send delivers html to every owner chat. Critical messages fall back to
// email if Telegram fails.
func (n *Notifier) Send(ctx context.Context, lvl Level, htmlMsg string) error {
	return n.SendWithKeyboard(ctx, lvl, htmlMsg, nil)
}

// SendWithKeyboard is Send with an inline keyboard.
func (n *Notifier) SendWithKeyboard(ctx context.Context, lvl Level, htmlMsg string, kb telegram.Keyboard) error {
	if lvl == LevelNone {
		return nil
	}
	if lvl < LevelCritical && n.muted != nil && n.muted() {
		n.log.Debug("notification muted", "msg", StripHTML(htmlMsg))
		return nil
	}
	if n.stdout != nil {
		fmt.Fprintf(n.stdout, "── notify (%s) ──\n%s\n", lvl, StripHTML(htmlMsg))
		return nil
	}
	var errs []error
	if n.bot != nil {
		for _, chat := range n.chats {
			_, err := n.bot.Send(ctx, chat, htmlMsg, telegram.SendOptions{Keyboard: kb, Silent: lvl == LevelInfo})
			var ae *telegram.APIError
			if errors.As(err, &ae) && strings.Contains(ae.Description, "can't parse entities") {
				_, err = n.bot.Send(ctx, chat, html.EscapeString(StripHTML(htmlMsg)), telegram.SendOptions{Keyboard: kb})
			}
			if err != nil {
				errs = append(errs, err)
			}
		}
	} else {
		errs = append(errs, errors.New("telegram not configured"))
	}
	if len(errs) > 0 {
		n.log.Warn("telegram delivery failed", "err", errors.Join(errs...))
		if n.email.enabled && (lvl == LevelCritical || n.bot == nil) {
			if err := n.sendEmail(StripHTML(htmlMsg)); err != nil {
				errs = append(errs, err)
				return errors.Join(errs...)
			}
			return nil
		}
		return errors.Join(errs...)
	}
	return nil
}

func (n *Notifier) sendEmail(body string) error {
	subject := "Sentinel alert"
	if line, _, ok := strings.Cut(body, "\n"); ok && line != "" {
		subject = "Sentinel: " + line
	}
	msg := "From: " + n.email.from + "\r\nTo: " + n.email.to + "\r\nSubject: " + subject +
		"\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + strings.ReplaceAll(body, "\n", "\r\n")
	var auth smtp.Auth
	if n.email.user != "" {
		auth = smtp.PlainAuth("", n.email.user, n.email.pass, n.email.host)
	}
	return smtp.SendMail(fmt.Sprintf("%s:%d", n.email.host, n.email.port), auth, n.email.from, []string{n.email.to}, []byte(msg))
}

func (l Level) String() string {
	switch l {
	case LevelInfo:
		return "info"
	case LevelNotice:
		return "notice"
	default:
		return "critical"
	}
}

var tagRe = regexp.MustCompile(`<[^>]*>`)

// StripHTML removes tags and unescapes entities.
func StripHTML(s string) string { return html.UnescapeString(tagRe.ReplaceAllString(s, "")) }

// E escapes text for Telegram HTML.
func E(s string) string { return html.EscapeString(s) }

// Bytes formats a byte count (binary units).
func Bytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// Dur formats a duration for humans.
func Dur(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd%02dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

// Ago formats the time since t ("never" for zero).
func Ago(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return Dur(time.Since(t)) + " ago"
}
