package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/sentinel-backup/sentinel/internal/telegram"
	"github.com/sentinel-backup/sentinel/watchdog/internal/config"
)

//go:embed sentinel-watchdog.service
var systemdUnit string

const (
	serviceName = "sentinel-watchdog.service"
	unitPath    = "/etc/systemd/system/sentinel-watchdog.service"
	caddyfile   = "/etc/caddy/Caddyfile"
	localListen = "127.0.0.1:8080"
)

func serviceActive() bool {
	return exec.Command("systemctl", "is-active", "--quiet", serviceName).Run() == nil
}

func cmdSetup(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	force := fs.Bool("force", false, "redo setup over an existing config (machines are kept)")
	noService := fs.Bool("no-service", false, "don't install/start the systemd service")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := requireRoot(); err != nil {
		return err
	}
	c := config.New()
	if old, err := config.ReadFile(configPath); err == nil {
		if !*force && !confirm(configPath+" exists. Reconfigure it? (registered machines are kept)", false) {
			return errors.New("cancelled (manage machines with: sentinel-watchdog machine add|list|remove)")
		}
		c = old
	}

	fmt.Printf("🛡  Sentinel watchdog %s setup\n", version)
	fmt.Println("The watchdog alerts you when a server's backups go silent or look suspicious.")
	fmt.Println("It must NOT run on a server it watches (different provider is best).")

	// --- address & HTTPS -------------------------------------------------
	section("Address")
	fmt.Println("Agents send heartbeats over the internet, so use HTTPS. Enter either")
	fmt.Println("  • a domain whose DNS A/AAAA record points at this machine, or")
	fmt.Println("  • the hostname of a tunnel or proxy that forwards to this machine. That also")
	fmt.Println("    works behind a home router, with no open ports (e.g. Cloudflare Tunnel).")
	fmt.Println("Leave empty for plain HTTP on port 8080 (testing only; no dashboard).")
	defDomain := ""
	if strings.HasPrefix(c.PublicURL, "https://") {
		defDomain = strings.TrimPrefix(c.PublicURL, "https://")
	}
	domain := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(prompt("Domain", defDomain), "https://"), "http://"), "/")
	tls := domain != ""
	caddy := false
	if tls {
		c.PublicURL = "https://" + domain
		c.Listen = localListen
		caddy = confirm("Get the HTTPS certificate on this machine, with Caddy? (No: a tunnel or proxy does it)", true)
		if !caddy {
			fmt.Printf("Point the tunnel or proxy for %s at http://%s\n", domain, localListen)
		}
	} else {
		c.Listen = ":8080"
		c.PublicURL = strings.TrimRight(prompt("Public URL agents will use", "http://"+publicIP()+":8080"), "/")
		fmt.Println("! Without HTTPS heartbeats are still signed and can't be forged, but anyone on")
		fmt.Println("  the path can read them. Re-run setup with a domain before production use.")
	}
	if c.StateFile == "" {
		c.StateFile = "/var/lib/sentinel-watchdog/state.json"
	}

	// --- telegram ----------------------------------------------------------
	section("Telegram")
	fmt.Println("Alerts come from a Telegram bot. Use a NEW bot just for the watchdog")
	fmt.Println("(@BotFather → /newbot): if a server is hacked, its own bot token leaks,")
	fmt.Println("but this one doesn't. A bot can't be shared with an agent anyway.")
	if c.Telegram.Token != "" && confirm("Keep the configured bot?", true) {
		// keep
	} else if tok := readSecret("Bot token (empty to skip): "); tok != "" {
		bot := telegram.New(tok)
		me, err := bot.GetMe(ctx)
		if err != nil {
			fmt.Println("✘", err, "— skipping Telegram; re-run setup to add it")
		} else {
			fmt.Printf("✔ bot @%s\n", me.Username)
			c.Telegram.Token = tok
			fmt.Printf("Open Telegram and send /start to @%s (waiting up to 3 minutes)…\n", me.Username)
			chat, err := bot.DiscoverChat(ctx, func(who string, chat int64) bool {
				return confirm(fmt.Sprintf("Got a message from %s (chat id %d). Send alerts there?", who, chat), true)
			})
			if err == nil {
				c.Telegram.ChatIDs = []int64{chat}
			} else {
				fmt.Println("!", err)
				var id int64
				if _, err := fmt.Sscan(prompt("Chat ID (from https://api.telegram.org/bot<TOKEN>/getUpdates)", "0"), &id); err == nil && id != 0 {
					c.Telegram.ChatIDs = []int64{id}
				}
			}
		}
	}
	if c.Telegram.Token != "" && len(c.Telegram.ChatIDs) > 0 {
		_, err := telegram.New(c.Telegram.Token).Send(ctx, c.Telegram.ChatIDs[0], "🛡 Sentinel watchdog is linked to this chat. Dead-man alerts and anomalies will arrive here.", telegram.SendOptions{Plain: true})
		if err != nil {
			fmt.Println("! test message failed:", err)
		} else {
			fmt.Println("✔ test message sent")
		}
	} else {
		fmt.Println("! No Telegram: alerts will only be written to the log (journalctl -u sentinel-watchdog).")
	}

	// --- dashboard -------------------------------------------------------------
	section("Dashboard")
	newPassword := ""
	if !tls {
		fmt.Println("Skipped: the dashboard needs HTTPS (its password would travel in clear text).")
		c.UI.Password = ""
	} else if confirm("Enable the read-only web dashboard at "+c.PublicURL+"/ ?", true) {
		if c.UI.Password != "" && confirm("Keep the current dashboard password?", true) {
			// keep
		} else {
			newPassword = randomString(24)
			c.UI.Password = newPassword
		}
		if c.UI.Username == "" {
			c.UI.Username = "admin"
		}
	} else {
		c.UI.Password = ""
	}

	// --- save ----------------------------------------------------------------
	section("Saving")
	if err := saveAndReload(c); err != nil {
		return err
	}
	fmt.Println("✔ config written to", configPath, "(0600)")

	// --- service & https ---------------------------------------------------
	if !*noService && configPath == config.DefaultPath {
		section("Service")
		if err := installService(); err != nil {
			fmt.Println("✘", err)
		} else if err := waitHealthy("http://"+localListen+"/healthz", 10*time.Second); err != nil {
			fmt.Println("✘ service started but not answering:", err, "— see: journalctl -u sentinel-watchdog")
		} else {
			fmt.Println("✔ sentinel-watchdog.service running")
		}
		if caddy {
			setupCaddy(domain)
		}
	}

	// --- summary -------------------------------------------------------------
	section("Done")
	fmt.Println("Watchdog URL:", c.PublicURL)
	if newPassword != "" {
		fmt.Printf("Dashboard:    %s/   user %s   password %s\n", c.PublicURL, c.UI.Username, newPassword)
		fmt.Println("              ⚠️  Save this password now. It is only shown once.")
	}
	fmt.Println("Uptime monitor (optional): point UptimeRobot at", c.PublicURL+"/status")
	if len(c.Machines) == 0 && confirm("\nRegister your first server now?", true) {
		return machineAdd(nil)
	}
	fmt.Println("\nNext: register each server with  sudo sentinel-watchdog machine add <id>")
	return nil
}

