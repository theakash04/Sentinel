package manifest

import (
	"archive/zip"
	"compress/bzip2"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// SumsFile lists the hashes of the installed binaries. `sentinel doctor`
// re-checks them to notice a binary that was swapped after install.
const SumsFile = "SHA256SUMS"

// maxArchive bounds a download; the real archives are 10 to 30 MB.
const maxArchive = 256 << 20

// httpClient only talks TLS, including after redirects (GitHub redirects
// release downloads). Tests replace it.
var httpClient = &http.Client{
	Timeout: 30 * time.Minute, // tens of MB over a slow home link
	Transport: func() http.RoundTripper {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		return t
	}(),
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return errors.New("refusing a redirect away from HTTPS")
		}
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return nil
	},
}

// retryDelay is the wait before the second download attempt; it doubles.
var retryDelay = 2 * time.Second

type tool struct {
	name   string
	bin    Binary
	unpack func(*os.File) (io.ReadCloser, error)
}

func (m Manifest) tools() []tool {
	return []tool{
		{"restic", m.Restic, func(f *os.File) (io.ReadCloser, error) { return io.NopCloser(bzip2.NewReader(f)), nil }},
		{"rclone", m.Rclone, func(f *os.File) (io.ReadCloser, error) { return openInZip(f, "rclone") }},
	}
}

// Install downloads the pinned restic and rclone for arch ("" means this
// machine), verifies each archive against its pinned SHA-256 before unpacking
// it, and puts both binaries plus SumsFile into dir. Nothing already in dir is
// replaced until both downloads have been verified and unpacked. It needs no
// external tools, so it works the same in an installer, an image build and CI.
func (m Manifest) Install(ctx context.Context, dir, arch string, say func(string)) error {
	arch, err := m.checkArch(arch)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Unpack next to the destination: /tmp may be a small RAM disk, and a
	// rename within one filesystem is atomic.
	work, err := os.MkdirTemp(dir, ".install-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	var sums strings.Builder
	for _, t := range m.tools() {
		say(fmt.Sprintf("downloading %s %s (linux/%s)", t.name, t.bin.Version, arch))
		archive := filepath.Join(work, t.name+".archive")
		if err := download(ctx, t.bin.ArchiveURL(arch), t.bin.SHA256[arch], archive); err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
		sum, err := unpack(t, archive, filepath.Join(work, t.name))
		if err != nil {
			return fmt.Errorf("%s: unpack: %w", t.name, err)
		}
		os.Remove(archive)
		fmt.Fprintf(&sums, "%s  %s\n", sum, t.name)
	}
	if err := os.WriteFile(filepath.Join(work, SumsFile), []byte(sums.String()), 0o644); err != nil {
		return err
	}
	for _, name := range []string{"restic", "rclone", SumsFile} {
		if err := os.Rename(filepath.Join(work, name), filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

// permanentError marks a failure that another attempt cannot fix.
type permanentError struct{ error }

func (e permanentError) Unwrap() error { return e.error }

func download(ctx context.Context, url, wantSHA, dst string) error {
	var err error
	delay := retryDelay
	for attempt := range 3 {
		if attempt > 0 {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return ctx.Err()
			}
			delay *= 2
		}
		var perm permanentError
		if err = downloadOnce(ctx, url, wantSHA, dst); err == nil || errors.As(err, &perm) || ctx.Err() != nil {
			return err
		}
	}
	return err
}

func downloadOnce(ctx context.Context, url, wantSHA, dst string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return permanentError{err}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
		if resp.StatusCode/100 == 4 && resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusRequestTimeout {
			return permanentError{err}
		}
		return err
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return permanentError{err}
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxArchive+1))
	if err != nil {
		return err
	}
	if n > maxArchive {
		return permanentError{fmt.Errorf("%s: larger than %d MB, refusing it", url, maxArchive>>20)}
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != wantSHA {
		return permanentError{fmt.Errorf("checksum mismatch for %s: got %s, pinned %s. Refusing to install", url, got, wantSHA)}
	}
	return f.Close()
}

// unpack writes t's binary from archive to dst (mode 0755) and returns its SHA-256.
func unpack(t tool, archive, dst string) (string, error) {
	in, err := os.Open(archive)
	if err != nil {
		return "", err
	}
	defer in.Close()
	r, err := t.unpack(in)
	if err != nil {
		return "", err
	}
	defer r.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return "", err
	}
	defer out.Close()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), r); err != nil {
		return "", err
	}
	if err := out.Chmod(0o755); err != nil { // the umask may have narrowed it
		return "", err
	}
	if err := out.Sync(); err != nil { // a power cut must not leave a truncated binary
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), out.Close()
}

// openInZip opens the first regular file called name, in any folder.
func openInZip(f *os.File, name string) (io.ReadCloser, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	zr, err := zip.NewReader(f, fi.Size())
	if err != nil {
		return nil, err
	}
	for _, zf := range zr.File {
		if path.Base(zf.Name) == name && zf.Mode().IsRegular() {
			return zf.Open()
		}
	}
	return nil, fmt.Errorf("no %q inside the archive", name)
}
