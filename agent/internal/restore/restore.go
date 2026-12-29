// Package restore gets data back: direct path restores, full restores and
// mounting snapshots like a disk.
package restore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/config"
	"github.com/sentinel-backup/sentinel/agent/internal/engine"
	"github.com/sentinel-backup/sentinel/agent/internal/notify"
)

// Request describes a restore.
type Request struct {
	Snapshot string // id, short id or "latest"
	Path     string // path inside the snapshot; "" = everything
	To       string // destination; defaults to Path (or "/" for everything)
	Verify   bool
	Source   string // audit source: cli, telegram:<chat>
}

// Result describes what was restored.
type Result struct {
	Snapshot string
	Path     string
	To       string
	Files    int64
	Bytes    int64
	Duration time.Duration
}

// Resolve fills defaults and validates a request.
func (r *Request) Resolve() error {
	if r.Snapshot == "" {
		r.Snapshot = "latest"
	}
	if strings.ContainsAny(r.Snapshot, ": \t\n") {
		return fmt.Errorf("invalid snapshot id %q", r.Snapshot)
	}
	if r.Path != "" {
		if !filepath.IsAbs(r.Path) {
			return fmt.Errorf("--path must be absolute, got %q", r.Path)
		}
		r.Path = filepath.Clean(r.Path)
	}
	if r.To == "" {
		if r.Path == "" {
			r.To = "/"
		} else {
			r.To = r.Path
		}
	}
	if !filepath.IsAbs(r.To) {
		abs, err := filepath.Abs(r.To)
		if err != nil {
			return err
		}
		r.To = abs
	}
	r.To = filepath.Clean(r.To)
	return nil
}

// Run performs the restore and sends a Telegram receipt.
func Run(ctx context.Context, a *app.App, req Request) (*Result, error) {
	if err := req.Resolve(); err != nil {
		return nil, err
	}
	lock, err := a.TryLock("restore")
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	start := time.Now()
	res, err := run(ctx, a, req)
	detail := fmt.Sprintf("snapshot=%s path=%s to=%s", req.Snapshot, orAll(req.Path), req.To)
	if err != nil {
		a.Audit(req.Source, "restore", detail, "failed: "+engine.Tail(err.Error(), 200))
		_ = a.Notify.Send(ctx, notify.LevelCritical, fmt.Sprintf("🔴 <b>%s</b> — restore FAILED\n<code>%s</code>\n<pre>%s</pre>",
			notify.E(a.Cfg.Machine.ID), notify.E(detail), notify.E(engine.Tail(err.Error(), 1200))))
		return nil, err
	}
	res.Duration = time.Since(start)
	a.Audit(req.Source, "restore", detail, fmt.Sprintf("ok files=%d bytes=%d", res.Files, res.Bytes))
	_ = a.Notify.Send(ctx, notify.LevelNotice, fmt.Sprintf("♻️ <b>%s</b> — restore complete\nSnapshot <code>%s</code> · <code>%s</code> → <code>%s</code>\n%d files · %s · %s · checksums verified by restic",
		notify.E(a.Cfg.Machine.ID), notify.E(res.Snapshot), notify.E(orAll(res.Path)), notify.E(res.To), res.Files, notify.Bytes(res.Bytes), notify.Dur(res.Duration)))
	return res, nil
}

func orAll(p string) string {
	if p == "" {
		return "(everything)"
	}
	return p
}

