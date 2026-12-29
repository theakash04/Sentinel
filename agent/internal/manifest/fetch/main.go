// Command fetch puts the pinned restic and rclone into a directory. It does the
// same as `sentinel engine install` but is built from this package alone, so an
// image build only repeats the download when the pinned versions change.
//
//	go run ./agent/internal/manifest/fetch DIR ARCH
package main

import (
	"context"
	"log"
	"os"

	"github.com/sentinel-backup/sentinel/agent/internal/manifest"
)

func main() {
	log.SetFlags(0)
	if len(os.Args) != 3 {
		log.Fatal("usage: fetch DIR amd64|arm64|arm")
	}
	if err := manifest.Get().Install(context.Background(), os.Args[1], os.Args[2], func(s string) { log.Print(s) }); err != nil {
		log.Fatal(err)
	}
}
