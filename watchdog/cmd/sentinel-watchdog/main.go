// Command sentinel-watchdog is the self-hosted Sentinel dead-man switch.
// Run it somewhere that does NOT share a failure domain with the servers it
// watches: a different provider beats a different region beats the same company.
//
//	sentinel-watchdog setup                      interactive first-time setup
//	sentinel-watchdog machine add <id>           register a server, print its token
//	sentinel-watchdog machine list | remove <id> | token <id>
//	sentinel-watchdog check                      validate the config and the storage
//	sentinel-watchdog healthcheck                ask the running server if it is alive
//	sentinel-watchdog [serve]                    run the server (used by systemd)
//
// On AWS Lambda, `serve` handles the function's events instead of a port.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/sentinel-backup/sentinel/internal/telegram"
	"github.com/sentinel-backup/sentinel/watchdog/internal/config"
	"github.com/sentinel-backup/sentinel/watchdog/internal/lambdahost"
	"github.com/sentinel-backup/sentinel/watchdog/internal/server"
	"github.com/sentinel-backup/sentinel/watchdog/internal/service"
	"github.com/sentinel-backup/sentinel/watchdog/internal/store"
)

var version = "dev"

var (
	configPath = config.DefaultPath
	// configRequired is set by --config. Without it a missing file is fine and
	// the environment is the configuration.
	configRequired bool
)

type command struct {
	name, summary string
	run           func(ctx context.Context, args []string) error
}

func commands() []command {
	return []command{
		{"setup", "Interactive setup: HTTPS, Telegram, dashboard, systemd service", cmdSetup},
		{"machine", "Manage watched servers: machine add <id> | list | remove <id> | token <id>", cmdMachine},
		{"serve", "Run the watchdog server (the default; used by systemd)", cmdServe},
		{"check", "Validate the config, test the state storage and exit", cmdCheck},
		{"healthcheck", "Exit 0 if the watchdog on this machine answers (for containers)", cmdHealthcheck},
		{"install-service", "(Re)install and restart the systemd unit (used by the installer on upgrade)", func(context.Context, []string) error {
			if err := requireRoot(); err != nil {
				return err
			}
			return installService()
		}},
		{"version", "Print version", func(context.Context, []string) error { fmt.Println("sentinel-watchdog", version); return nil }},
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, "Sentinel watchdog %s — alerts you when backups stop.\n\n", version)
	fmt.Fprintf(os.Stderr, "Usage: sentinel-watchdog [--config PATH] <command> [args]\n\nCommands:\n")
	w := tabwriter.NewWriter(os.Stderr, 0, 4, 2, ' ', 0)
	for _, c := range commands() {
		fmt.Fprintf(w, "  %s\t%s\n", c.name, c.summary)
	}
	w.Flush()
	fmt.Fprintf(os.Stderr, "\nConfig: %s (override with --config or SENTINEL_WD_CONFIG) and environment variables,\nsee docs/guides/watchdog.md\n", config.DefaultPath)
}

func main() {
	if v := os.Getenv("SENTINEL_WD_CONFIG"); v != "" {
		configPath = v
	}
	args := os.Args[1:]
	cmd := ""
	var rest []string
	// Global flags may appear anywhere; the old flag-only form
	// (`--config X`, `--check`, `--version`) keeps working.
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--config" || a == "-config" || a == "-c":
			if i+1 >= len(args) {
				fatal(errors.New("--config needs a path"))
			}
			configPath, configRequired = args[i+1], true
			i++
		case strings.HasPrefix(a, "--config=") || strings.HasPrefix(a, "-config="):
			configPath, configRequired = a[strings.Index(a, "=")+1:], true
		case a == "--check" || a == "-check":
			cmd = "check"
		case a == "--version" || a == "-version":
			cmd = "version"
		case a == "-h" || a == "--help" || a == "help":
			usage()
			return
		case cmd == "" && !strings.HasPrefix(a, "-"):
			cmd = a
		default:
			rest = append(rest, a)
		}
	}
	if cmd == "" {
		cmd = "serve"
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	for _, c := range commands() {
		if c.name == cmd {
			if err := c.run(ctx, rest); err != nil {
				fatal(err)
			}
			return
		}
	}
	usage()
	os.Exit(2)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

func cmdServe(ctx context.Context, _ []string) error {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	svc, cfg, st, err := open(log)
	if err != nil {
		return err
	}
	if lambdahost.Detected() {
		lambdahost.Run(server.Handler(svc, cfg, log), svc.Check)
		return nil
	}
	if _, remote := st.(*store.S3); remote {
		if err := store.Probe(ctx, st); err != nil {
			log.Error("state storage", "store", st, "err", err)
		}
	}
	return server.Run(ctx, svc, cfg, log)
}

// open builds the watchdog from the config file and the environment.
func open(log *slog.Logger) (*service.Service, *config.Source, store.Store, error) {
	if v := os.Getenv("TELEGRAM_API"); v != "" { // a self-hosted Bot API server, or a test
		telegram.API = strings.TrimRight(v, "/")
	}
	cfg, err := config.NewSource(configPath, configRequired, log)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("config: %w", err)
	}
	c := cfg.Get()
	st, err := store.Open(c.StateURL)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, w := range c.Warnings {
		log.Error("config: " + w)
	}
	if len(c.Machines) == 0 {
		log.Warn("no machines registered: nothing is being watched")
	}
	if c.Telegram.Token == "" || len(c.Telegram.ChatIDs) == 0 {
		log.Warn("telegram not configured: alerts will only be logged")
	}
	log.Info("sentinel watchdog", "version", version, "state", st)
	return service.New(cfg, st, log), cfg, st, nil
}

func cmdCheck(ctx context.Context, _ []string) error {
	c, err := config.Load(configPath, configRequired)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	st, err := store.Open(c.StateURL)
	if err != nil {
		return err
	}
	if err := store.Probe(ctx, st); err != nil {
		return fmt.Errorf("state storage %s: %w", st, err)
	}
	for _, w := range c.Warnings {
		fmt.Println("!", w)
	}
	if c.Telegram.Token == "" || len(c.Telegram.ChatIDs) == 0 {
		fmt.Println("! telegram not configured: alerts will only be logged")
	}
	fmt.Printf("config OK: %d machine(s), listen %s, state %s\n", len(c.Machines), c.Listen, st)
	return nil
}

func cmdHealthcheck(ctx context.Context, _ []string) error {
	c, err := config.Load(configPath, configRequired)
	if err != nil {
		return err
	}
	host, port, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return waitHealthy("http://"+net.JoinHostPort(host, port)+"/healthz", 0)
}

// waitHealthy polls url until it answers 200, for up to d (0 = one try).
func waitHealthy(url string, d time.Duration) error {
	client := &http.Client{Timeout: 5 * time.Second}
	deadline := time.Now().Add(d)
	for {
		resp, err := client.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		if !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(500 * time.Millisecond)
	}
}
