package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/config"
	"github.com/sentinel-backup/sentinel/agent/internal/engine"
	"github.com/sentinel-backup/sentinel/agent/internal/hooks"
	"github.com/sentinel-backup/sentinel/agent/internal/kit"
	"github.com/sentinel-backup/sentinel/agent/internal/notify"
)

// Paths never restored onto a fresh OS: they describe *this* disk layout,
// boot setup and network, or are the Sentinel install we are running from.
var recoverAlwaysExclude = []string{
	"/boot", "/etc/fstab", "/etc/crypttab", "/etc/mdadm", "/etc/mdadm.conf",
	"/etc/machine-id", "/var/lib/dbus/machine-id", "/etc/hostid",
	"/etc/default/grub", "/etc/ld.so.cache",
	"/etc/network/interfaces", "/etc/netplan", "/etc/sysconfig/network-scripts",
	"/etc/NetworkManager/system-connections", "/etc/systemd/network",
	"/usr/local/lib/sentinel", "/usr/local/bin/sentinel",
	"/etc/sentinel/rclone.conf", "/etc/sentinel/repo.pass",
	config.DefaultCacheDir,
}

// Additional excludes for "data" mode: OS-owned files that the fresh
// install already has (and the package list will reinstall).
var recoverDataExclude = []string{
	"/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32",
	"/usr/bin", "/usr/sbin", "/usr/lib", "/usr/lib32", "/usr/lib64", "/usr/libexec",
	"/usr/share", "/usr/include", "/usr/src", "/usr/games",
	"/var/lib/dpkg", "/var/lib/apt", "/var/lib/rpm", "/var/lib/dnf", "/var/lib/pacman",
	"/var/log/journal",
}

