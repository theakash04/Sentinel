package kit

import (
	"strings"
	"testing"
)

func TestPassword(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		p, err := GeneratePassword()
		if err != nil {
			t.Fatal(err)
		}
		if len(p) != PasswordLength || strings.ContainsAny(p, "0O1lI") {
			t.Fatalf("bad password %q", p)
		}
		if seen[p] {
			t.Fatal("duplicate password")
		}
		seen[p] = true
	}
}

func TestKitRoundTrip(t *testing.T) {
	k := Kit{Machine: "hetzner-01", Repo: "rclone:gdrive:backups/hetzner-01", Password: "XK7mP9vQ2LbR8wF3nZ5jT1yH6cE4aD0s", Remote: "gdrive", Account: "me@example.com", Watchdog: "https://wd.example"}
	got, err := Parse(k.Format())
	if err != nil {
		t.Fatal(err)
	}
	if *got != k {
		t.Fatalf("round trip:\n%+v\n%+v", *got, k)
	}
}

func TestParseForwarded(t *testing.T) {
	// as pasted from a forwarded Telegram message, with chatter and the
	// minimal fields from the original design doc
	text := `Forwarded from Sentinel Bot
📦 SENTINEL RECOVERY KIT — store this in your password manager
REPO:      rclone:gdrive:backups/web-2
PASSWORD:  abcDEF123
RECOVER:   install → sentinel recover → paste this message`
	k, err := Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	if k.Remote != "gdrive" || k.Machine != "web-2" || k.Password != "abcDEF123" {
		t.Fatalf("got %+v", k)
	}
	if _, err := Parse("hello"); err == nil {
		t.Fatal("empty kit accepted")
	}
}
