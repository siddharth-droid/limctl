// Package api serves the supervisor over authenticated loopback HTTP, plus the dashboard's static
// files. The API does not depend on the dashboard.
package api

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"

	"agent-supervisor/internal/supervisor"
)

//go:embed web
var webFiles embed.FS

// Server handles requests for one supervisor.
type Server struct {
	sup   *supervisor.Supervisor
	auth  *Auth
	hosts map[string]bool // accepted Host headers
	http  *http.Server
	ends  context.CancelFunc
}

// Listen binds addr, which must be a loopback IP address.
func Listen(addr string) (net.Listener, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("refusing to listen on %q: only loopback addresses such as 127.0.0.1 are allowed", host)
	}
	return net.Listen("tcp", addr)
}

// New prepares a server for the listener's address.
func New(sup *supervisor.Supervisor, auth *Auth, l net.Listener) *Server {
	_, port, _ := net.SplitHostPort(l.Addr().String())
	s := &Server{sup: sup, auth: auth, hosts: map[string]bool{"127.0.0.1:" + port: true, "localhost:" + port: true, "[::1]:" + port: true}}
	ctx, cancel := context.WithCancel(context.Background())
	s.ends = cancel
	s.http = &http.Server{
		Handler: s.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute,
		MaxHeaderBytes: 16 << 10, BaseContext: func(net.Listener) context.Context { return ctx },
	}
	return s
}

func (s *Server) Serve(l net.Listener) error {
	if err := s.http.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Shutdown ends event streams and waits briefly for other requests.
func (s *Server) Shutdown() {
	s.ends()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = s.http.Shutdown(ctx)
}

func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/login", s.login)
	authed := func(pattern string, h func(http.ResponseWriter, *http.Request) (any, error)) {
		if s.sup.ObserverOnly() && !observerRoutes[pattern] {
			h = func(http.ResponseWriter, *http.Request) (any, error) { return nil, supervisor.ErrObserverOnly }
		}
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if !s.auth.valid(bearer(r)) {
				writeError(w, http.StatusUnauthorized, "unauthorized", "sign in with a code from agctl login")
				return
			}
			out, err := h(w, r)
			if err != nil {
				s.fail(w, err)
			} else if out != nil {
				writeJSON(w, http.StatusOK, out)
			}
		})
	}
	authed("POST /api/v1/login-codes", s.newCode)
	authed("POST /api/v1/logout", func(_ http.ResponseWriter, r *http.Request) (any, error) {
		s.auth.Revoke(bearer(r))
		return done, nil
	})
	authed("GET /api/v1/overview", s.overview)
	authed("GET /api/v1/sessions", s.listSessions)
	authed("POST /api/v1/sessions", s.startSession)
	authed("GET /api/v1/sessions/{id}", s.getSession)
	authed("POST /api/v1/sessions/{id}/continue", s.continueSession)
	authed("POST /api/v1/sessions/{id}/interrupt", func(_ http.ResponseWriter, r *http.Request) (any, error) {
		return requested, s.sup.Interrupt(r.Context(), r.PathValue("id"))
	})
	authed("POST /api/v1/sessions/{id}/stop", func(_ http.ResponseWriter, r *http.Request) (any, error) {
		return requested, s.sup.Stop(r.Context(), r.PathValue("id"))
	})
	authed("GET /api/v1/sessions/{id}/conversation", s.conversation)
	authed("GET /api/v1/sessions/{id}/conversation/stream", s.conversationStream)
	authed("POST /api/v1/sessions/{id}/conversation/saving", s.setSaved)
	authed("GET /api/v1/sessions/{id}/files", s.files)
	authed("GET /api/v1/sessions/{id}/files/diff", s.fileDiff)
	authed("POST /api/v1/preferences", s.setPreferences)
	authed("GET /api/v1/quotas", func(_ http.ResponseWriter, r *http.Request) (any, error) { return s.sup.Quotas(r.Context()) })
	authed("GET /api/v1/quotas/history", func(_ http.ResponseWriter, r *http.Request) (any, error) {
		return s.sup.QuotaHistory(r.Context(), 7*24*time.Hour)
	})
	authed("POST /api/v1/quotas/{provider}/read", func(_ http.ResponseWriter, r *http.Request) (any, error) {
		return done, s.sup.ReadQuota(r.Context(), r.PathValue("provider"))
	})
	authed("POST /api/v1/claude-readings/clear", func(_ http.ResponseWriter, r *http.Request) (any, error) {
		return done, s.sup.ClearClaudeReadings(r.Context())
	})
	authed("GET /api/v1/attention", s.attention)
	authed("POST /api/v1/attention/dismiss", s.dismiss)
	authed("GET /api/v1/approvals", func(http.ResponseWriter, *http.Request) (any, error) { return s.sup.Approvals(), nil })
	authed("POST /api/v1/approvals/{id}/review", s.review)
	authed("POST /api/v1/approvals/{id}", s.decide)
	authed("GET /api/v1/providers", func(http.ResponseWriter, *http.Request) (any, error) { return s.sup.Providers(), nil })
	authed("GET /api/v1/runtimes", func(http.ResponseWriter, *http.Request) (any, error) { return s.sup.Runtimes(), nil })
	authed("GET /api/v1/external-agents", func(http.ResponseWriter, *http.Request) (any, error) { return s.sup.Observed(), nil })
	authed("GET /api/v1/events", s.stream)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "no such endpoint")
	})

	static, err := fs.Sub(webFiles, "web")
	if err != nil {
		panic(err)
	}
	mux.Handle("/", http.FileServerFS(static))
	return s.guard(mux)
}

