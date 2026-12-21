package server

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/samuel-adekunle/council/internal/catalog"
	"github.com/samuel-adekunle/council/internal/engine"
	"github.com/samuel-adekunle/council/internal/store"
)

var loopbackOriginHosts = map[string]struct{}{
	"127.0.0.1": {},
	"localhost": {},
	"::1":       {},
}

type allowedOrigin struct {
	scheme string
	host   string
	port   string
}

func normalizePort(scheme, port string) string {
	if port != "" {
		return port
	}
	if scheme == "https" {
		return "443"
	}
	if scheme == "http" {
		return "80"
	}
	return ""
}

func parseAllowedOrigins(raw string) []allowedOrigin {
	var out []allowedOrigin
	for _, entry := range strings.Split(raw, ",") {
		s := strings.TrimSpace(entry)
		if s == "" {
			continue
		}
		s = strings.TrimSuffix(s, "/")
		parsed, err := url.Parse(s)
		if err != nil || parsed.Opaque != "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
			log.Printf("server: warning: ignoring malformed COUNCIL_ALLOWED_ORIGINS entry %q", entry)
			continue
		}
		scheme := strings.ToLower(parsed.Scheme)
		host := strings.ToLower(strings.Trim(parsed.Hostname(), "[]"))
		if scheme != "https" || host == "" {
			log.Printf("server: warning: ignoring COUNCIL_ALLOWED_ORIGINS entry %q (must be https://host[:port])", entry)
			continue
		}
		out = append(out, allowedOrigin{
			scheme: scheme,
			host:   host,
			port:   normalizePort(scheme, parsed.Port()),
		})
	}
	return out
}

func (s *Server) isAllowedOrigin(r *http.Request) bool {
	secFetchSite := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if secFetchSite != "" && secFetchSite != "same-origin" && secFetchSite != "none" {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		parsed, err := url.Parse(origin)
		if err != nil || parsed.Opaque != "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Host == "" {
			return false
		}
		scheme := strings.ToLower(parsed.Scheme)
		host := strings.ToLower(strings.Trim(parsed.Hostname(), "[]"))
		port := normalizePort(scheme, parsed.Port())
		for _, ao := range s.allowedOrigins {
			if scheme == ao.scheme && host == ao.host && port == ao.port {
				return true
			}
		}
		if scheme != "http" && scheme != "https" {
			return false
		}
		if _, ok := loopbackOriginHosts[host]; !ok {
			return false
		}
	}
	return true
}

func (s *Server) requireSameOrigin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isAllowedOrigin(r) {
			writeError(w, http.StatusForbidden, "forbidden cross-origin request")
			return
		}
		next(w, r)
	}
}

func isJSONContentType(r *http.Request) bool {
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	return strings.EqualFold(mediaType, "application/json")
}

//go:embed static/*
var staticFiles embed.FS

// Server wires HTTP API routes, SSE streaming, and embedded static assets.
type Server struct {
	Manager        *engine.Manager
	allowedOrigins []allowedOrigin
	mux            *http.ServeMux
}

// New builds the HTTP server handler.
func New(mgr *engine.Manager) *Server {
	s := &Server{
		Manager:        mgr,
		allowedOrigins: parseAllowedOrigins(os.Getenv("COUNCIL_ALLOWED_ORIGINS")),
		mux:            http.NewServeMux(),
	}
	s.routes()
	return s
}

func splitRequestHost(rawHost string) (string, string, bool) {
	rawHost = strings.TrimSpace(rawHost)
	if rawHost == "" || strings.ContainsAny(rawHost, "@/?#\\ \t\r\n") {
		return "", "", false
	}
	if h, p, err := net.SplitHostPort(rawHost); err == nil {
		return strings.ToLower(strings.Trim(h, "[]")), p, h != ""
	}
	if strings.HasPrefix(rawHost, "[") && strings.HasSuffix(rawHost, "]") {
		inner := strings.Trim(rawHost, "[]")
		if net.ParseIP(inner) == nil {
			return "", "", false
		}
		return strings.ToLower(inner), "", true
	}
	return strings.ToLower(rawHost), "", true
}

func (s *Server) isAllowedHost(r *http.Request) bool {
	host, port, ok := splitRequestHost(r.Host)
	if !ok {
		return false
	}
	if _, isLoopback := loopbackOriginHosts[host]; isLoopback {
		return true
	}
	for _, ao := range s.allowedOrigins {
		if host != ao.host {
			continue
		}
		if port == "" || port == ao.port {
			return true
		}
	}
	return false
}

