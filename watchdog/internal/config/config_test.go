package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sentinel-backup/sentinel/internal/hb"
)

const secret = "config-test-secret-123"

func token(t *testing.T, id string) string {
	t.Helper()
	tok, err := hb.EncodeToken(hb.Registration{URL: "https://wd.example.com", MachineID: id, Secret: secret, IntervalS: 7200})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func write(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "watchdog.toml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func ids(c *Config) string {
	var out []string
	for _, m := range c.Machines {
		out = append(out, m.ID)
	}
	return strings.Join(out, " ")
}

func TestExampleLoads(t *testing.T) {
	c, err := Load("../../../examples/watchdog.toml", true)
	if err != nil || len(c.Machines) != 2 || c.Machines[0].GraceS != 1800 || c.Machines[1].GraceS != 900 {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestMissingFile(t *testing.T) {
	if _, err := Load("/nonexistent/watchdog.toml", true); err == nil {
		t.Fatal("--config with a missing file must fail")
	}
	c, err := Load("/nonexistent/watchdog.toml", false)
	if err != nil {
		t.Fatal(err)
	}
	r := c.Rules()
	if c.Listen != ":8080" || c.StateURL != "/var/lib/sentinel-watchdog/state.json" || c.GraceS != 1800 || len(r.Chats) != 0 ||
		r.Digest == nil || r.Digest.Weekday != time.Monday || r.Digest.HourUTC != 8 {
		t.Fatalf("defaults: %+v %+v", c, r.Digest)
	}
}

func TestEnvironmentOnly(t *testing.T) {
	for k, v := range map[string]string{
		"PORT": "9000", "STATE_URL": "s3://b/k?region=r", "PUBLIC_URL": "https://wd.example.com/", "GRACE_S": "600",
		"TELEGRAM_TOKEN": "T", "TELEGRAM_CHAT_IDS": "1, -100200300", "UI_PASSWORD": "a-long-enough-password",
		"DIGEST_WEEKDAY": "5", "DIGEST_HOUR_UTC": "0",
		"MACHINE_WEB_1": `{"id":"web-1","secret":"` + secret + `","interval_s":3600,"grace_s":60,"note":"extra keys are fine"}`,
		"MACHINE_DB":    token(t, "db"),
		"MACHINES":      token(t, "pi") + "\n" + token(t, "nas") + ",",
	} {
		t.Setenv(k, v)
	}
	c, err := Load("/nonexistent", false)
	if err != nil {
		t.Fatal(err)
	}
	if ids(c) != "db web-1 pi nas" || len(c.Warnings) != 0 {
		t.Fatalf("machines %q, warnings %q", ids(c), c.Warnings)
	}
	if m := c.Machine("web-1"); m.IntervalS != 3600 || m.GraceS != 60 || m.Secret != secret {
		t.Fatalf("web-1: %+v", m)
	}
	if m := c.Machine("pi"); m.IntervalS != 7200 || m.GraceS != 600 {
		t.Fatalf("pi: %+v", m)
	}
	r := c.Rules()
	if c.Listen != ":9000" || c.StateURL != "s3://b/k?region=r" || c.PublicURL != "https://wd.example.com" || c.UI.Username != "admin" || !c.UIEnabled() ||
		!slices.Equal(r.Chats, []int64{1, -100200300}) || r.Digest.Weekday != time.Friday || r.Digest.HourUTC != 0 {
		t.Fatalf("%+v %+v", c, r)
	}
	t.Setenv("DIGEST_WEEKDAY", "off")
	if c, err := Load("/nonexistent", false); err != nil || c.Rules().Digest != nil {
		t.Fatalf("digest off: %v", err)
	}
}

// One mistyped machine must not stop the watchdog for the others, and the
// message about it must not reveal a secret.
func TestBadMachineVariables(t *testing.T) {
	t.Setenv("MACHINE_A", token(t, "a"))
	t.Setenv("MACHINE_B", token(t, "a"))
	t.Setenv("MACHINE_C", token(t, "c")[:40])
	t.Setenv("MACHINE_D", `{"id":"d","secret":"tooshort"}`)
	t.Setenv("MACHINE_TYPE", "e2-micro") // someone else's variable
	c, err := Load("/nonexistent", false)
	if err != nil || ids(c) != "a" || len(c.Warnings) != 4 {
		t.Fatalf("machines %q, warnings %q, %v", ids(c), c.Warnings, err)
	}
	for _, w := range c.Warnings {
		if strings.Contains(w, secret) || strings.Contains(w, "swd1_e") || strings.Contains(w, "tooshort") {
			t.Errorf("warning contains a value: %s", w)
		}
	}
}

func TestEnvironmentWinsOverFile(t *testing.T) {
	p := write(t, `
listen = "127.0.0.1:1"
state_file = "/x/state.json"
[telegram]
token = "file"
chat_ids = [1]
[digest]
enabled = true
hour_utc = 0
[[machine]]
id = "web-1"
secret = "the-secret-in-the-file"
[[machine]]
id = "db"
secret = "the-secret-in-the-file"
`)
	c, err := Load(p, true)
	if err != nil || c.Listen != "127.0.0.1:1" || c.StateURL != "/x/state.json" || c.Rules().Digest.HourUTC != 0 {
		t.Fatalf("file alone: %+v %v", c, err)
	}
	t.Setenv("SENTINEL_WD_TELEGRAM_TOKEN", "env") // the names from before there were others
	t.Setenv("SENTINEL_WD_UI_PASSWORD", "from-the-environment-123")
	t.Setenv("MACHINE_WEB", token(t, "web-1"))
	c, err = Load(p, true)
	if err != nil || c.Telegram.Token != "env" || c.UI.Password != "from-the-environment-123" || ids(c) != "web-1 db" || c.Machine("web-1").Secret != secret {
		t.Fatalf("file and environment: %+v %v", c, err)
	}
	raw, err := ReadFile(p)
	if err != nil || raw.Telegram.Token != "file" || raw.Machine("web-1").Secret == secret {
		t.Fatal("the CLI must not write environment values into the file")
	}
}

func TestInvalid(t *testing.T) {
	for name, tc := range map[string]struct{ file, key, value string }{
		"port":            {"", "PORT", "http"},
		"grace":           {"", "GRACE_S", "30m"},
		"chat":            {"", "TELEGRAM_CHAT_IDS", "1,@me"},
		"hour":            {"", "DIGEST_HOUR_UTC", "24"},
		"weekday":         {"", "DIGEST_WEEKDAY", "someday"},
		"public url":      {"", "PUBLIC_URL", "wd.example.com"},
		"password":        {"", "UI_PASSWORD", "short"},
		"password, file":  {"[ui]\npassword = \"short\"\n", "", ""},
		"unknown key":     {"listn = \":1\"\n", "", ""},
		"listed twice":    {"[[machine]]\nid = \"a\"\nsecret = \"" + secret + "\"\n[[machine]]\nid = \"a\"\nsecret = \"" + secret + "\"\n", "", ""},
		"secret too weak": {"[[machine]]\nid = \"a\"\nsecret = \"x\"\n", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.key != "" {
				t.Setenv(tc.key, tc.value)
			}
			if _, err := Load(write(t, tc.file), true); err == nil {
				t.Error("accepted")
			}
		})
	}
}

func TestSourceReloads(t *testing.T) {
	p := filepath.Join(t.TempDir(), "watchdog.toml")
	src, err := NewSource(p, false, slog.New(slog.DiscardHandler))
	if err != nil || len(src.Get().Machines) != 0 {
		t.Fatalf("no file yet: %v", err)
	}
	add := func(id string) {
		c, err := ReadFile(p)
		if err != nil {
			c = New()
		}
		m, _ := parseMachine(token(t, id))
		c.Machines = append(c.Machines, m)
		if err := c.Write(p); err != nil {
			t.Fatal(err)
		}
	}
	add("a") // `machine add` in the running container
	if got := ids(src.Get()); got != "a" {
		t.Fatalf("after the file appeared: %q", got)
	}
	add("b")
	if got := ids(src.Get()); got != "a b" {
		t.Fatalf("after a change: %q", got)
	}
	_ = os.WriteFile(p, []byte("not toml ["), 0o600)
	if got := ids(src.Get()); got != "a b" {
		t.Fatalf("a broken file must not replace a working config: %q", got)
	}
}