func run(ctx context.Context, a *app.App, req Request) (*Result, error) {
	e := a.Engine
	res := &Result{Snapshot: req.Snapshot, Path: req.Path, To: req.To}

	if req.Path == "" || req.Path == "/" {
		o := engine.RestoreOptions{Snapshot: req.Snapshot, Target: req.To, Verify: req.Verify}
		if req.To == "/" {
			// don't clobber the live state database or scratch space
			o.Excludes = []string{a.Cfg.State.Dir, config.DefaultCacheDir}
		}
		if err := os.MkdirAll(req.To, 0o755); err != nil {
			return nil, err
		}
		s, err := e.Restore(ctx, o)
		if err != nil {
			return nil, err
		}
		res.Files, res.Bytes = s.FilesRestored, s.BytesRestored
		return res, nil
	}

	node, err := Stat(ctx, e, req.Snapshot, req.Path)
	if err != nil {
		return nil, err
	}
	if node.Type == "dir" {
		if err := os.MkdirAll(req.To, 0o755); err != nil {
			return nil, err
		}
		s, err := e.Restore(ctx, engine.RestoreOptions{Snapshot: req.Snapshot + ":" + req.Path, Target: req.To, Verify: req.Verify})
		if err != nil {
			return nil, err
		}
		res.Files, res.Bytes = s.FilesRestored, s.BytesRestored
		return res, nil
	}

	// single file (or symlink): restore next to the destination, then rename
	// into place atomically.
	destDir := filepath.Dir(req.To)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(destDir, ".sentinel-restore-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	base := path.Base(req.Path)
	s, err := e.Restore(ctx, engine.RestoreOptions{
		Snapshot: req.Snapshot + ":" + path.Dir(req.Path),
		Target:   tmp,
		Includes: []string{"/" + base},
		Verify:   req.Verify,
	})
	if err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(req.To); err == nil && fi.IsDir() {
		return nil, fmt.Errorf("%s is a directory; pass a file path to --to", req.To)
	}
	if err := os.Rename(filepath.Join(tmp, base), req.To); err != nil {
		return nil, err
	}
	res.Files, res.Bytes = s.FilesRestored, s.BytesRestored
	return res, nil
}

// ErrNotFound is returned when a path does not exist in a snapshot.
var ErrNotFound = errors.New("path not found in snapshot")

// Stat finds a single path in a snapshot.
func Stat(ctx context.Context, e *engine.Engine, snapshot, p string) (*engine.Node, error) {
	nodes, err := e.Ls(ctx, snapshot, false, p)
	if err != nil {
		return nil, err
	}
	for i := range nodes {
		if nodes[i].Path == p {
			return &nodes[i], nil
		}
	}
	// restic ls lists a directory's children rather than the dir itself
	if len(nodes) > 0 {
		return &engine.Node{Name: path.Base(p), Path: p, Type: "dir"}, nil
	}
	return nil, fmt.Errorf("%w: %s @ %s", ErrNotFound, p, snapshot)
}

// List returns the direct children of dir in a snapshot.
func List(ctx context.Context, e *engine.Engine, snapshot, dir string) ([]engine.Node, error) {
	dir = path.Clean(dir)
	nodes, err := e.Ls(ctx, snapshot, false, dir)
	if err != nil {
		return nil, err
	}
	var out []engine.Node
	for _, n := range nodes {
		if path.Dir(n.Path) == dir && n.Path != dir {
			out = append(out, n)
		}
	}
	return out, nil
}

// Mount mounts the repository (or one snapshot) at dir and blocks until
// interrupted. With a snapshot id, the snapshot's root appears directly at
// dir via a bind mount, so /mnt/past/home/app/.env just works.
func Mount(ctx context.Context, a *app.App, snapshot, dir string) error {
	if _, err := exec.LookPath("fusermount"); err != nil {
		if _, err3 := exec.LookPath("fusermount3"); err3 != nil {
			return errors.New("FUSE is not available: install the 'fuse3' package")
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	mountAt := dir
	if snapshot != "" {
		hidden := filepath.Join(a.Cfg.State.Dir, "mnt")
		if err := os.MkdirAll(hidden, 0o700); err != nil {
			return err
		}
		tmp, err := os.MkdirTemp(hidden, "repo-")
		if err != nil {
			return err
		}
		defer os.Remove(tmp)
		mountAt = tmp
	}

	cmd := a.Engine.MountCmd(context.Background(), mountAt)
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	stopRestic := func() {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-exited:
		case <-time.After(15 * time.Second):
			_ = cmd.Process.Kill()
		}
	}

	if snapshot == "" {
		fmt.Printf("Repository mounted at %s (snapshots/, ids/, hosts/). Ctrl-C to unmount.\n", dir)
		select {
		case <-ctx.Done():
			stopRestic()
			return nil
		case err := <-exited:
			return err
		}
	}

	// wait for the FUSE mount to come up and find the snapshot directory
	var src string
	deadline := time.Now().Add(2 * time.Minute)
	for src == "" {
		select {
		case err := <-exited:
			return fmt.Errorf("restic mount exited: %v", err)
		case <-ctx.Done():
			stopRestic()
			return nil
		case <-time.After(500 * time.Millisecond):
		}
		entries, err := os.ReadDir(filepath.Join(mountAt, "ids"))
		if err == nil {
			for _, en := range entries {
				if strings.HasPrefix(en.Name(), snapshot) || (snapshot == "latest" && en.Name() == "latest") {
					src = filepath.Join(mountAt, "ids", en.Name())
				}
			}
			if src == "" && snapshot == "latest" {
				// fall back to the snapshots/latest symlink
				if t, err := filepath.EvalSymlinks(filepath.Join(mountAt, "snapshots", "latest")); err == nil {
					src = t
				}
			}
			if src == "" && len(entries) > 0 {
				stopRestic()
				return fmt.Errorf("snapshot %q not found", snapshot)
			}
		}
		if time.Now().After(deadline) {
			stopRestic()
			return errors.New("timed out waiting for restic mount")
		}
	}

	if out, err := exec.Command("mount", "--bind", "-o", "ro", src, dir).CombinedOutput(); err != nil {
		stopRestic()
		return fmt.Errorf("bind mount: %v: %s", err, strings.TrimSpace(string(out)))
	}
	fmt.Printf("Snapshot %s mounted read-only at %s. Ctrl-C to unmount.\n", snapshot, dir)
	select {
	case <-ctx.Done():
	case <-exited:
	}
	if out, err := exec.Command("umount", dir).CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "umount %s: %v: %s\n", dir, err, strings.TrimSpace(string(out)))
	}
	stopRestic()
	return nil
}
