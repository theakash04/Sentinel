// Package engine wraps the pinned restic and rclone binaries. Sentinel never
// reimplements chunking, encryption or transport: everything here shells out
// and parses restic's --json output.
package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Options configures an Engine.
type Options struct {
	Restic       string // path to restic binary
	Rclone       string // path to rclone binary
	RcloneConfig string
	Repository   string // e.g. rclone:gdrive:backups/host
	PasswordFile string
	Password     string // used instead of PasswordFile when set (recover/init)
	CacheDir     string
	Host         string // restic --host for backup and snapshot filtering
	ExtraArgs    []string
	// TmpDir is where restic assembles packs before uploading them. Empty means
	// the system default, which is often a RAM disk too small for that.
	TmpDir string
	Tuning Tuning
}

// Engine runs restic commands against one repository.
type Engine struct {
	o Options
	// Stderr, if set, receives a copy of restic's stderr (for interactive CLI use).
	Stderr io.Writer
}

// New creates an Engine.
func New(o Options) *Engine { return &Engine{o: o} }

// Options returns a copy of the engine options.
func (e *Engine) Options() Options { return e.o }

// Error is returned when restic exits non-zero.
type Error struct {
	Args     []string
	ExitCode int
	Stderr   string
}

func (e *Error) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if msg == "" {
		msg = "no output"
	}
	return fmt.Sprintf("restic %s: exit %d: %s", firstArg(e.Args), e.ExitCode, Tail(msg, 1500))
}

func firstArg(a []string) string {
	for _, s := range a {
		if !strings.HasPrefix(s, "-") {
			return s
		}
	}
	return ""
}

// Tail returns the last n bytes of s, prefixed with an ellipsis if truncated.
func Tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

func (e *Engine) env() []string {
	env := os.Environ()
	filtered := env[:0]
	for _, kv := range env {
		// never let ambient restic settings point us at a different repo/password
		if strings.HasPrefix(kv, "RESTIC_") {
			continue
		}
		filtered = append(filtered, kv)
	}
	env = append(filtered, "RESTIC_REPOSITORY="+e.o.Repository, "RESTIC_PROGRESS_FPS=0.2")
	if e.o.Password != "" {
		env = append(env, "RESTIC_PASSWORD="+e.o.Password)
	} else if e.o.PasswordFile != "" {
		env = append(env, "RESTIC_PASSWORD_FILE="+e.o.PasswordFile)
	}
	if e.o.RcloneConfig != "" {
		env = append(env, "RCLONE_CONFIG="+e.o.RcloneConfig)
	}
	if e.o.TmpDir != "" && os.MkdirAll(e.o.TmpDir, 0o700) == nil { // `init` runs before the state dir exists
		env = append(env, "TMPDIR="+e.o.TmpDir)
	}
	if e.o.Tuning.GOGC > 0 && os.Getenv("GOGC") == "" {
		env = append(env, "GOGC="+strconv.Itoa(e.o.Tuning.GOGC))
	}
	return env
}

func (e *Engine) baseArgs() []string {
	var a []string
	if e.o.CacheDir != "" {
		a = append(a, "--cache-dir", e.o.CacheDir)
	}
	if e.o.Rclone != "" && strings.HasPrefix(e.o.Repository, "rclone:") {
		a = append(a, "-o", "rclone.program="+e.o.Rclone)
	}
	// "rclone:…", "sftp:…" and so on name the backend whose option this is. An
	// explicit choice in extra_args wins: restic rejects the option twice.
	if n := e.o.Tuning.Connections; n > 0 && !strings.Contains(strings.Join(e.o.ExtraArgs, " "), ".connections=") {
		backend, _, ok := strings.Cut(e.o.Repository, ":")
		if !ok || strings.Contains(backend, "/") {
			backend = "local" // a plain path
		}
		a = append(a, "-o", backend+".connections="+strconv.Itoa(n))
	}
	return append(a, e.o.ExtraArgs...)
}

