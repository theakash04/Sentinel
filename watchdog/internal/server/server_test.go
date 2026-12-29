package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sentinel-backup/sentinel/internal/hb"
	"github.com/sentinel-backup/sentinel/internal/telegram"
	"github.com/sentinel-backup/sentinel/internal/telegram/telegramtest"
	"github.com/sentinel-backup/sentinel/watchdog/internal/config"
	"github.com/sentinel-backup/sentinel/watchdog/internal/core"
	"github.com/sentinel-backup/sentinel/watchdog/internal/service"
	"github.com/sentinel-backup/sentinel/watchdog/internal/store"
)

const secret = "server-test-secret-123"

type fixture struct {
	http.Handler
	cfg   *config.Config
	tg    *telegramtest.Server
	state string
	now   time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{cfg: config.New(), tg: telegramtest.New(t), state: filepath.Join(t.TempDir(), "state.json")}
	telegram.API = f.tg.URL
	f.cfg.Telegram.Token, f.cfg.Telegram.ChatIDs = "TOKEN", []int64{42}
	f.cfg.CheckEveryS, f.cfg.Digest.Enabled = 60, false
	f.cfg.Machines = []core.MachineConfig{{ID: "m1", Secret: secret, IntervalS: 3600, GraceS: 600}}
	f.now = time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	f.restart()
	return f
}

// restart replaces the process; only the state file survives.
func (f *fixture) restart() {
	log, src := slog.New(slog.DiscardHandler), config.Static(f.cfg)
	svc := service.New(src, store.NewFile(f.state), log)
	svc.SetClock(func() time.Time { return f.now })
	f.Handler = Handler(svc, src, log)
}

func (f *fixture) post(t *testing.T, id string, p hb.Payload, sec string) int {
	t.Helper()
	body, sig, _ := hb.Encode(&p, sec)
	req := httptest.NewRequest(http.MethodPost, "/hb/"+id, bytes.NewReader(body))
	req.Header.Set(hb.SigHeader, sig)
	rec := httptest.NewRecorder()
	f.ServeHTTP(rec, req)
	return rec.Code
}

func (f *fixture) get(path, user, pass string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if user != "" || pass != "" {
		req.SetBasicAuth(user, pass)
	}
	rec := httptest.NewRecorder()
	f.ServeHTTP(rec, req)
	return rec
}

