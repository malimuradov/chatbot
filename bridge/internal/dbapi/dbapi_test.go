package dbapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type gateFunc func(context.Context, ApprovalRequest) (Approval, error)

func (f gateFunc) Approve(ctx context.Context, req ApprovalRequest) (Approval, error) {
	return f(ctx, req)
}

type hit struct {
	Method      string
	Path        string
	RawQuery    string
	Auth        string
	ContentType string
	Body        string
}

type mockServer struct {
	srv     *httptest.Server
	mu      sync.Mutex
	hits    []hit
	handler func(w http.ResponseWriter, r *http.Request, n int)
}

func newMock(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, n int)) *mockServer {
	t.Helper()
	m := &mockServer{handler: handler}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		m.hits = append(m.hits, hit{
			Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery,
			Auth: r.Header.Get("Authorization"), ContentType: r.Header.Get("Content-Type"),
			Body: string(body),
		})
		n := len(m.hits)
		m.mu.Unlock()
		m.handler(w, r, n)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockServer) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.hits)
}

func (m *mockServer) last() hit {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.hits) == 0 {
		return hit{}
	}
	return m.hits[len(m.hits)-1]
}

func TestLoadConfigDefaultsAndMode(t *testing.T) {
	cfg, err := LoadConfigFrom(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != ModeReadOnly || cfg.Enabled() {
		t.Fatalf("defaults = %+v", cfg)
	}
	if _, err := LoadConfigFrom(func(k string) string {
		switch k {
		case "DB_MODE":
			return "sometimes"
		}
		return ""
	}); !errors.Is(err, ErrInvalidMode) {
		t.Fatalf("invalid mode err = %v", err)
	}
	env := map[string]string{
		"DB_API_URL": "http://127.0.0.1:1234/api",
		"DB_API_KEY": "k",
		"DB_MODE":    "read_write",
	}
	cfg, err = LoadConfigFrom(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != ModeReadWrite || !cfg.Enabled() || cfg.BaseURL != env["DB_API_URL"] {
		t.Fatalf("cfg = %+v", cfg)
	}
	if _, err := LoadConfigFrom(func(k string) string {
		if k == "DB_API_URL" {
			return "ftp://example.com"
		}
		return ""
	}); err == nil {
		t.Fatal("invalid DB_API_URL accepted")
	}
	if _, err := LoadConfigFrom(func(k string) string {
		if k == "DB_API_URL" {
			return "http://user:pass@example.com"
		}
		return ""
	}); err == nil {
		t.Fatal("URL with credentials accepted")
	}
}

func TestReadOnlyModeRejectsWriter(t *testing.T) {
	cfg := Config{BaseURL: "http://127.0.0.1:1", APIKey: "k", Mode: ModeReadOnly}
	if _, err := NewWriter(cfg, gateFunc(func(context.Context, ApprovalRequest) (Approval, error) {
		return Approval{}, nil
	})); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("read_only NewWriter err = %v", err)
	}
	// Empty mode defaults to read_only.
	cfg.Mode = ""
	if _, err := NewWriter(cfg, gateFunc(func(context.Context, ApprovalRequest) (Approval, error) {
		return Approval{}, nil
	})); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("empty-mode NewWriter err = %v", err)
	}
	if _, err := NewWriter(Config{BaseURL: "http://127.0.0.1:1", APIKey: "k", Mode: "bogus"}, nil); !errors.Is(err, ErrInvalidMode) {
		t.Fatalf("invalid-mode NewWriter err = %v", err)
	}
	// read_write without a gate is rejected too.
	if _, err := NewWriter(Config{BaseURL: "http://127.0.0.1:1", APIKey: "k", Mode: ModeReadWrite}, nil); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("nil gate err = %v", err)
	}
}

func TestReaderCannotObtainWriterAtCompileTime(t *testing.T) {
	readerType := reflect.TypeOf((*Reader)(nil)).Elem()
	if readerType.NumMethod() != 1 || readerType.Method(0).Name != "Get" {
		t.Fatalf("Reader must expose only Get, got %v", readerType)
	}
	for i := 0; i < readerType.NumMethod(); i++ {
		if strings.Contains(readerType.Method(i).Type.String(), "Writer") {
			t.Fatalf("Reader method exposes Writer: %v", readerType.Method(i))
		}
	}
	writerType := reflect.TypeOf(&Writer{})
	if writerType.Implements(readerType) {
		t.Fatal("Writer must not implement Reader")
	}
	for i := 0; i < writerType.NumMethod(); i++ {
		m := writerType.Method(i)
		if m.Name == "Get" {
			t.Fatal("Writer must not expose the read method")
		}
	}
}

