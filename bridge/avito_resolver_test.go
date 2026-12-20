package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"chatbot/bazon"
)

func TestHTTPAvitoResolverSuccessAndRequestContract(t *testing.T) {
	var got struct {
		Method string
		Path   string
		Auth   string
		CT     string
		Body   map[string]any
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Method = r.Method
		got.Path = r.URL.Path
		got.Auth = r.Header.Get("Authorization")
		got.CT = r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"url":"https://www.avito.ru/moskva/zapchasti/fara_123"}`)
	}))
	defer srv.Close()

	r, err := NewHTTPAvitoResolver(srv.URL+"/find-item", "resolver-secret-token", 2*time.Second)
	if err != nil {
		t.Fatalf("NewHTTPAvitoResolver: %v", err)
	}
	link, err := r.FindItemLink(context.Background(), bazon.AvitoQuery{
		ProductID: 12, PartNumber: " 81150-33A70 ", Name: " Фара левая ", DonorNumber: " 1001 ",
	})
	if err != nil {
		t.Fatalf("FindItemLink: %v", err)
	}
	if link != "https://www.avito.ru/moskva/zapchasti/fara_123" {
		t.Fatalf("link = %q", link)
	}
	if got.Method != http.MethodPost || got.Path != "/find-item" {
		t.Fatalf("request = %s %s", got.Method, got.Path)
	}
	if got.Auth != "Bearer resolver-secret-token" {
		t.Fatalf("Authorization = %q", got.Auth)
	}
	if got.CT != "application/json" {
		t.Fatalf("Content-Type = %q", got.CT)
	}
	if got.Body["product_id"] != float64(12) || got.Body["part_number"] != "81150-33A70" ||
		got.Body["name"] != "Фара левая" || got.Body["donor_number"] != "1001" {
		t.Fatalf("request body = %+v", got.Body)
	}
}

func TestHTTPAvitoResolverWithoutTokenOmitsAuthorization(t *testing.T) {
	var auth string
	var called atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called.Add(1)
		auth = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, `{"url":"https://avito.ru/123"}`)
	}))
	defer srv.Close()
	r, err := NewHTTPAvitoResolver(srv.URL, "", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.FindItemLink(context.Background(), bazon.AvitoQuery{PartNumber: "X1"}); err != nil {
		t.Fatalf("FindItemLink: %v", err)
	}
	if auth != "" {
		t.Fatalf("Authorization sent without token: %q", auth)
	}
	if called.Load() != 1 {
		t.Fatalf("server calls = %d, want 1", called.Load())
	}
}

func TestHTTPAvitoResolverRejectsBadResponsesAndRedirects(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"non-avito link", 200, `{"url":"https://evil.example/item"}`},
		{"lookalike link", 200, `{"url":"https://avito.ru.evil.example/item"}`},
		{"scheme not http", 200, `{"url":"ftp://avito.ru/item"}`},
		{"empty url", 200, `{"url":""}`},
		{"invalid json", 200, `{"url":`},
		{"missing url", 200, `{}`},
		{"unknown field", 200, `{"url":"https://avito.ru/1","extra":true}`},
		{"trailing data", 200, `{"url":"https://avito.ru/1"} {}`},
		{"http error", 500, `{"url":"https://avito.ru/1"}`},
		{"too large", 200, `{"url":"https://avito.ru/1","pad":"` + strings.Repeat("a", avitoResolverMaxResponse) + `"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			r, err := NewHTTPAvitoResolver(srv.URL, "secret-token", time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.FindItemLink(context.Background(), bazon.AvitoQuery{PartNumber: "X1"}); err == nil {
				t.Fatal("bad resolver response was accepted")
			} else if strings.Contains(err.Error(), "secret-token") {
				t.Fatalf("error leaked token: %v", err)
			}
		})
	}

	t.Run("redirect is not followed", func(t *testing.T) {
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			_, _ = io.WriteString(w, `{"url":"https://avito.ru/1"}`)
		}))
		defer target.Close()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusFound)
		}))
		defer srv.Close()
		r, err := NewHTTPAvitoResolver(srv.URL, "secret-token", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.FindItemLink(context.Background(), bazon.AvitoQuery{PartNumber: "X1"}); err == nil {
			t.Fatal("redirect response was accepted as success")
		}
		if targetHits.Load() != 0 {
			t.Fatalf("redirect target received %d requests, want 0", targetHits.Load())
		}
	})
}

func TestHTTPAvitoResolverValidation(t *testing.T) {
	for _, raw := range []string{"", "   "} {
		r, err := NewHTTPAvitoResolver(raw, "", time.Second)
		if err != nil || r != nil {
			t.Fatalf("empty endpoint: r=%v err=%v, want nil/nil", r, err)
		}
	}
	bad := []string{
		"ftp://example.com/find",
		"example.com/find",
		"https://user:pass@example.com/find",
		"https://example.com/find?x=1",
		"https://example.com/find#frag",
		"https:///no-host",
	}
	for _, raw := range bad {
		if _, err := NewHTTPAvitoResolver(raw, "", time.Second); err == nil {
			t.Errorf("NewHTTPAvitoResolver(%q) accepted invalid endpoint", raw)
		}
	}

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer srv.Close()
	r, err := NewHTTPAvitoResolver(srv.URL, "", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.FindItemLink(context.Background(), bazon.AvitoQuery{PartNumber: "   "}); err == nil {
		t.Fatal("empty part number accepted")
	}
	if hits.Load() != 0 {
		t.Fatal("empty part number reached resolver endpoint")
	}
	r2, err := NewHTTPAvitoResolver(srv.URL, "", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	r2.endpoint = nil
	if _, err := r2.FindItemLink(context.Background(), bazon.AvitoQuery{PartNumber: "X1"}); err == nil {
		t.Fatal("unconfigured resolver accepted query")
	}
	var nilResolver *HTTPAvitoResolver
	if _, err := nilResolver.FindItemLink(context.Background(), bazon.AvitoQuery{PartNumber: "X1"}); err == nil {
		t.Fatal("nil resolver accepted query")
	}
}
