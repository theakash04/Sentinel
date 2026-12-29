package daemon

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/config"
	"github.com/sentinel-backup/sentinel/agent/internal/state"
)

func testApp(t *testing.T) *app.App {
	t.Helper()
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
	t.Cleanup(func() { a.Close() })
	return a
}

func TestInterruptedBackupStartsOver(t *testing.T) {
	a := testApp(t)
	d := New(a)
	if d.interrupted() {
		t.Fatal("nothing was running")
	}

	// a manual run in another process owns the marker
	_ = a.DB.SetTime(state.KeyActiveRun, time.Now())
	lock, err := a.TryLock("manual run")
	if err != nil {
		t.Fatal(err)
	}
	if d.interrupted() {
		t.Fatal("took a run in progress for an interrupted one")
	}
	lock.Unlock()
	if s, _ := a.DB.GetTime(state.KeyActiveRun); s.IsZero() {
		t.Fatal("cleared the marker of a run in progress")
	}

	// one power cut after another: three quick retries, then the normal schedule
	for i, want := range []bool{true, true, true, false, false} {
		_ = a.DB.SetTime(state.KeyActiveRun, time.Now())
		if got := d.interrupted(); got != want {
			t.Fatalf("interruption %d: start over = %v, want %v", i+1, got, want)
		}
		if d.interrupted() {
			t.Fatalf("interruption %d counted twice", i+1)
		}
	}
}

func TestStartRemovesDrillLeftovers(t *testing.T) {
	a := testApp(t)
	drill := filepath.Join(a.Cfg.TmpDir(), "drill-123", "etc")
	other := filepath.Join(a.Cfg.TmpDir(), "mine")
	for _, p := range []string{drill, other} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	New(a).interrupted()
	if _, err := os.Stat(filepath.Dir(drill)); !os.IsNotExist(err) {
		t.Fatal("files restored by an interrupted drill are still there")
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("removed something that isn't a drill directory")
	}
}

func TestAdoptNext(t *testing.T) {
	a := testApp(t)
	d := New(a)
	planned := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	d.setNext(planned)
	d.adoptNext()
	if !d.NextRun().Equal(planned) {
		t.Fatal("changed without a reason")
	}
	soon := time.Now().Add(time.Minute).Truncate(time.Second)
	_ = a.DB.SetTime(state.KeyNextRun, soon) // `sentinel resume` in another process
	d.adoptNext()
	if !d.NextRun().Equal(soon) {
		t.Fatalf("next run %v, want %v", d.NextRun(), soon)
	}
}
