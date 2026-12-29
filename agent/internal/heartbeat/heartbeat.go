// Package heartbeat sends HMAC-signed heartbeats to the external watchdog.
package heartbeat

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/sentinel-backup/sentinel/internal/hb"
)

// ErrRejected means the watchdog answered and refused the heartbeat (wrong
// secret, wrong clock, unknown status), so sending it again is pointless.
var ErrRejected = errors.New("watchdog rejected heartbeat")

var firstBackoff = 2 * time.Second // shortened by tests

// Client posts heartbeats for one machine.
type Client struct {
	URL       string // watchdog base URL, e.g. https://sentinel-watchdog.example.workers.dev
	MachineID string
	Secret    string
	HTTP      *http.Client
	// Retries is the number of attempts (default 4) with exponential backoff.
	Retries int

	mu     sync.Mutex
	lastTS int64
}

// nextTS returns the current time, but never the same second twice: the
// watchdog takes an equal or older timestamp for a replay.
func (c *Client) nextTS() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastTS = max(time.Now().Unix(), c.lastTS+1)
	return c.lastTS
}

// New returns a client; nil if url is empty (watchdog not configured).
func New(url, machineID, secret string) *Client {
	if url == "" {
		return nil
	}
	return &Client{URL: strings.TrimRight(url, "/"), MachineID: machineID, Secret: secret,
		HTTP: &http.Client{Timeout: 15 * time.Second}, Retries: 4}
}

// Send signs and posts p. TS is set to now if zero.
func (c *Client) Send(ctx context.Context, p hb.Payload) error {
	if c == nil {
		return nil
	}
	if p.TS == 0 {
		p.TS = c.nextTS()
	}
	body, sig, err := hb.Encode(&p, c.Secret)
	if err != nil {
		return err
	}
	url := c.URL + "/hb/" + c.MachineID
	backoff := firstBackoff
	var lastErr error
	attempts := c.Retries
	if attempts <= 0 {
		attempts = 1
	}
	for i := 0; i < attempts; i++ {
		if i > 0 {
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return ctx.Err()
			}
			backoff *= 3
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(hb.SigHeader, sig)
		req.Header.Set("User-Agent", "sentinel-agent/"+p.Version)
		resp, err := c.HTTP.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		switch {
		case resp.StatusCode/100 == 2:
			return nil
		case resp.StatusCode == http.StatusConflict:
			// replay rejection: an equal/newer heartbeat was already accepted
			return nil
		case resp.StatusCode/100 == 4 && resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode != http.StatusTooManyRequests:
			// auth / payload errors will not fix themselves on retry
			return fmt.Errorf("%w: HTTP %d: %s", ErrRejected, resp.StatusCode, strings.TrimSpace(string(msg)))
		default:
			lastErr = fmt.Errorf("watchdog HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
		}
	}
	return fmt.Errorf("heartbeat failed after %d attempts: %w", attempts, lastErr)
}

// Status fetches the watchdog's GET /status (for doctor).
func (c *Client) Status(ctx context.Context) (int, string, error) {
	if c == nil {
		return 0, "", fmt.Errorf("watchdog not configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+"/status", nil)
	if err != nil {
		return 0, "", err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, string(b), nil
}