func TestReadRetriesOnlyTransientAndUsesAuth(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, n int) {
		if n == 1 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, `{"items":[1,2]}`)
	})
	r, err := NewReader(Config{
		BaseURL: m.srv.URL, APIKey: "read-secret-key", Mode: ModeReadOnly,
		Timeout: 2 * time.Second, RetryBase: time.Millisecond, ReadAttempts: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	q := url.Values{"limit": {"5"}, "q": {"фара"}}
	resp, err := r.Get(context.Background(), "/items", q)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || string(resp.Body) != `{"items":[1,2]}` {
		t.Fatalf("resp = %+v", resp)
	}
	if m.count() != 2 {
		t.Fatalf("hits = %d, want 2 (500 must be retried once)", m.count())
	}
	last := m.last()
	if last.Method != http.MethodGet || last.Path != "/items" || last.Auth != "Bearer read-secret-key" {
		t.Fatalf("last hit = %+v", last)
	}
	if !strings.Contains(last.RawQuery, "limit=5") || !strings.Contains(last.RawQuery, "q=") {
		t.Fatalf("query = %q", last.RawQuery)
	}

	// 400 is terminal and not retried.
	m2 := newMock(t, func(w http.ResponseWriter, r *http.Request, n int) {
		http.Error(w, "bad", http.StatusBadRequest)
	})
	r2, err := NewReader(Config{BaseURL: m2.srv.URL, APIKey: "secret-read-key-2", Timeout: time.Second, RetryBase: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	_, err = r2.Get(context.Background(), "/items", nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 400 {
		t.Fatalf("400 err = %v", err)
	}
	if m2.count() != 1 {
		t.Fatalf("400 retried: hits = %d", m2.count())
	}
	if strings.Contains(err.Error(), "secret-read-key-2") || strings.Contains(err.Error(), "Bearer") {
		t.Fatalf("error leaked auth: %v", err)
	}
	if m2.last().Auth != "Bearer secret-read-key-2" {
		t.Fatalf("auth header = %q", m2.last().Auth)
	}
}

func TestReadRejectsLargeBodyAndRedirects(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, n int) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), 100))
	})
	r, err := NewReader(Config{BaseURL: m.srv.URL, APIKey: "k", MaxResponseBytes: 10, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Get(context.Background(), "/big", nil); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("big body err = %v", err)
	}
	if m.count() != 1 {
		t.Fatalf("too-large body retried: %d", m.count())
	}

	var targetHits int
	var mu sync.Mutex
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		targetHits++
		mu.Unlock()
		_, _ = io.WriteString(w, "target")
	}))
	defer target.Close()
	redir := newMock(t, func(w http.ResponseWriter, r *http.Request, n int) {
		http.Redirect(w, r, target.URL+"/stolen", http.StatusFound)
	})
	r3, err := NewReader(Config{BaseURL: redir.srv.URL, APIKey: "secret-redirect-key", Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	_, err = r3.Get(context.Background(), "/redirect", nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusFound {
		t.Fatalf("redirect err = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if targetHits != 0 {
		t.Fatal("redirect was followed and leaked auth to another host")
	}
}

func TestReaderRejectsForeignURLs(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, n int) {
		w.WriteHeader(http.StatusOK)
	})
	r, err := NewReader(Config{BaseURL: m.srv.URL, APIKey: "k", Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"", "items", "//evil.example/x", "http://evil.example/x", "/x?y=1", "/x#f"} {
		if _, err := r.Get(context.Background(), p, nil); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("path %q: err = %v", p, err)
		}
	}
	if m.count() != 0 {
		t.Fatalf("invalid paths reached network: %d", m.count())
	}
}

func newTestWriter(t *testing.T, srv *httptest.Server, gate ApprovalGate) (*Writer, string) {
	t.Helper()
	auditPath := filepath.Join(t.TempDir(), "audit", "writes.jsonl")
	w, err := NewWriter(Config{
		BaseURL: srv.URL, APIKey: "write-secret-key", Mode: ModeReadWrite,
		Timeout: 2 * time.Second, AuditPath: auditPath,
	}, gate)
	if err != nil {
		t.Fatal(err)
	}
	return w, auditPath
}

func readAudit(t *testing.T, path string) []AuditEntry {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	var out []AuditEntry
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var e AuditEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("audit line %q: %v", line, err)
		}
		out = append(out, e)
	}
	return out
}

