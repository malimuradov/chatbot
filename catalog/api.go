package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// Server exposes the read-only catalog API. It has no authentication, so main
// refuses to bind it to anything except loopback.
type Server struct {
	store *Store
	mux   *http.ServeMux
}

// NewServer builds the route table.
func NewServer(st *Store) *Server {
	s := &Server{store: st, mux: http.NewServeMux()}
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /v1/stats", s.handleStats)
	s.mux.HandleFunc("POST /v1/lookup", s.handleLookup)
	s.mux.HandleFunc("GET /v1/parts", s.handleParts)
	s.mux.HandleFunc("GET /v1/parts/{id}", s.handlePart)
	s.mux.HandleFunc("GET /v1/dictionary", s.handleDictionary)
	return s
}

// Handler returns the route table.
func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":    "ok",
		"rows":      s.store.Stats.Rows,
		"parts":     s.store.Stats.Parts,
		"loaded_at": s.store.Stats.LoadedAt,
	})
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.store.Stats)
}

type lookupRequest struct {
	Text  string `json:"text"`
	Limit int    `json:"limit,omitempty"`
}

func (s *Server) handleLookup(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var in lookupRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		if errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "empty JSON body")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	in.Text = strings.TrimSpace(in.Text)
	if in.Text == "" {
		writeError(w, http.StatusBadRequest, "text is required")
		return
	}
	writeJSON(w, http.StatusOK, s.store.Lookup(in.Text, in.Limit))
}

func (s *Server) handleParts(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		q = strings.TrimSpace(r.URL.Query().Get("brand") + " " +
			r.URL.Query().Get("model") + " " + r.URL.Query().Get("year"))
	}
	if q == "" {
		writeError(w, http.StatusBadRequest, "q is required")
		return
	}
	limit, err := intParam(r, "limit", 5)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.store.Lookup(q, limit))
}

func (s *Server) handlePart(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	i, ok := s.store.ByID[id]
	if !ok {
		writeError(w, http.StatusNotFound, "part not found")
		return
	}
	writeJSON(w, http.StatusOK, itemView(s.store.Parts[i]))
}

func (s *Server) handleDictionary(w http.ResponseWriter, r *http.Request) {
	if s.store.Dict == nil {
		writeError(w, http.StatusNotFound, "dictionary not loaded")
		return
	}
	writeJSON(w, http.StatusOK, s.store.Dict)
}

func intParam(r *http.Request, name string, def int) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 || n > 100 {
		return 0, errors.New(name + " must be an integer between 1 and 100")
	}
	return n, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
