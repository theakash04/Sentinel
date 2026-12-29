package store

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

// S3 is a store in one object of S3 or a compatible service. It relies on
// conditional writes (If-Match and If-None-Match on PUT).
type S3 struct {
	bucket, key string
	url         string // of the object
	region      string
	http        *http.Client
	now         func() time.Time
}

func newS3(u *url.URL) (*S3, error) {
	q := u.Query()
	s := &S3{
		bucket: u.Host,
		key:    strings.TrimPrefix(u.Path, "/"),
		region: cmp.Or(q.Get("region"), os.Getenv("AWS_REGION"), os.Getenv("AWS_DEFAULT_REGION")),
		http:   &http.Client{Timeout: 10 * time.Second},
		now:    time.Now,
	}
	if s.bucket == "" || s.key == "" {
		return nil, fmt.Errorf("state URL %q: expected s3://bucket/path/state.json", u)
	}
	for k := range q {
		if k != "region" && k != "endpoint" {
			return nil, fmt.Errorf("state URL %q: unknown parameter %q (region, endpoint)", u, k)
		}
	}
	path := "/" + escape(s.key)
	if ep := strings.TrimRight(q.Get("endpoint"), "/"); ep != "" {
		e, err := url.Parse(ep)
		if err != nil || (e.Scheme != "https" && e.Scheme != "http") || e.Host == "" {
			return nil, fmt.Errorf("state URL: endpoint %q must be http(s)://host", ep)
		}
		s.region = cmp.Or(s.region, "auto")
		s.url = ep + "/" + s.bucket + path
		return s, nil
	}
	if s.region == "" {
		return nil, fmt.Errorf("state URL %q: add ?region=… or set AWS_REGION", u)
	}
	if strings.Contains(s.bucket, ".") { // the wildcard certificate doesn't cover it
		s.url = "https://s3." + s.region + ".amazonaws.com/" + s.bucket + path
	} else {
		s.url = "https://" + s.bucket + ".s3." + s.region + ".amazonaws.com" + path
	}
	return s, nil
}

func (s *S3) String() string { return "s3://" + s.bucket + "/" + s.key }

// Load implements Store. The version is the object's ETag.
func (s *S3) Load(ctx context.Context) ([]byte, string, error) {
	resp, body, err := s.do(ctx, http.MethodGet, nil, nil)
	if err != nil {
		return nil, "", err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return body, resp.Header.Get("ETag"), nil
	case http.StatusNotFound:
		if code, _ := s3Error(body); code == "NoSuchBucket" {
			return nil, "", s.fail("read", resp, body)
		}
		return nil, "", nil
	case http.StatusForbidden:
		if code, _ := s3Error(body); code == "AccessDenied" {
			// also what S3 answers for a missing object if the key may not list the bucket
			return nil, "", fmt.Errorf("%w (the credentials need s3:GetObject, s3:PutObject and s3:ListBucket)", s.fail("read", resp, body))
		}
	}
	return nil, "", s.fail("read", resp, body)
}

// Save implements Store.
func (s *S3) Save(ctx context.Context, data []byte, version string) error {
	h := http.Header{"Content-Type": {"application/json"}}
	if version == "" {
		h.Set("If-None-Match", "*")
	} else {
		h.Set("If-Match", version)
	}
	resp, body, err := s.do(ctx, http.MethodPut, h, data)
	if err != nil {
		return err
	}
	switch code := resp.StatusCode; {
	case code/100 == 2:
		return nil
	case code == http.StatusPreconditionFailed, code == http.StatusConflict, code == http.StatusNotFound && version != "":
		if c, _ := s3Error(body); c == "NoSuchBucket" {
			break
		}
		return ErrConflict
	}
	return s.fail("write", resp, body)
}

func (s *S3) do(ctx context.Context, method string, h http.Header, body []byte) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.url, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	for k, v := range h {
		req.Header[k] = v
	}
	keys := credentials{os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY"), os.Getenv("AWS_SESSION_TOKEN")}
	if keys.id == "" || keys.secret == "" {
		return nil, nil, errors.New("S3 state: AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY are not set")
	}
	sign(req, body, keys, s.region, s.now())
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("S3 state: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	return resp, b, err
}

func (s *S3) fail(what string, resp *http.Response, body []byte) error {
	code, msg := s3Error(body)
	return fmt.Errorf("S3 state: cannot %s %s: HTTP %d %s %s", what, s, resp.StatusCode, code, msg)
}

func s3Error(body []byte) (code, message string) {
	var e struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	_ = xml.Unmarshal(body, &e)
	return e.Code, e.Message
}

// --- AWS Signature Version 4 --------------------------------------------------

type credentials struct{ id, secret, session string }

// sign adds the Authorization header. It covers the host, the body and every
// x-amz-* and conditional header.
func sign(req *http.Request, body []byte, keys credentials, region string, now time.Time) {
	stamp := now.UTC().Format("20060102T150405Z")
	hash := sha256.Sum256(body)
	req.Header.Set("X-Amz-Date", stamp)
	req.Header.Set("X-Amz-Content-Sha256", hex.EncodeToString(hash[:]))
	if keys.session != "" {
		req.Header.Set("X-Amz-Security-Token", keys.session)
	}

	names := []string{"host"}
	headers := map[string]string{"host": req.URL.Host}
	for k, v := range req.Header {
		k = strings.ToLower(k)
		names = append(names, k)
		headers[k] = strings.TrimSpace(strings.Join(v, ","))
	}
	slices.Sort(names)
	var canonical strings.Builder
	for _, n := range names {
		canonical.WriteString(n + ":" + headers[n] + "\n")
	}
	signed := strings.Join(names, ";")

	request := strings.Join([]string{req.Method, req.URL.EscapedPath(), req.URL.RawQuery, canonical.String(), signed, hex.EncodeToString(hash[:])}, "\n")
	scope := strings.Join([]string{stamp[:8], region, "s3", "aws4_request"}, "/")
	rh := sha256.Sum256([]byte(request))
	toSign := strings.Join([]string{"AWS4-HMAC-SHA256", stamp, scope, hex.EncodeToString(rh[:])}, "\n")

	key := []byte("AWS4" + keys.secret)
	for _, part := range []string{stamp[:8], region, "s3", "aws4_request", toSign} {
		key = mac(key, part)
	}
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s,SignedHeaders=%s,Signature=%s", keys.id, scope, signed, hex.EncodeToString(key)))
}

func mac(key []byte, msg string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(msg))
	return h.Sum(nil)
}

// escape percent-encodes an object key the way the signature expects: everything
// but unreserved characters and the slash.
func escape(key string) string {
	var b strings.Builder
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-_.~/", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
