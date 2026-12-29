package restore

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"

	"github.com/sentinel-backup/sentinel/agent/internal/app"
	"github.com/sentinel-backup/sentinel/agent/internal/engine"
	"github.com/sentinel-backup/sentinel/agent/internal/notify"
)

// Wizard runs the interactive restore flow: pick snapshot → browse → pick
// path → pick destination → confirm.
func Wizard(ctx context.Context, a *app.App, in io.Reader, out io.Writer) error {
	r := bufio.NewReader(in)
	ask := func(prompt string) (string, error) {
		fmt.Fprint(out, prompt)
		s, err := r.ReadString('\n')
		if err != nil && s == "" {
			return "", err
		}
		return strings.TrimSpace(s), nil
	}

	fmt.Fprintln(out, "Loading restore points…")
	snaps, err := a.Engine.Snapshots(ctx, false)
	if err != nil {
		return err
	}
	if len(snaps) == 0 {
		return fmt.Errorf("no snapshots found for host %s", a.Cfg.Machine.ID)
	}
	// newest first, show up to 30
	shown := snaps
	if len(shown) > 30 {
		shown = shown[len(shown)-30:]
	}
	fmt.Fprintln(out, "\nRestore points (newest first):")
	for i := len(shown) - 1; i >= 0; i-- {
		s := shown[i]
		fmt.Fprintf(out, "  %2d) %s  %s  %s\n", len(shown)-i, s.Short(), s.Time.Local().Format("2006-01-02 15:04"), snapSize(s))
	}
	var snap engine.Snapshot
	for {
		ans, err := ask("\nPick a restore point [1]: ")
		if err != nil {
			return err
		}
		if ans == "" {
			ans = "1"
		}
		if n, err := strconv.Atoi(ans); err == nil && n >= 1 && n <= len(shown) {
			snap = shown[len(shown)-n]
			break
		}
		found := false
		for _, s := range snaps {
			if strings.HasPrefix(s.ID, ans) {
				snap, found = s, true
				break
			}
		}
		if found {
			break
		}
		fmt.Fprintln(out, "  not a valid choice")
	}

	// browse
	cwd := "/"
	var chosen string
	fmt.Fprintln(out, "\nBrowse the snapshot. Type a name to enter a folder, '..' to go up,")
	fmt.Fprintln(out, "'.' to restore the current folder, '!name' to restore a file, or an absolute path.")
	for chosen == "" {
		children, err := List(ctx, a.Engine, snap.ID, cwd)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "\n%s @ %s\n", cwd, snap.Short())
		for i, c := range children {
			if i == 60 {
				fmt.Fprintf(out, "  … %d more\n", len(children)-60)
				break
			}
			suffix := ""
			if c.Type == "dir" {
				suffix = "/"
			}
			fmt.Fprintf(out, "  %-40s %s\n", c.Name+suffix, sizeOf(c))
		}
		ans, err := ask("> ")
		if err != nil {
			return err
		}
		switch {
		case ans == "":
		case ans == ".":
			chosen = cwd
		case ans == "..":
			cwd = path.Dir(cwd)
		case strings.HasPrefix(ans, "/"):
			if _, err := Stat(ctx, a.Engine, snap.ID, path.Clean(ans)); err != nil {
				fmt.Fprintln(out, "  ", err)
				continue
			}
			chosen = path.Clean(ans)
		case strings.HasPrefix(ans, "!"):
			chosen = path.Join(cwd, ans[1:])
		default:
			target := path.Join(cwd, ans)
			var node *engine.Node
			for i := range children {
				if children[i].Path == target {
					node = &children[i]
				}
			}
			if node == nil {
				fmt.Fprintln(out, "  no such entry")
			} else if node.Type == "dir" {
				cwd = target
			} else {
				chosen = target
			}
		}
	}

	defaultTo := chosen
	if chosen == "/" {
		defaultTo = "/"
	}
	to, err := ask(fmt.Sprintf("\nRestore %s to [%s] (or type a safe target like /tmp/restore): ", chosen, defaultTo))
	if err != nil {
		return err
	}
	if to == "" {
		to = defaultTo
	}
	verb := "OVERWRITE existing files at"
	if to != chosen {
		verb = "restore into"
	}
	ok, err := ask(fmt.Sprintf("\nAbout to %s %s from snapshot %s (%s).\nType 'yes' to continue: ", verb, to, snap.Short(), snap.Time.Local().Format("2006-01-02 15:04")))
	if err != nil {
		return err
	}
	if ok != "yes" {
		fmt.Fprintln(out, "Aborted.")
		return nil
	}
	p := chosen
	if p == "/" {
		p = ""
	}
	fmt.Fprintln(out, "Restoring…")
	res, err := Run(ctx, a, Request{Snapshot: snap.ID, Path: p, To: to, Verify: true, Source: "cli"})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "✔ Restored %d files (%s) to %s in %s\n", res.Files, notify.Bytes(res.Bytes), res.To, notify.Dur(res.Duration))
	return nil
}

func snapSize(s engine.Snapshot) string {
	if s.Summary == nil {
		return ""
	}
	return fmt.Sprintf("%d files, %s, +%s", s.Summary.TotalFilesProcessed, notify.Bytes(s.Summary.TotalBytesProcessed), notify.Bytes(s.Summary.DataAdded))
}

func sizeOf(n engine.Node) string {
	if n.Type == "dir" {
		return ""
	}
	return notify.Bytes(n.Size)
}
