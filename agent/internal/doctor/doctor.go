// Package doctor checks that everything Sentinel depends on is present,
// pinned, reachable and correctly permissioned.
package doctor

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/config"
	"github.com/sentinel-backup/sentinel/agent/internal/manifest"
	"github.com/sentinel-backup/sentinel/agent/internal/notify"
	"github.com/sentinel-backup/sentinel/internal/telegram"
)

// Severity of a check result.
type Severity int

const (
	OK Severity = iota
	Warn
	Fail
)

func (s Severity) String() string {
	return [...]string{"ok", "warn", "FAIL"}[s]
}

// Result is one doctor check.
type Result struct {
	Name   string
	Sev    Severity
	Detail string
}

// Run executes all checks. It never stops early: the point is a full picture.
func Run(ctx context.Context, a *app.App) []Result {
	var rs []Result
	add := func(name string, sev Severity, f string, args ...any) {
		rs = append(rs, Result{Name: name, Sev: sev, Detail: fmt.Sprintf(f, args...)})
	}
	cfg := a.Cfg
	m := manifest.Get()

	if os.Geteuid() == 0 {
		add("root", OK, "running as root")
	} else {
		add("root", Warn, "not running as root — full-system backups will miss files")
	}
	add("config", OK, "%s valid (machine %s, repo %s)", cfg.Path, cfg.Machine.ID, cfg.Repository())

	// engine binaries
	vctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	rv, err := a.Engine.Version(vctx)
	cancel()
	switch {
	case err != nil:
		add("restic", Fail, "%s: %v", cfg.Engine.Restic, err)
	case rv != m.Restic.Version:
		add("restic", Warn, "version %s, pinned %s — resync with `sudo sentinel engine install`", rv, m.Restic.Version)
	default:
		add("restic", OK, "%s (pinned)", rv)
	}
	if strings.HasPrefix(cfg.Repository(), "rclone:") {
		vctx, cancel = context.WithTimeout(ctx, 20*time.Second)
		cv, err := a.Engine.RcloneVersion(vctx)
		cancel()
		switch {
		case err != nil:
			add("rclone", Fail, "%s: %v", cfg.Engine.Rclone, err)
		case cv != m.Rclone.Version:
			add("rclone", Warn, "version %s, pinned %s — resync with `sudo sentinel engine install`", cv, m.Rclone.Version)
		default:
			add("rclone", OK, "%s (pinned)", cv)
		}
	}
	rs = append(rs, checksums(cfg)...)

	// secrets
	for _, p := range []string{cfg.Path, cfg.Repo.PasswordFile, cfg.Engine.RcloneConfig} {
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); os.IsNotExist(err) {
			if p == cfg.Engine.RcloneConfig && !strings.HasPrefix(cfg.Repository(), "rclone:") {
				continue
			}
			add("perms", Fail, "%s missing", p)
			continue
		}
		if err := config.CheckSecretPerms(p); err != nil {
			add("perms", Fail, "%v", err)
		} else {
			add("perms", OK, "%s is 0600", p)
		}
	}

	// repository
	rctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	if err := a.Engine.CatConfig(rctx); err != nil {
		add("repository", Fail, "cannot open %s: %v", cfg.Repository(), err)
	} else {
		add("repository", OK, "reachable, password accepted")
	}
	cancel()
	if strings.HasPrefix(cfg.Repository(), "rclone:") {
		actx, cancel := context.WithTimeout(ctx, time.Minute)
		if total, used, err := a.Engine.RemoteAbout(actx, cfg.Repo.Remote); err == nil && total > 0 {
			pct := float64(used) / float64(total) * 100
			sev := OK
			if pct > 90 {
				sev = Warn
			}
			add("drive quota", sev, "%s of %s used (%.0f%%)", notify.Bytes(used), notify.Bytes(total), pct)
		}
		cancel()
	}

	// telegram
	if cfg.Telegram.Token == "" {
		add("telegram", Warn, "not configured — you will not get alerts")
	} else {
		tctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		if u, err := telegram.New(cfg.Telegram.Token).GetMe(tctx); err != nil {
			add("telegram", Fail, "%v", err)
		} else {
			add("telegram", OK, "bot @%s, %d allowed chat(s)", u.Username, len(cfg.Telegram.AllowedChatIDs))
		}
		cancel()
	}

	// watchdog + clock skew
	if a.HB == nil {
		add("watchdog", Warn, "not configured — nobody will notice if backups stop")
	} else {
		wctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		code, body, err := a.HB.Status(wctx)
		cancel()
		switch {
		case err != nil:
			add("watchdog", Fail, "%s unreachable: %v", cfg.Watchdog.URL, err)
		case !strings.Contains(body, `"`+cfg.Machine.ID+`"`):
			add("watchdog", Warn, "reachable (HTTP %d) but machine %q not registered there yet", code, cfg.Machine.ID)
		default:
			add("watchdog", OK, "reachable (HTTP %d), machine registered", code)
		}
		if skew, err := clockSkew(ctx, cfg.Watchdog.URL+"/healthz"); err == nil {
			sev := OK
			if skew > 2*time.Minute || skew < -2*time.Minute {
				sev = Fail
			}
			add("clock", sev, "skew vs watchdog %s", skew.Round(time.Second))
		}
	}

	// FUSE (for mount)
	if _, err := exec.LookPath("fusermount3"); err == nil {
		add("fuse", OK, "available (sentinel mount works)")
	} else if _, err := exec.LookPath("fusermount"); err == nil {
		add("fuse", OK, "available (sentinel mount works)")
	} else if !app.InContainer() {
		add("fuse", Warn, "fusermount not found — install fuse3 to use `sentinel mount`")
	}

	// cache disk space
	dir := cfg.Engine.CacheDir
	for {
		if _, err := os.Stat(dir); err == nil || dir == "/" {
			break
		}
		dir = filepath.Dir(dir)
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err == nil {
		free := int64(st.Bavail) * int64(st.Bsize) // Bsize is int32 on 32-bit ARM
		sev := OK
		if free < 2<<30 {
			sev = Warn
		}
		add("disk", sev, "%s free for restic cache at %s", notify.Bytes(free), dir)
	}

	// recency
	if last, err := a.DB.LastSuccessfulRun(); err == nil {
		switch {
		case last == nil:
			add("last backup", Warn, "no successful backup recorded yet — run `sentinel run`")
		case time.Since(last.StartedAt) > 2*cfg.Interval()+time.Hour:
			add("last backup", Fail, "last success %s (interval %s)", notify.Ago(last.StartedAt), notify.Dur(cfg.Interval()))
		default:
			add("last backup", OK, "last success %s", notify.Ago(last.StartedAt))
		}
	}

	// service
	if out, err := exec.Command("systemctl", "is-active", "sentinel").Output(); err == nil && strings.TrimSpace(string(out)) == "active" {
		add("service", OK, "sentinel.service active")
	} else if _, err := exec.LookPath("systemctl"); err == nil {
		add("service", Warn, "sentinel.service not active — `systemctl enable --now sentinel`")
	}
	return rs
}

