// Package config is the watchdog's configuration: an optional watchdog.toml,
// overridden by environment variables. A server uses the file, a container
// either, and a serverless host only the environment.
package config

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/sentinel-backup/sentinel/internal/hb"
	"github.com/sentinel-backup/sentinel/watchdog/internal/core"
)

// Config is watchdog.toml.
type Config struct {
	// PublicURL is how agents reach this watchdog (https://watchdog.example.com).
	// Only used by the CLI to build registration tokens.
	PublicURL string `toml:"public_url,omitempty"`
	Listen    string `toml:"listen,omitempty"`
	StateFile string `toml:"state_file,omitempty"`
	// StateURL keeps the state somewhere else (see store.Open); wins over StateFile.
	StateURL    string `toml:"state_url,omitempty"`
	CheckEveryS int64  `toml:"check_every_s,omitzero"`
	GraceS      int64  `toml:"grace_s,omitzero"`
	Telegram    struct {
		Token   string  `toml:"token,omitempty"`
		ChatIDs []int64 `toml:"chat_ids,omitempty"`
	} `toml:"telegram"`
	Digest struct {
		Enabled bool   `toml:"enabled"`
		Weekday string `toml:"weekday,omitempty"`
		HourUTC *int   `toml:"hour_utc,omitempty"` // a pointer because 0 is midnight
	} `toml:"digest"`
	// UI is the read-only web dashboard at /. It is off unless a password is
	// set, and always behind HTTP Basic auth (serve it over TLS).
	UI struct {
		Username string `toml:"username,omitempty"`
		Password string `toml:"password,omitempty"`
	} `toml:"ui"`
	Machines []core.MachineConfig `toml:"machine"`

	// Warnings are machine variables that were skipped. One typo must not stop
	// the watchdog for every other machine.
	Warnings []string `toml:"-"`
}

// UIMinPassword is the minimum dashboard password length. There is no
// lockout (behind a reverse proxy every client shares one address), so the
// password itself must make online guessing hopeless.
const UIMinPassword = 16

// DefaultPath is where the CLI and the systemd unit expect the config.
const DefaultPath = "/etc/sentinel-watchdog/watchdog.toml"

// UIEnabled reports whether the dashboard is configured.
func (c *Config) UIEnabled() bool { return c.UI.Password != "" }

// Machine returns the machine with id, or nil.
func (c *Config) Machine(id string) *core.MachineConfig {
	i := slices.IndexFunc(c.Machines, func(m core.MachineConfig) bool { return m.ID == id })
	if i < 0 {
		return nil
	}
	return &c.Machines[i]
}

// Rules returns what the core rules need to know.
func (c *Config) Rules() *core.Config {
	r := &core.Config{Machines: c.Machines}
	if c.Telegram.Token != "" {
		r.Chats = c.Telegram.ChatIDs
	}
	if c.Digest.Enabled {
		r.Digest = &core.DigestTime{Weekday: weekdays[strings.ToLower(c.Digest.Weekday)], HourUTC: *c.Digest.HourUTC}
	}
	return r
}

// ReadFile decodes a config exactly as written: no environment overrides, no
// defaults. The CLI edits this and writes it back.
func ReadFile(path string) (*Config, error) {
	c := New()
	md, err := toml.DecodeFile(path, c)
	if err != nil {
		return nil, err
	}
	if und := md.Undecoded(); len(und) > 0 {
		return nil, fmt.Errorf("unknown keys in %s: %v", path, und)
	}
	return c, nil
}

// New returns an empty config.
func New() *Config {
	c := &Config{}
	c.Digest.Enabled = true
	return c
}

// Write writes c to path atomically with mode 0600 (it holds secrets).
func (c *Config) Write(path string) error {
	var buf bytes.Buffer
	buf.WriteString("# Sentinel watchdog config. Manage machines with:\n#   sentinel-watchdog machine add|list|remove\n# Hand edits apply within a minute; only `listen` needs a restart.\n\n")
	if err := toml.NewEncoder(&buf).Encode(c); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		// a single file mounted into a container can't be replaced, only rewritten
		return os.WriteFile(path, buf.Bytes(), 0o600)
	}
	return nil
}

