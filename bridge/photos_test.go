package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDetectImageType(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		ext  string
		ct   string
		ok   bool
	}{
		{"jpeg", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00}, ".jpg", "image/jpeg", true},
		{"png", []byte("\x89PNG\r\n\x1a\nrest"), ".png", "image/png", true},
		{"gif87", []byte("GIF87arest"), ".gif", "image/gif", true},
		{"gif89", []byte("GIF89arest"), ".gif", "image/gif", true},
		{"webp", []byte("RIFF1234WEBPrest"), ".webp", "image/webp", true},
		{"html", []byte("<html>not an image</html>"), "", "", false},
		{"empty", nil, "", "", false},
		{"truncated jpeg", []byte{0xFF, 0xD8}, "", "", false},
	}
	for _, tc := range cases {
		ext, ct, ok := detectImageType(tc.data)
		if ext != tc.ext || ct != tc.ct || ok != tc.ok {
			t.Errorf("%s: detectImageType = (%q,%q,%v), want (%q,%q,%v)", tc.name, ext, ct, ok, tc.ext, tc.ct, tc.ok)
		}
	}
}

// testPhotoFetcherWith builds a strict HTTPS fetcher for the local TLS test
// server with an explicit byte limit, host allowlist and path prefixes. Only
// the test hooks (loopback + server trust) are enabled.
func testPhotoFetcherWith(t *testing.T, srv *httptest.Server, maxBytes int64, hosts, prefixes []string) *PhotoFetcher {
	t.Helper()
	f := NewPhotoFetcherConfigured(maxBytes, hosts, prefixes)
	f.allowLoopback = true
	if srv != nil {
		if tr, ok := srv.Client().Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
			f.testTLSConfig = tr.TLSClientConfig.Clone()
		}
	}
	f.rebuildClient()
	return f
}

func TestPhotoFetcherRejectsNonPublicTargetsByDefault(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte{0xFF, 0xD8, 0xFF, 0xE0})
	}))
	defer srv.Close()

	// NewPhotoFetcher fails closed: no host allowlist and no loopback hook.
	f := NewPhotoFetcher(1024)
	if _, err := f.Fetch(context.Background(), srv.URL+"/photo.jpg?token=supersecret"); err == nil {
		t.Fatal("default fetcher downloaded a non-allowlisted loopback photo")
	} else if strings.Contains(err.Error(), "supersecret") || strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(err.Error(), srv.URL) {
		t.Fatalf("fetch error leaked URL details: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("loopback server received %d requests, want 0", hits.Load())
	}

	// Even an allowlisted host must not reach loopback in production: only the
	// explicit test hook enables loopback; private IPs stay blocked.
	strict := NewPhotoFetcherConfigured(1024, []string{"127.0.0.1"}, nil)
	strict.testTLSConfig = f.client.Transport.(*http.Transport).TLSClientConfig
	strict.rebuildClient()
	if _, err := strict.Fetch(context.Background(), srv.URL+"/photo.jpg"); err == nil {
		t.Fatal("production fetcher downloaded a loopback photo")
	}
	if hits.Load() != 0 {
		t.Fatalf("loopback server received %d requests without the test hook, want 0", hits.Load())
	}

	// Direct IP classification covers private, loopback, link-local, CGNAT and
	// documentation ranges; global unicast is allowed.
	f.allowLoopback = false
	blocked := []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1",
		"169.254.169.254", "100.64.0.1", "0.0.0.0", "224.0.0.1",
		"192.0.2.1", "198.51.100.1", "203.0.113.1", "::1", "fc00::1", "fe80::1",
	}
	for _, s := range blocked {
		if f.ipAllowed(net.ParseIP(s)) {
			t.Errorf("ipAllowed(%s) = true, want false", s)
		}
	}
	if !f.ipAllowed(net.ParseIP("8.8.8.8")) || !f.ipAllowed(net.ParseIP("2606:4700:4700::1111")) {
		t.Error("public addresses were rejected")
	}
	if f.ipAllowed(net.ParseIP("127.0.0.1")) {
		t.Error("loopback must stay disallowed without the test hook")
	}
	f.allowLoopback = true
	if !f.ipAllowed(net.ParseIP("127.0.0.1")) {
		t.Error("loopback test hook was not honored")
	}
	if f.ipAllowed(net.ParseIP("10.0.0.1")) || f.ipAllowed(net.ParseIP("169.254.169.254")) {
		t.Error("private/link-local address must stay disallowed even with loopback test hook")
	}
}

