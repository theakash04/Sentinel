package hb

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// A registration token carries everything an agent needs to report to a
// watchdog: the URL, the machine ID and the shared secret. The watchdog CLI
// prints one (`sentinel-watchdog machine add`); the agent consumes it
// (`sentinel watchdog connect`, or `sentinel init`). It contains the secret,
// so treat it like a password.
const tokenPrefix = "swd1_"

// Registration is the decoded content of a token.
type Registration struct {
	URL       string `json:"u"`
	MachineID string `json:"i"`
	Secret    string `json:"s"`
	IntervalS int64  `json:"n,omitempty"`
}

// MinSecretLen is the shortest secret either watchdog accepts.
const MinSecretLen = 16

// Validate checks a registration's fields.
func (r Registration) Validate() error {
	u, err := url.Parse(r.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("watchdog URL %q must be http(s)://host", r.URL)
	}
	if !ValidMachineID(r.MachineID) {
		return fmt.Errorf("machine id %q invalid", r.MachineID)
	}
	if len(r.Secret) < MinSecretLen {
		return fmt.Errorf("secret must be at least %d characters", MinSecretLen)
	}
	return nil
}

// EncodeToken returns the token for r.
func EncodeToken(r Registration) (string, error) {
	r.URL = strings.TrimRight(r.URL, "/")
	if err := r.Validate(); err != nil {
		return "", err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	return tokenPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// IsToken reports whether s looks like a registration token.
func IsToken(s string) bool { return strings.HasPrefix(strings.TrimSpace(s), tokenPrefix) }

// DecodeToken parses and validates a token.
func DecodeToken(s string) (Registration, error) {
	var r Registration
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, tokenPrefix) {
		return r, errors.New("not a Sentinel registration token (it starts with " + tokenPrefix + ")")
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, tokenPrefix))
	if err != nil {
		return r, errors.New("registration token is damaged (copy the whole line)")
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, errors.New("registration token is damaged (copy the whole line)")
	}
	r.URL = strings.TrimRight(r.URL, "/")
	return r, r.Validate()
}