func cmdRecover(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("recover", flag.ExitOnError)
	defMode, defTarget := "data", "/restored"
	if app.InContainer() { // restoring over the container's own system helps nobody
		defMode, defTarget = "dir", containerRestore
	}
	kitFile := fs.String("kit-file", "", "read the recovery kit from this file instead of pasting it")
	mode := fs.String("mode", defMode, `what to restore: "data" (configs, homes, apps, DBs — OS stays fresh), "full" (everything except boot/disk/network config), or "dir" (everything into --target for manual picking)`)
	target := fs.String("target", defTarget, `target directory for --mode dir`)
	snapshot := fs.String("snapshot", "", "snapshot id (default: newest for the machine)")
	yes := fs.Bool("yes", false, "skip the final confirmation")
	resticPath := fs.String("restic", filepath.Join(config.DefaultLibDir, "restic"), "restic binary")
	rclonePath := fs.String("rclone", filepath.Join(config.DefaultLibDir, "rclone"), "rclone binary")
	noService := fs.Bool("no-service", false, "don't enable the agent afterwards")
	_ = fs.Parse(args)

	if err := requireRoot(); err != nil {
		return err
	}
	switch *mode {
	case "data", "full":
		if app.InContainer() {
			return fmt.Errorf("--mode %s would restore into this container; use --mode dir and copy the files from %s", *mode, *target)
		}
	case "dir":
	default:
		return fmt.Errorf("--mode must be data, full or dir")
	}
	cfgDir := filepath.Dir(configPath)

	fmt.Printf("🛟  Sentinel %s — disaster recovery\n", app.Version)
	section("Recovery kit")
	var text string
	if *kitFile != "" {
		b, err := os.ReadFile(*kitFile)
		if err != nil {
			return err
		}
		text = string(b)
	} else {
		fmt.Println("Paste your Recovery Kit (the whole message), then an empty line:")
		var err error
		if text, err = readBlock(); err != nil {
			return err
		}
	}
	k, err := kit.Parse(text)
	if err != nil {
		return err
	}
	fmt.Printf("✔ machine %s, repo %s\n", k.Machine, k.Repo)

	cacheDir := config.DefaultCacheDir
	if configPath != config.DefaultPath {
		cacheDir = filepath.Join(cfgDir, "cache") // unprivileged / test runs
	}
	rcloneCfg := filepath.Join(cfgDir, "rclone.conf")
	passFile := filepath.Join(cfgDir, "repo.pass")
	eng := engine.New(engine.Options{
		Restic: *resticPath, Rclone: *rclonePath, RcloneConfig: rcloneCfg,
		Repository: k.Repo, Password: k.Password, Host: k.Machine,
		CacheDir: cacheDir,
	})

	if strings.HasPrefix(k.Repo, "rclone:") {
		section("Google Drive access")
		reuse := false
		if b, err := os.ReadFile(rcloneCfg); err == nil && strings.Contains(string(b), "["+k.Remote+"]") {
			reuse = confirmDefault("Drive remote already configured on this machine. Reuse it?", true)
		}
		if !reuse {
			if k.Account != "" {
				fmt.Println("Sign in as:", k.Account)
			}
			if err := setupDrive(ctx, eng, k.Remote); err != nil {
				return err
			}
		}
	}

	section("Repository")
	fmt.Print("Opening encrypted repository… ")
	octx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	err = eng.CatConfig(octx)
	cancel()
	if err != nil {
		fmt.Println("✘")
		if engine.IsExit(err, engine.ExitWrongPass) {
			return errors.New("wrong password in recovery kit")
		}
		return err
	}
	fmt.Println("✔")
	if err := writeSecretFile(passFile, k.Password); err != nil {
		return err
	}

	snaps, err := eng.Snapshots(ctx, true)
	if err != nil {
		return err
	}
	var pick *engine.Snapshot
	for i := len(snaps) - 1; i >= 0; i-- {
		s := &snaps[i]
		if *snapshot != "" {
			if strings.HasPrefix(s.ID, *snapshot) {
				pick = s
				break
			}
		} else if s.Hostname == k.Machine {
			pick = s
			break
		}
	}
	if pick == nil {
		return fmt.Errorf("no matching snapshot found (%d snapshots in repo; try --snapshot)", len(snaps))
	}
	fmt.Println("Recent restore points:")
	shown := 0
	for i := len(snaps) - 1; i >= 0 && shown < 5; i-- {
		if snaps[i].Hostname != pick.Hostname {
			continue
		}
		mark := " "
		if snaps[i].ID == pick.ID {
			mark = "▶"
		}
		fmt.Printf("  %s %s  %s\n", mark, snaps[i].Short(), snaps[i].Time.Local().Format("2006-01-02 15:04"))
		shown++
	}
	if *snapshot == "" {
		if alt := prompt("Snapshot to restore", pick.Short()); alt != pick.Short() {
			pick = nil
			for i := range snaps {
				if strings.HasPrefix(snaps[i].ID, alt) {
					pick = &snaps[i]
				}
			}
			if pick == nil {
				return fmt.Errorf("snapshot %q not found", alt)
			}
		}
	}

	section("Restore")
	opts := engine.RestoreOptions{Snapshot: pick.ID, Target: "/", Verify: true}
	switch *mode {
	case "dir":
		opts.Target = *target
		fmt.Printf("Mode dir: everything from %s → %s (nothing on the live system is touched)\n", pick.Short(), *target)
	case "full":
		opts.Excludes = recoverAlwaysExclude
		fmt.Printf("Mode full: everything from %s → / except boot, disk and network config:\n  %s\n", pick.Short(), strings.Join(recoverAlwaysExclude, " "))
	default:
		opts.Excludes = append(append([]string{}, recoverAlwaysExclude...), recoverDataExclude...)
		fmt.Printf("Mode data: configs, homes, apps, databases and /usr/local from %s → /\n", pick.Short())
		fmt.Println("  OS binaries and package databases are left to the fresh install; reinstall packages afterwards.")
	}
	if !*yes && !confirm("Start the restore?") {
		return errors.New("aborted")
	}
	if err := os.MkdirAll(opts.Target, 0o755); err != nil {
		return err
	}
	start := time.Now()
	eng.Stderr = os.Stderr
	res, err := eng.Restore(ctx, opts)
	if err != nil {
		return err
	}
	fmt.Printf("✔ restored %d files (%s) in %s, checksums verified\n", res.FilesRestored, notify.Bytes(res.BytesRestored), notify.Dur(time.Since(start)))

	root := "/"
	if *mode == "dir" {
		root = opts.Target
	}
	if hint := hooks.RestoreHint(root, config.DefaultDumpDir); hint != "" {
		section("Packages")
		fmt.Println("Reinstall the packages this server had:")
		fmt.Println("   ", hint)
		fmt.Printf("OS of the backed-up server: see %s\n", filepath.Join(root, config.DefaultDumpDir, "os-release.txt"))
	}
	if *mode == "dir" {
		fmt.Println("\nFiles are in", opts.Target, "— copy what you need. The agent was not enabled (this may be a different server).")
		return nil
	}

	// bring the agent back --------------------------------------------------
	section("Agent")
	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Println("Restored config not usable (", err, ") — writing a minimal one from the kit.")
		cfg = &config.Config{}
		cfg.Machine.ID = k.Machine
		cfg.Repo.Repository = ""
		if rest, ok := strings.CutPrefix(k.Repo, "rclone:"); ok {
			cfg.Repo.Remote, cfg.Repo.Path, _ = strings.Cut(rest, ":")
		} else {
			cfg.Repo.Repository = k.Repo
		}
		cfg.Repo.PasswordFile = passFile
		cfg.Repo.Account = k.Account
		cfg.Engine.Restic, cfg.Engine.Rclone, cfg.Engine.RcloneConfig = *resticPath, *rclonePath, rcloneCfg
		cfg.ApplyDefaults()
		if err := cfg.Write(configPath); err != nil {
			return err
		}
		if cfg, err = config.Load(configPath); err != nil {
			return err
		}
		fmt.Println("! Telegram and watchdog are not configured — edit", configPath, "or rerun `sentinel init --force`.")
	} else {
		fmt.Println("✔ restored config is valid (Telegram + watchdog settings came back with it)")
	}
	a, err := app.FromConfig(cfg, logger(slog.LevelWarn))
	if err != nil {
		return err
	}
	defer a.Close()
	a.Audit("cli", "recover", fmt.Sprintf("snapshot=%s mode=%s", pick.Short(), *mode), "ok")
	_ = a.Notify.Send(ctx, notify.LevelCritical, fmt.Sprintf("🛟 <b>%s</b> recovered from snapshot <code>%s</code> (%s, mode %s) — %d files, %s.",
		notify.E(cfg.Machine.ID), pick.Short(), pick.Time.Local().Format("Jan 02 15:04"), *mode, res.FilesRestored, notify.Bytes(res.BytesRestored)))

	if !*noService && configPath == config.DefaultPath {
		if err := installService(); err != nil {
			fmt.Println("!", err)
		} else {
			fmt.Println("✔ sentinel.service enabled — its first backup re-arms the watchdog's dead-man switch.")
		}
	}
	fmt.Println("\nNext: reinstall packages (above), restart your services (or reboot), then `sentinel doctor`.")
	return nil
}