func TestPhotoFetcherDownloadsValidatedImageOverHTTPS(t *testing.T) {
	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F'}
	var requests atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if !strings.Contains(r.Header.Get("Accept"), "image/") {
			t.Error("missing Accept image header")
		}
		w.Header().Set("Content-Type", "image/jpeg; charset=binary")
		_, _ = w.Write(jpeg)
	}))
	defer srv.Close()

	f := testPhotoFetcherWith(t, srv, 1024, []string{"127.0.0.1"}, nil)
	photo, err := f.Fetch(context.Background(), srv.URL+"/photo?token=topsecret")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !bytes.Equal(photo.Data, jpeg) || photo.Ext != ".jpg" || photo.ContentType != "image/jpeg" {
		t.Fatalf("photo = %+v", photo)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want 1", requests.Load())
	}
}

func TestPhotoFetcherEnforcesHostAllowlistAndPathPrefixes(t *testing.T) {
	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x01, 0x02}
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(jpeg)
	}))
	defer srv.Close()

	prefixes := []string{"/pub/c1884/productphoto/", "/pub/c1884/referencevalueimage/"}
	f := testPhotoFetcherWith(t, srv, 1024, []string{"127.0.0.1"}, prefixes)

	allowed := []string{
		srv.URL + "/pub/c1884/productphoto/one.jpg?sig=secret",
		srv.URL + "/pub/c1884/referencevalueimage/two.jpg",
	}
	for _, raw := range allowed {
		if _, err := f.Fetch(context.Background(), raw); err != nil {
			t.Errorf("allowed path %q rejected: %v", raw, err)
		}
	}
	rejected := []string{
		srv.URL + "/pub/c1884/other/one.jpg",
		srv.URL + "/pub/c1884/productphoto/../secret.jpg",
		srv.URL + "/pub/c1884/productphoto/%2e%2e/secret.jpg",
		srv.URL + "/pub/c1884/productphoto/..%5csecret.jpg",
		srv.URL + "/pub/c1884/productphoto/secret\x01.jpg",
	}
	for _, raw := range rejected {
		if _, err := f.Fetch(context.Background(), raw); err == nil {
			t.Errorf("non-allowlisted or traversing path %q accepted", raw)
		} else if strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(err.Error(), "secret") {
			t.Errorf("path rejection leaked URL details: %v", err)
		}
	}

	// No path prefixes configured allows any clean path on an allowed host.
	openPaths := testPhotoFetcherWith(t, srv, 1024, []string{"127.0.0.1"}, nil)
	if _, err := openPaths.Fetch(context.Background(), srv.URL+"/anything/one.jpg"); err != nil {
		t.Fatalf("allowed host with no path prefixes rejected clean path: %v", err)
	}

	// Host allowlist is exact and case-insensitive; other hosts are rejected
	// before any request is made.
	before := hits.Load()
	other := testPhotoFetcherWith(t, srv, 1024, []string{"cdn.baz-on.ru"}, nil)
	port := strings.TrimPrefix(srv.URL, "https://")
	port = port[strings.LastIndex(port, ":"):]
	if _, err := other.Fetch(context.Background(), "https://127.0.0.1"+port+"/pub/c1884/productphoto/one.jpg"); err == nil {
		t.Fatal("host outside PHOTO_ALLOWED_HOSTS was accepted")
	}
	if hits.Load() != before {
		t.Fatalf("non-allowlisted host reached server: hits %d -> %d", before, hits.Load())
	}
}