// Command builds an exec.Cmd for restic with Sentinel's environment.
func (e *Engine) Command(ctx context.Context, args ...string) *exec.Cmd {
	full := append(e.baseArgs(), args...)
	cmd := exec.CommandContext(ctx, e.o.Restic, full...)
	cmd.Env = e.env()
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 30 * time.Second
	return cmd
}

// run executes restic, returning stdout. Stderr is captured for errors.
func (e *Engine) run(ctx context.Context, args ...string) ([]byte, error) {
	cmd := e.Command(ctx, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = e.tee(&stderr)
	err := cmd.Run()
	if err != nil {
		return stdout.Bytes(), e.wrapErr(args, err, stderr.String())
	}
	return stdout.Bytes(), nil
}

func (e *Engine) tee(w io.Writer) io.Writer {
	if e.Stderr != nil {
		return io.MultiWriter(w, e.Stderr)
	}
	return w
}

func (e *Engine) wrapErr(args []string, err error, stderr string) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return &Error{Args: args, ExitCode: ee.ExitCode(), Stderr: stderr}
	}
	return fmt.Errorf("restic %s: %w", firstArg(args), err)
}

// Exit codes documented by restic.
const (
	ExitRepoMissing = 10
	ExitLocked      = 11
	ExitWrongPass   = 12
	ExitIncomplete  = 3 // backup: some source files could not be read
)

// IsExit reports whether err is a restic Error with the given exit code.
func IsExit(err error, code int) bool {
	var re *Error
	return errors.As(err, &re) && re.ExitCode == code
}

// Version returns restic's version string, e.g. "0.18.1".
func (e *Engine) Version(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, e.o.Restic, "version").Output()
	if err != nil {
		return "", fmt.Errorf("restic version: %w", err)
	}
	return ParseVersion(string(out), "restic"), nil
}

// RcloneVersion returns rclone's version string, e.g. "1.71.2".
func (e *Engine) RcloneVersion(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, e.o.Rclone, "version").Output()
	if err != nil {
		return "", fmt.Errorf("rclone version: %w", err)
	}
	return ParseVersion(string(out), "rclone"), nil
}

// ParseVersion extracts "X.Y.Z" from "restic 0.18.1 compiled..." or "rclone v1.71.2".
func ParseVersion(out, prog string) string {
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == prog {
			return strings.TrimPrefix(f[1], "v")
		}
	}
	return ""
}

// Init creates the repository.
func (e *Engine) Init(ctx context.Context) error {
	_, err := e.run(ctx, "init")
	return err
}

// CatConfig checks that the repository exists and the password works.
func (e *Engine) CatConfig(ctx context.Context) error {
	_, err := e.run(ctx, "cat", "config", "--no-lock")
	return err
}

// Unlock removes stale locks (locks of dead processes only).
func (e *Engine) Unlock(ctx context.Context) error {
	_, err := e.run(ctx, "unlock")
	return err
}

// BackupOptions configures a backup.
type BackupOptions struct {
	Paths         []string
	Excludes      []string
	ExcludeFile   string
	OneFileSystem bool
	Tags          []string
	// Progress, if set, is called with status updates.
	Progress func(Status)
}

// Status is a restic backup progress message.
type Status struct {
	PercentDone float64 `json:"percent_done"`
	TotalFiles  int64   `json:"total_files"`
	FilesDone   int64   `json:"files_done"`
	TotalBytes  int64   `json:"total_bytes"`
	BytesDone   int64   `json:"bytes_done"`
}

// Summary is restic backup's final JSON message.
type Summary struct {
	FilesNew            int64   `json:"files_new"`
	FilesChanged        int64   `json:"files_changed"`
	FilesUnmodified     int64   `json:"files_unmodified"`
	DirsNew             int64   `json:"dirs_new"`
	DirsChanged         int64   `json:"dirs_changed"`
	DataAdded           int64   `json:"data_added"`
	DataAddedPacked     int64   `json:"data_added_packed"`
	TotalFilesProcessed int64   `json:"total_files_processed"`
	TotalBytesProcessed int64   `json:"total_bytes_processed"`
	TotalDuration       float64 `json:"total_duration"`
	SnapshotID          string  `json:"snapshot_id"`
	// Warnings collects per-file errors restic reported (exit code 3).
	Warnings []string `json:"-"`
}

