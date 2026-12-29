// Command sentinel is the Sentinel backup agent and CLI.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/bot"
	"github.com/sentinel-backup/sentinel/agent/internal/config"
	"github.com/sentinel-backup/sentinel/agent/internal/daemon"
	"github.com/sentinel-backup/sentinel/agent/internal/doctor"
	"github.com/sentinel-backup/sentinel/agent/internal/engine"
	"github.com/sentinel-backup/sentinel/agent/internal/kit"
	"github.com/sentinel-backup/sentinel/agent/internal/manifest"
	"github.com/sentinel-backup/sentinel/agent/internal/notify"
	"github.com/sentinel-backup/sentinel/agent/internal/report"
	"github.com/sentinel-backup/sentinel/agent/internal/restore"
	"github.com/sentinel-backup/sentinel/agent/internal/runner"
	"github.com/sentinel-backup/sentinel/agent/internal/state"
	"github.com/sentinel-backup/sentinel/agent/internal/verify"
)

type command struct {
	name    string
	summary string
	run     func(ctx context.Context, args []string) error
}

var configPath = config.DefaultPath

func commands() []command {
	return []command{
		{"init", "Set up Sentinel on this server (interactive)", cmdInit},
		{"daemon", "Run the agent (scheduler + Telegram bot); used by systemd", cmdDaemon},
		{"run", "Back up now", cmdRun},
		{"status", "Show last run, next run, repo size", cmdStatus},
		{"snapshots", "List restore points", cmdSnapshots},
		{"restore", "Restore files (wizard, or: restore <snap> [--path P] [--to T])", cmdRestore},
		{"mount", "Mount a snapshot like a disk: mount <snap|all> <dir>", cmdMount},
		{"verify", "Run an integrity check now", cmdVerify},
		{"drill", "Run a restore drill now", cmdDrill},
		{"doctor", "Check binaries, permissions, repo, Telegram, watchdog", cmdDoctor},
		{"watchdog", "Link to a watchdog: watchdog connect <token | https://…> | test | disconnect", cmdWatchdog},
		{"recover", "Rebuild a dead server from its Recovery Kit", cmdRecover},
		{"kit", "Re-send the Recovery Kit to Telegram (--print to show here)", cmdKit},
		{"pin", "Set or clear the Telegram PIN: pin set | pin clear", cmdPin},
		{"pause", "Pause scheduled backups: pause 6h", cmdPause},
		{"resume", "Resume scheduled backups", cmdResume},
		{"report", "Digest of the last N days (default 7)", cmdReport},
		{"audit", "Show the audit log", cmdAudit},
		{"engine", "Install the pinned restic and rclone: engine install [--dir D] [--arch A]", cmdEngine},
		{"manifest", "Print the pinned restic/rclone versions and checksums", cmdManifest},
		{"version", "Print version", cmdVersion},
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, "Sentinel %s — backups that tell you when they stop happening.\n\n", app.Version)
	fmt.Fprintf(os.Stderr, "Usage: sentinel [--config PATH] <command> [args]\n\nCommands:\n")
	w := tabwriter.NewWriter(os.Stderr, 0, 4, 2, ' ', 0)
	for _, c := range commands() {
		fmt.Fprintf(w, "  %s\t%s\n", c.name, c.summary)
	}
	w.Flush()
	fmt.Fprintf(os.Stderr, "\nConfig: %s (override with --config or SENTINEL_CONFIG)\n", config.DefaultPath)
}

func main() {
	if v := os.Getenv("SENTINEL_CONFIG"); v != "" {
		configPath = v
	}
	args := os.Args[1:]
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		switch {
		case args[0] == "--config" || args[0] == "-c":
			if len(args) < 2 {
				usage()
				os.Exit(2)
			}
			configPath, args = args[1], args[2:]
		case strings.HasPrefix(args[0], "--config="):
			configPath, args = strings.TrimPrefix(args[0], "--config="), args[1:]
		case args[0] == "--version":
			args = []string{"version"}
		default:
			usage()
			os.Exit(2)
		}
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" {
		usage()
		os.Exit(0)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	for _, c := range commands() {
		if c.name == args[0] {
			if err := c.run(ctx, args[1:]); err != nil {
				fmt.Fprintln(os.Stderr, "error:", err)
				os.Exit(1)
			}
			return
		}
	}
	fmt.Fprintf(os.Stderr, "unknown command %q\n\n", args[0])
	usage()
	os.Exit(2)
}