func TestWriteValidApprovalExecutesOnceAndAudits(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, n int) {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":7}`)
	})
	token := ""
	var issued *Approval
	gate := gateFunc(func(ctx context.Context, req ApprovalRequest) (Approval, error) {
		if issued != nil {
			return *issued, nil
		}
		a, err := IssueApproval(req, "admin-1", time.Now())
		if err != nil {
			return Approval{}, err
		}
		token = a.Token
		issued = &a
		return a, nil
	})
	w, auditPath := newTestWriter(t, m.srv, gate)
	body := []byte(`{"name":"Фара","qty":2}`)
	resp, err := w.Write(context.Background(), WriteRequest{Method: "post", Path: "/parts", Body: body})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusCreated || string(resp.Body) != `{"id":7}` {
		t.Fatalf("resp = %+v", resp)
	}
	if m.count() != 1 {
		t.Fatalf("hits = %d", m.count())
	}
	h := m.last()
	if h.Method != http.MethodPost || h.Path != "/parts" || h.Auth != "Bearer write-secret-key" ||
		h.ContentType != "application/json" || h.Body != string(body) {
		t.Fatalf("hit = %+v", h)
	}
	entries := readAudit(t, auditPath)
	if len(entries) != 1 {
		t.Fatalf("audit entries = %+v", entries)
	}
	e := entries[0]
	if e.Approver != "admin-1" || e.Result != "ok" || e.ContentHash != ContentHash("POST", "/parts", body) || e.Time.IsZero() {
		t.Fatalf("audit entry = %+v", e)
	}
	rawAudit, _ := os.ReadFile(auditPath)
	for _, secret := range []string{"write-secret-key", token, string(body)} {
		if strings.Contains(string(rawAudit), secret) {
			t.Fatalf("audit leaked %q: %s", secret, rawAudit)
		}
	}

	// The same approval token cannot be used twice.
	if _, err := w.Write(context.Background(), WriteRequest{Method: "POST", Path: "/parts", Body: body}); !errors.Is(err, ErrApprovalUsed) {
		t.Fatalf("reused token err = %v", err)
	}
	if m.count() != 1 {
		t.Fatalf("reused token reached network: hits=%d", m.count())
	}
	entries = readAudit(t, auditPath)
	if len(entries) != 2 || entries[1].Result != "approval_reused" {
		t.Fatalf("reuse audit = %+v", entries)
	}
}

func TestWriteWithoutApprovalRejected(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, n int) {
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	// Empty approval (no token) returned by a gate.
	w, auditPath := newTestWriter(t, m.srv, gateFunc(func(context.Context, ApprovalRequest) (Approval, error) {
		return Approval{}, nil
	}))
	if _, err := w.Write(context.Background(), WriteRequest{Method: "POST", Path: "/parts", Body: []byte(`{}`)}); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("empty approval err = %v", err)
	}
	if m.count() != 0 {
		t.Fatalf("unapproved write reached network: %d", m.count())
	}
	entries := readAudit(t, auditPath)
	if len(entries) != 1 || entries[0].Result != "approval_missing" || entries[0].Approver != "" {
		t.Fatalf("audit = %+v", entries)
	}

	// Human denies the gate.
	w2, audit2 := newTestWriter(t, m.srv, gateFunc(func(context.Context, ApprovalRequest) (Approval, error) {
		return Approval{}, ErrApprovalDenied
	}))
	if _, err := w2.Write(context.Background(), WriteRequest{Method: "POST", Path: "/parts", Body: []byte(`{}`)}); !errors.Is(err, ErrApprovalDenied) {
		t.Fatalf("denied err = %v", err)
	}
	if m.count() != 0 {
		t.Fatal("denied write reached network")
	}
	if entries := readAudit(t, audit2); len(entries) != 1 || entries[0].Result != "approval_denied" {
		t.Fatalf("deny audit = %+v", entries)
	}
}

func TestWriteRejectsForeignHashAndExpiredTokens(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, n int) {
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	body := []byte(`{"name":"Фара"}`)

	// Approval issued for different content.
	w, auditPath := newTestWriter(t, m.srv, gateFunc(func(ctx context.Context, req ApprovalRequest) (Approval, error) {
		other := ApprovalRequest{
			Method: "POST", Path: "/other", Body: []byte(`{"name":"Другое"}`),
		}
		other.ContentHash = ContentHash(other.Method, other.Path, other.Body)
		return IssueApproval(other, "admin-foreign", time.Now())
	}))
	if _, err := w.Write(context.Background(), WriteRequest{Method: "POST", Path: "/parts", Body: body}); !errors.Is(err, ErrApprovalHashMismatch) {
		t.Fatalf("foreign hash err = %v", err)
	}
	if m.count() != 0 {
		t.Fatal("foreign-hash write reached network")
	}
	entries := readAudit(t, auditPath)
	if len(entries) != 1 || entries[0].Result != "approval_hash_mismatch" || entries[0].Approver != "admin-foreign" {
		t.Fatalf("hash audit = %+v", entries)
	}

	// Expired token: issued 6 minutes ago, valid 5 minutes.
	w2, audit2 := newTestWriter(t, m.srv, gateFunc(func(ctx context.Context, req ApprovalRequest) (Approval, error) {
		return IssueApproval(req, "admin-expired", time.Now().Add(-6*time.Minute))
	}))
	if _, err := w2.Write(context.Background(), WriteRequest{Method: "POST", Path: "/parts", Body: body}); !errors.Is(err, ErrApprovalExpired) {
		t.Fatalf("expired err = %v", err)
	}
	if m.count() != 0 {
		t.Fatal("expired write reached network")
	}
	if entries := readAudit(t, audit2); len(entries) != 1 || entries[0].Result != "approval_expired" {
		t.Fatalf("expired audit = %+v", entries)
	}

	// A token claiming a lifetime longer than 5 minutes is invalid.
	w3, _ := newTestWriter(t, m.srv, gateFunc(func(ctx context.Context, req ApprovalRequest) (Approval, error) {
		a, err := IssueApproval(req, "admin-long", time.Now())
		if err != nil {
			return Approval{}, err
		}
		a.ExpiresAt = a.IssuedAt.Add(10 * time.Minute)
		return a, nil
	}))
	if _, err := w3.Write(context.Background(), WriteRequest{Method: "POST", Path: "/parts", Body: body}); !errors.Is(err, ErrApprovalInvalid) {
		t.Fatalf("long-lived token err = %v", err)
	}
	if m.count() != 0 {
		t.Fatal("overlong token reached network")
	}
}

