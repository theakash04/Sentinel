package store

import (
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var ctx = context.Background()

// contract is what every store must do.
func contract(t *testing.T, s Store) {
	t.Helper()
	if data, v, err := s.Load(ctx); err != nil || data != nil || v != "" {
		t.Fatalf("empty store: %q %q %v", data, v, err)
	}
	if err := Probe(ctx, s); err != nil {
		t.Fatalf("probe of an empty store: %v", err)
	}
	if err := s.Save(ctx, []byte("one"), ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, []byte("other"), ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("created twice: %v", err)
	}
	data, v1, err := s.Load(ctx)
	if err != nil || string(data) != "one" || v1 == "" {
		t.Fatalf("load: %q %q %v", data, v1, err)
	}
	if err := s.Save(ctx, []byte("two"), v1); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, []byte("late"), v1); !errors.Is(err, ErrConflict) {
		t.Fatalf("overwrote a newer version: %v", err)
	}
	if err := Probe(ctx, s); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if data, _, _ := s.Load(ctx); string(data) != "two" {
		t.Fatalf("content after conflicts: %q", data)
	}

	// many writers at once: every increment must survive
	const writers, each = 4, 5
	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			for range each {
				for {
					data, v, err := s.Load(ctx)
					if err != nil {
						t.Error(err)
						return
					}
					if err = s.Save(ctx, append(data, '+'), v); err == nil {
						break
					} else if !errors.Is(err, ErrConflict) {
						t.Error(err)
						return
					}
				}
			}
		})
	}
	wg.Wait()
	if data, _, _ := s.Load(ctx); string(data) != "two"+strings.Repeat("+", writers*each) {
		t.Fatalf("lost updates: %q", data)
	}
}

func TestFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new", "state.json")
	s, err := Open("file://" + path)
	if err != nil {
		t.Fatal(err)
	}
	contract(t, s)
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi.Mode(), err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".state-*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
	// a file that lost its content in a power cut counts as no state
	_ = os.WriteFile(path, nil, 0o600)
	if data, v, err := s.Load(ctx); data != nil || v != "" || err != nil {
		t.Fatalf("%q %q %v", data, v, err)
	}
}

// fakeS3 has one bucket named "bucket" and honours conditional writes.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string]string
	ignore  bool // of conditions, like some compatible services
	seen    http.Header
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = r.Header.Clone()
	fail := func(status int, code string) {
		w.WriteHeader(status)
		fmt.Fprintf(w, "<Error><Code>%s</Code><Message>m</Message></Error>", code)
	}
	if !strings.HasPrefix(r.URL.Path, "/bucket/") {
		fail(404, "NoSuchBucket")
		return
	}
	cur, exists := f.objects[r.URL.Path]
	etag := func(s string) string { return fmt.Sprintf(`"%x"`, md5.Sum([]byte(s))) }
	switch r.Method {
	case http.MethodGet:
		if !exists {
			fail(404, "NoSuchKey")
			return
		}
		w.Header().Set("ETag", etag(cur))
		io.WriteString(w, cur)
	case http.MethodPut:
		if m := r.Header.Get("If-Match"); m != "" && !f.ignore {
			if !exists {
				fail(404, "NoSuchKey")
				return
			}
			if m != etag(cur) {
				fail(412, "PreconditionFailed")
				return
			}
		}
		if r.Header.Get("If-None-Match") == "*" && exists && !f.ignore {
			fail(412, "PreconditionFailed")
			return
		}
		b, _ := io.ReadAll(r.Body)
		f.objects[r.URL.Path] = string(b)
	}
}

func setKeys(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "id")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_SESSION_TOKEN", "session")
}

