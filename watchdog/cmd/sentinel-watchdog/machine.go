package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/sentinel-backup/sentinel/internal/hb"
	"github.com/sentinel-backup/sentinel/watchdog/internal/config"
	"github.com/sentinel-backup/sentinel/watchdog/internal/core"
	"github.com/sentinel-backup/sentinel/watchdog/internal/store"
)

func cmdMachine(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: sentinel-watchdog machine add <id> | list | remove <id> | token <id>")
	}
	switch args[0] {
	case "add":
		return machineAdd(args[1:])
	case "list", "ls":
		return machineList(ctx)
	case "remove", "rm", "delete":
		return machineRemove(args[1:])
	case "token":
		return machineToken(args[1:])
	}
	return fmt.Errorf("unknown machine command %q (add, list, remove, token)", args[0])
}

// parseInterval accepts "4h", "90m", "1d" or plain seconds.
func parseInterval(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n, nil
	}
	if d, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseFloat(d, 64)
		if err != nil {
			return 0, err
		}
		return int64(n * 86400), nil
	}
	d, err := time.ParseDuration(s)
	return int64(d.Seconds()), err
}

func loadForEdit() (*config.Config, error) {
	if err := requireRoot(); err != nil {
		return nil, err
	}
	c, err := config.ReadFile(configPath)
	if errors.Is(err, os.ErrNotExist) {
		if configPath != config.DefaultPath {
			return config.New(), nil // a container configured by environment variables
		}
		return nil, fmt.Errorf("%s not found — run `sudo sentinel-watchdog setup` first", configPath)
	}
	return c, err
}

// splitArgs separates flags from positional args so `add web-1 --interval 2h`
// and `add --interval 2h web-1` both work.
func splitArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) > 0 {
			pos = append(pos, args[0])
			args = args[1:]
		}
	}
	return pos, nil
}

func machineAdd(args []string) error {
	fs := flag.NewFlagSet("machine add", flag.ContinueOnError)
	interval := fs.String("interval", "4h", "how often the agent backs up (4h, 90m, 1d); the agent's own value wins once it reports")
	secret := fs.String("secret", "", "use this secret (when the agent generated it); default: generate one")
	urlFlag := fs.String("url", "", "public URL agents use to reach this watchdog (saved as public_url)")
	pos, err := splitArgs(fs, args)
	if err != nil {
		return err
	}
	c, err := loadForEdit()
	if err != nil {
		return err
	}
	id := ""
	if len(pos) > 0 {
		id = pos[0]
	} else {
		id = prompt("Machine ID (the agent's [machine] id, e.g. hetzner-01)", "")
	}
	if !hb.ValidMachineID(id) {
		return fmt.Errorf("machine id %q invalid: letters, digits, '.', '_' and '-' only", id)
	}
	if c.Machine(id) != nil {
		return fmt.Errorf("%s is already registered (print its token with: sentinel-watchdog machine token %s)", id, id)
	}
	iv, err := parseInterval(*interval)
	if err != nil || iv < 900 {
		return fmt.Errorf("--interval %q: must be at least 15m", *interval)
	}
	sec := strings.TrimSpace(*secret)
	if sec == "" {
		sec = randomString(40)
	} else if len(sec) < hb.MinSecretLen {
		return fmt.Errorf("--secret must be at least %d characters", hb.MinSecretLen)
	}
	if *urlFlag != "" {
		c.PublicURL = strings.TrimRight(*urlFlag, "/")
	}
	c.Machines = append(c.Machines, core.MachineConfig{ID: id, Secret: sec, IntervalS: iv})
	if err := saveAndReload(c); err != nil {
		return err
	}
	fmt.Printf("✔ %s registered (expects a heartbeat every %s).\n", id, humanS(iv))
	if *secret != "" {
		fmt.Println("  Using the secret the agent generated; nothing to do on the server.")
		return nil
	}
	return printToken(c, id)
}

func printToken(c *config.Config, id string) error {
	m := c.Machine(id)
	if m == nil {
		return fmt.Errorf("%s is not registered", id)
	}
	url := cmp.Or(strings.TrimSpace(os.Getenv("PUBLIC_URL")), c.PublicURL)
	if url == "" {
		c.PublicURL = strings.TrimRight(prompt("Public URL of this watchdog (e.g. https://watchdog.example.com)", ""), "/")
		if c.PublicURL == "" {
			return errors.New("public URL needed to build the token (set public_url in the config, or pass --url)")
		}
		url = c.PublicURL
		if err := c.Write(configPath); err != nil {
			return err
		}
	}
	tok, err := hb.EncodeToken(hb.Registration{URL: url, MachineID: m.ID, Secret: m.Secret, IntervalS: m.IntervalS})
	if err != nil {
		return err
	}
	fmt.Printf(`
On %s, run:

    sudo sentinel watchdog connect %s

(or paste the token when `+"`sudo sentinel init`"+` asks for the watchdog)
The token contains the machine's secret: treat it like a password.
`, m.ID, tok)
	return nil
}