// Changed reports whether any file was added or modified. Directory metadata
// churn alone (e.g. a parent dir's mtime) doesn't count as a change for
// reporting, although restic may still have written a small snapshot.
func (s *Summary) Changed() bool {
	return s.FilesNew > 0 || s.FilesChanged > 0
}

type jsonMsg struct {
	MessageType string          `json:"message_type"`
	Error       json.RawMessage `json:"error"`
	During      string          `json:"during"`
	Item        string          `json:"item"`
}

// Backup runs restic backup and returns its summary. Exit code 3 (some files
// unreadable) still yields a snapshot; it is returned as a summary with
// Warnings and a nil error.
func (e *Engine) Backup(ctx context.Context, o BackupOptions) (*Summary, error) {
	packSize := e.o.Tuning.PackSizeMiB
	if packSize == 0 {
		packSize = MaxPackSizeMiB
	}
	args := []string{"backup", "--json", "--pack-size", strconv.Itoa(packSize), "--skip-if-unchanged"}
	if e.o.Host != "" {
		args = append(args, "--host", e.o.Host)
	}
	for _, t := range o.Tags {
		args = append(args, "--tag", t)
	}
	for _, x := range o.Excludes {
		args = append(args, "--exclude", x)
	}
	if o.ExcludeFile != "" {
		args = append(args, "--exclude-file", o.ExcludeFile)
	}
	if o.OneFileSystem {
		args = append(args, "--one-file-system")
	}
	args = append(args, "--")
	args = append(args, o.Paths...)

	cmd := e.Command(ctx, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = e.tee(&limitedBuffer{buf: &stderr, max: 256 << 10})
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start restic: %w", err)
	}
	sum, perr := ParseBackupStream(stdout, o.Progress)
	werr := cmd.Wait()
	if werr != nil {
		var ee *exec.ExitError
		if errors.As(werr, &ee) && ee.ExitCode() == ExitIncomplete && sum != nil {
			return sum, nil
		}
		return nil, e.wrapErr(args, werr, stderr.String())
	}
	if perr != nil {
		return nil, perr
	}
	if sum == nil {
		return nil, errors.New("restic backup produced no summary")
	}
	return sum, nil
}

// ParseBackupStream reads restic backup --json output.
func ParseBackupStream(r io.Reader, progress func(Status)) (*Summary, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	var sum *Summary
	var warnings []string
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var m jsonMsg
		if json.Unmarshal(line, &m) != nil {
			continue
		}
		switch m.MessageType {
		case "status":
			if progress != nil {
				var s Status
				if json.Unmarshal(line, &s) == nil {
					progress(s)
				}
			}
		case "error":
			var em struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(m.Error, &em)
			w := strings.TrimSpace(m.Item + ": " + em.Message)
			if len(warnings) < 50 {
				warnings = append(warnings, w)
			}
		case "summary":
			var s Summary
			if err := json.Unmarshal(line, &s); err != nil {
				return nil, fmt.Errorf("parse summary: %w", err)
			}
			sum = &s
		}
	}
	if sum != nil {
		sum.Warnings = warnings
	}
	if err := sc.Err(); err != nil {
		return sum, err
	}
	return sum, nil
}

// Retention is a forget policy.
type Retention struct {
	Hourly, Daily, Weekly, Monthly, Yearly int
}

// Forget applies the retention policy for this host. It only drops snapshots;
// Prune frees the space.
func (e *Engine) Forget(ctx context.Context, r Retention) error {
	args := []string{"forget", "--group-by", "host"}
	if e.o.Host != "" {
		args = append(args, "--host", e.o.Host)
	}
	add := func(flag string, n int) {
		if n > 0 {
			args = append(args, flag, strconv.Itoa(n))
		}
	}
	add("--keep-hourly", r.Hourly)
	add("--keep-daily", r.Daily)
	add("--keep-weekly", r.Weekly)
	add("--keep-monthly", r.Monthly)
	add("--keep-yearly", r.Yearly)
	// always keep the newest snapshot regardless of policy
	args = append(args, "--keep-last", "1")
	_, err := e.run(ctx, args...)
	return err
}

