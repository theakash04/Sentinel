package main

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sentinel-backup/sentinel/internal/hb"
	"github.com/sentinel-backup/sentinel/internal/telegram/telegramtest"
)

// process runs the real binary, configured by environment variables only, the
// way a container platform does.
type process struct {
	t    *testing.T
	bin  string
	url  string
	env  []string
	cmd  *exec.Cmd
	log  bytes.Buffer
	home string
}

func newProcess(t *testing.T, env ...string) *process {
	t.Helper()
	dir := t.TempDir()
	p := &process{t: t, bin: filepath.Join(dir, "sentinel-watchdog"), home: dir}
	if out, err := exec.Command("go", "build", "-o", p.bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	p.url = fmt.Sprintf("http://127.0.0.1:%d", port)
	p.env = append([]string{fmt.Sprintf("PORT=%d", port), "STATE_URL=file://" + filepath.Join(dir, "state.json"), "SENTINEL_WD_CONFIG=" + filepath.Join(dir, "watchdog.toml")}, env...)
	t.Cleanup(func() {
		p.kill()
		if t.Failed() {
			t.Log(p.log.String())
		}
	})
	return p
}

func (p *process) run(args ...string) (string, error) {
	cmd := exec.Command(p.bin, args...)
	cmd.Env = p.env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (p *process) start() {
	p.t.Helper()
	p.cmd = exec.Command(p.bin)
	p.cmd.Env, p.cmd.Stderr = p.env, &p.log
	if err := p.cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
	if err := waitHealthy(p.url+"/healthz", 10*time.Second); err != nil {
		p.t.Fatal(err)
	}
}

// kill stops the process without any chance to clean up.
func (p *process) kill() {
	if p.cmd != nil {
		_ = p.cmd.Process.Kill()
		_ = p.cmd.Wait()
		p.cmd = nil
	}
}

func (p *process) get(path string) (int, string) {
	p.t.Helper()
	resp, err := http.Get(p.url + path)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (p *process) beat(id, secret string) int {
	p.t.Helper()
	body, sig, _ := hb.Encode(&hb.Payload{TS: time.Now().Unix(), Status: hb.StatusOK, IntervalS: 1}, secret)
	req, _ := http.NewRequest(http.MethodPost, p.url+"/hb/"+id, bytes.NewReader(body))
	req.Header.Set(hb.SigHeader, sig)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// A host that kills the process between requests must neither lose an alert nor
// repeat one, even if Telegram is down at the wrong moment.
func TestKilledBetweenRequests(t *testing.T) {
	const secret = "process-test-secret-123"
	tok, err := hb.EncodeToken(hb.Registration{URL: "https://wd.example.com", MachineID: "web-1", Secret: secret, IntervalS: 1})
	if err != nil {
		t.Fatal(err)
	}
	tg := telegramtest.New(t)
	p := newProcess(t, "TELEGRAM_API="+tg.URL, "TELEGRAM_TOKEN=T", "TELEGRAM_CHAT_IDS=42", "MACHINES="+tok, "GRACE_S=1", "DIGEST_WEEKDAY=off")
	expect := func(want ...string) {
		t.Helper()
		var got []string
		for _, m := range tg.Take() {
			got = append(got, m.Text)
		}
		ok := len(got) == len(want)
		for i := 0; ok && i < len(want); i++ {
			ok = strings.Contains(got[i], want[i])
		}
		if !ok {
			t.Fatalf("messages %q, want %q", got, want)
		}
	}
	// visit is one short life of the process
	visit := func(f func()) {
		t.Helper()
		p.start()
		f()
		p.kill()
	}
	tick := func() {
		if code, body := p.get("/tick"); code != 200 {
			t.Fatalf("/tick: %d %s", code, body)
		}
	}

	if out, err := p.run("check"); err != nil || !strings.Contains(out, "config OK: 1 machine(s)") {
		t.Fatalf("check: %v\n%s", err, out)
	}
	visit(func() {
		if out, err := p.run("healthcheck"); err != nil {
			t.Fatalf("healthcheck: %v\n%s", err, out)
		}
		if code := p.beat("web-1", secret); code != 200 {
			t.Fatalf("heartbeat: %d", code)
		}
	})
	expect("The watchdog is running. Watching: web-1.")
	if out, err := p.run("healthcheck"); err == nil {
		t.Fatalf("healthcheck of a stopped watchdog succeeded: %s", out)
	}

	time.Sleep(4 * time.Second) // past 2 x interval + grace
	slow := os.Getenv("SENTINEL_TEST_SLOW") != ""
	tg.SetDown(slow)
	visit(tick)
	if slow { // a retry comes after a minute
		expect()
		tg.SetDown(false)
		visit(tick)
		expect()
		time.Sleep(61 * time.Second)
		visit(tick)
	}
	expect("DEAD-MAN ALERT: web-1")
	visit(tick)
	visit(func() {
		if code, body := p.get("/status"); code != 503 || !strings.Contains(body, `"overdue"`) {
			t.Fatalf("/status: %d %s", code, body)
		}
	})
	expect()
	visit(func() { p.beat("web-1", secret) })
	expect("web-1 is back")
}

// Registering a machine must work without systemd, on a running watchdog.
func TestMachineAddWhileRunning(t *testing.T) {
	p := newProcess(t)
	p.start()
	out, err := p.run("machine", "add", "pi", "--url", "https://wd.example.com", "--interval", "2h")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	i := strings.Index(out, "swd1_")
	if i < 0 {
		t.Fatalf("no token in %s", out)
	}
	reg, err := hb.DecodeToken(strings.Fields(out[i:])[0])
	if err != nil || reg.MachineID != "pi" || reg.URL != "https://wd.example.com" || reg.IntervalS != 7200 {
		t.Fatalf("%+v %v", reg, err)
	}
	if code := p.beat("pi", reg.Secret); code != 200 {
		t.Fatalf("heartbeat of the new machine: %d", code)
	}
	if out, err := p.run("machine", "list"); err != nil || !strings.Contains(out, "pi  ok") {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := p.run("machine", "remove", "pi", "--yes"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if code := p.beat("pi", reg.Secret); code != 401 {
		t.Fatalf("heartbeat of a removed machine: %d", code)
	}
}

func TestMissingConfig(t *testing.T) {
	p := newProcess(t)
	missing := filepath.Join(p.home, "missing.toml")
	if out, err := p.run("--config", missing, "check"); err == nil || !strings.Contains(out, "missing.toml") {
		t.Fatalf("--config with a missing file must fail: %v %s", err, out)
	}
}
