// Package config loads and validates /etc/sentinel/config.toml.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/sentinel-backup/sentinel/internal/hb"
)

// Default filesystem locations.
const (
	DefaultPath      = "/etc/sentinel/config.toml"
	DefaultDir       = "/etc/sentinel"
	DefaultStateDir  = "/var/lib/sentinel"
	DefaultCacheDir  = "/var/cache/sentinel/restic"
	DefaultLibDir    = "/usr/local/lib/sentinel"
	DefaultDumpDir   = "/var/backups/sentinel"
	DefaultLockPath  = "/run/sentinel/run.lock"
	DefaultRcloneCfg = "/etc/sentinel/rclone.conf"
	DefaultPassFile  = "/etc/sentinel/repo.pass"
)

// DefaultExcludes are always excluded in full mode: pseudo filesystems,
// volatile directories and Sentinel's own scratch space.
var DefaultExcludes = []string{
	"/proc", "/sys", "/dev", "/run", "/tmp", "/mnt", "/media",
	"/var/cache", "/var/tmp", "/lost+found",
	"/swapfile", "/swap.img",
	DefaultCacheDir, DefaultStateDir + "/tmp", DefaultStateDir + "/restore-*",
}

// Duration is a time.Duration that decodes from TOML strings like "168h".
type Duration struct{ time.Duration }

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := ParseDuration(string(b))
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// MarshalText implements encoding.TextMarshaler.
func (d Duration) MarshalText() ([]byte, error) { return []byte(FormatDuration(d.Duration)), nil }

