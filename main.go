package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

//go:embed web/*
var assets embed.FS

type App struct {
	cfg    Config
	store  *Store
	auth   *Auth
	client *http.Client
	mu     sync.Mutex
	active map[string]bool
}

func (a *App) reserve(user string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.active[user] {
		return false
	}
	a.active[user] = true
	return true
}
func (a *App) release(user string) { a.mu.Lock(); delete(a.active, user); a.mu.Unlock() }
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		if response, ok := w.(*recordedResponse); ok {
			response.recorder.responseFailed("response_encoding", diagnose("downstream", "response_encoding", "write", err))
		}
	}
}
func problem(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
func requestRejected(r *http.Request, reason string) {
	requestLogger(r.Context()).DebugContext(r.Context(), "request rejected", "rejection_reason", reason)
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	started := time.Now()
	r.Body = http.MaxBytesReader(w, r.Body, 65536)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		requestRejected(r, "invalid_json")
		problem(w, 400, "Ungültige Anfrage.")
		return false
	}
	requestLogger(r.Context()).DebugContext(r.Context(), "input.validated", "request_bytes", r.ContentLength, "body_limit_bytes", 65536, "duration_ms", elapsedMS(started))
	return true
}
func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/site", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"imprint_url": a.cfg.ImprintURL, "privacy_url": a.cfg.PrivacyURL, "revision": buildRevision()})
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /auth/login", a.auth.login)
	mux.HandleFunc("GET /auth/callback", a.auth.callback)
	mux.HandleFunc("POST /auth/logout", a.auth.logout)
	mux.HandleFunc("GET /api/session", func(w http.ResponseWriter, r *http.Request) {
		s, reason := a.auth.sessionWithReason(r)
		if s == nil {
			authRejected(r, reason)
			problem(w, 401, "Bitte anmelden.")
			return
		}
		requestLogger(r.Context()).DebugContext(r.Context(), "auth.completed", "authenticated", true)
		writeJSON(w, 200, map[string]string{"csrf": s.CSRF})
	})
	mux.HandleFunc("GET /api/conversations", a.api(a.list))
	mux.HandleFunc("POST /api/conversations", a.api(a.create))
	mux.HandleFunc("GET /api/conversations/{id}", a.api(a.get))
	mux.HandleFunc("DELETE /api/conversations/{id}", a.api(a.remove))
	mux.HandleFunc("POST /api/conversations/{id}/messages", a.api(a.message))
	web, _ := fs.Sub(assets, "web")
	mux.Handle("GET /", http.FileServer(http.FS(web)))
	return recordRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
		_, pattern := mux.Handler(r)
		if pattern == "" {
			pattern = "unmatched"
		}
		requestLogger(r.Context()).DebugContext(r.Context(), "request routed", "route", pattern)
		if r.Method != "GET" && r.Method != "HEAD" && r.Header.Get("Origin") != a.cfg.PublicURL {
			requestRejected(r, "origin_invalid")
			problem(w, 403, "Ungültiger Ursprung.")
			return
		}
		if r.Method != "GET" && r.Method != "HEAD" {
			requestLogger(r.Context()).DebugContext(r.Context(), "auth.completed", "origin_valid", true)
		}
		mux.ServeHTTP(w, r)
	}), slog.Default().Handler())
}
func (a *App) api(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, reason := a.auth.sessionWithReason(r)
		if s == nil {
			authRejected(r, reason)
			problem(w, 401, "Bitte erneut anmelden.")
			return
		}
		if r.Method != "GET" && r.Header.Get("X-CSRF-Token") != s.CSRF {
			authRejected(r, "csrf_invalid")
			problem(w, 403, "Ungültige Sitzung.")
			return
		}
		requestLogger(r.Context()).DebugContext(r.Context(), "auth.completed", "authenticated", true, "authorized", true)
		if r.Method != "GET" {
			requestLogger(r.Context()).DebugContext(r.Context(), "auth.completed", "csrf_valid", true)
		}
		next(w, r, s.User)
	}
}
func (a *App) list(w http.ResponseWriter, r *http.Request, u string) {
	started := time.Now()
	storageStarted(r.Context(), "list_conversations", 0)
	cs, err := a.store.List(u)
	storageCompleted(r.Context(), "list_conversations", started, len(cs), err)
	if err != nil {
		logFailure(r.Context(), "list_conversations", err)
		problem(w, 500, "Chats konnten nicht geladen werden.")
		return
	}
	requestOutcome(r.Context(), "complete", "", "")
	writeJSON(w, 200, cs)
}
func (a *App) create(w http.ResponseWriter, r *http.Request, u string) {
	var v struct {
		// Accept legacy clients; all new replies are German regardless of this field.
		Language string `json:"language"`
		Thinking string `json:"thinking"`
	}
	if !decode(w, r, &v) {
		return
	}
	if v.Thinking != "quick" && v.Thinking != "thoughtful" {
		requestRejected(r, "invalid_thinking")
		problem(w, 400, "Denkmodus ungültig.")
		return
	}
	now := time.Now().UTC()
	c := &Conversation{ID: opaqueID(), Title: "Neue Frage", Thinking: v.Thinking, Model: a.cfg.Model, Created: now, Updated: now, Messages: []Message{}}
	requestLogger(r.Context()).DebugContext(r.Context(), "input.validated", "mode", v.Thinking)
	if err := a.saveConversation(r.Context(), "create_conversation", u, c); err != nil {
		requestOutcome(r.Context(), "failed", "failed", "")
		logFailure(r.Context(), "create_conversation", err)
		problem(w, 500, "Chat konnte nicht gespeichert werden.")
		return
	}
	requestOutcome(r.Context(), "complete", "saved", "")
	writeJSON(w, 201, c)
}
func (a *App) get(w http.ResponseWriter, r *http.Request, u string) {
	c, err := a.loadConversation(r.Context(), u, r.PathValue("id"))
	if err != nil {
		a.storeError(w, r, err)
		return
	}
	started := time.Now()
	view, err := renderConversation(c)
	if err != nil {
		logFailureSince(r.Context(), "render_conversation", diagnose("rendering", "render_failed", "render", err), started)
		problem(w, 500, "Chat konnte nicht dargestellt werden.")
		return
	}
	requestLogger(r.Context()).DebugContext(r.Context(), "render.completed", "operation", "render_conversation", "message_count", len(c.Messages), "duration_ms", elapsedMS(started), "result", "success")
	view.Context = a.conversationContext(r.Context(), c)
	requestOutcome(r.Context(), "complete", "", "")
	writeJSON(w, 200, view)
}
func (a *App) remove(w http.ResponseWriter, r *http.Request, u string) {
	if !a.reserve(u) {
		requestRejected(r, "generation_active")
		problem(w, 409, "Bitte zuerst die laufende Antwort stoppen.")
		return
	}
	requestLogger(r.Context()).DebugContext(r.Context(), "generation.admitted", "accepted", true)
	defer a.release(u)
	started := time.Now()
	storageStarted(r.Context(), "delete_conversation", 1)
	err := a.store.Delete(u, r.PathValue("id"))
	storageCompleted(r.Context(), "delete_conversation", started, 1, err)
	if err != nil {
		if !errors.Is(err, errMissing) {
			requestOutcome(r.Context(), "failed", "failed", "")
		}
		a.storeError(w, r, err)
		return
	}
	requestOutcome(r.Context(), "complete", "saved", "")
	w.WriteHeader(204)
}
func (a *App) storeError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errMissing) {
		requestRejected(r, "conversation_missing")
		problem(w, 404, "Chat nicht gefunden.")
	} else {
		logFailure(r.Context(), "access_conversation", err)
		problem(w, 500, "Speicherfehler.")
	}
}
func main() {
	if err := run(); err != nil {
		os.Exit(1)
	}
}
func run() error {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	slog.Info("service.starting", "build", buildRevision())
	started := time.Now()
	cfg, err := config()
	if err != nil {
		logFailureSince(context.Background(), "load_configuration", diagnose("configuration", "invalid_configuration", "startup", err), started)
		return err
	}
	slog.Info("configuration.validated", "backend", cfg.Backend, "generation_timeout_ms", cfg.GenerationTimeout.Milliseconds(), "history_limit_bytes", cfg.MaxHistory, "duration_ms", elapsedMS(started))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	started = time.Now()
	auth, err := newAuth(cfg)
	if err != nil {
		logFailureSince(ctx, "discover_oidc_provider", err, started)
		return err
	}
	slog.Info("oidc.discovery_completed", "duration_ms", elapsedMS(started))
	store := &Store{root: cfg.DataDir}
	started = time.Now()
	if err = store.Recover(); err != nil {
		logFailureSince(ctx, "recover_conversations", err, started)
		return err
	}
	slog.Info("storage.recovery_completed", "duration_ms", elapsedMS(started))
	a := &App{cfg: cfg, store: store, auth: auth, client: inferenceClient(cfg.GenerationTimeout), active: map[string]bool{}}
	srv := &http.Server{Addr: cfg.Listen, Handler: a.routes(), ErrorLog: log.New(safeHTTPErrorWriter{}, "", 0), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384, BaseContext: func(_ net.Listener) context.Context { return ctx }}
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		logFailure(ctx, "listen_http", err)
		return err
	}
	slog.Info("service.listening", "build", buildRevision())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(listener) }()
	select {
	case err = <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		logFailure(ctx, "listen_http", err)
		return err
	case <-ctx.Done():
		started := time.Now()
		slog.Info("service.shutdown_started")
		shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdown); err != nil {
			logFailureSince(shutdown, "shutdown_http", err, started)
			return err
		}
		slog.Info("service.shutdown_completed", "duration_ms", elapsedMS(started))
		return nil
	}
}

// net/http error output may include a panic value, stack, or remote address.
// The request recorder reports the correlated failure first.
type safeHTTPErrorWriter struct{}

func (safeHTTPErrorWriter) Write(p []byte) (int, error) {
	slog.Error("http.server_error")
	return len(p), nil
}
