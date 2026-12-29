// Package verify proves backups are restorable: a periodic integrity check
// that re-reads a random subset of pack data, and a restore drill that
// actually restores sample files and compares them to the live system.
package verify

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/engine"
	"github.com/sentinel-backup/sentinel/agent/internal/notify"
	"github.com/sentinel-backup/sentinel/agent/internal/state"
)

// Check runs `restic check --read-data-subset` and records/report the result.
func Check(ctx context.Context, a *app.App, source string) (*state.Check, error) {
	lock, err := a.TryLock("integrity check")
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	c := &state.Check{Kind: state.KindCheck, StartedAt: time.Now()}
	cctx, cancel := context.WithTimeout(ctx, 12*time.Hour)
	defer cancel()
	out, err := a.Engine.Check(cctx, a.Cfg.Verify.Subset)
	c.FinishedAt = time.Now()
	c.OK = err == nil
	if err != nil {
		c.Detail = err.Error()
	} else {
		c.Detail = lastLines(out, 3)
	}
	if err := a.DB.InsertCheck(c); err != nil {
		a.Log.Warn("record check", "err", err)
	}
	a.Audit(source, "verify", a.Cfg.Verify.Subset, okStr(c.OK))

	host := notify.E(a.Cfg.Machine.ID)
	if c.OK {
		_ = a.Notify.Send(ctx, notify.LevelNotice, fmt.Sprintf("🔍 <b>%s</b> — integrity check passed (%s of data re-read) in %s",
			host, notify.E(a.Cfg.Verify.Subset), notify.Dur(c.FinishedAt.Sub(c.StartedAt))))
	} else {
		_ = a.Notify.Send(ctx, notify.LevelCritical, fmt.Sprintf("⚠️ <b>%s</b> — INTEGRITY CHECK FAILED\n<pre>%s</pre>\nThe repository may be damaged. Run <code>sentinel doctor</code> and consider <code>restic repair</code> (see docs/guides/recovery-runbook.md).",
			host, notify.E(engine.Tail(c.Detail, 1500))))
	}
	return c, nil
}

// DrillReport is the outcome of a restore drill.
type DrillReport struct {
	Snapshot   string
	Files      int
	Bytes      int64
	Compared   int // files whose live copy was unchanged and matched by hash
	Mismatched []string
	Skipped    int // live file changed since snapshot; restored but not compared
	Err        error
}

// Drill restores a random sample of files from the latest snapshot into a
// scratch directory with --verify, then compares hashes against live files
// that have not changed since the snapshot.
func Drill(ctx context.Context, a *app.App, source string) (*state.Check, *DrillReport, error) {
	lock, err := a.TryLock("restore drill")
	if err != nil {
		return nil, nil, err
	}
	defer lock.Unlock()
	c := &state.Check{Kind: state.KindDrill, StartedAt: time.Now()}
	rep := runDrill(ctx, a)
	c.FinishedAt = time.Now()
	c.OK = rep.Err == nil && len(rep.Mismatched) == 0 && rep.Files > 0
	c.Detail = fmt.Sprintf("snapshot=%s files=%d bytes=%d compared=%d mismatched=%d", rep.Snapshot, rep.Files, rep.Bytes, rep.Compared, len(rep.Mismatched))
	if rep.Err != nil {
		c.Detail += " err=" + rep.Err.Error()
	}
	if err := a.DB.InsertCheck(c); err != nil {
		a.Log.Warn("record drill", "err", err)
	}
	a.Audit(source, "drill", c.Detail, okStr(c.OK))

	host := notify.E(a.Cfg.Machine.ID)
	var b strings.Builder
	if c.OK {
		fmt.Fprintf(&b, "🧪 <b>%s</b> — restore drill PASSED\n", host)
	} else {
		fmt.Fprintf(&b, "🧪⚠️ <b>%s</b> — restore drill FAILED\n", host)
	}
	fmt.Fprintf(&b, "Snapshot <code>%s</code> · %d files · %s restored and verified in %s\n", notify.E(rep.Snapshot), rep.Files, notify.Bytes(rep.Bytes), notify.Dur(c.FinishedAt.Sub(c.StartedAt)))
	fmt.Fprintf(&b, "%d byte-identical to live copies · %d changed since snapshot (skipped)\n", rep.Compared, rep.Skipped)
	for i, m := range rep.Mismatched {
		if i == 5 {
			fmt.Fprintf(&b, "…and %d more\n", len(rep.Mismatched)-5)
			break
		}
		fmt.Fprintf(&b, "❌ mismatch: <code>%s</code>\n", notify.E(m))
	}
	if rep.Err != nil {
		fmt.Fprintf(&b, "<pre>%s</pre>", notify.E(engine.Tail(rep.Err.Error(), 1200)))
	}
	lvl := notify.LevelNotice
	if !c.OK {
		lvl = notify.LevelCritical
	}
	_ = a.Notify.Send(ctx, lvl, strings.TrimSpace(b.String()))
	return c, rep, nil
}

