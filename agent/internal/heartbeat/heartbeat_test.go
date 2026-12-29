package heartbeat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sentinel-backup/sentinel/internal/hb"
)

func TestSend(t *testing.T) {
	defer func(d time.Duration) { firstBackoff = d }(firstBackoff)
	firstBackoff = time.Millisecond

	for _, tc := range []struct {
		name     string
		answers  []int // the last one repeats
		requests int
		ok       bool
		rejected bool
	}{
		{"accepted", []int{200}, 1, true, false},
		{"already has a newer one", []int{409}, 1, true, false},
		{"host is waking up", []int{503, 502, 200}, 3, true, false},
		{"rate limited", []int{429, 200}, 2, true, false},
		{"request timeout", []int{408, 200}, 2, true, false},
		{"wrong secret", []int{401}, 1, false, true},
		{"down", []int{500}, 4, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent []int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var p hb.Payload
				b, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(b, &p)
				code := tc.answers[min(len(sent), len(tc.answers)-1)]
				sent = append(sent, p.TS)
				w.WriteHeader(code)
			}))
			defer srv.Close()
			err := New(srv.URL, "m", "secret-0123456789").Send(context.Background(), hb.Payload{Status: hb.StatusOK})
			if (err == nil) != tc.ok || errors.Is(err, ErrRejected) != tc.rejected || len(sent) != tc.requests {
				t.Fatalf("err %v after %d requests", err, len(sent))
			}
			for _, ts := range sent {
				if ts != sent[0] {
					t.Fatalf("a retry must repeat the same heartbeat: %v", sent)
				}
			}
		})
	}
}

func TestTimestampsNeverRepeat(t *testing.T) {
	c := New("http://x", "m", "s")
	now := time.Now().Unix()
	a, b, d := c.nextTS(), c.nextTS(), c.nextTS()
	if a < now || b <= a || d <= b {
		t.Fatalf("%d %d %d", a, b, d)
	}
}