func TestS3(t *testing.T) {
	setKeys(t)
	f := &fakeS3{objects: map[string]string{}}
	srv := httptest.NewServer(f)
	defer srv.Close()

	s, err := Open("s3://bucket/watchdog/state.json?endpoint=" + srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	contract(t, s)
	auth := f.seen.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=id/") || !strings.Contains(auth, "/auto/s3/aws4_request") ||
		!strings.Contains(auth, "host;") || !strings.Contains(auth, "x-amz-security-token") {
		t.Fatalf("Authorization: %s", auth)
	}

	f.ignore = true
	if err := Probe(ctx, s); err == nil || !strings.Contains(err.Error(), "ignores conditional writes") {
		t.Fatalf("a service that ignores conditions must be found out: %v", err)
	}
	missing, _ := Open("s3://typo/state.json?endpoint=" + srv.URL)
	if _, _, err := missing.Load(ctx); err == nil || !strings.Contains(err.Error(), "NoSuchBucket") {
		t.Fatalf("a missing bucket is not an empty state: %v", err)
	}
	if err := missing.Save(ctx, []byte("x"), "v"); err == nil || errors.Is(err, ErrConflict) {
		t.Fatalf("a missing bucket is not a conflict: %v", err)
	}
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	if _, _, err := s.Load(ctx); err == nil || !strings.Contains(err.Error(), "AWS_SECRET_ACCESS_KEY") {
		t.Fatalf("without credentials: %v", err)
	}
}

// Real S3-compatible storage, e.g. a local container:
// SENTINEL_TEST_S3='s3://bucket/key?endpoint=http://127.0.0.1:9000' plus AWS_* keys.
func TestS3Real(t *testing.T) {
	base := os.Getenv("SENTINEL_TEST_S3")
	if base == "" {
		t.Skip("SENTINEL_TEST_S3 not set")
	}
	s, err := Open(strings.Replace(base, "?", fmt.Sprintf("-%d?", time.Now().UnixNano()), 1))
	if err != nil {
		t.Fatal(err)
	}
	object := s.(*S3)
	bucket := *object
	bucket.url = strings.TrimSuffix(object.url, "/"+escape(object.key))
	if resp, body, err := bucket.do(ctx, http.MethodPut, nil, nil); err != nil || resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusConflict {
		t.Fatalf("create the bucket: %v %s", err, body)
	}
	contract(t, s)
}

// The examples from "Signature Calculations for the Authorization Header" in
// the Amazon S3 API reference.
func TestSignatureV4(t *testing.T) {
	keys := credentials{id: "AKIAIOSFODNN7EXAMPLE", secret: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}
	at := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		method, path, body string
		header             map[string]string
		signature          string
	}{
		{"GET", "/test.txt", "", map[string]string{"Range": "bytes=0-9"},
			"f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"},
		{"PUT", "/" + escape("test$file.text"), "Welcome to Amazon S3.",
			map[string]string{"Date": "Fri, 24 May 2013 00:00:00 GMT", "X-Amz-Storage-Class": "REDUCED_REDUNDANCY"},
			"98ad721746da40c64f1a55b78f14c238d841ea1380cd77a1b5971af0ece108bd"},
	} {
		req, _ := http.NewRequest(tc.method, "https://examplebucket.s3.amazonaws.com"+tc.path, strings.NewReader(tc.body))
		for k, v := range tc.header {
			req.Header.Set(k, v)
		}
		sign(req, []byte(tc.body), keys, "us-east-1", at)
		if got := req.Header.Get("Authorization"); !strings.HasSuffix(got, "Signature="+tc.signature) {
			t.Errorf("%s: %s", tc.method, got)
		}
	}
}

func TestOpen(t *testing.T) {
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	for in, want := range map[string]string{
		"/data/state.json":                            "/data/state.json",
		"file:///data/state.json":                     "/data/state.json",
		"s3://b/dir/a b.json?region=eu-west-1":        "https://b.s3.eu-west-1.amazonaws.com/dir/a%20b.json",
		"s3://b.example/k?region=eu-west-1":           "https://s3.eu-west-1.amazonaws.com/b.example/k",
		"s3://b/k?endpoint=https://x.r2.example.com/": "https://x.r2.example.com/b/k",
		"file://data/state.json":                      "error: three slashes",
		"s3://b":                                      "error: expected s3://bucket/path",
		"s3://b/k":                                    "error: AWS_REGION",
		"s3://b/k?region=r&x=1":                       "error: unknown parameter",
		"s3://b/k?endpoint=x.example.com":             "error: must be http(s)",
		"redis://localhost":                           "error: supported are",
	} {
		s, err := Open(in)
		got := ""
		switch s := s.(type) {
		case *File:
			got = s.path
		case *S3:
			got = s.url
		}
		if msg, isErr := strings.CutPrefix(want, "error: "); isErr {
			if err == nil || !strings.Contains(err.Error(), msg) || s != nil {
				t.Errorf("%s: %v, error %v, want %q", in, s, err, msg)
			}
		} else if err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", in, got, err, want)
		}
	}
}