func logger(level slog.Level) *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

func openApp() (*app.App, error) {
	a, err := app.Open(configPath, logger(slog.LevelWarn))
	if err != nil && errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w\nRun `%s` first", err, initCommand())
	}
	return a, err
}

func isTTY() bool { return term.IsTerminal(int(os.Stdin.Fd())) }

// --- commands ---------------------------------------------------------------

func cmdDaemon(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	debug := fs.Bool("debug", false, "verbose logging")
	_ = fs.Parse(args)
	lvl := slog.LevelInfo
	if *debug {
		lvl = slog.LevelDebug
	}
	log := logger(lvl)
	if app.InContainer() {
		if waitForConfig(ctx, log); ctx.Err() != nil {
			return nil
		}
	}
	a, err := app.Open(configPath, log)
	if err != nil {
		return err
	}
	defer a.Close()
	return daemon.New(a).Run(ctx)
}

func cmdRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	quiet := fs.Bool("quiet", false, "don't send the Telegram result message (failures still alert)")
	_ = fs.Parse(args)
	a, err := openApp()
	if err != nil {
		return err
	}
	defer a.Close()
	a.Audit("cli", "run", "", "started")
	var progress func(engine.Status)
	if isTTY() {
		last := time.Time{}
		progress = func(s engine.Status) {
			if time.Since(last) < time.Second {
				return
			}
			last = time.Now()
			fmt.Fprintf(os.Stderr, "\r  %5.1f%%  %d/%d files  %s/%s   ", s.PercentDone*100, s.FilesDone, s.TotalFiles, notify.Bytes(s.BytesDone), notify.Bytes(s.TotalBytes))
		}
	}
	fmt.Fprintln(os.Stderr, "Backing up…")
	res, err := runner.Run(ctx, a, runner.Options{Trigger: runner.TriggerCLI, Progress: progress, Quiet: *quiet})
	if progress != nil {
		fmt.Fprint(os.Stderr, "\r\033[K")
	}
	if err != nil {
		return err
	}
	_, msg := runner.FormatRun(a.Cfg, res.Run, res.Warnings)
	fmt.Println(notify.StripHTML(msg))
	if res.Run.Status == "failed" {
		os.Exit(1)
	}
	return nil
}

func cmdStatus(ctx context.Context, args []string) error {
	a, err := openApp()
	if err != nil {
		return err
	}
	defer a.Close()
	next, _ := a.DB.GetTime(state.KeyNextRun)
	fmt.Println(notify.StripHTML(report.Status(a, report.StatusInfo{NextRun: next, DaemonActive: !next.IsZero()})))
	return nil
}

func cmdReport(ctx context.Context, args []string) error {
	days := 7
	if len(args) > 0 {
		fmt.Sscanf(args[0], "%d", &days)
	}
	a, err := openApp()
	if err != nil {
		return err
	}
	defer a.Close()
	fmt.Println(notify.StripHTML(report.Digest(a, days)))
	return nil
}