// observerRoutes is all that an observer answers. The supervisor refuses the rest by itself, too.
var observerRoutes = map[string]bool{
	"POST /api/v1/login-codes": true, "POST /api/v1/logout": true, "GET /api/v1/overview": true, "GET /api/v1/events": true, "GET /api/v1/external-agents": true, "GET /api/v1/providers": true,
	"GET /api/v1/quotas": true, "GET /api/v1/quotas/history": true, "POST /api/v1/quotas/{provider}/read": true, "POST /api/v1/preferences": true, "POST /api/v1/claude-readings/clear": true,
}

// guard rejects requests that did not come from this origin or a local client, before any routing.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")

		if !s.hosts[r.Host] { // defeats DNS rebinding
			writeError(w, http.StatusMisdirectedRequest, "bad_host", "unexpected Host header")
			return
		}
		if o := r.Header.Get("Origin"); o != "" && o != "http://"+r.Host {
			writeError(w, http.StatusForbidden, "cross_origin", "cross-origin requests are not allowed")
			return
		}
		if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
			// Following a link to the dashboard is fine; loading anything else from another site is not.
			if r.Method != http.MethodGet || r.Header.Get("Sec-Fetch-Mode") != "navigate" || strings.HasPrefix(r.URL.Path, "/api/") {
				writeError(w, http.StatusForbidden, "cross_origin", "cross-site requests are not allowed")
				return
			}
		}
		if r.Method == http.MethodPost {
			if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct != "application/json" {
				writeError(w, http.StatusUnsupportedMediaType, "bad_content_type", "send application/json")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 512<<10)
		} else if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeError(w, http.StatusMethodNotAllowed, "bad_method", "method not allowed")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func bearer(r *http.Request) string {
	t, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	return t
}

var (
	done      = map[string]string{"status": "done"}
	requested = map[string]string{"status": "requested"} // accepted, not yet confirmed
)

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, kind, msg string) {
	writeJSON(w, code, map[string]any{"error": map[string]string{"code": kind, "message": msg}})
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	var in supervisor.InputError
	var cf supervisor.ConflictError
	switch {
	case errors.As(err, &in):
		writeError(w, http.StatusBadRequest, "invalid", in.Error())
	case errors.As(err, &cf):
		writeError(w, http.StatusConflict, "conflict", cf.Error())
	case errors.Is(err, supervisor.ErrApprovalGone):
		writeError(w, http.StatusConflict, "approval_gone", err.Error())
	case errors.Is(err, supervisor.ErrApprovalMismatch):
		writeError(w, http.StatusConflict, "approval_mismatch", err.Error())
	case errors.Is(err, supervisor.ErrApprovalNoReview):
		writeError(w, http.StatusConflict, "review_needed", err.Error())
	case errors.Is(err, supervisor.ErrApprovalTooSoon):
		writeError(w, http.StatusConflict, "too_soon", err.Error())
	case errors.Is(err, sql.ErrNoRows):
		writeError(w, http.StatusNotFound, "not_found", "no such session")
	case errors.Is(err, supervisor.ErrObserverOnly):
		writeError(w, http.StatusForbidden, "observer_only", err.Error())
	case errors.Is(err, errForbidden):
		writeError(w, http.StatusForbidden, "forbidden", err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}

var errForbidden = errors.New("only the agctl command can do this")

func readBody(r *http.Request, v any) error {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return supervisor.InvalidInput("the request body is not valid")
	}
	return nil
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var in struct{ Code string }
	if err := readBody(r, &in); err != nil {
		s.fail(w, err)
		return
	}
	token, ends, err := s.auth.Redeem(in.Code)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "bad_code", errBadCode.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "expires_at": ends})
}