func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	if !s.isAllowedHost(r) {
		writeError(w, http.StatusForbidden, "forbidden host header")
		return
	}
	s.mux.ServeHTTP(w, r)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("GET /api/models", s.handleModels)
	s.mux.HandleFunc("GET /api/debates", s.handleListDebates)
	s.mux.HandleFunc("POST /api/debates", s.requireSameOrigin(s.handleStartDebate))
	s.mux.HandleFunc("GET /api/debates/{id}", s.handleGetDebate)
	s.mux.HandleFunc("GET /api/debates/{id}/stream", s.handleStream)
	s.mux.HandleFunc("POST /api/debates/{id}/pause", s.requireSameOrigin(s.handlePause))
	s.mux.HandleFunc("POST /api/debates/{id}/next", s.requireSameOrigin(s.handleNext))
	s.mux.HandleFunc("POST /api/debates/{id}/synthesize", s.requireSameOrigin(s.handleSynthesize))
	s.mux.HandleFunc("POST /api/debates/{id}/cancel", s.requireSameOrigin(s.handleCancel))
	s.mux.HandleFunc("DELETE /api/debates/{id}", s.requireSameOrigin(s.handleDelete))
	s.mux.HandleFunc("GET /api/debates/{id}/export.md", s.handleExportMD)

	sub, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic(err)
	}
	fileServer := http.FileServer(http.FS(sub))
	s.mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p == "" {
			r2 := r.Clone(r.Context())
			r2.URL.Path = "/"
			fileServer.ServeHTTP(w, r2)
			return
		}
		if _, err := fs.Stat(sub, p); err == nil {
			fileServer.ServeHTTP(w, r)
			return
		}
		// SPA fallback for client routes.
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			data, err := fs.ReadFile(sub, "index.html")
			if err == nil {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write(data)
				return
			}
		}
		http.NotFound(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "service": "council"})
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	cat, err := s.Manager.Loader.Load(r.Context(), true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if cat == nil {
		cat = &catalog.CatalogResponse{Models: []catalog.ModelSpec{}, Presets: []catalog.Preset{}}
	}
	writeJSON(w, http.StatusOK, cat)
}

func (s *Server) handleListDebates(w http.ResponseWriter, r *http.Request) {
	list, err := s.Manager.Store.ListDebates()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"debates": list})
}

func (s *Server) handleStartDebate(w http.ResponseWriter, r *http.Request) {
	if !isJSONContentType(r) {
		writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	var payload struct {
		Topic      string   `json:"topic"`
		Context    string   `json:"context"`
		Models     []string `json:"models"`
		ChairModel string   `json:"chair_model"`
		Anonymize  *bool    `json:"anonymize"`
		StepByStep bool     `json:"step_by_step"`
		Threshold  *float64 `json:"threshold"`
		MaxRounds  int      `json:"max_rounds"`
		BudgetUSD  *float64 `json:"budget_usd"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&payload); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	req := engine.StartRequest{
		Topic:      strings.TrimSpace(payload.Topic),
		Context:    payload.Context,
		Models:     payload.Models,
		ChairModel: payload.ChairModel,
		Anonymize:  payload.Anonymize,
		StepByStep: payload.StepByStep,
		MaxRounds:  payload.MaxRounds,
	}
	if payload.Threshold != nil {
		v := *payload.Threshold
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v > 1 {
			writeError(w, http.StatusBadRequest, "threshold must be finite and in (0, 1]")
			return
		}
		req.Threshold = v
	}
	if payload.BudgetUSD != nil {
		v := *payload.BudgetUSD
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v > 50 {
			writeError(w, http.StatusBadRequest, "budget_usd must be finite and in (0, 50]")
			return
		}
		req.BudgetUSD = v
	}
	d, err := s.Manager.Start(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, d)
}

func (s *Server) handleGetDebate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	df, err := s.Manager.Store.GetDebateFull(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "debate not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, df)
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	// Subscribe before reading the snapshot so events emitted during the DB read are not missed.
	sub := s.Manager.Subscribe(id)
	defer s.Manager.Unsubscribe(id, sub)

	df, err := s.Manager.Store.GetDebateFull(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "debate not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	snapFrame, err := engine.MarshalEvent(engine.SSEEvent{Type: "snapshot", Data: df})
	if err == nil {
		_, _ = fmt.Fprint(w, snapFrame)
		flusher.Flush()
	}

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		events, closed := sub.Drain()
		for _, ev := range events {
			frame, err := engine.MarshalEvent(ev)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprint(w, frame); err != nil {
				return
			}
			flusher.Flush()
		}
		if closed {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-sub.Notify():
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.Manager.RequestPause(id); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "pause_requested"})
}

func (s *Server) handleNext(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Interjection string `json:"interjection"`
	}
	hasCT := strings.TrimSpace(r.Header.Get("Content-Type")) != ""
	if r.Body != nil && (hasCT || r.ContentLength > 0) {
		if !isJSONContentType(r) {
			writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
			return
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid JSON payload")
			return
		}
	}
	if err := s.Manager.NextRound(id, strings.TrimSpace(body.Interjection)); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "resumed"})
}

func (s *Server) handleSynthesize(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.Manager.SynthesizeNow(id); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "synthesizing"})
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.Manager.Cancel(id); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	waitCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if err := s.Manager.CancelAndWait(waitCtx, id); err != nil {
		writeError(w, http.StatusConflict, "debate cancellation still in progress")
		return
	}
	deleted, err := s.Manager.Store.DeleteDebate(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !deleted {
		writeError(w, http.StatusNotFound, "debate not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func (s *Server) handleExportMD(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	df, err := s.Manager.Store.GetDebateFull(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "debate not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	md := store.ExportMarkdown(df)
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="council-%s.md"`, id))
	_, _ = w.Write([]byte(md))
}
