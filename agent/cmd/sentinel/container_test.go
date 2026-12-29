package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/config"
)

func TestContainerScope(t *testing.T) {
	data := t.TempDir()
	cfg := &config.Config{}
	cfg.Machine.ID, cfg.Repo.Repository = "nas", "/repo"
	out := output(t, func() error { containerScope(cfg, data, "/etc/sentinel"); return nil })
	if !strings.Contains(out, "Nothing is mounted") {
		t.Errorf("no warning about an empty folder:\n%s", out)
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.BackupPaths(), " "); got != data+" /etc/sentinel" {
		t.Errorf("backs up %s", got)
	}
	if *cfg.Backup.PackageList || !strings.HasPrefix(cfg.State.LockPath, cfg.State.Dir) || !strings.HasPrefix(cfg.Backup.DumpDir, cfg.State.Dir) {
		t.Errorf("a read-only container can't run this: %+v %+v", cfg.Backup, cfg.State)
	}
	if err := os.WriteFile(filepath.Join(data, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out := output(t, func() error { containerScope(cfg, data, "/etc/sentinel"); return nil }); strings.Contains(out, "Nothing") {
		t.Errorf("warning although files are mounted:\n%s", out)
	}
}

func TestWaitForConfig(t *testing.T) {
	useConfig(t)
	log := slog.New(slog.DiscardHandler)
	waitForConfig(t.Context(), log) // there already

	configPath = filepath.Join(t.TempDir(), "config.toml")
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	waitForConfig(ctx, log)
	if ctx.Err() == nil {
		t.Error("returned without a config")
	}
}

// Restoring over the container's own system would lose the files with the container.
func TestContainerRecoverMode(t *testing.T) {
	useConfig(t)
	t.Setenv("SENTINEL_CONTAINER", "1")
	for _, mode := range []string{"data", "full"} {
		if err := cmdRecover(t.Context(), []string{"--mode", mode}); err == nil || !strings.Contains(err.Error(), containerRestore) {
			t.Errorf("mode %s: %v", mode, err)
		}
	}
}