func (s *Server) newCode(_ http.ResponseWriter, r *http.Request) (any, error) {
	if !s.auth.isCLI(bearer(r)) {
		return nil, errForbidden
	}
	code, ends, err := s.auth.NewCode()
	return map[string]any{"code": code, "expires_at": ends}, err
}

func (s *Server) startSession(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in supervisor.StartRequest
	if err := readBody(r, &in); err != nil {
		return nil, err
	}
	id, err := s.sup.Start(in)
	return map[string]string{"id": id}, err
}

func (s *Server) continueSession(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct{ Prompt, Access string }
	if err := readBody(r, &in); err != nil {
		return nil, err
	}
	return requested, s.sup.Continue(r.PathValue("id"), in.Prompt, in.Access)
}

func (s *Server) review(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct{ Digest string }
	if err := readBody(r, &in); err != nil {
		return nil, err
	}
	confirm, err := s.sup.ReviewApproval(r.PathValue("id"), in.Digest)
	return map[string]string{"confirm": confirm}, err
}

func (s *Server) decide(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct{ Digest, Decision, Confirm string }
	if err := readBody(r, &in); err != nil {
		return nil, err
	}
	if in.Decision != "approve_once" && in.Decision != "decline" {
		return nil, supervisor.InvalidInput("decision must be approve_once or decline")
	}
	return requested, s.sup.DecideApproval(r.PathValue("id"), in.Digest, in.Confirm, in.Decision == "approve_once")
}

func (s *Server) dismiss(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct{ ID string }
	if err := readBody(r, &in); err != nil {
		return nil, err
	}
	if in.ID == "" || len(in.ID) > 300 {
		return nil, supervisor.InvalidInput("id is required")
	}
	return done, s.sup.Store.DismissAttention(r.Context(), in.ID)
}

// stream sends server-sent events. Browsers read it with fetch, because EventSource cannot send an
// Authorization header.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) (any, error) {
	ctx := r.Context()
	changes, unsubscribe := s.sup.Subscribe()
	defer unsubscribe()
	seq, err := s.sup.Store.MaxEventSeq(ctx)
	if err != nil {
		return nil, err
	}
	if after := r.URL.Query().Get("after"); after != "" {
		if _, err := fmt.Sscan(after, &seq); err != nil {
			return nil, supervisor.InvalidInput("after must be a number")
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	send := func(name string, v any) bool {
		b, err := json.Marshal(v)
		if err != nil {
			return false
		}
		_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", seq, name, b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	beat := time.NewTicker(15 * time.Second)
	defer beat.Stop()
	if !send("ready", map[string]int64{"seq": seq}) {
		return nil, nil
	}
	for {
		for more := true; more; {
			evs, err := s.sup.Store.ListEventsAfter(ctx, seq, 200)
			if err != nil {
				return nil, nil
			}
			more = len(evs) == 200
			for _, ev := range evs {
				seq = ev.Seq
				if !send("event", eventView(ev)) {
					return nil, nil
				}
			}
		}
		select {
		case <-changes:
			if !send("changed", map[string]int64{"seq": seq}) { // also covers changes that are not events
				return nil, nil
			}
		case <-beat.C:
			if !s.auth.valid(bearer(r)) || !send("ping", map[string]int64{"seq": seq}) {
				return nil, nil
			}
		case <-ctx.Done():
			return nil, nil
		}
	}
}
