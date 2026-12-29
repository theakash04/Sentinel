package main

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/sentinel-backup/sentinel/agent/internal/config"
	"github.com/sentinel-backup/sentinel/agent/internal/manifest"
)

// cmdEngine installs the restic and rclone builds pinned in this binary. The
// installer, the container image and CI all go through here.
func cmdEngine(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "install" {
		return errors.New("usage: sentinel engine install [--dir DIR] [--arch amd64|arm64|arm]")
	}
	fs := flag.NewFlagSet("engine install", flag.ExitOnError)
	dir := fs.String("dir", config.DefaultLibDir, "where to put the binaries")
	arch := fs.String("arch", "", "target architecture (default: this machine)")
	_ = fs.Parse(args[1:])
	if err := manifest.Get().Install(ctx, *dir, *arch, func(s string) { fmt.Println("→", s) }); err != nil {
		return err
	}
	fmt.Println("✔ installed in", *dir)
	return nil
}
