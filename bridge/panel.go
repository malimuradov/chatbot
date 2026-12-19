package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"chatbot/bridge/internal/dbapi"
)

//go:embed web/admin.html
var adminWebFS embed.FS

// ValidateAdminAddr accepts only a literal 127.0.0.1 listen address. The
// admin panel must never be reachable from a LAN interface or a wildcard bind.
func ValidateAdminAddr(addr string) error {
	addr = strings.TrimSpace(addr)
	host, portRaw, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("ADMIN_LISTEN_ADDR must be host:port: %w", err)
	}
	if host != "127.0.0.1" {
		return fmt.Errorf("ADMIN_LISTEN_ADDR must bind exactly 127.0.0.1 (got %q)", host)
	}
	port, err := strconv.Atoi(portRaw)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("ADMIN_LISTEN_ADDR has invalid port %q", portRaw)
	}
	return nil
}

type panelSession struct {
	csrf    string
	expires time.Time
}

// AdminPanel is the loopback-only admin UI with cookie/Bearer auth, CSRF
// protection for cookie-authenticated POSTs, SSE, and a gated DB write screen.
type AdminPanel struct {
	Engine   *Engine
	Token    string
	Addr     string
	DBConfig dbapi.Config
	Approver string
	Hub      *Hub
	Masker   *Masker

	tmpl *template.Template

	mu       sync.Mutex
	sessions map[string]panelSession
	writes   map[string]*pendingWrite
	order    []string
	seq      uint64
	now      func() time.Time
	seqNum   uint64
}

type pendingWrite struct {
	ID           string    `json:"id"`
	Method       string    `json:"method"`
	Path         string    `json:"path"`
	Body         string    `json:"body"`
	ContentType  string    `json:"content_type"`
	ContentHash  string    `json:"content_hash"`
	CreatedAt    time.Time `json:"created_at"`
	Confirmed    bool      `json:"confirmed"`
	Done         bool      `json:"done"`
	StatusCode   int       `json:"status_code,omitempty"`
	ResponseBody string    `json:"response_body,omitempty"`
	Error        string    `json:"error,omitempty"`
	BodyBytes    []byte    `json:"-"`
}

type panelAuth struct {
	bearer bool
	csrf   string
}

// NewAdminPanel validates loopback binding and mandatory token, then wires the
// HTTP handler. It does not open a socket; call Listen for that.
func NewAdminPanel(engine *Engine, token, addr string, dbCfg dbapi.Config) (*AdminPanel, error) {
	if engine == nil {
		return nil, errors.New("admin panel: engine is required")
	}
	if err := ValidateAdminAddr(addr); err != nil {
		return nil, err
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errors.New("admin panel: ADMIN_TOKEN is required")
	}
	if len(token) < minAdminTokenLen {
		return nil, fmt.Errorf("admin panel: ADMIN_TOKEN must be at least %d characters", minAdminTokenLen)
	}
	data, err := adminWebFS.ReadFile("web/admin.html")
	if err != nil {
		return nil, err
	}
	tmpl, err := template.New("admin").Parse(string(data))
	if err != nil {
		return nil, fmt.Errorf("admin template: %w", err)
	}
	p := &AdminPanel{
		Engine: engine, Token: token, Addr: addr, DBConfig: dbCfg,
		Hub: engine.hub, Masker: engine.masker,
		tmpl:     tmpl,
		sessions: make(map[string]panelSession),
		writes:   make(map[string]*pendingWrite),
		now:      time.Now,
	}
	if p.Hub == nil {
		p.Hub = NewHub(p.Masker, engine.log, 500)
	}
	if p.Masker == nil {
		p.Masker = NewMasker()
	}
	if approver := strings.TrimSpace(getUsername()); approver != "" {
		p.Approver = approver
	} else {
		p.Approver = "admin-panel"
	}
	return p, nil
}

