package config

import (
	"path/filepath"
	"testing"
)

// Every shipped example must be a valid config.
func TestExamplesLoad(t *testing.T) {
	files, _ := filepath.Glob("../../../examples/*-*.toml")
	if len(files) < 3 {
		t.Fatalf("expected example configs, found %v", files)
	}
	for _, f := range files {
		if filepath.Base(f) == "watchdog.toml" {
			continue
		}
		if _, err := Load(f); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}