// Prune deletes data no snapshot needs any more, including leftovers of
// interrupted backups. It is separate from Forget because `forget --prune`
// skips pruning unless that very call removed a snapshot.
func (e *Engine) Prune(ctx context.Context) error {
	args := []string{"prune"}
	if n := e.o.Tuning.PackSizeMiB; n > 0 {
		args = append(args, "--pack-size", strconv.Itoa(n)) // repacking buffers packs too
	}
	_, err := e.run(ctx, args...)
	return err
}

// Snapshot is one restic snapshot.
type Snapshot struct {
	ID       string    `json:"id"`
	ShortID  string    `json:"short_id"`
	Time     time.Time `json:"time"`
	Hostname string    `json:"hostname"`
	Paths    []string  `json:"paths"`
	Tags     []string  `json:"tags"`
	Summary  *struct {
		DataAdded           int64 `json:"data_added"`
		TotalFilesProcessed int64 `json:"total_files_processed"`
		TotalBytesProcessed int64 `json:"total_bytes_processed"`
	} `json:"summary"`
}

// Short returns the 8-char snapshot id.
func (s *Snapshot) Short() string {
	if s.ShortID != "" {
		return s.ShortID
	}
	if len(s.ID) > 8 {
		return s.ID[:8]
	}
	return s.ID
}

// Snapshots lists snapshots for this host (all hosts if allHosts), oldest first.
func (e *Engine) Snapshots(ctx context.Context, allHosts bool) ([]Snapshot, error) {
	args := []string{"snapshots", "--json", "--no-lock"}
	if e.o.Host != "" && !allHosts {
		args = append(args, "--host", e.o.Host)
	}
	out, err := e.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	var snaps []Snapshot
	if err := json.Unmarshal(bytes.TrimSpace(out), &snaps); err != nil {
		return nil, fmt.Errorf("parse snapshots: %w", err)
	}
	return snaps, nil
}

// RepoStats is the result of restic stats --mode raw-data.
type RepoStats struct {
	TotalSize             int64 `json:"total_size"`
	TotalUncompressedSize int64 `json:"total_uncompressed_size"`
	SnapshotsCount        int   `json:"snapshots_count"`
}

// Stats returns raw repository size across all snapshots.
func (e *Engine) Stats(ctx context.Context) (*RepoStats, error) {
	out, err := e.run(ctx, "stats", "--mode", "raw-data", "--json", "--no-lock")
	if err != nil {
		return nil, err
	}
	var s RepoStats
	if err := json.Unmarshal(lastJSONLine(out), &s); err != nil {
		return nil, fmt.Errorf("parse stats: %w", err)
	}
	return &s, nil
}

func lastJSONLine(b []byte) []byte {
	lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		if l := bytes.TrimSpace(lines[i]); len(l) > 0 && (l[0] == '{' || l[0] == '[') {
			return l
		}
	}
	return b
}

// Check runs restic check, reading the given subset of pack data ("5%").
func (e *Engine) Check(ctx context.Context, subset string) (string, error) {
	args := []string{"check"}
	if subset != "" {
		args = append(args, "--read-data-subset="+subset)
	}
	out, err := e.run(ctx, args...)
	return string(out), err
}

// Node is an entry from restic ls --json.
type Node struct {
	Name  string    `json:"name"`
	Type  string    `json:"type"`
	Path  string    `json:"path"`
	Size  int64     `json:"size"`
	Mtime time.Time `json:"mtime"`
}

// Ls lists snapshot contents. If paths are given, restic limits output to
// those directories (non-recursive unless recursive is set).
func (e *Engine) Ls(ctx context.Context, snapshot string, recursive bool, paths ...string) ([]Node, error) {
	var nodes []Node
	err := e.LsEach(ctx, snapshot, recursive, func(n Node) { nodes = append(nodes, n) }, paths...)
	return nodes, err
}