// ParseDuration accepts Go durations plus a "d" (day) suffix, e.g. "7d", "6h", "1d12h".
func ParseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("empty duration")
	}
	var total time.Duration
	if i := strings.Index(s, "d"); i > 0 {
		var days int
		if _, err := fmt.Sscanf(s[:i], "%d", &days); err != nil || fmt.Sprint(days) != s[:i] {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		total = time.Duration(days) * 24 * time.Hour
		s = s[i+1:]
		if s == "" {
			return total, nil
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	return total + d, nil
}

// FormatDuration renders d compactly ("7d", "6h", "1d12h", "30m").
func FormatDuration(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	days := d / (24 * time.Hour)
	rest := d % (24 * time.Hour)
	var b strings.Builder
	if days > 0 {
		fmt.Fprintf(&b, "%dd", days)
	}
	if rest > 0 {
		s := rest.String() // e.g. "6h0m0s", "30m0s", "1h30m0s", "45s"
		if strings.HasSuffix(s, "m0s") {
			s = strings.TrimSuffix(s, "0s")
		}
		if strings.HasSuffix(s, "h0m") {
			s = strings.TrimSuffix(s, "0m")
		}
		b.WriteString(s)
	}
	return b.String()
}

// Hook is one pre/post backup command, run via /bin/sh -c.
type Hook struct {
	Name    string   `toml:"name"`
	Command string   `toml:"command"`
	Timeout Duration `toml:"timeout"`
}

// Config is the full agent configuration.
type Config struct {
	Machine struct {
		ID string `toml:"id"`
	} `toml:"machine"`

	Backup struct {
		Mode          string   `toml:"mode"` // "full" or "paths"
		Paths         []string `toml:"paths"`
		IntervalHours float64  `toml:"interval_hours"`
		JitterMinutes float64  `toml:"jitter_minutes"`
		Exclude       []string `toml:"exclude"`
		ExcludeFile   string   `toml:"exclude_file"`
		OneFileSystem bool     `toml:"one_file_system"`
		PackageList   *bool    `toml:"package_list"` // built-in hook; default true
		DumpDir       string   `toml:"dump_dir"`     // where the package list goes; default /var/backups/sentinel
	} `toml:"backup"`

	Hooks struct {
		Pre  []Hook `toml:"pre"`
		Post []Hook `toml:"post"`
	} `toml:"hooks"`

	Retention struct {
		Hourly  int `toml:"hourly"`
		Daily   int `toml:"daily"`
		Weekly  int `toml:"weekly"`
		Monthly int `toml:"monthly"`
		Yearly  int `toml:"yearly"`
		// PruneEvery is how often space of dropped snapshots is reclaimed.
		PruneEvery Duration `toml:"prune_every"`
	} `toml:"retention"`

	Verify struct {
		CheckEvery  Duration `toml:"check_every"`
		Subset      string   `toml:"subset"`
		DrillEvery  Duration `toml:"drill_every"`
		DrillFiles  int      `toml:"drill_files"`
		DrillMaxMiB int64    `toml:"drill_max_mib"`
	} `toml:"verify"`

	Repo struct {
		Remote       string `toml:"remote"`
		Path         string `toml:"path"`
		Repository   string `toml:"repository"` // overrides remote/path (e.g. local path for tests)
		PasswordFile string `toml:"password_file"`
		Account      string `toml:"account"`
	} `toml:"repo"`

	Engine struct {
		Restic       string   `toml:"restic"`
		Rclone       string   `toml:"rclone"`
		RcloneConfig string   `toml:"rclone_config"`
		CacheDir     string   `toml:"cache_dir"`
		ExtraArgs    []string `toml:"extra_args"`
		PackSizeMiB  int      `toml:"pack_size_mib"` // upload unit; 0 = choose by available memory
		Connections  int      `toml:"connections"`   // parallel uploads; 0 = choose by available memory
	} `toml:"engine"`

	Telegram struct {
		Token          string  `toml:"token"`
		AllowedChatIDs []int64 `toml:"allowed_chat_ids"`
		PinHash        string  `toml:"pin_hash"`
	} `toml:"telegram"`

	Watchdog struct {
		URL    string `toml:"url"`
		Secret string `toml:"secret"`
	} `toml:"watchdog"`

	Notify struct {
		NotifyNoChange *bool `toml:"notify_nochange"` // default true
		Email          struct {
			Enabled  bool   `toml:"enabled"`
			Host     string `toml:"host"`
			Port     int    `toml:"port"`
			Username string `toml:"username"`
			Password string `toml:"password"`
			From     string `toml:"from"`
			To       string `toml:"to"`
		} `toml:"email"`
	} `toml:"notify"`

	State struct {
		Dir      string `toml:"dir"`
		LockPath string `toml:"lock_path"`
	} `toml:"state"`

	// Path is where the config was loaded from (not serialized).
	Path string `toml:"-"`
}

// Load reads, defaults and validates a config file.
func Load(path string) (*Config, error) {
	var c Config
	md, err := toml.DecodeFile(path, &c)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	if und := md.Undecoded(); len(und) > 0 {
		keys := make([]string, len(und))
		for i, k := range und {
			keys[i] = k.String()
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("config %s: unknown keys: %s", path, strings.Join(keys, ", "))
	}
	c.Path = path
	c.ApplyDefaults()
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return &c, nil
}

// ApplyDefaults fills zero values with defaults.
func (c *Config) ApplyDefaults() {
	b := &c.Backup
	if b.Mode == "" {
		b.Mode = "full"
	}
	if b.IntervalHours == 0 {
		b.IntervalHours = 4
	}
	if b.JitterMinutes == 0 {
		b.JitterMinutes = 15
	}
	if b.DumpDir == "" {
		b.DumpDir = DefaultDumpDir
	}
	if b.PackageList == nil {
		t := true
		b.PackageList = &t
	}
	r := &c.Retention
	if r.Hourly == 0 && r.Daily == 0 && r.Weekly == 0 && r.Monthly == 0 && r.Yearly == 0 {
		r.Hourly, r.Daily, r.Weekly, r.Monthly = 48, 14, 8, 12
	}
	if r.PruneEvery.Duration == 0 {
		r.PruneEvery.Duration = 24 * time.Hour
	}
	v := &c.Verify
	if v.CheckEvery.Duration == 0 {
		v.CheckEvery.Duration = 7 * 24 * time.Hour
	}
	if v.Subset == "" {
		v.Subset = "5%"
	}
	if v.DrillEvery.Duration == 0 {
		v.DrillEvery.Duration = 30 * 24 * time.Hour
	}
	if v.DrillFiles == 0 {
		v.DrillFiles = 20
	}
	if v.DrillMaxMiB == 0 {
		v.DrillMaxMiB = 50
	}
	if c.Repo.Remote == "" {
		c.Repo.Remote = "gdrive"
	}
	if c.Repo.Path == "" && c.Machine.ID != "" {
		c.Repo.Path = "backups/" + c.Machine.ID
	}
	if c.Repo.PasswordFile == "" {
		c.Repo.PasswordFile = DefaultPassFile
	}
	e := &c.Engine
	if e.Restic == "" {
		e.Restic = filepath.Join(DefaultLibDir, "restic")
	}
	if e.Rclone == "" {
		e.Rclone = filepath.Join(DefaultLibDir, "rclone")
	}
	if e.RcloneConfig == "" {
		e.RcloneConfig = DefaultRcloneCfg
	}
	if e.CacheDir == "" {
		e.CacheDir = DefaultCacheDir
	}
	if c.Notify.NotifyNoChange == nil {
		t := true
		c.Notify.NotifyNoChange = &t
	}
	if c.Notify.Email.Port == 0 {
		c.Notify.Email.Port = 587
	}
	if c.State.Dir == "" {
		c.State.Dir = DefaultStateDir
	}
	if c.State.LockPath == "" {
		c.State.LockPath = DefaultLockPath
	}
	for i := range c.Hooks.Pre {
		if c.Hooks.Pre[i].Timeout.Duration == 0 {
			c.Hooks.Pre[i].Timeout.Duration = 30 * time.Minute
		}
	}
	for i := range c.Hooks.Post {
		if c.Hooks.Post[i].Timeout.Duration == 0 {
			c.Hooks.Post[i].Timeout.Duration = 10 * time.Minute
		}
	}
}

// Validate checks semantic correctness.
func (c *Config) Validate() error {
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }
	if !hb.ValidMachineID(c.Machine.ID) {
		add("machine.id %q must match [a-zA-Z0-9][a-zA-Z0-9._-]{0,62}", c.Machine.ID)
	}
	switch c.Backup.Mode {
	case "full":
	case "paths":
		if len(c.Backup.Paths) == 0 {
			add(`backup.paths must be set when backup.mode = "paths"`)
		}
	default:
		add(`backup.mode must be "full" or "paths"`)
	}
	for _, p := range c.Backup.Paths {
		if !filepath.IsAbs(p) {
			add("backup.paths entry %q must be absolute", p)
		}
	}
	if c.Backup.IntervalHours < 0.25 {
		add("backup.interval_hours must be >= 0.25")
	}
	if c.Backup.JitterMinutes < 0 || c.Backup.JitterMinutes*2 >= c.Backup.IntervalHours*60 {
		add("backup.jitter_minutes must be >= 0 and less than half the interval")
	}
	for _, h := range append(append([]Hook{}, c.Hooks.Pre...), c.Hooks.Post...) {
		if h.Name == "" || h.Command == "" {
			add("every hook needs name and command")
		}
	}
	r := c.Retention
	if r.Hourly < 0 || r.Daily < 0 || r.Weekly < 0 || r.Monthly < 0 || r.Yearly < 0 {
		add("retention values must be >= 0")
	}
	if n := c.Engine.PackSizeMiB; n != 0 && (n < 4 || n > 128) {
		add("engine.pack_size_mib must be between 4 and 128 (or 0 to choose automatically)")
	}
	if n := c.Engine.Connections; n < 0 || n > 64 {
		add("engine.connections must be between 1 and 64 (or 0 to choose automatically)")
	}
	if !strings.HasSuffix(c.Verify.Subset, "%") && !strings.Contains(c.Verify.Subset, "/") {
		add(`verify.subset must look like "5%%" or "1/20"`)
	}
	if c.Repo.Repository == "" && (c.Repo.Remote == "" || c.Repo.Path == "") {
		add("repo.remote and repo.path (or repo.repository) are required")
	}
	if c.Telegram.Token != "" && len(c.Telegram.AllowedChatIDs) == 0 {
		add("telegram.allowed_chat_ids must not be empty when telegram.token is set")
	}
	if c.Watchdog.URL != "" {
		if !strings.HasPrefix(c.Watchdog.URL, "https://") && !strings.HasPrefix(c.Watchdog.URL, "http://") {
			add("watchdog.url must be http(s)")
		}
		if len(c.Watchdog.Secret) < 16 {
			add("watchdog.secret must be at least 16 characters")
		}
	}
	if c.Notify.Email.Enabled && (c.Notify.Email.Host == "" || c.Notify.Email.To == "" || c.Notify.Email.From == "") {
		add("notify.email requires host, from and to")
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// Interval returns the configured backup interval.
func (c *Config) Interval() time.Duration {
	return time.Duration(c.Backup.IntervalHours * float64(time.Hour))
}

// Jitter returns the configured jitter amplitude.
func (c *Config) Jitter() time.Duration {
	return time.Duration(c.Backup.JitterMinutes * float64(time.Minute))
}

// Repository returns the restic repository string.
func (c *Config) Repository() string {
	if c.Repo.Repository != "" {
		return c.Repo.Repository
	}
	return "rclone:" + c.Repo.Remote + ":" + c.Repo.Path
}

// BackupPaths returns what restic should back up.
func (c *Config) BackupPaths() []string {
	if c.Backup.Mode == "full" {
		return []string{"/"}
	}
	return c.Backup.Paths
}

// Excludes returns the effective exclude list.
func (c *Config) Excludes() []string {
	seen := map[string]bool{}
	var out []string
	add := func(list []string) {
		for _, e := range list {
			if e != "" && !seen[e] {
				seen[e] = true
				out = append(out, e)
			}
		}
	}
	if c.Backup.Mode == "full" {
		add(DefaultExcludes)
	}
	add([]string{c.Engine.CacheDir})
	add(c.Backup.Exclude)
	return out
}

// DBPath is the SQLite state database path.
func (c *Config) DBPath() string { return filepath.Join(c.State.Dir, "state.db") }

// TmpDir is Sentinel's scratch directory (excluded from backups).
func (c *Config) TmpDir() string { return filepath.Join(c.State.Dir, "tmp") }

// CheckSecretPerms returns an error if a secret-bearing file is group/world readable.
func CheckSecretPerms(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s has mode %04o; must not be group/world accessible (chmod 600)", path, fi.Mode().Perm())
	}
	return nil
}

// Write serializes c to path with mode 0600 (atomic rename).
func (c *Config) Write(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	fmt.Fprintln(f, "# Sentinel agent configuration — see examples/ and docs/ for all options.")
	enc := toml.NewEncoder(f)
	enc.Indent = ""
	if err := enc.Encode(c); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
