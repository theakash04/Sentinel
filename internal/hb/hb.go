// Package hb defines the heartbeat wire protocol shared by the Sentinel agent
// and the watchdog. The TypeScript Worker implements the same contract; both
// are tested against watchdog/testdata/hb-vectors.json.
//
// Wire format:
//
//	POST /hb/<machineId>
//	X-Sentinel-Sig: hex(HMAC-SHA256(rawBody, secret))
//	Content-Type: application/json
//	<Payload as JSON>
package hb

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// SigHeader is the HTTP header carrying the HMAC signature.
const SigHeader = "X-Sentinel-Sig"

// MaxSkew is the maximum accepted difference between heartbeat ts and the
// watchdog clock.
const MaxSkew = 10 * time.Minute

// MaxBodyBytes bounds the size of a heartbeat body.
const MaxBodyBytes = 16 << 10

// Status values.
const (
	StatusOK       = "ok"       // backup ran and uploaded changes
	StatusNoChange = "nochange" // backup ran, nothing changed
	StatusFailed   = "failed"   // backup run failed
	StatusPaused   = "paused"   // owner paused backups until PausedUntil
	StatusRunning  = "running"  // a long backup is still making progress (DurationS so far)
)

// Payload is the heartbeat body.
type Payload struct {
	TS            int64  `json:"ts"`
	Status        string `json:"status"`
	BytesAdded    int64  `json:"bytes_added"`
	SnapshotID    string `json:"snapshot_id,omitempty"`
	SnapshotCount int    `json:"snapshot_count"`
	RepoSize      int64  `json:"repo_size"`
	DurationS     int64  `json:"duration_s"`
	IntervalS     int64  `json:"interval_s"`
	PausedUntil   int64  `json:"paused_until,omitempty"`
	DrillOK       *bool  `json:"drill_ok,omitempty"`
	CheckOK       *bool  `json:"check_ok,omitempty"`
	Error         string `json:"error,omitempty"`
	Version       string `json:"version,omitempty"`
}

var machineIDRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)

// ValidMachineID reports whether id is an acceptable machine identifier.
func ValidMachineID(id string) bool { return machineIDRe.MatchString(id) }

// Sign returns the hex HMAC-SHA256 of body under secret.
func Sign(body []byte, secret string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// VerifySig checks sig against body in constant time.
func VerifySig(body []byte, secret, sig string) bool {
	want, err := hex.DecodeString(sig)
	if err != nil || len(want) != sha256.Size {
		return false
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return hmac.Equal(m.Sum(nil), want)
}

// Errors returned by Verify.
var (
	ErrBadSignature = errors.New("bad signature")
	ErrBadPayload   = errors.New("bad payload")
	ErrSkew         = errors.New("timestamp outside allowed window")
	ErrReplay       = errors.New("timestamp not newer than last heartbeat")
)

// Verify authenticates and decodes a heartbeat. lastTS is the ts of the most
// recently accepted heartbeat for this machine (0 if none).
func Verify(body []byte, secret, sig string, now time.Time, lastTS int64) (*Payload, error) {
	if len(body) > MaxBodyBytes {
		return nil, ErrBadPayload
	}
	if !VerifySig(body, secret, sig) {
		return nil, ErrBadSignature
	}
	var p Payload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadPayload, err)
	}
	switch p.Status {
	case StatusOK, StatusNoChange, StatusFailed, StatusPaused, StatusRunning:
	default:
		return nil, fmt.Errorf("%w: unknown status %q", ErrBadPayload, p.Status)
	}
	skew := now.Unix() - p.TS
	if skew < 0 {
		skew = -skew
	}
	if time.Duration(skew)*time.Second > MaxSkew {
		return nil, ErrSkew
	}
	if p.TS <= lastTS {
		return nil, ErrReplay
	}
	return &p, nil
}

// Encode marshals p and returns the body and signature.
func Encode(p *Payload, secret string) (body []byte, sig string, err error) {
	body, err = json.Marshal(p)
	if err != nil {
		return nil, "", err
	}
	return body, Sign(body, secret), nil
}