// LsEach streams snapshot contents to fn without buffering the whole listing
// (a full-system snapshot can contain millions of entries).
func (e *Engine) LsEach(ctx context.Context, snapshot string, recursive bool, fn func(Node), paths ...string) error {
	args := []string{"ls", "--json", "--no-lock"}
	if e.o.Host != "" && snapshot == "latest" {
		args = append(args, "--host", e.o.Host)
	}
	if recursive && len(paths) > 0 {
		args = append(args, "--recursive")
	}
	args = append(args, snapshot)
	args = append(args, paths...)
	cmd := e.Command(ctx, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: 64 << 10}
	if err := cmd.Start(); err != nil {
		return err
	}
	perr := ParseLs(stdout, fn)
	if err := cmd.Wait(); err != nil {
		return e.wrapErr(args, err, stderr.String())
	}
	return perr
}

// ParseLs parses restic ls --json output, skipping the leading snapshot record.
func ParseLs(r io.Reader, fn func(Node)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		var probe struct {
			StructType  string `json:"struct_type"`
			MessageType string `json:"message_type"`
		}
		line := sc.Bytes()
		if json.Unmarshal(line, &probe) != nil {
			continue
		}
		if probe.StructType != "node" && probe.MessageType != "node" {
			continue
		}
		var n Node
		if json.Unmarshal(line, &n) == nil {
			fn(n)
		}
	}
	return sc.Err()
}

// RestoreOptions configures a restore.
type RestoreOptions struct {
	Snapshot  string   // id or "latest"; may use "id:subfolder" syntax
	Target    string   // directory to restore into
	Includes  []string // optional --include patterns
	Excludes  []string // optional --exclude patterns
	Verify    bool     // re-read restored files and verify content
	Overwrite string   // "always" (default), "if-changed", "if-newer", "never"
}

// RestoreSummary is restic restore's final JSON message.
type RestoreSummary struct {
	TotalFiles    int64 `json:"total_files"`
	FilesRestored int64 `json:"files_restored"`
	FilesSkipped  int64 `json:"files_skipped"`
	TotalBytes    int64 `json:"total_bytes"`
	BytesRestored int64 `json:"bytes_restored"`
	BytesSkipped  int64 `json:"bytes_skipped"`
}

// Restore runs restic restore.
func (e *Engine) Restore(ctx context.Context, o RestoreOptions) (*RestoreSummary, error) {
	args := []string{"restore", "--json", "--target", o.Target}
	if e.o.Host != "" && strings.HasPrefix(o.Snapshot, "latest") {
		args = append(args, "--host", e.o.Host)
	}
	for _, i := range o.Includes {
		args = append(args, "--include", i)
	}
	for _, x := range o.Excludes {
		args = append(args, "--exclude", x)
	}
	if o.Verify {
		args = append(args, "--verify")
	}
	if o.Overwrite != "" {
		args = append(args, "--overwrite", o.Overwrite)
	}
	args = append(args, o.Snapshot)
	out, err := e.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	var s RestoreSummary
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		var m jsonMsg
		if json.Unmarshal(sc.Bytes(), &m) == nil && m.MessageType == "summary" {
			_ = json.Unmarshal(sc.Bytes(), &s)
		}
	}
	return &s, nil
}

// MountCmd returns a command that mounts the repository at dir (FUSE). The
// caller manages the process lifetime.
func (e *Engine) MountCmd(ctx context.Context, dir string) *exec.Cmd {
	args := []string{"mount", "--no-lock", "--allow-other"}
	if e.o.Host != "" {
		args = append(args, "--host", e.o.Host)
	}
	args = append(args, dir)
	cmd := e.Command(ctx, args...)
	cmd.Stderr = e.Stderr
	return cmd
}

// limitedBuffer keeps only the last max bytes written.
type limitedBuffer struct {
	mu  sync.Mutex
	buf *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf.Write(p)
	if over := l.buf.Len() - l.max; over > 0 {
		l.buf.Next(over)
	}
	return len(p), nil
}
