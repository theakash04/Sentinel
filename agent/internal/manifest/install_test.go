package manifest

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// "#!/bin/sh\necho "restic 0.0.1"\n" compressed with bzip2 (the standard
// library can only decompress it).
const resticBz2 = "QlpoOTFBWSZTWUb7OPsAAAPZgAAQeAHgABphnAAgADFMmJkGRhEA9JiNMl2dgoClt8KTO5+jkyIlEP4u5IpwoSCN9nH2"

func hash(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func rcloneZip(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		"rclone-v0/rclone.1": "a man page, not the binary",
		"rclone-v0/rclone":   "#!/bin/sh\necho rclone\n",
	} {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		f.Write([]byte(body))
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// fixture serves both archives over TLS and returns a manifest that pins them.
func fixture(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body []byte)) Manifest {
	t.Helper()
	bz, err := base64.StdEncoding.DecodeString(resticBz2)
	if err != nil {
		t.Fatal(err)
	}
	zb := rcloneZip(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := bz
		if strings.Contains(r.URL.Path, "rclone") {
			body = zb
		}
		if handler != nil {
			handler(w, r, body)
			return
		}
		w.Write(body)
	}))
	oldClient, oldDelay := httpClient, retryDelay
	c := srv.Client()
	c.CheckRedirect = oldClient.CheckRedirect
	httpClient, retryDelay = c, time.Millisecond
	t.Cleanup(func() { srv.Close(); httpClient, retryDelay = oldClient, oldDelay })
	return Manifest{
		Restic: Binary{Version: "0.0.1", URL: srv.URL + "/restic_{version}_{arch}.bz2", SHA256: map[string]string{"arm": hash(bz)}},
		Rclone: Binary{Version: "0.0.2", URL: srv.URL + "/rclone-{version}-{arch}.zip", Arch: map[string]string{"arm": "arm-v6"}, SHA256: map[string]string{"arm": hash(zb)}},
	}
}

func quiet(string) {}

func TestInstall(t *testing.T) {
	var paths []string
	m := fixture(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		paths = append(paths, r.URL.Path)
		w.Write(body)
	})
	dir := filepath.Join(t.TempDir(), "lib")
	if err := m.Install(context.Background(), dir, "arm", quiet); err != nil {
		t.Fatal(err)
	}
	// upstream's own architecture name is used per tool
	if got := strings.Join(paths, " "); got != "/restic_0.0.1_arm.bz2 /rclone-0.0.2-arm-v6.zip" {
		t.Errorf("downloaded %s", got)
	}
	sums, err := os.ReadFile(filepath.Join(dir, SumsFile))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"restic": "restic 0.0.1", "rclone": "echo rclone"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), want) {
			t.Errorf("%s = %q", name, b)
		}
		if fi, _ := os.Stat(filepath.Join(dir, name)); fi.Mode().Perm() != 0o755 {
			t.Errorf("%s mode %v", name, fi.Mode())
		}
		if !strings.Contains(string(sums), hash(b)+"  "+name+"\n") {
			t.Errorf("%s missing from %s:\n%s", name, SumsFile, sums)
		}
	}
	left, _ := filepath.Glob(filepath.Join(dir, ".install-*"))
	if len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}

// A tampered archive must not touch a working install, not even partly.
func TestInstallRejectsTampering(t *testing.T) {
	requests := 0
	m := fixture(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if strings.Contains(r.URL.Path, "rclone") {
			requests++
			body = append([]byte("x"), body...)
		}
		w.Write(body)
	})
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "restic"), []byte("working"), 0o755)
	err := m.Install(context.Background(), dir, "arm", quiet)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("err = %v", err)
	}
	if requests != 1 {
		t.Errorf("a wrong checksum was downloaded %d times; it cannot fix itself", requests)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "restic")); string(b) != "working" {
		t.Error("the existing restic was replaced although rclone failed verification")
	}
	if _, err := os.Stat(filepath.Join(dir, "rclone")); err == nil {
		t.Error("an unverified rclone was installed")
	}
}

func TestInstallRetriesFlakyServer(t *testing.T) {
	var n atomic.Int32
	m := fixture(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if n.Add(1) <= 2 {
			http.Error(w, "busy", http.StatusBadGateway)
			return
		}
		w.Write(body)
	})
	if err := m.Install(context.Background(), t.TempDir(), "arm", quiet); err != nil {
		t.Fatal(err)
	}
}

func TestInstallRefusesPlainHTTPRedirect(t *testing.T) {
	m := fixture(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		http.Redirect(w, r, "http://127.0.0.1:1/evil", http.StatusFound)
	})
	err := m.Install(context.Background(), t.TempDir(), "arm", quiet)
	if err == nil || !strings.Contains(err.Error(), "away from HTTPS") {
		t.Fatalf("err = %v", err)
	}
}

func TestInstallUnknownArch(t *testing.T) {
	err := fixture(t, nil).Install(context.Background(), t.TempDir(), "mips", quiet)
	if err == nil || !strings.Contains(err.Error(), "have arm") {
		t.Fatalf("err = %v", err)
	}
}

// Every architecture we release for must have both engines pinned.
func TestEmbeddedManifest(t *testing.T) {
	m := Get()
	if got := strings.Join(m.Arches(), " "); got != "amd64 arm arm64" {
		t.Errorf("pinned for %s", got)
	}
	for _, b := range []Binary{m.Restic, m.Rclone} {
		for arch, sum := range b.SHA256 {
			if len(sum) != 64 || !strings.HasPrefix(b.ArchiveURL(arch), "https://") || strings.Contains(b.ArchiveURL(arch), "{") {
				t.Errorf("%s: %s %s", arch, b.ArchiveURL(arch), sum)
			}
		}
	}
	if u := m.Rclone.ArchiveURL("arm"); !strings.HasSuffix(u, "-linux-arm-v6.zip") {
		t.Errorf("rclone arm URL %s", u)
	}
}
