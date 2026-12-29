// Package telegramtest is a stand-in for the Telegram Bot API in tests.
package telegramtest

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// Message is a delivered message.
type Message struct {
	Chat   int64  `json:"chat_id"`
	Text   string `json:"text"`
	Silent bool   `json:"disable_notification"`
	Mode   string `json:"parse_mode"`
}

// Server records every message it accepts.
type Server struct {
	URL  string
	mu   sync.Mutex
	down bool
	sent []Message
}

// New starts a server that lives as long as the test.
func New(t testing.TB) *Server {
	f := &Server{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	f.URL = srv.URL
	return f
}

func (f *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var m Message
	_ = json.NewDecoder(r.Body).Decode(&m)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		w.WriteHeader(http.StatusBadGateway)
		io.WriteString(w, `{"ok":false,"error_code":502,"description":"Bad Gateway"}`)
		return
	}
	f.sent = append(f.sent, m)
	io.WriteString(w, `{"ok":true,"result":{"message_id":1}}`)
}

// SetDown makes every call fail until it is called with false.
func (f *Server) SetDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

// Take returns the messages delivered since the last call.
func (f *Server) Take() []Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.sent
	f.sent = nil
	return out
}
