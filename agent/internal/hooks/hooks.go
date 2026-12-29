// Package hooks runs pre/post backup commands. A failing pre-hook fails the
// whole run — loudly — because a backup without its database dump is a
// backup you only think you have.
package hooks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/config"
)

// Result is the outcome of one hook.
type Result struct {
	Name     string
	Duration time.Duration
	Output   string // combined stdout/stderr tail
	Err      error
}

// HookError is returned when a hook fails.
type HookError struct{ Result Result }

func (e *HookError) Error() string {
	out := strings.TrimSpace(e.Result.Output)
	if out != "" {
		out = "\n" + tail(out, 1200)
	}
	return fmt.Sprintf("hook %q failed after %s: %v%s", e.Result.Name, e.Result.Duration.Round(time.Second), e.Result.Err, out)
}

// RunAll runs hooks in order, stopping at the first failure.
func RunAll(ctx context.Context, hooks []config.Hook, env []string) ([]Result, error) {
	var results []Result
	for _, h := range hooks {
		r := Run(ctx, h, env)
		results = append(results, r)
		if r.Err != nil {
			return results, &HookError{Result: r}
		}
	}
	return results, nil
}

// Run executes one hook via /bin/sh -c with its timeout. The whole process
// group is killed on timeout so stray children (pg_dump | gzip) don't linger.
func Run(ctx context.Context, h config.Hook, env []string) Result {
	start := time.Now()
	timeout := h.Timeout.Duration
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", h.Command)
	cmd.Env = append(os.Environ(), env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		err = fmt.Errorf("timed out after %s", timeout)
	}
	return Result{Name: h.Name, Duration: time.Since(start), Output: tail(out.String(), 4000), Err: err}
}

// PackageListHook returns the built-in hook that records the installed
// package set and OS details so a rebuild on a fresh box is fast.
func PackageListHook(dumpDir string) config.Hook {
	d := shellQuote(dumpDir)
	script := strings.Join([]string{
		"set -e",
		"umask 077",
		"mkdir -p " + d,
		"if command -v dpkg >/dev/null 2>&1; then dpkg --get-selections > " + d + "/packages.txt; " +
			"apt-mark showmanual > " + d + "/packages-manual.txt 2>/dev/null || true; " +
			"elif command -v rpm >/dev/null 2>&1; then rpm -qa --qf '%{NAME}\\n' | sort > " + d + "/packages.txt; " +
			"elif command -v apk >/dev/null 2>&1; then apk info > " + d + "/packages.txt; " +
			"elif command -v pacman >/dev/null 2>&1; then pacman -Qqe > " + d + "/packages.txt; fi",
		"uname -a > " + d + "/uname.txt",
		"cp /etc/os-release " + d + "/os-release.txt 2>/dev/null || true",
		"(crontab -l 2>/dev/null || true) > " + d + "/root-crontab.txt",
		"(systemctl list-unit-files --state=enabled --no-pager --no-legend 2>/dev/null || true) > " + d + "/enabled-units.txt",
		"(ip -br addr 2>/dev/null || true) > " + d + "/network.txt",
		"(lsblk -f 2>/dev/null || true) > " + d + "/disks.txt",
	}, "\n")
	return config.Hook{Name: "sentinel:package-list", Command: script, Timeout: config.Duration{Duration: 5 * time.Minute}}
}

// RestoreHint returns the command to reinstall packages from a restored dump.
func RestoreHint(root, dumpDir string) string {
	p := filepath.Join(root, dumpDir, "packages.txt")
	if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if _, err := exec.LookPath("dpkg"); err == nil {
		return fmt.Sprintf("dpkg --set-selections < %s && apt-get -y dselect-upgrade", p)
	}
	if _, err := exec.LookPath("dnf"); err == nil {
		return fmt.Sprintf("xargs -a %s dnf install -y", p)
	}
	return "reinstall packages listed in " + p
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}