func TestPhotoFetcherRejectsNonHTTPSPortsCredentialsAndOpaqueURLs(t *testing.T) {
	// validatePhotoURL is the policy gate used for initial URLs and redirects.
	f := NewPhotoFetcherConfigured(1024, []string{"cdn.baz-on.ru"}, []string{"/pub/c1884/productphoto/"})
	cases := []string{
		"http://cdn.baz-on.ru/pub/c1884/productphoto/a.jpg",
		"file:///C:/secret.jpg",
		"ftp://cdn.baz-on.ru/pub/c1884/productphoto/a.jpg",
		"https://user:pass@cdn.baz-on.ru/pub/c1884/productphoto/a.jpg",
		"https://cdn.baz-on.ru:8443/pub/c1884/productphoto/a.jpg",
		"https://cdn.baz-on.ru@evil.example/pub/c1884/productphoto/a.jpg",
		"https://cdn.baz-on.ru.evil.example/pub/c1884/productphoto/a.jpg",
		"https://cdn.baz-on.ru./pub/c1884/productphoto/a.jpg",
		"https://sub.cdn.baz-on.ru/pub/c1884/productphoto/a.jpg",
		"https://cdn.baz-on.ru/other/a.jpg",
		"https:cdn.baz-on.ru/pub/c1884/productphoto/a.jpg",
		"https:///pub/c1884/productphoto/a.jpg",
	}
	for _, raw := range cases {
		u, err := url.Parse(raw)
		if err != nil {
			continue // malformed on its own; Fetch rejects below
		}
		if err := f.validatePhotoURL(u); err == nil {
			t.Errorf("validatePhotoURL(%q) accepted, want rejection", raw)
		} else if strings.Contains(err.Error(), "cdn.baz-on.ru") || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "pass") {
			t.Errorf("validatePhotoURL(%q) leaked URL details: %v", raw, err)
		}
	}

	// The default HTTPS port is accepted.
	u, _ := url.Parse("https://cdn.baz-on.ru/pub/c1884/productphoto/a.jpg?sig=secret")
	if err := f.validatePhotoURL(u); err != nil {
		t.Fatalf("valid https URL rejected: %v", err)
	}

	// Fetch surfaces generic errors for invalid URLs without leaking them.
	for _, raw := range []string{
		"", "   ", "http://cdn.baz-on.ru/pub/c1884/productphoto/supersecret.jpg",
		"https://user:pass@cdn.baz-on.ru/pub/c1884/productphoto/supersecret.jpg",
		"https://cdn.baz-on.ru/pub/c1884/productphoto/supersecret with space.jpg",
		"https://cdn.baz-on.ru/" + strings.Repeat("a", maxPhotoURLLength),
	} {
		_, err := f.Fetch(context.Background(), raw)
		if err == nil {
			t.Errorf("Fetch(%q) succeeded, want error", raw)
			continue
		}
		for _, leaked := range []string{"supersecret", "user:pass", "cdn.baz-on.ru"} {
			if strings.Contains(err.Error(), leaked) {
				t.Errorf("Fetch(%q) error leaked %q: %v", raw, leaked, err)
			}
		}
	}
}