func getUsername() string {
	for _, n := range []string{"USERNAME", "USER"} {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

// Handler returns the complete HTTP handler.
func (p *AdminPanel) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /login", p.handleLogin)
	mux.HandleFunc("GET /{$}", p.auth(p.handleIndex))
	mux.HandleFunc("GET /events", p.auth(p.handleEvents))
	mux.HandleFunc("GET /api/state", p.auth(p.handleState))
	mux.HandleFunc("POST /api/settings/manual", p.auth(p.handleManual))
	mux.HandleFunc("POST /api/settings/delay", p.auth(p.handleDefaultDelay))
	mux.HandleFunc("POST /api/dialogs/{id}/hold", p.auth(p.handleHold))
	mux.HandleFunc("POST /api/dialogs/{id}/resume", p.auth(p.handleResume))
	mux.HandleFunc("POST /api/dialogs/{id}/send-now", p.auth(p.handleSendNow))
	mux.HandleFunc("POST /api/dialogs/{id}/regenerate", p.auth(p.handleRegenerate))
	mux.HandleFunc("POST /api/dialogs/{id}/edit", p.auth(p.handleEdit))
	mux.HandleFunc("POST /api/dialogs/{id}/delete-part", p.auth(p.handleDeletePart))
	mux.HandleFunc("POST /api/dialogs/{id}/delay", p.auth(p.handleDialogsDelay))
	mux.HandleFunc("GET /api/db/write-requests", p.auth(p.handleListWrites))
	mux.HandleFunc("POST /api/db/write-requests", p.auth(p.handleCreateWrite))
	mux.HandleFunc("POST /api/db/write-requests/{id}/confirm", p.auth(p.handleConfirmWrite))
	return mux
}

// Listen opens the loopback listener. Any non-loopback address is rejected
// before net.Listen is called.
func (p *AdminPanel) Listen() (net.Listener, error) {
	if p == nil {
		return nil, errors.New("admin panel is nil")
	}
	if err := ValidateAdminAddr(p.Addr); err != nil {
		return nil, err
	}
	host, _, _ := net.SplitHostPort(p.Addr)
	if host != "127.0.0.1" {
		return nil, fmt.Errorf("refusing to listen on non-loopback host %q", host)
	}
	ln, err := net.Listen("tcp4", p.Addr)
	if err != nil {
		return nil, err
	}
	if tcp, ok := ln.Addr().(*net.TCPAddr); !ok || !tcp.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		_ = ln.Close()
		return nil, fmt.Errorf("refusing non-loopback listener %v", ln.Addr())
	}
	return ln, nil
}

// Serve runs the HTTP server on an already opened loopback listener until ctx
// is cancelled.
func (p *AdminPanel) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           p.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      0, // SSE keeps the response open
		IdleTimeout:       60 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func (p *AdminPanel) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !sameOriginRequest(r) {
		http.Error(w, "cross-origin login rejected", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		p.renderLogin(w, http.StatusBadRequest, "Некорректная форма")
		return
	}
	token := strings.TrimSpace(r.FormValue("token"))
	if subtle.ConstantTimeCompare([]byte(token), []byte(p.Token)) != 1 {
		p.renderLogin(w, http.StatusUnauthorized, "Неверный токен")
		return
	}
	sid := randomHex(32)
	csrf := randomHex(32)
	exp := p.now().Add(12 * time.Hour)
	p.mu.Lock()
	p.cleanupSessionsLocked()
	p.sessions[sid] = panelSession{csrf: csrf, expires: exp}
	p.mu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name: "bridge_admin", Value: sid, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, MaxAge: 12 * 60 * 60,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func randomHex(n int) string {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		// Crypto/rand failing should not produce an empty predictable token.
		panic("crypto/rand: " + err.Error())
	}
	return hex.EncodeToString(raw)
}

func (p *AdminPanel) cleanupSessionsLocked() {
	now := p.now()
	for id, s := range p.sessions {
		if now.After(s.expires) {
			delete(p.sessions, id)
		}
	}
}

