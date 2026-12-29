package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/config"
	"github.com/sentinel-backup/sentinel/agent/internal/kit"
	"github.com/sentinel-backup/sentinel/agent/internal/runner"
	"github.com/sentinel-backup/sentinel/internal/hb"
)

func cmdWatchdog(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: sentinel watchdog connect <token | https://…> | test | disconnect")
	}
	switch args[0] {
	case "connect":
		tok := ""
		if len(args) > 1 {
			tok = args[1]
		} else if s, err := promptRequired("Registration token (from `sentinel-watchdog machine add`) or the watchdog's URL"); err == nil {
			tok = s
		} else {
			return err
		}
		return watchdogConnect(ctx, tok)
	case "test":
		return watchdogTest(ctx)
	case "disconnect":
		return watchdogDisconnect()
	}
	return fmt.Errorf("unknown watchdog command %q (connect, test, disconnect)", args[0])
}

func watchdogConnect(ctx context.Context, target string) error {
	if err := requireRoot(); err != nil {
		return err
	}
	if !hb.IsToken(target) && !isURL(target) {
		return errors.New("expected a token (swd1_…) or a URL starting with https://")
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("%w\nRun `%s` first (it can take the token or URL directly)", err, initCommand())
	}
	registered, err := linkWatchdog(cfg, target)
	if err != nil {
		return err
	}
	if err := cfg.Write(configPath); err != nil {
		return err
	}
	fmt.Println("✔ watchdog set to", cfg.Watchdog.URL)
	restartAgent()
	if !registered {
		if err := printRegistration(cfg); err != nil {
			return err
		}
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			fmt.Println("\nWhen it is registered, check the link with: sudo sentinel watchdog test")
			return nil
		}
		_ = prompt("\nPress Enter when done", "")
	}
	return watchdogTest(ctx)
}

func isURL(s string) bool {
	s = strings.TrimSpace(s)
	return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")
}

// linkWatchdog points cfg at a watchdog, given a registration token or the
// watchdog's URL. With a token the watchdog already knows this machine. With a
// URL it doesn't yet: the secret is made here and the user adds it there.
func linkWatchdog(cfg *config.Config, target string) (registered bool, err error) {
	if hb.IsToken(target) {
		reg, err := hb.DecodeToken(target)
		if err != nil {
			return false, err
		}
		if reg.MachineID != cfg.Machine.ID {
			return false, fmt.Errorf("this token is for %q, but this server is %q.\nOn the watchdog, run: sudo sentinel-watchdog machine add %s",
				reg.MachineID, cfg.Machine.ID, cfg.Machine.ID)
		}
		cfg.Watchdog.URL, cfg.Watchdog.Secret = reg.URL, reg.Secret
		return true, nil
	}
	url, secret := strings.TrimRight(strings.TrimSpace(target), "/"), cfg.Watchdog.Secret
	if url != strings.TrimRight(cfg.Watchdog.URL, "/") || len(secret) < hb.MinSecretLen { // asking again for the same watchdog shows the same secret
		if secret, err = kit.Random(40); err != nil {
			return false, err
		}
	}
	reg := hb.Registration{URL: url, MachineID: cfg.Machine.ID, Secret: secret}
	if err := reg.Validate(); err != nil {
		return false, err
	}
	cfg.Watchdog.URL, cfg.Watchdog.Secret = url, secret
	return false, nil
}

// printRegistration prints what to add to the watchdog so that it accepts this
// machine: one environment variable, whatever the host.
func printRegistration(cfg *config.Config) error {
	interval := int64(cfg.Interval().Seconds())
	tok, err := hb.EncodeToken(hb.Registration{
		URL: cfg.Watchdog.URL, MachineID: cfg.Machine.ID, Secret: cfg.Watchdog.Secret, IntervalS: interval,
	})
	if err != nil {
		return err
	}
	name := "MACHINE_" + strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(cfg.Machine.ID))
	fmt.Printf(`
Register this machine: add this environment variable to the watchdog.
It contains the machine's secret, so treat it like a password.

    %s=%s

  Docker Compose, Cloud Run, AWS Lambda
                     add the line to the watchdog's .env file, then run
                     docker compose up -d, or the deploy script again
  Cloudflare         npx wrangler secret put %s   (paste the swd1_… part)
  Fly.io             fly secrets set, with the whole line
  Netlify, Vercel    add it to the project's environment variables, then redeploy
  Watchdog on your own server, without the variable:
    sudo sentinel-watchdog machine add %s --secret %s --interval %ds
`, name, tok, name, cfg.Machine.ID, cfg.Watchdog.Secret, interval)
	return nil
}

