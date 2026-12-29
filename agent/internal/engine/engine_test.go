package engine

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const backupOutput = `{"message_type":"status","percent_done":0.5,"total_files":10,"files_done":5,"total_bytes":1000,"bytes_done":500}
{"message_type":"error","error":{"message":"permission denied"},"during":"archival","item":"/root/locked"}
{"message_type":"summary","files_new":3,"files_changed":2,"files_unmodified":100,"dirs_new":0,"dirs_changed":1,"data_added":4096,"data_added_packed":2048,"total_files_processed":105,"total_bytes_processed":999999,"total_duration":1.5,"snapshot_id":"a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6abcd"}
`

func TestParseBackupStream(t *testing.T) {
	var progress int
	s, err := ParseBackupStream(strings.NewReader(backupOutput), func(Status) { progress++ })
	if err != nil {
		t.Fatal(err)
	}
	if progress != 1 || s.FilesNew != 3 || s.DataAddedPacked != 2048 || !s.Changed() || len(s.Warnings) != 1 {
		t.Fatalf("bad summary %+v progress=%d", s, progress)
	}
	if !strings.Contains(s.Warnings[0], "/root/locked") {
		t.Fatalf("warning = %q", s.Warnings[0])
	}
}

func TestParseBackupNoChange(t *testing.T) {
	s, err := ParseBackupStream(strings.NewReader(`{"message_type":"summary","files_new":0,"files_changed":0,"files_unmodified":100,"data_added":0,"total_files_processed":100}`), nil)
	if err != nil || s.Changed() || s.SnapshotID != "" {
		t.Fatalf("got %+v %v", s, err)
	}
}

func TestParseLs(t *testing.T) {
	in := `{"time":"2026-11-19T10:00:00Z","tree":"x","paths":["/"],"hostname":"h","id":"abc","short_id":"abc","struct_type":"snapshot","message_type":"snapshot"}
{"name":"etc","type":"dir","path":"/etc","struct_type":"node","message_type":"node"}
{"name":"hostname","type":"file","path":"/etc/hostname","size":7,"mtime":"2026-11-19T09:00:00Z","struct_type":"node"}
not json
`
	var nodes []Node
	if err := ParseLs(strings.NewReader(in), func(n Node) { nodes = append(nodes, n) }); err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 || nodes[1].Path != "/etc/hostname" || nodes[1].Size != 7 {
		t.Fatalf("nodes = %+v", nodes)
	}
}

func TestParseVersion(t *testing.T) {
	if v := ParseVersion("restic 0.19.1 compiled with go1.25.4 on linux/amd64\n", "restic"); v != "0.19.1" {
		t.Fatal(v)
	}
	if v := ParseVersion("rclone v1.76.0\n- os/version: x\n", "rclone"); v != "1.76.0" {
		t.Fatal(v)
	}
}

func TestAuthorizeRoundTrip(t *testing.T) {
	arg := AuthorizeArgs("id.apps.googleusercontent.com", "sec", "")
	raw, err := base64.RawStdEncoding.DecodeString(arg)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]string
	json.Unmarshal(raw, &m)
	if m["scope"] != "drive.file" || m["client_id"] == "" {
		t.Fatalf("args = %v", m)
	}
	tok := `{"access_token":"a","token_type":"Bearer","refresh_token":"r","expiry":"2026-01-01T00:00:00Z"}`
	if got, err := ParseAuthorizeResult(tok); err != nil || got != tok {
		t.Fatalf("raw json: %q %v", got, err)
	}
	blob, _ := json.Marshal(map[string]string{"token": tok})
	enc := base64.RawStdEncoding.EncodeToString(blob)
	pasted := "Paste the following into your remote machine --->\n" + enc[:20] + "\n" + enc[20:] + "\n<---End paste"
	if got, err := ParseAuthorizeResult(pasted); err != nil || got != tok {
		t.Fatalf("new format: %q %v", got, err)
	}
	if _, err := ParseAuthorizeResult("garbage!!"); err == nil {
		t.Fatal("garbage accepted")
	}
}

// TestEnvIsolation ensures ambient RESTIC_* variables can never redirect
// Sentinel to another repository or password.
func TestEnvIsolation(t *testing.T) {
	t.Setenv("RESTIC_REPOSITORY", "/evil")
	t.Setenv("RESTIC_PASSWORD", "evil")
	e := New(Options{Restic: "/bin/true", Repository: "rclone:gdrive:x", PasswordFile: "/etc/sentinel/repo.pass", Rclone: "/usr/local/lib/sentinel/rclone"})
	cmd := e.Command(context.Background(), "snapshots")
	env := strings.Join(cmd.Env, "\n")
	if strings.Contains(env, "/evil") || strings.Contains(env, "RESTIC_PASSWORD=evil") {
		t.Fatal("ambient restic env leaked")
	}
	if !strings.Contains(env, "RESTIC_REPOSITORY=rclone:gdrive:x") || !strings.Contains(strings.Join(cmd.Args, " "), "rclone.program=/usr/local/lib/sentinel/rclone") {
		t.Fatalf("env/args wrong: %v %v", cmd.Env, cmd.Args)
	}
}