const drillPrefix = "drill-"

// RemoveLeftovers deletes files that a drill had restored when a crash or power
// cut ended it. The caller holds the operation lock.
func RemoveLeftovers(a *app.App) {
	entries, _ := os.ReadDir(a.Cfg.TmpDir())
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), drillPrefix) {
			_ = os.RemoveAll(filepath.Join(a.Cfg.TmpDir(), e.Name()))
		}
	}
}

func runDrill(ctx context.Context, a *app.App) *DrillReport {
	rep := &DrillReport{}
	snaps, err := a.Engine.Snapshots(ctx, false)
	if err != nil {
		rep.Err = err
		return rep
	}
	if len(snaps) == 0 {
		rep.Err = fmt.Errorf("no snapshots to drill")
		return rep
	}
	snap := snaps[len(snaps)-1]
	rep.Snapshot = snap.Short()

	lctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()
	s := NewSampler(a.Cfg.Verify.DrillFiles, a.Cfg.Verify.DrillMaxMiB<<20, a.Cfg.Path)
	if err := a.Engine.LsEach(lctx, snap.ID, false, s.Add); err != nil {
		rep.Err = err
		return rep
	}
	sample := s.Sample()
	if len(sample) == 0 {
		rep.Err = fmt.Errorf("snapshot %s has no regular files to drill", rep.Snapshot)
		return rep
	}

	target, err := os.MkdirTemp(a.Cfg.TmpDir(), drillPrefix)
	if err != nil {
		rep.Err = err
		return rep
	}
	defer os.RemoveAll(target)

	includes := make([]string, len(sample))
	for i, n := range sample {
		includes[i] = n.Path
	}
	rctx, rcancel := context.WithTimeout(ctx, 6*time.Hour)
	defer rcancel()
	if _, err := a.Engine.Restore(rctx, engine.RestoreOptions{Snapshot: snap.ID, Target: target, Includes: includes, Verify: true}); err != nil {
		rep.Err = err
		return rep
	}

	for _, n := range sample {
		restored := filepath.Join(target, n.Path)
		fi, err := os.Lstat(restored)
		if err != nil {
			rep.Mismatched = append(rep.Mismatched, n.Path+" (missing after restore)")
			continue
		}
		if fi.Size() != n.Size {
			rep.Mismatched = append(rep.Mismatched, fmt.Sprintf("%s (size %d, expected %d)", n.Path, fi.Size(), n.Size))
			continue
		}
		rep.Files++
		rep.Bytes += n.Size
		live, err := os.Lstat(n.Path)
		if err != nil || !live.Mode().IsRegular() || live.Size() != n.Size || !live.ModTime().Equal(n.Mtime) {
			rep.Skipped++
			continue
		}
		h1, err1 := hashFile(restored)
		h2, err2 := hashFile(n.Path)
		if err1 != nil || err2 != nil {
			rep.Skipped++
			continue
		}
		if h1 != h2 {
			// re-check: the live file may have been rewritten in place with
			// identical size/mtime precision loss; only flag if still unchanged
			if live2, err := os.Lstat(n.Path); err == nil && live2.ModTime().Equal(live.ModTime()) {
				rep.Mismatched = append(rep.Mismatched, n.Path)
				continue
			}
			rep.Skipped++
			continue
		}
		rep.Compared++
	}
	return rep
}

// Sampler picks up to n uniformly random regular files (reservoir sampling,
// O(n) memory) no larger than maxBytes, always keeping the Sentinel config.
type Sampler struct {
	n        int
	maxBytes int64
	pinned   string
	seen     int
	pin      *engine.Node
	res      []engine.Node
}

// NewSampler creates a Sampler.
func NewSampler(n int, maxBytes int64, pinned string) *Sampler {
	return &Sampler{n: n, maxBytes: maxBytes, pinned: pinned}
}

// Add offers one node.
func (s *Sampler) Add(nd engine.Node) {
	if nd.Type != "file" || nd.Size > s.maxBytes || nd.Size == 0 {
		return
	}
	if nd.Path == s.pinned {
		c := nd
		s.pin = &c
		return
	}
	s.seen++
	if len(s.res) < s.n {
		s.res = append(s.res, nd)
	} else if j := rand.IntN(s.seen); j < s.n {
		s.res[j] = nd
	}
}

// Sample returns the chosen nodes.
func (s *Sampler) Sample() []engine.Node {
	out := append([]engine.Node{}, s.res...)
	if s.pin != nil {
		if len(out) >= s.n && len(out) > 0 {
			out[len(out)-1] = *s.pin
		} else {
			out = append(out, *s.pin)
		}
	}
	return out
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func okStr(ok bool) string {
	if ok {
		return "ok"
	}
	return "failed"
}
