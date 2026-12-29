package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/config"
	"github.com/sentinel-backup/sentinel/agent/internal/engine"
	"github.com/sentinel-backup/sentinel/agent/internal/kit"
	"github.com/sentinel-backup/sentinel/agent/internal/notify"
	"github.com/sentinel-backup/sentinel/internal/hb"
	"github.com/sentinel-backup/sentinel/internal/telegram"
)

func cmdInit(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	force := fs.Bool("force", false, "overwrite an existing config")
	repository := fs.String("repository", "", "advanced: use this restic repository instead of Google Drive (e.g. /srv/backup-repo, sftp:host:/path)")
	resticPath := fs.String("restic", filepath.Join(config.DefaultLibDir, "restic"), "restic binary")
	rclonePath := fs.String("rclone", filepath.Join(config.DefaultLibDir, "rclone"), "rclone binary")
	noService := fs.Bool("no-service", false, "don't install/enable the systemd service")
	stateDir := fs.String("state-dir", "", "state directory (default /var/lib/sentinel)")
	_ = fs.Parse(args)

	if err := requireRoot(); err != nil {
		return err
	}
	if _, err := os.Stat(configPath); err == nil && !*force {
		return fmt.Errorf("%s already exists (use --force to redo setup; your repo password file is kept)", configPath)
	}
	cfgDir := filepath.Dir(configPath)

	fmt.Printf("🛡  Sentinel %s setup\n", app.Version)
	fmt.Println("Backups that tell you when they stop happening.")

	cfg := &config.Config{}
	cfg.Engine.Restic, cfg.Engine.Rclone = *resticPath, *rclonePath
	cfg.Engine.RcloneConfig = filepath.Join(cfgDir, "rclone.conf")
	cfg.Repo.PasswordFile = filepath.Join(cfgDir, "repo.pass")
	cfg.State.Dir = *stateDir

	for _, p := range []string{cfg.Engine.Restic} {
		if _, err := os.Stat(p); err != nil {
			return fmt.Errorf("%s not found — run `sudo sentinel engine install` first, or pass --restic", p)
		}
	}

	// machine ---------------------------------------------------------------
	section("Machine")
	for attempt := 0; ; attempt++ {
		cfg.Machine.ID = prompt("Machine name (used in alerts and the Drive folder)", defaultMachineID())
		if hb.ValidMachineID(cfg.Machine.ID) {
			break
		}
		fmt.Println("  letters, digits, '.', '_' and '-' only")
		if attempt == 5 {
			return errors.New("no valid machine name given")
		}
	}
	if app.InContainer() {
		containerScope(cfg, containerData, cfgDir)
	} else {
		cfg.Backup.Mode = "full"
		fmt.Println("Backup scope: FULL system (everything except /proc /sys /dev /run /tmp /mnt /var/cache …).")
	}
	fmt.Println("  Edit [backup] in the config later to narrow or add excludes.")
	if v, err := strconv.ParseFloat(prompt("Back up every N hours", "4"), 64); err == nil && v >= 0.25 {
		cfg.Backup.IntervalHours = v
	} else {
		cfg.Backup.IntervalHours = 4
	}
	cfg.Backup.JitterMinutes = min(15, cfg.Backup.IntervalHours*60/4)

	// storage ---------------------------------------------------------------
	section("Storage")
	eng := engine.New(engine.Options{Restic: cfg.Engine.Restic, Rclone: cfg.Engine.Rclone, RcloneConfig: cfg.Engine.RcloneConfig})
	if *repository != "" {
		cfg.Repo.Repository = *repository
		fmt.Println("Repository:", *repository)
	} else {
		if _, err := os.Stat(cfg.Engine.Rclone); err != nil {
			return fmt.Errorf("%s not found — run `sudo sentinel engine install` first, or pass --rclone", cfg.Engine.Rclone)
		}
		cfg.Repo.Remote = "gdrive"
		cfg.Repo.Path = "backups/" + cfg.Machine.ID
		reuse := false
		if b, err := os.ReadFile(cfg.Engine.RcloneConfig); err == nil && strings.Contains(string(b), "["+cfg.Repo.Remote+"]") {
			reuse = confirmDefault("A Google Drive remote is already configured. Reuse it?", true)
		}
		if !reuse {
			if err := setupDrive(ctx, eng, cfg.Repo.Remote); err != nil {
				return err
			}
		}
		cfg.Repo.Account = prompt("Google account email (only written into your recovery kit, optional)", "")
		fmt.Printf("Repository: rclone:%s:%s\n", cfg.Repo.Remote, cfg.Repo.Path)
	}

	// encryption ------------------------------------------------------------
	section("Encryption")
	password := ""
	if b, err := os.ReadFile(cfg.Repo.PasswordFile); err == nil && len(strings.TrimSpace(string(b))) > 0 {
		password = strings.TrimSpace(string(b))
		fmt.Println("Keeping the existing repository password from", cfg.Repo.PasswordFile)
	} else {
		pw, err := kit.GeneratePassword()
		if err != nil {
			return err
		}
		password = pw
		if err := writeSecretFile(cfg.Repo.PasswordFile, password); err != nil {
			return err
		}
		fmt.Println("Generated a 32-character repository password →", cfg.Repo.PasswordFile, "(0600)")
	}
	ropts := app.EngineOptions(withDefaults(cfg))
	ropts.Password = password
	reng := engine.New(ropts)
	reng.Stderr = nil
	fmt.Print("Opening repository… ")
	octx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	err := reng.CatConfig(octx)
	cancel()
	if err == nil {
		fmt.Println("✔ existing repository found, password accepted")
	} else if engine.IsExit(err, engine.ExitWrongPass) {
		fmt.Println("✘")
		return errors.New("a repository already exists there but the password does not match — restore the right repo.pass or choose another machine name")
	} else {
		fmt.Println("not found, creating")
		ictx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		err := reng.Init(ictx)
		cancel()
		if err != nil {
			return fmt.Errorf("could not create repository: %w", err)
		}
		fmt.Println("✔ encrypted repository created")
	}

	// telegram --------------------------------------------------------------
	section("Telegram")
	fmt.Println("Create a bot with @BotFather (/newbot) and paste its token. Leave empty to skip (not recommended).")
	if tok, _ := readSecret("Bot token: "); tok != "" {
		bot := telegram.New(tok)
		u, err := bot.GetMe(ctx)
		if err != nil {
			fmt.Println("✘", err, "— skipping Telegram; set [telegram] in the config later")
		} else {
			fmt.Printf("✔ bot @%s\n", u.Username)
			cfg.Telegram.Token = tok
			if chat, err := discoverChat(ctx, bot, u.Username); err != nil {
				fmt.Println("!", err)
				cfg.Telegram.Token = ""
			} else {
				cfg.Telegram.AllowedChatIDs = []int64{chat}
				_, _ = bot.Send(ctx, chat, "🛡 Sentinel is linked to this chat. Only this chat can control <b>"+notify.E(cfg.Machine.ID)+"</b>.", telegram.SendOptions{})
			}
		}
	}

	// watchdog --------------------------------------------------------------
	section("Watchdog")
	fmt.Println("The watchdog runs OUTSIDE this server (a free Cloudflare Worker, another server, a Pi")
	fmt.Println("elsewhere) and alerts you when heartbeats stop. See docs/guides/watchdog.md.")
	fmt.Println("  • Paste the watchdog's URL, and you get one line to add there.")
	fmt.Println("  • Or paste the token printed by `sudo sentinel-watchdog machine add " + cfg.Machine.ID + "`.")
	fmt.Println("  • Leave empty to set it up later (sudo sentinel watchdog connect <token | https://…>).")
	for {
		in := prompt("Registration token or watchdog URL", "")
		if in == "" {
			break
		}
		if !hb.IsToken(in) && !isURL(in) {
			fmt.Println("✘ expected a token (swd1_…) or a URL starting with https://")
			continue
		}
		registered, err := linkWatchdog(cfg, in)
		if err != nil {
			fmt.Println("✘", err)
			continue
		}
		if registered {
			fmt.Println("✔ watchdog", cfg.Watchdog.URL, "— this machine is registered there")
			break
		}
		if err := printRegistration(cfg); err != nil {
			return err
		}
		_ = prompt("\nPress Enter when done (you can also do it later)", "")
		break
	}

	// write -----------------------------------------------------------------
	section("Saving")
	cfg.ApplyDefaults() // write every effective value so the file documents itself
	if err := cfg.Write(configPath); err != nil {
		return err
	}
	loaded, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("wrote an invalid config (bug): %w", err)
	}
	fmt.Println("✔ config written to", configPath)

	// recovery kit ----------------------------------------------------------
	k := kit.Kit{Machine: cfg.Machine.ID, Repo: loaded.Repository(), Password: password, Remote: loaded.Repo.Remote, Account: cfg.Repo.Account, Watchdog: cfg.Watchdog.URL}
	section("Recovery kit")
	fmt.Println(k.Format())
	fmt.Println("\n⚠️  If you lose this password your backups are gone. Permanently. By design.")
	fmt.Println("   Store it in your password manager NOW.")
	a, err := app.FromConfig(loaded, logger(0))
	if err != nil {
		return err
	}
	defer a.Close()
	if loaded.Telegram.Token != "" {
		if err := kit.Send(ctx, a.Notify, a.DB, k, false); err != nil {
			fmt.Println("! could not send kit to Telegram:", err)
		} else {
			fmt.Println("✔ also sent to Telegram — forward it to Saved Messages and tap “Stored ✅”.")
		}
	}
	a.Audit("cli", "init", cfg.Machine.ID, "ok")

	// service ---------------------------------------------------------------
	if app.InContainer() {
		fmt.Println("\nDone. A running agent container notices this by itself and starts the first backup")
		fmt.Println("in about a minute (docker compose logs -f agent). If it isn't running: docker compose up -d")
		return nil
	}
	if !*noService && configPath == config.DefaultPath {
		section("Service")
		if err := installService(); err != nil {
			fmt.Println("!", err)
		} else {
			fmt.Println("✔ sentinel.service enabled — the first backup starts in ~1 minute.")
			fmt.Println("  Follow it with: journalctl -fu sentinel")
		}
	} else if confirmDefault("Run the first backup now (in the foreground)?", true) {
		return cmdRun(ctx, nil)
	}
	fmt.Println("\nDone. Next: `sentinel doctor` to double-check everything.")
	return nil
}

// withDefaults returns a copy of cfg with defaults applied (for engine options).
func withDefaults(cfg *config.Config) *config.Config {
	c := *cfg
	c.ApplyDefaults()
	return &c
}
