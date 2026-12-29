package runner

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/config"
	"github.com/sentinel-backup/sentinel/agent/internal/engine"
	"github.com/sentinel-backup/sentinel/agent/internal/state"
	"github.com/sentinel-backup/sentinel/internal/hb"
)

// fakeRestic logs its subcommands and prints what restic would. FAIL names a
// subcommand that fails; HANG makes the backup wait for a signal.
const fakeRestic = `#!/bin/sh
dir=$(dirname "$0")
for a in "$@"; do case $a in backup|forget|prune|unlock|snapshots|stats) cmd=$a; break;; esac; done
echo "$cmd" >> "$dir/calls"
[ "$cmd" = "$(cat "$dir/fail" 2>/dev/null)" ] && { echo "boom" >&2; exit 1; }
case $cmd in
backup)
  if [ -e "$dir/hang" ]; then trap 'exit 130' INT; touch "$dir/hanging"; while :; do sleep 0.05; done; fi
  for done in 100 100 200; do echo '{"message_type":"status","files_done":1,"bytes_done":'$done'}'; done
  echo '{"message_type":"summary","files_new":1,"data_added":10,"snapshot_id":"abcdef1234567890"}';;
snapshots) echo '[{"id":"abcdef1234567890"}]';;
stats) echo '{"total_size":1000}';;
esac
`

type fixture struct {
	*app.App
	dir string
	mu  sync.Mutex
	got []hb.Payload // heartbeats, in order of arrival
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{dir: t.TempDir()}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p hb.Payload
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &p)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.got = append(f.got, p)
	}))
	t.Cleanup(srv.Close)
	restic := filepath.Join(f.dir, "restic")
	if err := os.WriteFile(restic, []byte(fakeRestic), 0o755); err != nil {
		t.Fatal(err)
	}
	no := false
	cfg := &config.Config{}
	cfg.Machine.ID = "test"
	cfg.Backup.PackageList = &no
	cfg.Repo.Repository = filepath.Join(f.dir, "repo")
	cfg.Engine.Restic = restic
	cfg.State.Dir = filepath.Join(f.dir, "state")
	cfg.State.LockPath = filepath.Join(f.dir, "lock")
	cfg.Watchdog.URL, cfg.Watchdog.Secret = srv.URL, "secret-0123456789"
	cfg.ApplyDefaults()
	a, err := app.FromConfig(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	f.App = a
	return f
}

// calls returns the restic subcommands since the last call.
func (f *fixture) calls(t *testing.T) string {
	t.Helper()
	p := filepath.Join(f.dir, "calls")
	b, _ := os.ReadFile(p)
	_ = os.Remove(p)
	return strings.Join(strings.Fields(string(b)), " ")
}

func (f *fixture) run(t *testing.T) *Result {
	t.Helper()
	res, err := Run(context.Background(), f.App, Options{Trigger: TriggerSchedule})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestPruneOnlyWhenDue(t *testing.T) {
	f := newFixture(t)
	const plain = "unlock backup forget snapshots stats"
	const pruned = "unlock backup forget prune snapshots stats"

	for _, when := range []string{"the first run starts the clock", "not due yet"} {
		f.run(t)
		if got := f.calls(t); got != plain {
			t.Fatalf("%s: restic %s", when, got)
		}
	}

	longAgo := time.Now().Add(-25 * time.Hour).Truncate(time.Second)
	_ = f.DB.SetTime(state.KeyLastPrune, longAgo)
	_ = os.WriteFile(filepath.Join(f.dir, "fail"), []byte("prune"), 0o600)
	res := f.run(t)
	if got := f.calls(t); got != pruned || res.Run.Status != hb.StatusOK || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "prune: ") {
		t.Fatalf("failed prune: restic %s, status %s, warnings %q", got, res.Run.Status, res.Warnings)
	}
	if last, _ := f.DB.GetTime(state.KeyLastPrune); !last.Equal(longAgo) {
		t.Fatal("a failed prune must be retried by the next run")
	}

	_ = os.Remove(filepath.Join(f.dir, "fail"))
	if res := f.run(t); f.calls(t) != pruned || len(res.Warnings) != 0 {
		t.Fatalf("prune was due: warnings %q", res.Warnings)
	}
	f.run(t)
	if got := f.calls(t); got != plain {
		t.Fatalf("pruned twice in a row: restic %s", got)
	}
}

func TestRunMarker(t *testing.T) {
	f := newFixture(t)
	marked := func() bool { v, _ := f.DB.GetTime(state.KeyActiveRun); return !v.IsZero() }

	_ = f.DB.Set(state.KeyInterruptedRuns, "2")
	f.run(t)
	if n, _ := f.DB.Get(state.KeyInterruptedRuns); marked() || n != "" {
		t.Fatalf("a finished run must clear the marker (%v) and the count (%q)", marked(), n)
	}

	_ = os.WriteFile(filepath.Join(f.dir, "hang"), nil, 0o600)
	for trigger, want := range map[string]bool{TriggerSchedule: true, TriggerTelegram: true, TriggerCLI: false} {
		_ = os.Remove(filepath.Join(f.dir, "hanging"))
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			for {
				if _, err := os.Stat(filepath.Join(f.dir, "hanging")); err == nil {
					if !marked() {
						t.Errorf("%s: no marker while the backup runs", trigger)
					}
					cancel() // what a shutdown or Ctrl-C does
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
		if _, err := Run(ctx, f.App, Options{Trigger: trigger}); err != nil {
			t.Fatal(err)
		}
		if marked() != want {
			t.Errorf("%s run stopped by a signal: marker %v, want %v", trigger, marked(), want)
		}
	}
}

func TestLongBackupReportsProgress(t *testing.T) {
	defer func(d time.Duration) { maxPingEvery = d }(maxPingEvery)
	maxPingEvery = 0
	f := newFixture(t)
	f.run(t)

	// restic reported 100, 100 and 200 bytes: the repeat is no progress
	count := func() (running, final int) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, p := range f.got {
			if p.Status == hb.StatusRunning {
				running++
			} else if p.Status == hb.StatusOK {
				final++
			}
		}
		return
	}
	for i := 0; i < 200; i++ {
		if r, _ := count(); r == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if running, final := count(); running != 2 || final != 1 {
		t.Fatalf("%d progress reports and %d results, want 2 and 1: %+v", running, final, f.got)
	}
}

func TestPinger(t *testing.T) {
	f := newFixture(t)
	if p := newPinger(f.App, time.Now()); p.every != 30*time.Minute {
		t.Fatalf("every %v", p.every)
	}
	f.Cfg.Backup.IntervalHours = 0.25
	p := newPinger(f.App, time.Now().Add(-time.Hour))
	if p.every != 15*time.Minute {
		t.Fatalf("a short interval must shorten the reports: %v", p.every)
	}

	p.observe(engine.Status{}) // an hour in, but nothing processed yet
	if !p.last.Equal(p.started) {
		t.Fatal("a stuck backup must stay silent")
	}

	// a watchdog from before this status existed
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unknown status", http.StatusBadRequest)
	}))
	defer old.Close()
	f.HB.URL = old.URL
	p.ping()
	p.observe(engine.Status{BytesDone: 1})
	if !p.last.Equal(p.started) {
		t.Fatal("kept reporting to a watchdog that rejects it")
	}
}
