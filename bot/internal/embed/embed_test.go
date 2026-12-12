package embed_test

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"chatbot.local/bot/internal/embed"
)

// TestMain doubles as the embedding plugin used by TestExecEmbedder. The child
// process inherits EMBED_EXEC_HELPER and answers one JSON request on stdin.
func TestMain(m *testing.M) {
	if os.Getenv("EMBED_EXEC_HELPER") == "1" {
		runExecHelper()
		return
	}
	if os.Getenv("EMBED_EXEC_BAD") == "1" {
		_, _ = os.Stdout.WriteString("not json")
		return
	}
	os.Exit(m.Run())
}

func runExecHelper() {
	if os.Getenv("EMBED_EXEC_SLEEP") == "1" {
		time.Sleep(2 * time.Second)
	}
	var req struct {
		Text   string `json:"text"`
		Prefix string `json:"prefix"`
		Dim    int    `json:"dim"`
	}
	if err := json.NewDecoder(os.Stdin).Decode(&req); err != nil {
		os.Exit(2)
	}
	dim := req.Dim
	if dim <= 0 {
		dim = 4
	}
	vec := make([]float32, dim)
	for i := range vec {
		vec[i] = float32(i + 1)
	}
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
		"embedding": vec,
		"seen":      req.Prefix + req.Text,
	})
}

func TestMockEmbedderIsDeterministicAndNormalized(t *testing.T) {
	m := &embed.Mock{Dim: 64}
	a, err := m.Embed(context.Background(), "Reset my password")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := m.Embed(context.Background(), "Reset my password")
	if len(a) != 64 {
		t.Fatalf("dim = %d", len(a))
	}
	var norm float64
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("not deterministic at %d: %v != %v", i, a[i], b[i])
		}
		norm += float64(a[i]) * float64(a[i])
	}
	if math.Abs(norm-1) > 1e-5 {
		t.Fatalf("norm = %f", norm)
	}
	other, _ := m.Embed(context.Background(), "VPN error")
	if cosine(a, other) > 0.99 {
		t.Fatal("different texts produced identical vectors")
	}
	if _, err := (&embed.Mock{}).Embed(context.Background(), "x"); err == nil {
		t.Fatal("expected error for zero dim")
	}
}

func cosine(a, b []float32) float64 {
	var sum float64
	for i := range a {
		sum += float64(a[i]) * float64(b[i])
	}
	return sum
}

func TestHTTPEmbedderSendsRequestAndNormalizes(t *testing.T) {
	var gotAuth, gotPath string
	var gotInput []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		var body struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotInput = body.Input
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"embedding": []float32{3, 4}, "index": 0}},
		})
	}))
	defer srv.Close()

	h := &embed.HTTP{
		BaseURL: srv.URL + "/v1",
		APIKey:  "test-key",
		Model:   "embed-small",
		Dim:     2,
		Prefix:  "query: ",
		Timeout: 2 * time.Second,
	}
	vec, err := h.Embed(context.Background(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/embeddings" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAuth != "Bearer test-key" {
		t.Fatalf("auth = %q", gotAuth)
	}
	if len(gotInput) != 1 || gotInput[0] != "query: hello" {
		t.Fatalf("input = %v", gotInput)
	}
	if math.Abs(float64(vec[0])-0.6) > 1e-6 || math.Abs(float64(vec[1])-0.8) > 1e-6 {
		t.Fatalf("vector = %v", vec)
	}
}

func TestHTTPEmbedderRetriesServerErrors(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n < 3 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"upstream"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"embedding": []float32{1, 0}}},
		})
	}))
	defer srv.Close()

	h := &embed.HTTP{
		BaseURL:     srv.URL,
		Model:       "embed-small",
		Dim:         2,
		Timeout:     time.Second,
		MaxRetries:  2,
		BackoffBase: time.Millisecond,
	}
	if _, err := h.Embed(context.Background(), "hello"); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("calls = %d, want 3", got)
	}
}

func TestHTTPEmbedderDimMismatchAndEmptyConfig(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"embedding": []float32{1, 2, 3}}},
		})
	}))
	defer srv.Close()
	h := &embed.HTTP{BaseURL: srv.URL, Model: "m", Dim: 2, Timeout: time.Second}
	if _, err := h.Embed(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "dim") {
		t.Fatalf("expected dim error, got %v", err)
	}
	if _, err := (&embed.HTTP{Model: "m"}).Embed(context.Background(), "x"); err == nil {
		t.Fatal("expected empty base URL error")
	}
	if _, err := (&embed.HTTP{BaseURL: "http://example.invalid"}).Embed(context.Background(), "x"); err == nil {
		t.Fatal("expected empty model error")
	}
}

func TestExecEmbedder(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Skipf("no executable path: %v", err)
	}
	e := &embed.Exec{
		Command: []string{exe},
		Env:     []string{"EMBED_EXEC_HELPER=1"},
		Timeout: 5 * time.Second,
		Dim:     4,
		Prefix:  "p:",
	}
	vec, err := e.Embed(context.Background(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	if len(vec) != 4 {
		t.Fatalf("dim = %d", len(vec))
	}
	// [1 2 3 4] normalized.
	norm := math.Sqrt(1 + 4 + 9 + 16)
	if math.Abs(float64(vec[3])-4/norm) > 1e-6 {
		t.Fatalf("vector = %v", vec)
	}
}

func TestExecEmbedderTimeout(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Skipf("no executable path: %v", err)
	}
	e := &embed.Exec{
		Command: []string{exe},
		Env:     []string{"EMBED_EXEC_HELPER=1", "EMBED_EXEC_SLEEP=1"},
		Timeout: 150 * time.Millisecond,
		Dim:     4,
	}
	start := time.Now()
	_, err = e.Embed(context.Background(), "hello")
	if err == nil {
		t.Fatal("expected timeout")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("error = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("timeout took %s", elapsed)
	}
}

func TestExecEmbedderErrors(t *testing.T) {
	if _, err := (&embed.Exec{}).Embed(context.Background(), "x"); err == nil {
		t.Fatal("expected empty command error")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Skipf("no executable path: %v", err)
	}
	e := &embed.Exec{Command: []string{exe}, Env: []string{"EMBED_EXEC_BAD=1"}, Timeout: time.Second, Dim: 3}
	// The helper writes invalid JSON, so decoding fails deterministically.
	if _, err := e.Embed(context.Background(), "x"); err == nil {
		t.Fatal("expected decode error")
	}
}

func TestNormalizeHandlesZeroAndNaN(t *testing.T) {
	if got := embed.Normalize([]float32{0, 0}); len(got) != 2 || got[0] != 0 {
		t.Fatalf("zero vector = %v", got)
	}
	nan := float32(math.NaN())
	got := embed.Normalize([]float32{nan, 1})
	if len(got) != 2 {
		t.Fatalf("nan vector length = %d", len(got))
	}
}