// Load returns the effective config: the file at path, overridden by the
// environment, with defaults filled in. Without required, a missing file is
// fine and the environment alone counts.
func Load(path string, required bool) (*Config, error) {
	c, err := ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) && !required {
		c, err = New(), nil
	}
	if err != nil {
		return nil, err
	}
	if err := c.applyEnv(os.Environ()); err != nil {
		return nil, err
	}
	return c, c.finish()
}

// applyEnv overrides c with environment variables. The TypeScript hosts use the
// same names (watchdog/worker/src/config.ts).
func (c *Config) applyEnv(environ []string) error {
	env := map[string]string{}
	for _, kv := range environ {
		if k, v, _ := strings.Cut(kv, "="); strings.TrimSpace(v) != "" {
			env[k] = strings.TrimSpace(v)
		}
	}
	str := func(dst *string, names ...string) {
		for _, n := range names {
			if v := env[n]; v != "" {
				*dst = v
			}
		}
	}
	str(&c.PublicURL, "PUBLIC_URL")
	str(&c.StateURL, "STATE_URL")
	str(&c.Telegram.Token, "TELEGRAM_TOKEN", "SENTINEL_WD_TELEGRAM_TOKEN")
	str(&c.UI.Username, "UI_USERNAME")
	str(&c.UI.Password, "UI_PASSWORD", "SENTINEL_WD_UI_PASSWORD")
	if v := env["PORT"]; v != "" { // set by most platforms
		if _, err := strconv.ParseUint(v, 10, 16); err != nil {
			return fmt.Errorf("PORT %q is not a port number", v)
		}
		c.Listen = ":" + v
	}
	if v := env["GRACE_S"]; v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return fmt.Errorf("GRACE_S %q must be a number of seconds", v)
		}
		c.GraceS = n
	}
	if v := env["TELEGRAM_CHAT_IDS"]; v != "" {
		c.Telegram.ChatIDs = nil
		for _, f := range splitList(v) {
			id, err := strconv.ParseInt(f, 10, 64)
			if err != nil {
				return fmt.Errorf("TELEGRAM_CHAT_IDS: %q is not a chat id (a number)", f)
			}
			c.Telegram.ChatIDs = append(c.Telegram.ChatIDs, id)
		}
	}
	if v := strings.ToLower(env["DIGEST_WEEKDAY"]); v == "off" {
		c.Digest.Enabled = false
	} else if v != "" {
		c.Digest.Enabled, c.Digest.Weekday = true, v
	}
	if v := env["DIGEST_HOUR_UTC"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("DIGEST_HOUR_UTC %q must be 0 to 23", v)
		}
		c.Digest.HourUTC = &n
	}
	c.addMachines(env)
	return nil
}

// addMachines reads MACHINES (a list of registration tokens) and every
// MACHINE_<name> (a token or JSON). They win over the file's entry for the
// same machine. Warnings never contain a value, which holds a secret.
func (c *Config) addMachines(env map[string]string) {
	type entry struct{ name, value string }
	var found []entry
	for k, v := range env {
		if strings.HasPrefix(k, "MACHINE_") {
			found = append(found, entry{k, v})
		}
	}
	slices.SortFunc(found, func(a, b entry) int { return cmp.Compare(a.name, b.name) })
	for _, tok := range splitList(env["MACHINES"]) {
		found = append(found, entry{"MACHINES", tok})
	}
	from := map[string]string{}
	for _, e := range found {
		m, err := parseMachine(e.value)
		if err == nil {
			err = checkMachine(m)
		}
		if err != nil {
			c.Warnings = append(c.Warnings, fmt.Sprintf("%s ignored: %v", e.name, err))
			continue
		}
		if other, dup := from[m.ID]; dup {
			c.Warnings = append(c.Warnings, fmt.Sprintf("%s ignored: %s is already for machine %q", e.name, other, m.ID))
			continue
		}
		from[m.ID] = e.name
		if old := c.Machine(m.ID); old != nil {
			*old = m
		} else {
			c.Machines = append(c.Machines, m)
		}
	}
}