func (p *AdminPanel) authenticate(r *http.Request) (panelAuth, bool) {
	if h := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(h), "bearer ") {
		tok := strings.TrimSpace(h[len("Bearer "):])
		if tok != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(p.Token)) == 1 {
			return panelAuth{bearer: true}, true
		}
		return panelAuth{}, false
	}
	c, err := r.Cookie("bridge_admin")
	if err != nil || c.Value == "" {
		return panelAuth{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.sessions[c.Value]
	if !ok || p.now().After(s.expires) {
		delete(p.sessions, c.Value)
		return panelAuth{}, false
	}
	return panelAuth{csrf: s.csrf}, true
}

func (p *AdminPanel) auth(next func(http.ResponseWriter, *http.Request, panelAuth)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a, ok := p.authenticate(r)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="bridge-admin"`)
			if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/events" {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized: ADMIN_TOKEN required")
				return
			}
			p.renderLogin(w, http.StatusUnauthorized, "Требуется токен администратора")
			return
		}
		if r.Method == http.MethodPost && !a.bearer {
			if !sameOriginRequest(r) {
				writeJSONError(w, http.StatusForbidden, "csrf: cross-origin request rejected")
				return
			}
			got := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
			if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(a.csrf)) != 1 {
				writeJSONError(w, http.StatusForbidden, "csrf: missing or invalid X-CSRF-Token")
				return
			}
		}
		next(w, r, a)
	}
}

// sameOriginRequest rejects requests that declare a foreign Origin/Referer.
// Requests without either header (curl/tests) are allowed; cookie POSTs still
// need the secret X-CSRF-Token header, which cross-site forms cannot set.
func sameOriginRequest(r *http.Request) bool {
	hostMatches := func(rawURL string) bool {
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" {
			return true
		}
		u, err := url.Parse(rawURL)
		if err != nil || u.Host == "" {
			return false
		}
		return strings.EqualFold(u.Host, r.Host)
	}
	if !hostMatches(r.Header.Get("Origin")) {
		return false
	}
	if ref := strings.TrimSpace(r.Header.Get("Referer")); ref != "" && !hostMatches(ref) {
		return false
	}
	return true
}

const loginPageHTML = `<!doctype html>
<html lang="ru"><head><meta charset="utf-8"><title>Bridge admin — вход</title>
<style>body{font-family:system-ui,sans-serif;background:#111;color:#eee;display:grid;place-items:center;height:100vh;margin:0}
form{background:#1d1d1d;padding:24px;border-radius:10px;min-width:300px;box-shadow:0 8px 30px #0008}
input{width:100%;padding:10px;margin:10px 0;box-sizing:border-box;background:#111;color:#eee;border:1px solid #444;border-radius:6px}
button{width:100%;padding:10px;background:#2f7d32;color:#fff;border:0;border-radius:6px;cursor:pointer}.err{color:#ff8a80}</style></head>
<body><form method="post" action="/login"><h2>Bridge admin</h2><p class="err">%ERR%</p>
<label>ADMIN_TOKEN<input type="password" name="token" autocomplete="current-password" autofocus required></label>
<button type="submit">Войти</button></form></body></html>`

func (p *AdminPanel) renderLogin(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, strings.Replace(loginPageHTML, "%ERR%", template.HTMLEscapeString(msg), 1))
}

func (p *AdminPanel) handleIndex(w http.ResponseWriter, r *http.Request, a panelAuth) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Bearer-authenticated requests get an empty CSRF meta; API calls using
	// Bearer do not need it. Cookie sessions get their per-session token.
	if err := p.tmpl.Execute(w, map[string]any{"CSRF": a.csrf}); err != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
	}
}

func (p *AdminPanel) handleState(w http.ResponseWriter, r *http.Request, _ panelAuth) {
	writeJSON(w, http.StatusOK, p.Engine.Snapshot())
}

func (p *AdminPanel) handleEvents(w http.ResponseWriter, r *http.Request, _ panelAuth) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, cancel := p.Hub.Subscribe()
	defer cancel()

	// Subscribe first, then send the snapshot, so no event is lost between
	// snapshot and live stream.
	if err := writeSSE(w, "snapshot", json.RawMessage(p.Engine.SnapshotJSON())); err != nil {
		return
	}
	// Recent tail lets a reloaded panel show recent steps immediately.
	if tail := p.Hub.Recent(); len(tail) > 0 {
		if err := writeSSE(w, "tail", tail); err != nil {
			return
		}
	}
	flusher.Flush()

	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if err := writeSSE(w, "step", ev); err != nil {
				return
			}
			flusher.Flush()
		case <-ping.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func writeSSE(w io.Writer, event string, data any) error {
	var raw []byte
	switch v := data.(type) {
	case json.RawMessage:
		raw = v
	case []byte:
		raw = v
	default:
		var err error
		raw, err = json.Marshal(v)
		if err != nil {
			return err
		}
	}
	// One JSON document per data line; compact so no embedded newlines.
	raw = bytes.ReplaceAll(raw, []byte("\n"), []byte(" "))
	_, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw)
	return err
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": msg})
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	// Reject trailing garbage.
	if dec.More() {
		return errors.New("unexpected trailing JSON")
	}
	return nil
}

func (p *AdminPanel) actionResult(w http.ResponseWriter, err error) {
	if err != nil {
		msg := err.Error()
		status := http.StatusBadRequest
		if strings.Contains(msg, "not found") {
			status = http.StatusNotFound
		}
		writeJSONError(w, status, msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": p.Engine.Snapshot()})
}

func (p *AdminPanel) handleHold(w http.ResponseWriter, r *http.Request, _ panelAuth) {
	p.actionResult(w, p.Engine.Hold(r.PathValue("id")))
}
func (p *AdminPanel) handleResume(w http.ResponseWriter, r *http.Request, _ panelAuth) {
	p.actionResult(w, p.Engine.Resume(r.PathValue("id")))
}
func (p *AdminPanel) handleSendNow(w http.ResponseWriter, r *http.Request, _ panelAuth) {
	p.actionResult(w, p.Engine.SendNow(r.PathValue("id")))
}
func (p *AdminPanel) handleRegenerate(w http.ResponseWriter, r *http.Request, _ panelAuth) {
	var req struct {
		Hint string `json:"hint"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSONBody(w, r, &req); err != nil && !errors.Is(err, io.EOF) {
			writeJSONError(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
	}
	p.actionResult(w, p.Engine.Regenerate(r.PathValue("id"), req.Hint))
}
func (p *AdminPanel) handleEdit(w http.ResponseWriter, r *http.Request, _ panelAuth) {
	var req struct {
		PartID string `json:"part_id"`
		Text   string `json:"text"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	p.actionResult(w, p.Engine.EditPart(context.Background(), r.PathValue("id"), req.PartID, req.Text))
}
func (p *AdminPanel) handleDeletePart(w http.ResponseWriter, r *http.Request, _ panelAuth) {
	var req struct {
		PartID string `json:"part_id"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	p.actionResult(w, p.Engine.DeletePart(r.PathValue("id"), req.PartID))
}
func (p *AdminPanel) handleDialogsDelay(w http.ResponseWriter, r *http.Request, _ panelAuth) {
	var req struct {
		DelayS *int `json:"delay_s"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil || req.DelayS == nil {
		writeJSONError(w, http.StatusBadRequest, "delay_s is required")
		return
	}
	p.actionResult(w, p.Engine.SetDelay(r.PathValue("id"), *req.DelayS))
}
func (p *AdminPanel) handleManual(w http.ResponseWriter, r *http.Request, _ panelAuth) {
	var req struct {
		ManualOnly *bool `json:"manual_only"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil || req.ManualOnly == nil {
		writeJSONError(w, http.StatusBadRequest, "manual_only is required")
		return
	}
	p.actionResult(w, p.Engine.SetManualOnly(*req.ManualOnly))
}
func (p *AdminPanel) handleDefaultDelay(w http.ResponseWriter, r *http.Request, _ panelAuth) {
	var req struct {
		DelayS *int `json:"delay_s"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil || req.DelayS == nil {
		writeJSONError(w, http.StatusBadRequest, "delay_s is required")
		return
	}
	p.actionResult(w, p.Engine.SetDefaultDelay(*req.DelayS))
}

// ---- DB write approval screen ----

func (p *AdminPanel) handleListWrites(w http.ResponseWriter, r *http.Request, _ panelAuth) {
	p.mu.Lock()
	list := make([]pendingWrite, 0, len(p.order))
	for i := len(p.order) - 1; i >= 0; i-- {
		if pw := p.writes[p.order[i]]; pw != nil {
			list = append(list, *pw)
		}
	}
	p.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"db_write_enabled": p.DBConfig.Enabled() && p.DBConfig.Mode == dbapi.ModeReadWrite, "requests": list})
}

func (p *AdminPanel) handleCreateWrite(w http.ResponseWriter, r *http.Request, _ panelAuth) {
	if !p.DBConfig.Enabled() || p.DBConfig.Mode != dbapi.ModeReadWrite {
		writeJSONError(w, http.StatusBadRequest, "DB writes require DB_API_URL, DB_API_KEY and DB_MODE=read_write")
		return
	}
	var req struct {
		Method      string `json:"method"`
		Path        string `json:"path"`
		Body        string `json:"body"`
		ContentType string `json:"content_type"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		writeJSONError(w, http.StatusBadRequest, "method must be POST, PUT, PATCH or DELETE")
		return
	}
	path := strings.TrimSpace(req.Path)
	if path == "" || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		writeJSONError(w, http.StatusBadRequest, "path must start with a single /")
		return
	}
	if int64(len(req.Body)) > dbapi.MaxWriteBodyBytes {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("body exceeds %d bytes", dbapi.MaxWriteBodyBytes))
		return
	}
	ct := strings.TrimSpace(req.ContentType)
	if ct == "" {
		ct = "application/json"
	}
	if strings.ContainsAny(ct, "\r\n") {
		writeJSONError(w, http.StatusBadRequest, "content_type must not contain line breaks")
		return
	}
	body := []byte(req.Body)
	p.mu.Lock()
	p.seq++
	id := fmt.Sprintf("w%d", p.seq)
	pw := &pendingWrite{
		ID: id, Method: method, Path: path, Body: req.Body, BodyBytes: body,
		ContentType: ct, ContentHash: dbapi.ContentHash(method, path, body),
		CreatedAt: p.now().UTC(),
	}
	p.writes[id] = pw
	p.order = append(p.order, id)
	// Keep the preview list bounded.
	for len(p.order) > 50 {
		old := p.order[0]
		p.order = p.order[1:]
		delete(p.writes, old)
	}
	out := *pw
	p.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

// confirmedWriteGate implements dbapi.ApprovalGate for one exact human-clicked
// content hash. It refuses any request whose hash/method/path/body differs from
// what the panel displayed and confirmed.
type confirmedWriteGate struct {
	req      dbapi.ApprovalRequest
	approver string
}

func (g confirmedWriteGate) Approve(ctx context.Context, req dbapi.ApprovalRequest) (dbapi.Approval, error) {
	if err := ctx.Err(); err != nil {
		return dbapi.Approval{}, err
	}
	if req.ContentHash != g.req.ContentHash || req.Method != g.req.Method || req.Path != g.req.Path || !bytes.Equal(req.Body, g.req.Body) {
		return dbapi.Approval{}, fmt.Errorf("%w: confirmed content does not match the write request", dbapi.ErrApprovalDenied)
	}
	if strings.TrimSpace(g.approver) == "" {
		return dbapi.Approval{}, fmt.Errorf("%w: approver is required", dbapi.ErrApprovalDenied)
	}
	return dbapi.IssueApproval(req, g.approver, time.Now())
}

func (p *AdminPanel) handleConfirmWrite(w http.ResponseWriter, r *http.Request, a panelAuth) {
	var req struct {
		Confirm bool `json:"confirm"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil || !req.Confirm {
		writeJSONError(w, http.StatusBadRequest, "confirm=true is required")
		return
	}
	if !p.DBConfig.Enabled() || p.DBConfig.Mode != dbapi.ModeReadWrite {
		writeJSONError(w, http.StatusBadRequest, "DB_MODE=read_write is required for writing")
		return
	}
	id := r.PathValue("id")
	p.mu.Lock()
	pw := p.writes[id]
	if pw == nil {
		p.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "write request not found")
		return
	}
	if pw.Done {
		p.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "write request was already executed")
		return
	}
	// Copy exact bytes for the writer; do not allow concurrent execution.
	if pw.Confirmed {
		p.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "write request is already being confirmed")
		return
	}
	pw.Confirmed = true
	writeReq := dbapi.WriteRequest{Method: pw.Method, Path: pw.Path, Body: append([]byte(nil), pw.BodyBytes...), ContentType: pw.ContentType}
	approvalReq := dbapi.ApprovalRequest{Method: pw.Method, Path: pw.Path, Body: append([]byte(nil), pw.BodyBytes...), ContentHash: pw.ContentHash}
	p.mu.Unlock()

	approver := p.Approver
	if approver == "" {
		approver = "admin"
	}
	gate := confirmedWriteGate{req: approvalReq, approver: approver}
	writer, err := dbapi.NewWriter(p.DBConfig, gate)
	var resp dbapi.Response
	if err == nil {
		resp, err = writer.Write(r.Context(), writeReq)
	}

	p.mu.Lock()
	if err != nil {
		pw.Done = true
		pw.Error = p.Masker.Shorten(err.Error(), 300)
	} else {
		pw.Done = true
		pw.StatusCode = resp.StatusCode
		pw.ResponseBody = p.Masker.Shorten(string(resp.Body), 300)
	}
	out := *pw
	p.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": pwError(out.Error), "request": out})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "request": out})
}

func pwError(s string) string { return s }
