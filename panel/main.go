package main

import (
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

//go:embed index.html
var indexHTML []byte

type panelServer struct {
	m    *Manager
	addr string
}

type actionRequest struct {
	Name   string `json:"name"`
	Action string `json:"action"`
}

type askRequest struct {
	Text string `json:"text"`
}

func main() {
	log.SetFlags(log.LstdFlags)
	addr := flag.String("addr", envOr("PANEL_ADDR", "127.0.0.1:18095"), "listen address (loopback only)")
	rootFlag := flag.String("root", envOr("PANEL_ROOT", ""), "project root (auto-detected by default)")
	autostart := flag.Bool("autostart", envOr("PANEL_AUTOSTART", "") == "1", "start chatbot, catalog and bridge on launch")
	flag.Parse()

	if err := requireLoopback(*addr); err != nil {
		log.Fatalf("panel: %v", err)
	}
	root := resolveRoot(*rootFlag)
	m, err := newManager(root)
	if err != nil {
		log.Fatalf("panel: %v", err)
	}
	if *autostart {
		resp := m.Do("all", "start")
		log.Printf("panel: autostart: %s", resp.Message)
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           (&panelServer{m: m, addr: *addr}).handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Printf("panel: root=%s; listening http://%s", root, *addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("panel: %v", err)
	}
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func resolveRoot(flagValue string) string {
	var candidates []string
	seen := map[string]struct{}{}
	add := func(p string) {
		if strings.TrimSpace(p) == "" {
			return
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return
		}
		abs = filepath.Clean(abs)
		if _, ok := seen[abs]; ok {
			return
		}
		seen[abs] = struct{}{}
		candidates = append(candidates, abs)
	}
	add(flagValue)
	add(os.Getenv("PANEL_ROOT"))
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		add(dir)
		add(filepath.Dir(dir))
	}
	if wd, err := os.Getwd(); err == nil {
		add(wd)
		add(filepath.Dir(wd))
	}
	isRoot := func(dir string) bool {
		for _, sub := range []string{"bot", "bridge", "catalog"} {
			st, err := os.Stat(filepath.Join(dir, sub))
			if err != nil || !st.IsDir() {
				return false
			}
		}
		return true
	}
	for _, c := range candidates {
		if isRoot(c) {
			return c
		}
	}
	if len(candidates) > 0 {
		return candidates[0]
	}
	return "."
}

func requireLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("некорректный адрес %q: %w", addr, err)
	}
	switch host {
	case "127.0.0.1", "::1", "localhost":
		return nil
	default:
		return fmt.Errorf("панель без авторизации должна слушать только loopback (127.0.0.1, ::1 или localhost), получено %q", host)
	}
}

func (s *panelServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/api/action", s.handleAction)
	mux.HandleFunc("/api/logs", s.handleLogs)
	mux.HandleFunc("/api/ask", s.handleAsk)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		mux.ServeHTTP(w, r)
	})
}

func (s *panelServer) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy",
		"default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src 'self' data:; connect-src 'self'")
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(indexHTML)
}

func (s *panelServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	writeJSON(w, http.StatusOK, s.m.Status(s.addr))
}

func (s *panelServer) handleAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "message": "method not allowed"})
		return
	}
	var req actionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "некорректный запрос: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.Name) == "" || strings.TrimSpace(req.Action) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "нужны name и action"})
		return
	}
	if err := s.m.assertKnown(req.Name, req.Action); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s.m.Do(req.Name, req.Action))
}

func (s *panelServer) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	lines, _ := strconv.Atoi(r.URL.Query().Get("lines"))
	text, ok := s.m.Logs(name, lines)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "неизвестный сервис"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name, "text": text})
}

func (s *panelServer) handleAsk(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, AskResult{Error: "method not allowed"})
		return
	}
	var req askRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, AskResult{Error: "некорректный запрос: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s.m.Ask(req.Text))
}

func decodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}