func installService() error {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return errors.New("systemd not found — run `sentinel-watchdog serve` under your init system")
	}
	if err := os.WriteFile(unitPath, []byte(systemdUnit), 0o644); err != nil {
		return err
	}
	cmds := [][]string{{"daemon-reload"}, {"enable", serviceName}, {"restart", serviceName}}
	for _, a := range cmds {
		if out, err := exec.Command("systemctl", a...).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl %s: %v: %s", strings.Join(a, " "), err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// setupCaddy puts Caddy (automatic Let's Encrypt HTTPS) in front of the watchdog.
func setupCaddy(domain string) {
	section("HTTPS (Caddy)")
	if _, err := exec.LookPath("caddy"); err != nil {
		if _, aerr := exec.LookPath("apt-get"); aerr == nil && confirm("Caddy (free automatic HTTPS) is not installed. Install it with apt-get?", true) {
			cmd := exec.Command("apt-get", "install", "-y", "caddy")
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			if err := cmd.Run(); err != nil {
				fmt.Println("✘ apt-get install caddy failed. Install it from https://caddyserver.com/docs/install then re-run setup.")
				return
			}
		} else {
			fmt.Println("Install Caddy (https://caddyserver.com/docs/install), then add to", caddyfile+":")
			fmt.Printf("\n%s\n", caddyBlock(domain))
			return
		}
	}
	b, _ := os.ReadFile(caddyfile)
	if strings.Contains(string(b), domain+" {") {
		fmt.Println("✔", caddyfile, "already has", domain)
	} else if confirm("Add "+domain+" to "+caddyfile+"?", true) {
		nb := append(bytes.TrimRight(b, "\n"), []byte("\n\n# Sentinel watchdog (added by sentinel-watchdog setup)\n"+caddyBlock(domain))...)
		if len(b) == 0 {
			nb = []byte(caddyBlock(domain))
		}
		if err := os.MkdirAll(filepath.Dir(caddyfile), 0o755); err == nil {
			err = os.WriteFile(caddyfile, nb, 0o644)
			if err != nil {
				fmt.Println("✘", err)
				return
			}
		}
	} else {
		fmt.Printf("Add this to your reverse proxy:\n\n%s\n", caddyBlock(domain))
		return
	}
	if out, err := exec.Command("systemctl", "reload-or-restart", "caddy").CombinedOutput(); err != nil {
		fmt.Println("✘ reloading caddy:", strings.TrimSpace(string(out)))
		return
	}
	fmt.Println("Waiting for the HTTPS certificate (needs DNS pointing here and ports 80/443 open)…")
	if err := waitHealthy("https://"+domain+"/healthz", 90*time.Second); err != nil {
		fmt.Println("! https://"+domain+" not reachable yet:", err)
		fmt.Println("  Check DNS, open ports 80 and 443 (e.g. ufw allow 80,443/tcp), then: journalctl -u caddy")
		return
	}
	fmt.Println("✔ https://" + domain + " is live")
}

func caddyBlock(domain string) string {
	return domain + " {\n\treverse_proxy " + localListen + "\n}\n"
}

func publicIP() string {
	conn, err := net.Dial("udp", "1.1.1.1:80") // no packets sent; picks the outbound interface
	if err != nil {
		return "YOUR_SERVER_IP"
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP.String()
}
