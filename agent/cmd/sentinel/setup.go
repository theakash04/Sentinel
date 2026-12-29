package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/config"
	"github.com/sentinel-backup/sentinel/agent/internal/engine"
	"github.com/sentinel-backup/sentinel/internal/telegram"
)

//go:embed sentinel.service
var systemdUnit string

const unitPath = "/etc/systemd/system/sentinel.service"

// requireRoot refuses to run as non-root unless the config path is not the
// system default (useful for tests and unprivileged trial runs).
func requireRoot() error {
	if os.Geteuid() == 0 || configPath != config.DefaultPath {
		return nil
	}
	return errors.New("this command must run as root (sudo sentinel ...)")
}

var (
	idSanitize  = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)
	containerID = regexp.MustCompile(`^[0-9a-f]{12}$`)
)

func defaultMachineID() string {
	h, _ := os.Hostname()
	if app.InContainer() && containerID.MatchString(h) {
		return "" // Docker's random name; ask instead
	}
	h, _, _ = strings.Cut(h, ".")
	h = strings.Trim(idSanitize.ReplaceAllString(h, "-"), "-._")
	if h == "" {
		h = "server"
	}
	if len(h) > 63 {
		h = h[:63]
	}
	return h
}

// setupDrive walks the user through creating a Drive remote with their own
// OAuth client and writes it to the rclone config.
func setupDrive(ctx context.Context, e *engine.Engine, remote string) error {
	fmt.Print(`
Sentinel uses YOUR OWN Google OAuth client (free), so you are never
throttled by rclone's shared client ID. One-time setup, ~3 minutes:

  1. https://console.cloud.google.com/ → create a project (e.g. "sentinel")
  2. APIs & Services → Library → enable "Google Drive API"
  3. OAuth consent screen → External → add your Gmail as a test user,
     then PUBLISH the app ("In production"). Unpublished apps get tokens
     that expire after 7 days. The drive.file scope needs no Google review.
  4. Credentials → Create credentials → OAuth client ID → "Desktop app"
     → copy the Client ID and Client secret.

Scope used: drive.file — Sentinel can only see files it created itself,
never the rest of your Drive.
`)
	id, err := promptRequired("Client ID")
	if err != nil {
		return err
	}
	secret, err := readSecret("Client secret: ")
	if err != nil || secret == "" {
		return errors.New("client secret is required")
	}
	fmt.Printf(`
Now, on any computer with a web browser and rclone installed
(https://rclone.org/install/), run:

    rclone authorize "drive" "%s"

Sign in with the Google account that should hold the backups, then paste
everything rclone prints between the ---> and <--- markers below,
followed by an empty line:
`, engine.AuthorizeArgs(id, secret, "drive.file"))
	for attempt := 0; attempt < 3; attempt++ {
		tok, err := readBlock()
		if err != nil {
			return err
		}
		err = e.CreateDriveRemote(ctx, engine.DriveRemote{Name: remote, ClientID: id, ClientSecret: secret, Token: tok})
		if err == nil {
			break
		}
		fmt.Println("✘", err, "— try pasting again:")
		if attempt == 2 {
			return err
		}
	}
	fmt.Print("Checking Drive access… ")
	cctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := e.RemoteReachable(cctx, remote); err != nil {
		fmt.Println("✘")
		return err
	}
	fmt.Println("✔")
	return nil
}

// discoverChat waits for the owner to message the bot and returns the chat.
func discoverChat(ctx context.Context, bot *telegram.Bot, username string) (int64, error) {
	fmt.Printf("\nOpen Telegram and send /start to @%s (waiting up to 3 minutes)…\n", username)
	chat, err := bot.DiscoverChat(ctx, func(who string, chat int64) bool {
		return confirmDefault(fmt.Sprintf("Got a message from %s (chat id %d). Make this the owner?", who, chat), true)
	})
	if err != nil {
		return 0, fmt.Errorf("%w; you can add telegram.allowed_chat_ids to the config later", err)
	}
	return chat, nil
}

// installService writes and enables the systemd unit.
func installService() error {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return errors.New("systemd not found — run `sentinel daemon` under your init system")
	}
	if err := os.WriteFile(unitPath, []byte(systemdUnit), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", "--now", "sentinel.service"}} {
		if out, err := exec.Command("systemctl", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func writeSecretFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content+"\n"), 0o600)
}
