package main

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/sentinel-backup/sentinel/agent/internal/config"
	"github.com/sentinel-backup/sentinel/internal/hb"
)

// useConfig points the CLI at a throwaway config.
func useConfig(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	old := configPath
	configPath = filepath.Join(dir, "config.toml")
	t.Cleanup(func() { configPath = old })
	err := os.WriteFile(configPath, []byte(`
[machine]
id = "web-1.example"
[backup]
interval_hours = 6
[repo]
repository = "`+dir+`/repo"
password_file = "`+dir+`/repo.pass"
[state]
dir = "`+dir+`/state"
`), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// output returns what f prints. Stdin is no terminal in tests, so nothing waits
// for the user.
func output(t *testing.T, f func() error) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	ferr := f()
	os.Stdout = old
	w.Close()
	b, _ := io.ReadAll(r)
	if ferr != nil {
		t.Fatalf("%v\n%s", ferr, b)
	}
	return string(b)
}

// Connecting to a URL makes the secret here and prints one variable that
// registers this machine on any kind of watchdog.
func TestConnectURL(t *testing.T) {
	useConfig(t)
	connect := func(url string) hb.Registration {
		t.Helper()
		out := output(t, func() error { return cmdWatchdog(t.Context(), []string{"connect", url}) })
		m := regexp.MustCompile(`(?m)^ +MACHINE_WEB_1_EXAMPLE=(swd1_\S+)$`).FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("no registration line in:\n%s", out)
		}
		reg, err := hb.DecodeToken(m[1])
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(configPath)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Watchdog.URL != reg.URL || cfg.Watchdog.Secret != reg.Secret {
			t.Fatalf("config has %+v, the registration %+v", cfg.Watchdog, reg)
		}
		return reg
	}
	first := connect("https://wd.example.com/")
	if first.URL != "https://wd.example.com" || first.MachineID != "web-1.example" || first.IntervalS != 6*3600 || len(first.Secret) != 40 {
		t.Errorf("registration %+v", first)
	}
	if again := connect("https://wd.example.com"); again != first {
		t.Error("the same URL must show the same registration again")
	}
	if other := connect("https://other.example.com"); other.Secret == first.Secret {
		t.Error("another watchdog must get another secret")
	}
}

func TestConnectRejects(t *testing.T) {
	useConfig(t)
	before, _ := os.ReadFile(configPath)
	foreign, err := hb.EncodeToken(hb.Registration{URL: "https://wd.example.com", MachineID: "other", Secret: strings.Repeat("s", 20)})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ arg, want string }{
		{foreign, `this token is for "other"`},
		{"swd1_garbage", "damaged"},
		{"wd.example.com", "expected a token"},
		{"https://", "must be http(s)://host"},
	} {
		if err := cmdWatchdog(t.Context(), []string{"connect", c.arg}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("connect %q: %v, want %q", c.arg, err, c.want)
		}
	}
	if after, _ := os.ReadFile(configPath); string(after) != string(before) {
		t.Error("a rejected watchdog must not change the config")
	}
}
