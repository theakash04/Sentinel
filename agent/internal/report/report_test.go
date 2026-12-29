package report

import (
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/config"
	"github.com/sentinel-backup/sentinel/agent/internal/state"
)

func TestStatusNextRun(t *testing.T) {
	cfg := &config.Config{}
	cfg.Machine.ID = "test"
	cfg.State.Dir = t.TempDir()
	cfg.State.LockPath = filepath.Join(cfg.State.Dir, "lock")
	cfg.Repo.Repository = "/nonexistent"
	cfg.ApplyDefaults()
	a, err := app.FromConfig(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	at := func(d time.Duration) StatusInfo {
		return StatusInfo{NextRun: time.Now().Add(d), DaemonActive: true}
	}
	for _, tc := range []struct {
		info StatusInfo
		want string
	}{
		{at(90*time.Minute + time.Second), "(in 1h30m)"},
		{at(-10 * time.Second), "(in 0s)"},
		{at(-3*time.Hour - time.Second), "overdue by 3h00m. Is the agent running?"},
		{StatusInfo{}, "daemon not running"},
	} {
		if got := Status(a, tc.info); !strings.Contains(got, tc.want) || strings.Contains(got, "in progress") {
			t.Errorf("want %q in:\n%s", tc.want, got)
		}
	}
	_ = a.DB.SetTime(state.KeyActiveRun, time.Now().Add(-5*time.Hour-time.Second))
	if got := Status(a, at(time.Hour)); !strings.Contains(got, "Backup in progress: started 5h00m ago") {
		t.Errorf("a long first upload must be visible:\n%s", got)
	}
}