func TestTuningReachesRestic(t *testing.T) {
	t.Setenv("GOGC", "")
	tmp := filepath.Join(t.TempDir(), "state", "tmp") // `sentinel init` runs before the state dir exists
	small := Tuning{PackSizeMiB: 16, Connections: 2, GOGC: 20}
	for _, tc := range []struct {
		repo  string
		extra []string
		want  string // "" = no connections option
	}{
		{"rclone:gdrive:backups/pi", nil, "-o rclone.connections=2"},
		{"sftp:nas:/backups", nil, "-o sftp.connections=2"},
		{"/srv/backups", nil, "-o local.connections=2"},
		{"/srv/odd:name", nil, "-o local.connections=2"},
		{"rclone:gdrive:x", []string{"-o", "rclone.connections=9"}, ""},
	} {
		e := New(Options{Restic: "/bin/true", Repository: tc.repo, ExtraArgs: tc.extra, TmpDir: tmp, Tuning: small})
		cmd := e.Command(context.Background(), "snapshots")
		args, env := strings.Join(cmd.Args, " "), "\n"+strings.Join(cmd.Env, "\n")+"\n"
		if tc.want == "" && strings.Count(args, ".connections=") != 1 || !strings.Contains(args, tc.want) {
			t.Errorf("%s %v: %s", tc.repo, tc.extra, args)
		}
		if !strings.Contains(env, "\nGOGC=20\n") || !strings.Contains(env, "\nTMPDIR="+tmp+"\n") {
			t.Errorf("%s: GOGC or TMPDIR missing", tc.repo)
		}
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Error("TMPDIR must exist, or restic can't start")
	}
	t.Setenv("GOGC", "50")
	env := strings.Join(New(Options{Tuning: small}).Command(context.Background(), "x").Env, "\n")
	if strings.Contains(env, "GOGC=20") {
		t.Error("the owner's own GOGC must win")
	}
}

// TestIntegration runs real restic against a local repository. It is skipped
// unless restic is available (SENTINEL_TEST_RESTIC or PATH).
func TestIntegration(t *testing.T) {
	restic := os.Getenv("SENTINEL_TEST_RESTIC")
	if restic == "" {
		var err error
		if restic, err = exec.LookPath("restic"); err != nil {
			t.Skip("restic not available")
		}
	}
	// keep the repo outside the source tree's parent: restic records parent
	// directories, and writing the repo next to src would change them.
	dir := t.TempDir()
	src := filepath.Join(t.TempDir(), "src")
	os.MkdirAll(filepath.Join(src, "app"), 0o755)
	os.WriteFile(filepath.Join(src, "app", ".env"), []byte("SECRET=1\n"), 0o600)
	os.WriteFile(filepath.Join(src, "app", "data.txt"), []byte("hello"), 0o644)
	e := New(Options{Restic: restic, Repository: filepath.Join(dir, "repo"), Password: "integration-pass", CacheDir: filepath.Join(dir, "cache"), Host: "itest",
		TmpDir: filepath.Join(dir, "tmp"), Tuning: TuningFor(512 << 20)}) // a Pi Zero's settings
	ctx := context.Background()
	if err := e.Init(ctx); err != nil {
		t.Fatal(err)
	}
	s1, err := e.Backup(ctx, BackupOptions{Paths: []string{src}, Tags: []string{"sentinel"}})
	if err != nil {
		t.Fatal(err)
	}
	if !s1.Changed() || s1.SnapshotID == "" {
		t.Fatalf("first backup: %+v", s1)
	}
	s2, err := e.Backup(ctx, BackupOptions{Paths: []string{src}})
	if err != nil {
		t.Fatal(err)
	}
	if s2.Changed() {
		t.Fatalf("unchanged files reported as changed: %+v", s2)
	}
	snaps, err := e.Snapshots(ctx, false)
	if err != nil || len(snaps) < 1 {
		t.Fatalf("snapshots: %v %v", snaps, err)
	}
	nodes, err := e.Ls(ctx, "latest", false, filepath.Join(src, "app", ".env"))
	if err != nil || len(nodes) != 1 || nodes[0].Type != "file" {
		t.Fatalf("ls: %+v %v", nodes, err)
	}
	out := filepath.Join(dir, "out")
	rs, err := e.Restore(ctx, RestoreOptions{Snapshot: "latest:" + src + "/app", Target: out, Includes: []string{"/.env"}, Verify: true})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(out, ".env"))
	if string(b) != "SECRET=1\n" || rs.FilesRestored != 1 {
		t.Fatalf("restored %q, summary %+v", b, rs)
	}
	// retention drops the old snapshot, and pruning then frees its data
	big := make([]byte, 3<<20)
	_, _ = rand.Read(big)
	os.WriteFile(filepath.Join(src, "app", "data.txt"), big, 0o644)
	if _, err := e.Backup(ctx, BackupOptions{Paths: []string{src}}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(src, "app", "data.txt"), []byte("small again"), 0o644)
	if _, err := e.Backup(ctx, BackupOptions{Paths: []string{src}}); err != nil {
		t.Fatal(err)
	}
	if err := e.Forget(ctx, Retention{Daily: 7}); err != nil {
		t.Fatal(err)
	}
	if size := dirSize(t, filepath.Join(dir, "repo", "data")); size < 3<<20 {
		t.Fatalf("forget alone must not prune: %d bytes left", size)
	}
	if err := e.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	if size := dirSize(t, filepath.Join(dir, "repo", "data")); size > 1<<20 {
		t.Fatalf("prune left %d bytes", size)
	}
	st, err := e.Stats(ctx)
	if err != nil || st.TotalSize == 0 {
		t.Fatalf("stats %+v %v", st, err)
	}
	if out, err := e.Check(ctx, "10%"); err != nil {
		t.Fatalf("check: %v %s", err, out)
	}
	wrong := New(Options{Restic: restic, Repository: filepath.Join(dir, "repo"), Password: "nope", CacheDir: filepath.Join(dir, "cache")})
	if err := wrong.CatConfig(ctx); !IsExit(err, ExitWrongPass) {
		t.Fatalf("wrong password: want exit %d, got %v", ExitWrongPass, err)
	}
	fmt.Println("integration: restic", s1.SnapshotID[:8], "ok")
}

func dirSize(t *testing.T, dir string) (total int64) {
	t.Helper()
	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		if err == nil {
			total += fi.Size()
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return total
}