// watchdogTest sends an "alive" heartbeat and checks the watchdog sees us.
func watchdogTest(ctx context.Context) error {
	a, err := openApp()
	if err != nil {
		return err
	}
	defer a.Close()
	if a.HB == nil {
		return errors.New("no watchdog configured (sudo sentinel watchdog connect <token | https://…>)")
	}
	fmt.Print("Sending a test heartbeat… ")
	if err := sendAlive(ctx, a); err != nil {
		fmt.Println("✘")
		if strings.Contains(err.Error(), "HTTP 401") {
			return fmt.Errorf("%w\nThe watchdog doesn't know this machine or has another secret for it.\n"+
				"See what to add there with: sudo sentinel watchdog connect %s", err, a.Cfg.Watchdog.URL)
		}
		return err
	}
	fmt.Println("✔ accepted")
	sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, body, err := a.HB.Status(sctx)
	if err != nil {
		return err
	}
	var st struct {
		Machines []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"machines"`
	}
	if json.Unmarshal([]byte(body), &st) == nil {
		for _, m := range st.Machines {
			if m.ID == a.Cfg.Machine.ID {
				fmt.Printf("✔ watchdog reports %s as %q\n", m.ID, m.State)
			}
		}
	}
	a.Audit("cli", "watchdog-test", a.Cfg.Watchdog.URL, "ok")
	return nil
}

// sendAlive reports "alive, nothing new" with the last known repo figures, so
// it never skews the watchdog's growth/shrink baselines. While paused it
// re-sends the pause instead.
func sendAlive(ctx context.Context, a *app.App) error {
	if until := a.PausedUntil(); until.After(time.Now()) {
		return runner.SendPausedHeartbeat(ctx, a, until)
	}
	p := hb.Payload{Status: hb.StatusNoChange, IntervalS: int64(a.Cfg.Interval().Seconds()), Version: app.Version}
	if last, err := a.DB.LastSuccessfulRun(); err == nil && last != nil {
		p.SnapshotCount, p.RepoSize = last.SnapshotCount, last.RepoSize
		p.SnapshotID = last.SnapshotID
		if len(p.SnapshotID) > 8 {
			p.SnapshotID = p.SnapshotID[:8]
		}
	}
	runner.AttachVerification(a, &p)
	hctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return a.HB.Send(hctx, p)
}

func watchdogDisconnect() error {
	if err := requireRoot(); err != nil {
		return err
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if cfg.Watchdog.URL == "" {
		fmt.Println("No watchdog configured.")
		return nil
	}
	if !confirm(fmt.Sprintf("Stop reporting to %s? Remove the machine there too, or it will raise a dead-man alert.", cfg.Watchdog.URL)) {
		return errors.New("cancelled")
	}
	cfg.Watchdog.URL, cfg.Watchdog.Secret = "", ""
	if err := cfg.Write(configPath); err != nil {
		return err
	}
	restartAgent()
	fmt.Printf("✔ disconnected. On the watchdog, remove its MACHINE_… variable or run: sudo sentinel-watchdog machine remove %s\n", cfg.Machine.ID)
	return nil
}

// restartAgent restarts a running daemon so it picks up the new config.
func restartAgent() {
	if app.InContainer() {
		fmt.Println("! restart the agent to apply this:", restartCommand())
		return
	}
	if configPath != config.DefaultPath {
		return
	}
	if exec.Command("systemctl", "is-active", "--quiet", "sentinel.service").Run() != nil {
		return
	}
	if out, err := exec.Command("systemctl", "restart", "sentinel.service").CombinedOutput(); err != nil {
		fmt.Println("! restarting sentinel.service failed:", strings.TrimSpace(string(out)))
		return
	}
	fmt.Println("✔ sentinel.service restarted")
}
