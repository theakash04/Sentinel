package main

import (
	"os"
	"testing"
)

// The unit is embedded for `sentinel init`/`recover`; install/systemd holds the
// reviewable copy. They must never drift.
func TestEmbeddedUnitMatchesInstallCopy(t *testing.T) {
	b, err := os.ReadFile("../../../install/systemd/sentinel.service")
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != systemdUnit {
		t.Fatal("agent/cmd/sentinel/sentinel.service differs from install/systemd/sentinel.service — run `make sync-unit`")
	}
}