func machineToken(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: sentinel-watchdog machine token <id>")
	}
	c, err := loadForEdit()
	if err != nil {
		return err
	}
	return printToken(c, args[0])
}

func machineRemove(args []string) error {
	fs := flag.NewFlagSet("machine remove", flag.ContinueOnError)
	yes := fs.Bool("yes", false, "don't ask")
	pos, err := splitArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: sentinel-watchdog machine remove <id> [--yes]")
	}
	c, err := loadForEdit()
	if err != nil {
		return err
	}
	id := pos[0]
	if c.Machine(id) == nil {
		if eff, err := config.Load(configPath, configRequired); err == nil && eff.Machine(id) != nil {
			return fmt.Errorf("%s is registered by an environment variable (MACHINES or MACHINE_…): remove it there", id)
		}
		return fmt.Errorf("%s is not registered", id)
	}
	if !*yes && !confirm(fmt.Sprintf("Stop watching %s? Its heartbeats will be rejected from now on.", id), false) {
		return errors.New("cancelled")
	}
	kept := c.Machines[:0]
	for _, m := range c.Machines {
		if m.ID != id {
			kept = append(kept, m)
		}
	}
	c.Machines = kept
	if err := saveAndReload(c); err != nil {
		return err
	}
	fmt.Printf("✔ %s removed.\n", id)
	return nil
}

func machineList(ctx context.Context) error {
	if err := requireRoot(); err != nil {
		return err
	}
	cfg, err := config.Load(configPath, configRequired)
	if err != nil {
		return err
	}
	if len(cfg.Machines) == 0 {
		fmt.Println("No machines registered. Add one with: sudo sentinel-watchdog machine add <id>")
		return nil
	}
	st, err := store.Open(cfg.StateURL)
	if err != nil {
		return err
	}
	data, _, err := st.Load(ctx)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	state, _ := core.LoadState(data, cfg.Rules(), now)
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tSTATE\tLAST SEEN\tINTERVAL")
	for _, m := range cfg.Machines {
		st := core.Status(m, state.Machines[m.ID], now)
		seen := "never"
		if st.LastSeen > 0 {
			seen = humanS(now-st.LastSeen) + " ago"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", m.ID, st.State, seen, humanS(core.Interval(m, state.Machines[m.ID])))
	}
	return w.Flush()
}

// saveAndReload validates, writes the config and restarts a running service. A
// watchdog that isn't run by systemd notices the change by itself.
func saveAndReload(c *config.Config) error {
	if err := c.Write(configPath + ".check"); err != nil {
		return err
	}
	_, verr := config.Load(configPath+".check", true)
	os.Remove(configPath + ".check")
	if verr != nil {
		return fmt.Errorf("refusing to save an invalid config: %w", verr)
	}
	if err := c.Write(configPath); err != nil {
		return err
	}
	if configPath == config.DefaultPath && serviceActive() {
		if out, err := exec.Command("systemctl", "restart", serviceName).CombinedOutput(); err != nil {
			return fmt.Errorf("config saved, but restarting the service failed: %v: %s", err, strings.TrimSpace(string(out)))
		}
		fmt.Println("✔ watchdog restarted with the new config")
	} else if configPath == config.DefaultPath {
		fmt.Println("  (service not running; start it with: systemctl enable --now " + serviceName + ")")
	}
	return nil
}

func humanS(s int64) string {
	d := time.Duration(s) * time.Second
	switch {
	case s >= 86400 && s%86400 == 0:
		return fmt.Sprintf("%dd", s/86400)
	case s >= 3600 && s%3600 == 0:
		return fmt.Sprintf("%dh", s/3600)
	case s >= 86400:
		return fmt.Sprintf("%dd%dh", s/86400, (s%86400)/3600)
	case s >= 3600:
		return fmt.Sprintf("%dh%dm", s/3600, (s%3600)/60)
	case s >= 60:
		return fmt.Sprintf("%dm", s/60)
	}
	return d.String()
}