// checksums verifies installed binaries against SHA256SUMS written by the
// installer (itself derived from upstream-verified archives).
func checksums(cfg *config.Config) []Result {
	sums := filepath.Join(filepath.Dir(cfg.Engine.Restic), manifest.SumsFile)
	f, err := os.Open(sums)
	if err != nil {
		return []Result{{Name: "checksums", Sev: Warn, Detail: "no " + sums + " (binaries not installed by `sentinel engine install`?)"}}
	}
	defer f.Close()
	var out []Result
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		parts := strings.Fields(sc.Text())
		if len(parts) != 2 {
			continue
		}
		want, name := parts[0], parts[1]
		p := filepath.Join(filepath.Dir(sums), name)
		got, err := fileSHA(p)
		switch {
		case err != nil:
			out = append(out, Result{"checksums", Fail, fmt.Sprintf("%s: %v", p, err)})
		case got != want:
			out = append(out, Result{"checksums", Fail, fmt.Sprintf("%s was modified after install (sha256 %s…)", p, got[:12])})
		default:
			out = append(out, Result{"checksums", OK, p + " matches install-time sha256"})
		}
	}
	return out
}

func fileSHA(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func clockSkew(ctx context.Context, url string) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	t0 := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	rtt := time.Since(t0)
	d, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil {
		return 0, err
	}
	// positive = local clock ahead of the watchdog (Date has 1s resolution)
	return time.Since(d.Add(rtt / 2)).Truncate(time.Second), nil
}

// Print renders results and returns true if nothing failed.
func Print(w io.Writer, rs []Result) bool {
	ok := true
	for _, r := range rs {
		mark := "✔"
		switch r.Sev {
		case Warn:
			mark = "!"
		case Fail:
			mark = "✘"
			ok = false
		}
		fmt.Fprintf(w, " %s %-12s %s\n", mark, r.Name, r.Detail)
	}
	return ok
}
