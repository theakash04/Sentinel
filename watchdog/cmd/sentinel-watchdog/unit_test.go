package main

import (
	"os"
	"testing"
)

// The embedded unit must equal the one shipped in install/systemd.
func TestEmbeddedUnitInSync(t *testing.T) {
	b, err := os.ReadFile("../../../install/systemd/sentinel-watchdog.service")
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != systemdUnit {
		t.Fatal("watchdog/cmd/sentinel-watchdog/sentinel-watchdog.service is stale: run `make sync-unit`")
	}
}
