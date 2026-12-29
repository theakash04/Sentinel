// Package server is the watchdog's HTTP interface, and the loop that runs it as
// a normal process (systemd, containers).
//
//	POST /hb/{machine}   signed heartbeat from an agent
//	GET  /status         JSON; 503 if any machine is overdue or failing
//	GET  /tick, POST     run the checks now (for hosts that sleep between requests)
//	GET  /healthz        liveness
//	GET  /               read-only dashboard, if a password is set
//	GET  /api/dashboard  its data
package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/sentinel-backup/sentinel/internal/hb"
	"github.com/sentinel-backup/sentinel/watchdog/internal/config"
	"github.com/sentinel-backup/sentinel/watchdog/internal/service"
	"github.com/sentinel-backup/sentinel/watchdog/ui"
)

type server struct {
	svc *service.Service
	cfg *config.Source
	log *slog.Logger
}

// Handler returns the HTTP interface. It is the same on every host.
func Handler(svc *service.Service, cfg *config.Source, log *slog.Logger) http.Handler {
	s := &server{svc, cfg, log}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /hb/{id}", s.heartbeat)
	mux.HandleFunc("GET /status", s.status)
	mux.HandleFunc("GET /tick", s.tick)
	mux.HandleFunc("POST /tick", s.tick)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /{$}", s.page)
	mux.HandleFunc("GET /api/dashboard", s.dashboard)
	return mux
}

func (s *server) heartbeat(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, hb.MaxBodyBytes+1))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	id := r.PathValue("id")
	err = s.svc.Heartbeat(r.Context(), id, body, r.Header.Get(hb.SigHeader))
	code := http.StatusOK
	switch {
	case err == nil:
		writeJSON(w, code, map[string]bool{"ok": true})
		return
	case errors.Is(err, hb.ErrBadSignature):
		code = http.StatusUnauthorized
	case errors.Is(err, hb.ErrReplay):
		code = http.StatusConflict
	case errors.Is(err, hb.ErrBadPayload), errors.Is(err, hb.ErrSkew):
		code = http.StatusBadRequest
	default:
		s.storageError(w, err) // the agent tries again
		return
	}
	s.log.Warn("heartbeat rejected", "machine", id, "err", err, "remote", r.RemoteAddr)
	http.Error(w, err.Error(), code)
}

func (s *server) tick(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.CheckIfDue(r.Context()); err != nil {
		s.storageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *server) status(w http.ResponseWriter, r *http.Request) {
	// an uptime monitor on this page is enough to keep a sleeping host checking
	err := s.svc.CheckIfDue(r.Context())
	var out *service.Status
	if err == nil {
		out, err = s.svc.Status(r.Context())
	}
	if err != nil {
		s.storageError(w, err)
		return
	}
	code := http.StatusOK
	if !out.OK {
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, out)
}

func (s *server) page(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.Get().UIEnabled() {
		io.WriteString(w, "Sentinel watchdog. POST /hb/:machine, GET /status\n")
		return
	}
	uiHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if !s.authorized(r) {
		// This makes the browser ask for the password. If it doesn't, because
		// the host dropped the header or the user cancelled, the page asks. It
		// holds no data itself.
		w.Header().Set("WWW-Authenticate", `Basic realm="Sentinel watchdog", charset="UTF-8"`)
		w.WriteHeader(http.StatusUnauthorized)
	}
	io.WriteString(w, ui.HTML)
}

func (s *server) dashboard(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.Get().UIEnabled() {
		http.NotFound(w, r)
		return
	}
	uiHeaders(w)
	if !s.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized) // no challenge: the page has a form
		return
	}
	out, err := s.svc.Dashboard(r.Context())
	if err != nil {
		s.storageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *server) storageError(w http.ResponseWriter, err error) {
	s.log.Error("storage", "err", err)
	http.Error(w, "storage error", http.StatusInternalServerError)
}

// authorized checks HTTP Basic credentials in constant time.
func (s *server) authorized(r *http.Request) bool {
	want := s.cfg.Get().UI
	user, pass, ok := r.BasicAuth()
	hu, hp := sha256.Sum256([]byte(user)), sha256.Sum256([]byte(pass))
	wu, wp := sha256.Sum256([]byte(want.Username)), sha256.Sum256([]byte(want.Password))
	good := subtle.ConstantTimeCompare(hu[:], wu[:]) & subtle.ConstantTimeCompare(hp[:], wp[:])
	if ok && good == 1 {
		return true
	}
	if ok {
		s.log.Warn("dashboard login failed", "remote", r.RemoteAddr)
	}
	return false
}

func uiHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", ui.CSP)
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
}

// Run serves HTTP and checks on a timer until ctx is cancelled.
func Run(ctx context.Context, svc *service.Service, cfg *config.Source, log *slog.Logger) error {
	c := cfg.Get()
	srv := &http.Server{Addr: c.Listen, Handler: Handler(svc, cfg, log), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("watchdog listening", "addr", c.Listen, "machines", len(c.Machines))
	t := time.NewTicker(time.Duration(c.CheckEveryS) * time.Second)
	defer t.Stop()
	for {
		if err := svc.Check(ctx); err != nil && ctx.Err() == nil {
			log.Error("check", "err", err)
		}
		select {
		case <-ctx.Done():
			sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			return srv.Shutdown(sctx)
		case err := <-errc:
			return err
		case <-t.C:
		}
	}
}