// parseMachine reads a registration token (swd1_…) or the JSON form
// {"id":"web-1","secret":"…","interval_s":14400,"grace_s":1800}.
func parseMachine(s string) (core.MachineConfig, error) {
	if hb.IsToken(s) {
		r, err := hb.DecodeToken(s)
		return core.MachineConfig{ID: r.MachineID, Secret: r.Secret, IntervalS: r.IntervalS}, err
	}
	var m core.MachineConfig
	if json.Unmarshal([]byte(s), &m) != nil {
		return m, errors.New(`expected a registration token (swd1_…) or JSON like {"id":"web-1","secret":"…","interval_s":14400}`)
	}
	return m, nil
}

func checkMachine(m core.MachineConfig) error {
	if !hb.ValidMachineID(m.ID) {
		return fmt.Errorf("machine id %q invalid", m.ID)
	}
	if len(m.Secret) < hb.MinSecretLen {
		return fmt.Errorf("machine %q: secret must be at least %d characters", m.ID, hb.MinSecretLen)
	}
	return nil
}

func splitList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t' })
}

// finish fills in defaults and validates.
func (c *Config) finish() error {
	c.UI.Username = cmp.Or(c.UI.Username, "admin")
	if c.UI.Password != "" && len(c.UI.Password) < UIMinPassword {
		return fmt.Errorf("the dashboard password must be at least %d characters (try: openssl rand -base64 24)", UIMinPassword)
	}
	c.Listen = cmp.Or(c.Listen, ":8080")
	c.StateFile = cmp.Or(c.StateFile, "/var/lib/sentinel-watchdog/state.json")
	c.StateURL = cmp.Or(c.StateURL, c.StateFile)
	if c.CheckEveryS <= 0 {
		c.CheckEveryS = 60
	}
	if c.GraceS <= 0 {
		c.GraceS = core.DefaultGraceS
	}
	c.PublicURL = strings.TrimRight(c.PublicURL, "/")
	if c.PublicURL != "" {
		if u, err := url.Parse(c.PublicURL); err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return fmt.Errorf("public URL %q must be http(s)://host", c.PublicURL)
		}
	}
	c.Digest.Weekday = cmp.Or(c.Digest.Weekday, "monday")
	if n, err := strconv.Atoi(c.Digest.Weekday); err == nil && n >= 0 && n <= 6 { // 0 = Sunday, as on the other hosts
		c.Digest.Weekday = strings.ToLower(time.Weekday(n).String())
	}
	if _, ok := weekdays[strings.ToLower(c.Digest.Weekday)]; !ok {
		return fmt.Errorf("digest weekday %q invalid", c.Digest.Weekday)
	}
	if c.Digest.HourUTC == nil {
		eight := 8
		c.Digest.HourUTC = &eight
	}
	if h := *c.Digest.HourUTC; h < 0 || h > 23 {
		return fmt.Errorf("digest hour %d must be 0 to 23", h)
	}
	seen := map[string]bool{}
	for i := range c.Machines {
		m := &c.Machines[i]
		if err := checkMachine(*m); err != nil {
			return err
		}
		if seen[m.ID] {
			return fmt.Errorf("machine %q listed twice", m.ID)
		}
		seen[m.ID] = true
		if m.GraceS <= 0 {
			m.GraceS = c.GraceS
		}
	}
	return nil
}

var weekdays = map[string]time.Weekday{
	"sunday": time.Sunday, "monday": time.Monday, "tuesday": time.Tuesday, "wednesday": time.Wednesday,
	"thursday": time.Thursday, "friday": time.Friday, "saturday": time.Saturday,
}