func cmdSnapshots(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("snapshots", flag.ExitOnError)
	all := fs.Bool("all", false, "include snapshots from other hosts")
	_ = fs.Parse(args)
	a, err := openApp()
	if err != nil {
		return err
	}
	defer a.Close()
	snaps, err := a.Engine.Snapshots(ctx, *all)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tTIME\tHOST\tFILES\tSIZE\tADDED")
	for i := len(snaps) - 1; i >= 0; i-- {
		s := snaps[i]
		files, size, added := "", "", ""
		if s.Summary != nil {
			files = fmt.Sprint(s.Summary.TotalFilesProcessed)
			size = notify.Bytes(s.Summary.TotalBytesProcessed)
			added = "+" + notify.Bytes(s.Summary.DataAdded)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", s.Short(), s.Time.Local().Format("2006-01-02 15:04"), s.Hostname, files, size, added)
	}
	w.Flush()
	fmt.Printf("%d restore points\n", len(snaps))
	return nil
}

func cmdRestore(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	p := fs.String("path", "", "path inside the snapshot (default: everything)")
	to := fs.String("to", "", "destination (default: original location)")
	yes := fs.Bool("yes", false, "don't ask for confirmation")
	noVerify := fs.Bool("no-verify", false, "skip re-reading restored files")
	snap, rest := splitPositional(args)
	_ = fs.Parse(rest)
	if snap == "" && fs.NArg() > 0 {
		snap = fs.Arg(0)
	}
	a, err := openApp()
	if err != nil {
		return err
	}
	defer a.Close()
	if snap == "" && *p == "" && *to == "" {
		if !isTTY() {
			return errors.New("no snapshot given; use `sentinel restore latest --path ... --to ...` in scripts")
		}
		return restore.Wizard(ctx, a, os.Stdin, os.Stdout)
	}
	req := restore.Request{Snapshot: snap, Path: *p, To: *to, Verify: !*noVerify, Source: "cli"}
	if err := req.Resolve(); err != nil {
		return err
	}
	if !*yes {
		what := req.Path
		if what == "" {
			what = "EVERYTHING"
		}
		if !confirm(fmt.Sprintf("Restore %s from %s to %s? Existing files there will be overwritten.", what, req.Snapshot, req.To)) {
			return errors.New("aborted")
		}
	}
	res, err := restore.Run(ctx, a, req)
	if err != nil {
		return err
	}
	fmt.Printf("✔ Restored %d files (%s) to %s in %s\n", res.Files, notify.Bytes(res.Bytes), res.To, notify.Dur(res.Duration))
	return nil
}

// splitPositional lets `restore latest --path X` and `restore --path X latest` both work.
func splitPositional(args []string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

func cmdMount(ctx context.Context, args []string) error {
	if len(args) != 2 {
		return errors.New("usage: sentinel mount <snapshot|latest|all> <dir>")
	}
	a, err := openApp()
	if err != nil {
		return err
	}
	defer a.Close()
	snap := args[0]
	if snap == "all" {
		snap = ""
	}
	a.Audit("cli", "mount", args[0]+" "+args[1], "ok")
	return restore.Mount(ctx, a, snap, args[1])
}

func cmdVerify(ctx context.Context, args []string) error {
	a, err := openApp()
	if err != nil {
		return err
	}
	defer a.Close()
	fmt.Fprintf(os.Stderr, "Checking repository integrity (reading %s of data)…\n", a.Cfg.Verify.Subset)
	c, err := verify.Check(ctx, a, "cli")
	if err != nil {
		return err
	}
	if !c.OK {
		return fmt.Errorf("integrity check FAILED: %s", c.Detail)
	}
	fmt.Println("✔ integrity check passed")
	return nil
}

func cmdDrill(ctx context.Context, args []string) error {
	a, err := openApp()
	if err != nil {
		return err
	}
	defer a.Close()
	fmt.Fprintln(os.Stderr, "Running restore drill…")
	c, rep, err := verify.Drill(ctx, a, "cli")
	if err != nil {
		return err
	}
	fmt.Printf("snapshot %s: %d files restored (%s), %d byte-identical to live, %d changed since snapshot\n",
		rep.Snapshot, rep.Files, notify.Bytes(rep.Bytes), rep.Compared, rep.Skipped)
	for _, m := range rep.Mismatched {
		fmt.Println("  MISMATCH", m)
	}
	if !c.OK {
		return fmt.Errorf("restore drill FAILED: %s", c.Detail)
	}
	fmt.Println("✔ restore drill passed")
	return nil
}

func cmdDoctor(ctx context.Context, args []string) error {
	a, err := openApp()
	if err != nil {
		return err
	}
	defer a.Close()
	fmt.Printf("Sentinel %s doctor — %s\n\n", app.Version, a.Cfg.Machine.ID)
	if !doctor.Print(os.Stdout, doctor.Run(ctx, a)) {
		return errors.New("some checks failed")
	}
	fmt.Println("\nAll critical checks passed.")
	return nil
}

func cmdKit(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("kit", flag.ExitOnError)
	print := fs.Bool("print", false, "print the kit to this terminal instead of Telegram")
	_ = fs.Parse(args)
	a, err := openApp()
	if err != nil {
		return err
	}
	defer a.Close()
	k, err := bot.KitFromConfig(a.Cfg)
	if err != nil {
		return err
	}
	a.Audit("cli", "kit", fmt.Sprintf("print=%v", *print), "ok")
	if *print {
		fmt.Println(k.Format())
		return nil
	}
	if err := kit.Send(ctx, a.Notify, a.DB, k, false); err != nil {
		return err
	}
	_ = a.DB.Delete(state.KeyKitAcked)
	fmt.Println("Recovery kit sent to Telegram. Forward it to Saved Messages and store it in your password manager.")
	return nil
}

func cmdPin(ctx context.Context, args []string) error {
	if len(args) != 1 || (args[0] != "set" && args[0] != "clear") {
		return errors.New("usage: sentinel pin set | sentinel pin clear")
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if args[0] == "clear" {
		cfg.Telegram.PinHash = ""
	} else {
		pin, err := readSecret("New PIN (min 4 chars): ")
		if err != nil {
			return err
		}
		again, err := readSecret("Repeat PIN: ")
		if err != nil {
			return err
		}
		if pin != again {
			return errors.New("PINs do not match")
		}
		h, err := bot.HashPIN(pin)
		if err != nil {
			return err
		}
		cfg.Telegram.PinHash = h
	}
	if err := cfg.Write(configPath); err != nil {
		return err
	}
	fmt.Println("Saved. Restart the agent to apply:", restartCommand())
	return nil
}

func cmdPause(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: sentinel pause <duration>, e.g. 6h or 2d")
	}
	d, err := config.ParseDuration(args[0])
	if err != nil || d <= 0 || d > bot.MaxPause {
		return errors.New("duration must be between 1m and 7d")
	}
	a, err := openApp()
	if err != nil {
		return err
	}
	defer a.Close()
	until := time.Now().Add(d)
	if err := a.DB.SetTime(state.KeyPausedUntil, until); err != nil {
		return err
	}
	a.Audit("cli", "pause", args[0], "ok")
	if err := runner.SendPausedHeartbeat(ctx, a, until); err != nil {
		fmt.Fprintln(os.Stderr, "warning: could not notify watchdog:", err)
	}
	_ = a.Notify.Send(ctx, notify.LevelNotice, fmt.Sprintf("⏸ <b>%s</b> — backups paused from the CLI until %s", notify.E(a.Cfg.Machine.ID), until.Local().Format("Jan 2 15:04")))
	fmt.Printf("Paused until %s. `sentinel resume` ends the pause early.\n", until.Local().Format(time.RFC1123))
	return nil
}

func cmdResume(ctx context.Context, args []string) error {
	a, err := openApp()
	if err != nil {
		return err
	}
	defer a.Close()
	_ = a.DB.Delete(state.KeyPausedUntil)
	_ = a.DB.SetTime(state.KeyNextRun, time.Now().Add(time.Minute))
	a.Audit("cli", "resume", "", "ok")
	fmt.Println("Resumed. The agent starts a backup within about 10 minutes; `sentinel run` starts one right away.")
	return nil
}

func cmdAudit(ctx context.Context, args []string) error {
	a, err := openApp()
	if err != nil {
		return err
	}
	defer a.Close()
	es, err := a.DB.RecentAudit(50)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "TIME\tSOURCE\tACTION\tDETAIL\tOUTCOME")
	for i := len(es) - 1; i >= 0; i-- {
		e := es[i]
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", e.TS.Local().Format("2006-01-02 15:04:05"), e.Source, e.Action, engine.Tail(e.Detail, 60), engine.Tail(e.Outcome, 60))
	}
	return w.Flush()
}

func cmdManifest(ctx context.Context, args []string) error {
	m := manifest.Get()
	fmt.Printf("restic %s\nrclone %s\n", m.Restic.Version, m.Rclone.Version)
	for _, a := range m.Arches() {
		fmt.Printf("  %s restic %s\n  %s rclone %s\n", a, m.Restic.SHA256[a], a, m.Rclone.SHA256[a])
	}
	return nil
}

func cmdVersion(ctx context.Context, args []string) error {
	m := manifest.Get()
	fmt.Printf("sentinel %s (restic %s, rclone %s pinned)\n", app.Version, m.Restic.Version, m.Rclone.Version)
	return nil
}