func TestPhotoFetcherValidatesTypeSizeAndRedirects(t *testing.T) {
	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x01, 0x02}
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpeg)
		case "/start":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/c1":
			http.Redirect(w, r, "/c2", http.StatusFound)
		case "/c2":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/chain1":
			http.Redirect(w, r, "/chain2", http.StatusFound)
		case "/chain2":
			http.Redirect(w, r, "/chain3", http.StatusFound)
		case "/chain3":
			http.Redirect(w, r, "/chain4", http.StatusFound)
		case "/chain4":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/to-file":
			w.Header().Set("Location", "file:///C:/secret.jpg")
			w.WriteHeader(http.StatusFound)
		case "/to-http":
			w.Header().Set("Location", "http://127.0.0.1/secret.jpg")
			w.WriteHeader(http.StatusFound)
		case "/to-other-host":
			w.Header().Set("Location", "https://evil.example/pub/c1884/productphoto/secret.jpg")
			w.WriteHeader(http.StatusFound)
		case "/pub/c1884/productphoto/out":
			w.Header().Set("Location", "/outside/secret.jpg")
			w.WriteHeader(http.StatusFound)
		case "/text-type":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write(jpeg)
		case "/png-type-jpeg-data":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(jpeg)
		case "/bad-magic":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("<html>not a jpeg</html>"))
		case "/empty":
			w.Header().Set("Content-Type", "image/jpeg")
		case "/missing":
			http.NotFound(w, r)
		case "/bad-content-type":
			w.Header().Set("Content-Type", "this is not a content type")
			_, _ = w.Write(jpeg)
		case "/png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(testPhotoPNG)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	root := testPhotoFetcherWith(t, srv, 1024, []string{"127.0.0.1"}, nil)

	// Hard limit is enforced on the streamed body; exact limit is accepted.
	tooSmall := testPhotoFetcherWith(t, srv, int64(len(jpeg)-1), []string{"127.0.0.1"}, nil)
	if _, err := tooSmall.Fetch(context.Background(), srv.URL+"/ok"); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("size limit err = %v, want larger-than error", err)
	}
	if photo, err := root.Fetch(context.Background(), srv.URL+"/ok"); err != nil || !bytes.Equal(photo.Data, jpeg) {
		t.Fatalf("valid image rejected: photo=%+v err=%v", photo, err)
	}

	// Invalid Content-Type, mismatched magic bytes, empty body and non-200 all
	// fail with generic errors that do not expose the signed URL.
	for _, path := range []string{"/text-type", "/png-type-jpeg-data", "/bad-magic", "/empty", "/missing", "/bad-content-type"} {
		if _, err := root.Fetch(context.Background(), srv.URL+path+"?token=supersecret"); err == nil {
			t.Errorf("%s: invalid image was accepted", path)
		} else if strings.Contains(err.Error(), "supersecret") || strings.Contains(err.Error(), "127.0.0.1") {
			t.Errorf("%s: error leaked URL details: %v", path, err)
		}
	}
	// PNG with matching header + magic bytes works and selects .png.
	if photo, err := root.Fetch(context.Background(), srv.URL+"/png"); err != nil || photo.Ext != ".png" || photo.ContentType != "image/png" {
		t.Fatalf("valid png: photo=%+v err=%v", photo, err)
	}

	// Redirects are validated (scheme, host, path) and capped; valid redirects
	// still work.
	if photo, err := root.Fetch(context.Background(), srv.URL+"/start"); err != nil || photo.Ext != ".jpg" {
		t.Fatalf("valid redirect: photo=%+v err=%v", photo, err)
	}
	if photo, err := root.Fetch(context.Background(), srv.URL+"/c1"); err != nil || photo.Ext != ".jpg" {
		t.Fatalf("two-hop valid redirect: photo=%+v err=%v", photo, err)
	}
	for _, path := range []string{"/loop", "/to-file", "/to-http", "/to-other-host", "/chain1"} {
		if _, err := root.Fetch(context.Background(), srv.URL+path); err == nil {
			t.Errorf("%s: unsafe or overlong redirect was accepted", path)
		} else if strings.Contains(err.Error(), "evil.example") || strings.Contains(err.Error(), "secret.jpg") || strings.Contains(err.Error(), "127.0.0.1") {
			t.Errorf("%s: redirect error leaked URL details: %v", path, err)
		}
	}
	// A redirect leaving the configured path prefixes is re-validated against
	// the path allowlist and rejected.
	prefixed := testPhotoFetcherWith(t, srv, 1024, []string{"127.0.0.1"}, []string{"/pub/c1884/productphoto/"})
	if _, err := prefixed.Fetch(context.Background(), srv.URL+"/pub/c1884/productphoto/out"); err == nil {
		t.Fatal("redirect outside allowed path prefixes was accepted")
	} else if strings.Contains(err.Error(), "secret.jpg") {
		t.Fatalf("path redirect error leaked URL: %v", err)
	}
}

func TestPhotoFetcherHonorsTimeoutAndCancelledContext(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte{0xFF, 0xD8, 0xFF, 0xE0})
	}))
	defer srv.Close()

	// Cancelled context fails without hanging or leaking the URL.
	f := testPhotoFetcherWith(t, srv, 1024, []string{"127.0.0.1"}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.Fetch(ctx, srv.URL+"/photo.jpg?token=supersecret"); err == nil {
		t.Fatal("cancelled context did not fail the fetch")
	} else if strings.Contains(err.Error(), "supersecret") || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("cancelled fetch error leaked URL: %v", err)
	}

	// Bounded download timeout.
	slow := testPhotoFetcherWith(t, srv, 1024, []string{"127.0.0.1"}, nil)
	slow.Timeout = 80 * time.Millisecond
	slow.rebuildClient()
	start := time.Now()
	if _, err := slow.Fetch(context.Background(), srv.URL+"/photo.jpg?token=supersecret"); err == nil {
		t.Fatal("timed out download succeeded")
	} else if strings.Contains(err.Error(), "supersecret") || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("timeout error leaked URL: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("timeout fetch took %s, want bounded by fetcher timeout", elapsed)
	}
}