func TestHeartbeatAndDeadman(t *testing.T) {
	f := newFixture(t)
	ts := f.now.Unix()
	for _, tc := range []struct {
		name, id string
		p        hb.Payload
		secret   string
		want     int
	}{
		{"heartbeat", "m1", hb.Payload{TS: ts, Status: hb.StatusOK, SnapshotCount: 3, IntervalS: 3600}, secret, 200},
		{"replay", "m1", hb.Payload{TS: ts, Status: hb.StatusOK, IntervalS: 3600}, secret, 409},
		{"bad signature", "m1", hb.Payload{TS: ts + 1, Status: hb.StatusOK}, "wrong-secret-xxxxxxxx", 401},
		{"unknown machine", "nobody", hb.Payload{TS: ts + 1, Status: hb.StatusOK}, secret, 401},
		{"unknown status", "m1", hb.Payload{TS: ts + 1, Status: "odd"}, secret, 400},
		{"wrong clock", "m1", hb.Payload{TS: ts + 3600, Status: hb.StatusOK}, secret, 400},
		{"too big", "m1", hb.Payload{TS: ts + 1, Status: hb.StatusOK, Error: strings.Repeat("x", hb.MaxBodyBytes)}, secret, 400},
	} {
		if got := f.post(t, tc.id, tc.p, tc.secret); got != tc.want {
			t.Fatalf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
	if rec := f.get("/status", "", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"state":"ok"`) {
		t.Fatalf("status: %d %s", rec.Code, rec.Body)
	}
	f.tg.Take() // the message about the first start

	// 2 x interval + grace later. Only an uptime monitor visits, and the process
	// was replaced meanwhile.
	for range 5 {
		f.now = f.now.Add(26*time.Minute + time.Second)
		f.restart()
		f.get("/status", "", "")
	}
	if sent := f.tg.Take(); len(sent) != 1 || !strings.Contains(sent[0].Text, "[watchdog] 🔴 DEAD-MAN ALERT: m1") || sent[0].Chat != 42 || sent[0].Silent {
		t.Fatalf("expected the dead-man alert, got %+v", sent)
	}
	if rec := f.get("/status", "", ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status while overdue: want 503, got %d", rec.Code)
	}
	if c := f.post(t, "m1", hb.Payload{TS: f.now.Unix(), Status: hb.StatusNoChange, SnapshotCount: 3, IntervalS: 3600}, secret); c != 200 {
		t.Fatalf("heartbeat: %d", c)
	}
	if sent := f.tg.Take(); len(sent) != 1 || !strings.Contains(sent[0].Text, "m1 is back") || !sent[0].Silent {
		t.Fatalf("expected recovered, got %+v", sent)
	}
}

func TestTick(t *testing.T) {
	f := newFixture(t)
	for _, method := range []string{http.MethodGet, http.MethodPost} { // schedulers differ in what they can send
		rec := httptest.NewRecorder()
		f.ServeHTTP(rec, httptest.NewRequest(method, "/tick", nil))
		if rec.Code != 200 || strings.Contains(rec.Body.String(), "m1") {
			t.Fatalf("%s /tick: %d %s", method, rec.Code, rec.Body)
		}
	}
	if sent := f.tg.Take(); len(sent) != 1 || !strings.Contains(sent[0].Text, "Watching: m1.") {
		t.Fatalf("the first check announces the watchdog: %+v", sent)
	}
	f.state = filepath.Join(f.state, "not-a-directory", "state.json")
	f.restart()
	for _, path := range []string{"/tick", "/status"} {
		if rec := f.get(path, "", ""); rec.Code != 500 || strings.Contains(rec.Body.String(), "not-a-directory") {
			t.Fatalf("%s without storage: %d %s", path, rec.Code, rec.Body)
		}
	}
	if rec := f.get("/healthz", "", ""); rec.Code != 200 {
		t.Fatalf("healthz: %d", rec.Code)
	}
}

func TestRunStopsWithItsContext(t *testing.T) {
	f := newFixture(t)
	f.cfg.Listen = "127.0.0.1:0"
	log, src := slog.New(slog.DiscardHandler), config.Static(f.cfg)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, service.New(src, store.NewFile(f.state), log), src, log) }()
	for i := 0; len(f.tg.Take()) == 0; i++ {
		if i > 500 {
			t.Fatal("no check after the start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

const uiPass = "correct-horse-battery-staple"

func TestDashboardDisabledByDefault(t *testing.T) {
	f := newFixture(t)
	if rec := f.get("/", "", ""); rec.Code != 200 || strings.Contains(rec.Body.String(), "<html") {
		t.Fatalf("/ without ui config: %d %q", rec.Code, rec.Body.String())
	}
	if rec := f.get("/api/dashboard", "admin", uiPass); rec.Code != 404 {
		t.Fatalf("/api/dashboard without ui config: %d", rec.Code)
	}
}

func TestDashboardAuth(t *testing.T) {
	f := newFixture(t)
	f.cfg.UI.Username, f.cfg.UI.Password = "admin", uiPass
	if c := f.post(t, "m1", hb.Payload{TS: f.now.Unix(), Status: "ok", BytesAdded: 2048, SnapshotCount: 3, RepoSize: 1 << 20, Error: "<script>x</script>"}, secret); c != 200 {
		t.Fatalf("heartbeat: %d", c)
	}

	for _, path := range []string{"/", "/api/dashboard"} {
		for _, cred := range [][2]string{{"", ""}, {"admin", "wrong"}, {"root", uiPass}, {"admin", uiPass + "x"}} {
			rec := f.get(path, cred[0], cred[1])
			if rec.Code != 401 {
				t.Fatalf("%s with %q: got %d, want 401", path, cred, rec.Code)
			}
			// The page makes the browser ask, or asks itself with its form. Its
			// requests must not open a second prompt.
			challenge := strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Basic ")
			form := strings.Contains(rec.Body.String(), `<form id="login"`)
			if page := path == "/"; challenge != page || form != page {
				t.Fatalf("%s: challenge %v, login form %v", path, challenge, form)
			}
			if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "form-action 'none'") {
				t.Fatalf("%s: headers %v", path, rec.Header())
			}
			if strings.Contains(rec.Body.String(), "m1") {
				t.Fatalf("%s leaked data without auth", path)
			}
		}
	}

	rec := f.get("/", "admin", uiPass)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "<title>Sentinel watchdog</title>") {
		t.Fatalf("/: %d", rec.Code)
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("CSP = %q", csp)
	}

	rec = f.get("/api/dashboard", "admin", uiPass)
	if rec.Code != 200 {
		t.Fatalf("/api/dashboard: %d", rec.Code)
	}
	var d service.Dashboard
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if !d.OK || len(d.Machines) != 1 || d.Machines[0].State != "ok" || len(d.Machines[0].History) != 1 ||
		d.Machines[0].Last.RepoSize != 1<<20 || d.Machines[0].Deadline == 0 {
		t.Fatalf("dashboard = %+v", d)
	}
	// the secret never appears in the dashboard
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatal("machine secret leaked")
	}
	// /status stays public
	if rec := f.get("/status", "", ""); rec.Code != 200 {
		t.Fatalf("/status: %d", rec.Code)
	}
}
