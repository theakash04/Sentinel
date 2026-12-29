package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/config"
)

// Where the container image expects its mounts: the files to back up, and an
// empty folder to restore into.
const (
	containerData    = "/backup"
	containerRestore = "/restore"
)

// containerScope sets up a backup of what is mounted into the container. The
// container's own system is not worth backing up, but its configuration is: a
// recovery then brings back the Telegram and watchdog settings too.
func containerScope(cfg *config.Config, dataDir, cfgDir string) {
	off := false
	cfg.Backup.Mode = "paths"
	cfg.Backup.Paths = []string{dataDir, cfgDir}
	cfg.Backup.PackageList = &off
	// Everything the agent writes is in the state volume, so the rest of the
	// container can be read-only and two containers can't work at once.
	cfg.Backup.DumpDir = filepath.Join(config.DefaultStateDir, "dumps")
	cfg.State.LockPath = filepath.Join(config.DefaultStateDir, "run.lock")

	fmt.Printf("Backup scope: the folders mounted under %s, plus this configuration.\n", dataDir)
	if entries, err := os.ReadDir(dataDir); err != nil || len(entries) == 0 {
		fmt.Printf("  ! Nothing is mounted under %s yet. Add your folders to the container's volumes.\n", dataDir)
	}
}

// waitForConfig lets a new container start before it is set up, so that `init`
// can run inside it.
func waitForConfig(ctx context.Context, log *slog.Logger) {
	if !configMissing() {
		return
	}
	log.Info("not set up yet: waiting for " + configPath + ". Create it with: " + initCommand())
	for configMissing() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func configMissing() bool {
	_, err := os.Stat(configPath)
	return errors.Is(err, fs.ErrNotExist)
}

// The commands to show in messages: there is no sudo or systemd in a container.

func initCommand() string {
	if app.InContainer() {
		return "docker compose exec agent sentinel init"
	}
	return "sudo sentinel init"
}

func restartCommand() string {
	if app.InContainer() {
		return "docker compose restart agent"
	}
	return "systemctl restart sentinel"
}