func TestWriteNeverRetriesAndReadsDoRetry(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, n int) {
		http.Error(w, "server down", http.StatusInternalServerError)
	})
	w, auditPath := newTestWriter(t, m.srv, gateFunc(func(ctx context.Context, req ApprovalRequest) (Approval, error) {
		return IssueApproval(req, "admin", time.Now())
	}))
	_, err := w.Write(context.Background(), WriteRequest{Method: "POST", Path: "/parts", Body: []byte(`{"x":1}`)})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 500 {
		t.Fatalf("write 500 err = %v", err)
	}
	if m.count() != 1 {
		t.Fatalf("write was retried: hits=%d", m.count())
	}
	if entries := readAudit(t, auditPath); len(entries) != 1 || entries[0].Result != "http_500" {
		t.Fatalf("audit = %+v", entries)
	}
	if strings.Contains(err.Error(), "write-secret-key") || strings.Contains(err.Error(), `{"x":1}`) {
		t.Fatalf("write error leaked content/key: %v", err)
	}

	// A timed-out write is also executed only once.
	slow := newMock(t, func(w http.ResponseWriter, r *http.Request, n int) {
		time.Sleep(150 * time.Millisecond)
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	wt, err := NewWriter(Config{
		BaseURL: slow.srv.URL, APIKey: "secret-timeout-key", Mode: ModeReadWrite,
		Timeout: 20 * time.Millisecond, AuditPath: filepath.Join(t.TempDir(), "audit.jsonl"),
	}, gateFunc(func(ctx context.Context, req ApprovalRequest) (Approval, error) {
		return IssueApproval(req, "admin", time.Now())
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Write(context.Background(), WriteRequest{Method: "POST", Path: "/parts", Body: []byte(`{}`)}); err == nil {
		t.Fatal("timed-out write unexpectedly succeeded")
	} else if strings.Contains(err.Error(), "secret-timeout-key") {
		t.Fatalf("timeout error leaked API key: %v", err)
	}
	if slow.count() != 1 {
		t.Fatalf("timed-out write retried: hits=%d", slow.count())
	}
}

func TestStdinApprovalGate(t *testing.T) {
	req := ApprovalRequest{Method: "POST", Path: "/parts", Body: []byte(`{"name":"x"}`), ContentHash: ContentHash("POST", "/parts", []byte(`{"name":"x"}`))}

	var out bytes.Buffer
	gate := NewStdinApprovalGate(strings.NewReader("yes\n"), &out, "admin-console")
	a, err := gate.Approve(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if a.ContentHash != req.ContentHash || a.Approver != "admin-console" || a.Token == "" {
		t.Fatalf("approval = %+v", a)
	}
	if d := a.ExpiresAt.Sub(a.IssuedAt); d != ApprovalTokenTTL {
		t.Fatalf("token lifetime = %s, want %s", d, ApprovalTokenTTL)
	}
	if !strings.Contains(out.String(), req.ContentHash) || !strings.Contains(out.String(), "/parts") {
		t.Fatalf("prompt missing details: %q", out.String())
	}

	out.Reset()
	gate = NewStdinApprovalGate(strings.NewReader("no\n"), &out, "admin")
	if _, err := gate.Approve(context.Background(), req); !errors.Is(err, ErrApprovalDenied) {
		t.Fatalf("deny err = %v", err)
	}
	out.Reset()
	gate = NewStdinApprovalGate(strings.NewReader(""), &out, "admin")
	if _, err := gate.Approve(context.Background(), req); !errors.Is(err, ErrApprovalDenied) {
		t.Fatalf("eof err = %v", err)
	}
}
