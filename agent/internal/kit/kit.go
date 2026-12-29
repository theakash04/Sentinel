// Package kit generates the repository password and the Recovery Kit — the
// one message that must survive the server burning down.
package kit

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/notify"
	"github.com/sentinel-backup/sentinel/agent/internal/state"
	"github.com/sentinel-backup/sentinel/internal/telegram"
)

const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789" // no 0/O/1/l/I

// PasswordLength is the generated password length (~185 bits of entropy).
const PasswordLength = 32

// GeneratePassword returns a random password using crypto/rand.
func GeneratePassword() (string, error) { return Random(PasswordLength) }

// Random returns n random characters from an unambiguous alphabet.
func Random(n int) (string, error) {
	var b strings.Builder
	max := big.NewInt(int64(len(alphabet)))
	for i := 0; i < n; i++ {
		k, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		b.WriteByte(alphabet[k.Int64()])
	}
	return b.String(), nil
}

// Kit is the information needed to recover from total server loss.
type Kit struct {
	Machine  string
	Repo     string // e.g. rclone:gdrive:backups/hetzner-01
	Password string
	Remote   string
	Account  string
	Watchdog string
}

// Header is the first line of a formatted kit; Parse looks for it.
const Header = "📦 SENTINEL RECOVERY KIT"

// Format renders the kit as plain text (also valid inside <pre>).
func (k Kit) Format() string {
	var b strings.Builder
	b.WriteString(Header + " — store this in your password manager\n")
	fmt.Fprintf(&b, "MACHINE:   %s\n", k.Machine)
	fmt.Fprintf(&b, "REPO:      %s\n", k.Repo)
	fmt.Fprintf(&b, "PASSWORD:  %s\n", k.Password)
	fmt.Fprintf(&b, "REMOTE:    %s\n", k.Remote)
	if k.Account != "" {
		fmt.Fprintf(&b, "ACCOUNT:   %s\n", k.Account)
	}
	if k.Watchdog != "" {
		fmt.Fprintf(&b, "WATCHDOG:  %s\n", k.Watchdog)
	}
	b.WriteString("RECOVER:   install → sentinel recover → paste this message\n")
	b.WriteString("NO-SENTINEL: restic -r <REPO> snapshots   (password above)")
	return b.String()
}

// Parse extracts a Kit from pasted text (tolerates surrounding chatter,
// Telegram forwarding headers and missing optional fields).
func Parse(text string) (*Kit, error) {
	k := &Kit{}
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		key, val, ok := strings.Cut(strings.TrimSpace(sc.Text()), ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		switch strings.ToUpper(strings.TrimSpace(key)) {
		case "MACHINE":
			k.Machine = val
		case "REPO":
			k.Repo = val
		case "PASSWORD":
			k.Password = val
		case "REMOTE":
			k.Remote = val
		case "ACCOUNT":
			k.Account = val
		case "WATCHDOG":
			k.Watchdog = val
		}
	}
	if k.Repo == "" || k.Password == "" {
		return nil, errors.New("recovery kit must contain at least REPO: and PASSWORD: lines")
	}
	if k.Remote == "" {
		if rest, ok := strings.CutPrefix(k.Repo, "rclone:"); ok {
			k.Remote, _, _ = strings.Cut(rest, ":")
		}
	}
	if k.Machine == "" {
		if i := strings.LastIndex(k.Repo, "/"); i >= 0 {
			k.Machine = k.Repo[i+1:]
		}
	}
	return k, nil
}

// Callback data for the "stored" button.
const CallbackStored = "kit:stored"

// Send delivers the kit to the owner with a "Stored ✅" button and records
// when it was sent.
func Send(ctx context.Context, n *notify.Notifier, db *state.DB, k Kit, reminder bool) error {
	var b strings.Builder
	if reminder {
		b.WriteString("🔔 <b>Monthly reminder:</b> you haven't confirmed your recovery kit is stored safely.\n")
		b.WriteString("Without the password below your backups are <b>unrecoverable</b> — by design.\n\n")
	}
	b.WriteString("<pre>" + notify.E(k.Format()) + "</pre>\n")
	b.WriteString("Bots can't post to Saved Messages: <b>forward this</b> to Saved Messages and copy it into your password manager, then tap the button.")
	kb := telegram.Keyboard{{{Text: "Stored ✅", CallbackData: CallbackStored}}}
	if err := n.SendWithKeyboard(ctx, notify.LevelCritical, b.String(), kb); err != nil {
		return err
	}
	return db.SetTime(state.KeyKitLastSent, time.Now())
}

// ReminderDue reports whether the monthly kit reminder should be sent.
func ReminderDue(db *state.DB, now time.Time) bool {
	acked, _ := db.GetTime(state.KeyKitAcked)
	if !acked.IsZero() {
		return false
	}
	last, _ := db.GetTime(state.KeyKitLastSent)
	return last.IsZero() || now.Sub(last) >= 30*24*time.Hour
}
