package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, s string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(write(t, `[machine]
id = "hetzner-01"
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Backup.Mode != "full" || c.Interval() != 4*time.Hour || c.Jitter() != 15*time.Minute {
		t.Fatalf("bad backup defaults: %+v", c.Backup)
	}
	if c.Repository() != "rclone:gdrive:backups/hetzner-01" {
		t.Fatalf("repo = %s", c.Repository())
	}
	if c.Retention.Hourly != 48 || c.Retention.Monthly != 12 {
		t.Fatalf("retention defaults: %+v", c.Retention)
	}
	if c.Retention.PruneEvery.Duration != 24*time.Hour {
		t.Fatalf("prune_every default: %v", c.Retention.PruneEvery)
	}
	if c.Verify.CheckEvery.Duration != 7*24*time.Hour || c.Verify.Subset != "5%" {
		t.Fatalf("verify defaults: %+v", c.Verify)
	}
	ex := strings.Join(c.Excludes(), " ")
	for _, want := range []string{"/proc", "/sys", "/dev", "/run", "/tmp", "/var/cache"} {
		if !strings.Contains(ex, want) {
			t.Errorf("excludes missing %s", want)
		}
	}
	if got := c.BackupPaths(); len(got) != 1 || got[0] != "/" {
		t.Fatalf("paths = %v", got)
	}
}

func TestUnknownKeysRejected(t *testing.T) {
	_, err := Load(write(t, "[machine]\nid = \"x\"\n[backup]\nintervall_hours = 3\n"))
	if err == nil || !strings.Contains(err.Error(), "intervall_hours") {
		t.Fatalf("want unknown key error, got %v", err)
	}
}

func TestValidation(t *testing.T) {
	cases := map[string]string{
		"bad id":          "[machine]\nid = \"bad id\"\n",
		"paths required":  "[machine]\nid = \"x\"\n[backup]\nmode = \"paths\"\n",
		"relative path":   "[machine]\nid = \"x\"\n[backup]\nmode = \"paths\"\npaths = [\"etc\"]\n",
		"jitter too big":  "[machine]\nid = \"x\"\n[backup]\ninterval_hours = 1\njitter_minutes = 40\n",
		"chat ids needed": "[machine]\nid = \"x\"\n[telegram]\ntoken = \"t\"\n",
		"weak secret":     "[machine]\nid = \"x\"\n[watchdog]\nurl = \"https://w\"\nsecret = \"short\"\n",
		"pack too small":  "[machine]\nid = \"x\"\n[engine]\npack_size_mib = 2\n",
		"pack too big":    "[machine]\nid = \"x\"\n[engine]\npack_size_mib = 256\n",
		"connections":     "[machine]\nid = \"x\"\n[engine]\nconnections = -1\n",
	}
	for name, body := range cases {
		if _, err := Load(write(t, body)); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}
}

func TestDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{"6h": 6 * time.Hour, "7d": 7 * 24 * time.Hour, "1d12h": 36 * time.Hour, "30m": 30 * time.Minute} {
		got, err := ParseDuration(in)
		if err != nil || got != want {
			t.Errorf("ParseDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
		if back, _ := ParseDuration(FormatDuration(got)); back != got {
			t.Errorf("FormatDuration round trip %q → %q", in, FormatDuration(got))
		}
	}
	for _, bad := range []string{"", "d", "xd", "1x", "1.5d"} {
		if _, err := ParseDuration(bad); err == nil {
			t.Errorf("ParseDuration(%q) should fail", bad)
		}
	}
}

func TestWriteRoundTrip(t *testing.T) {
	c := &Config{}
	c.Machine.ID = "rt"
	c.Telegram.Token = "tok"
	c.Telegram.AllowedChatIDs = []int64{123}
	c.Hooks.Pre = []Hook{{Name: "pg", Command: "pg_dumpall > /var/backups/pg.sql"}}
	c.ApplyDefaults()
	p := filepath.Join(t.TempDir(), "c.toml")
	if err := c.Write(p); err != nil {
		t.Fatal(err)
	}
	if err := CheckSecretPerms(p); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if got.Hooks.Pre[0].Timeout.Duration != 30*time.Minute || got.Telegram.AllowedChatIDs[0] != 123 || got.Verify.DrillEvery.Duration != 30*24*time.Hour {
		t.Fatalf("round trip lost data: %+v", got)
	}
}

func TestSecretPerms(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s")
	os.WriteFile(p, []byte("x"), 0o644)
	if CheckSecretPerms(p) == nil {
		t.Fatal("0644 should be rejected")
	}
}
