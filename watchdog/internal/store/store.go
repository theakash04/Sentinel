// Package store keeps the watchdog's state document where the host can:
// a local file, or an object in S3-compatible storage.
package store

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Store holds one document. Save only succeeds if nobody else saved in the
// meantime, so any number of instances can share a store without locks.
type Store interface {
	// Load returns the document and its version. No document yet is (nil, "", nil).
	Load(ctx context.Context) (data []byte, version string, err error)
	// Save replaces the document that Load returned version for ("" = there was
	// none). It returns ErrConflict if that is no longer the current one.
	Save(ctx context.Context, data []byte, version string) error
	// String describes the store for logs, without secrets.
	String() string
}

// ErrConflict means that someone else saved first: load again and retry.
var ErrConflict = errors.New("state was changed by another instance")

// Open returns the store for a URL:
//
//	/var/lib/sentinel-watchdog/state.json   a local file (also file:///path)
//	s3://bucket/key?region=eu-central-1     AWS S3
//	s3://bucket/key?endpoint=https://…      any S3-compatible storage
//
// S3 credentials come from AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and
// AWS_SESSION_TOKEN.
func Open(rawURL string) (Store, error) {
	if !strings.Contains(rawURL, "://") {
		return NewFile(rawURL), nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("state URL: %w", err)
	}
	switch u.Scheme {
	case "file":
		if u.Host != "" || u.Path == "" {
			return nil, fmt.Errorf("state URL %q: a file needs three slashes, e.g. file:///data/state.json", rawURL)
		}
		return NewFile(u.Path), nil
	case "s3":
		s, err := newS3(u)
		if err != nil {
			return nil, err // not s: a nil *S3 would make a non-nil Store
		}
		return s, nil
	}
	return nil, fmt.Errorf("state URL %q: supported are file:// and s3://", rawURL)
}

// Probe checks that a store refuses an outdated write. Some S3-compatible
// services ignore the condition; two instances would then overwrite each other.
func Probe(ctx context.Context, s Store) error {
	data, _, err := s.Load(ctx)
	if err != nil {
		return err
	}
	switch err := s.Save(ctx, data, `"00000000000000000000000000000000"`); {
	case errors.Is(err, ErrConflict):
		return nil
	case err != nil:
		return err
	}
	return errors.New("this storage ignores conditional writes: run only one instance of the watchdog on it")
}
