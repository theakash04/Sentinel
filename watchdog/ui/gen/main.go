// Command gen writes watchdog/worker/src/ui_html.ts (used by `make ui`).
package main

import (
	"os"

	"github.com/sentinel-backup/sentinel/watchdog/ui"
)

func main() {
	if err := os.WriteFile(os.Args[1], []byte(ui.WorkerModule()), 0o644); err != nil {
		panic(err)
	}
}
