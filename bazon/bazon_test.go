package bazon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const testToken = "test-secret-token-1234567890"

type record struct {
	Path        string
	Auth        string
	Body        map[string]any
	Method      string
	Query       url.Values
	ContentType string
	Raw         []byte
}

type mockBazon struct {
	srv     *httptest.Server
	mu      sync.Mutex
	calls   []record
	handler func(w http.ResponseWriter, r *http.Request, body map[string]any)
}

func newMock(t *testing.T, h func(w http.ResponseWriter, r *http.Request, body map[string]any)) *mockBazon {
	t.Helper()
	m := &mockBazon{handler: h}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			_ = json.Unmarshal(raw, &body)
		}
		m.mu.Lock()
		m.calls = append(m.calls, record{
			Path:        r.URL.Path,
			Auth:        r.Header.Get("Authorization"),
			Body:        body,
			Method:      r.Method,
			Query:       r.URL.Query(),
			ContentType: r.Header.Get("Content-Type"),
			Raw:         raw,
		})
		m.mu.Unlock()
		m.handler(w, r, body)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockBazon) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

func (m *mockBazon) last() record {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.calls) == 0 {
		return record{}
	}
	return m.calls[len(m.calls)-1]
}

func newTestClient(t *testing.T, srv *httptest.Server, cfg Config, logger Logger) *Client {
	t.Helper()
	if cfg.Token == "" {
		cfg.Token = testToken
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 3 * time.Second
	}
	c, err := NewClientForTest(cfg, srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	c.retryBase = time.Millisecond
	c.sleep = func(ctx context.Context, d time.Duration) error {
		if d > 50*time.Millisecond {
			return errors.New("test would sleep too long")
		}
		return nil
	}
	// Callers may attach a logger after construction (tests use this).
	c.SetLogger(logger)
	return c
}

func okJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

func TestPolicyLevelsAndUnknownMethodRejectedBeforeNetwork(t *testing.T) {
	if !IsReadMethod("getCompanySettings") || IsReadMethod("saleCancel") || IsReadMethod("hackDatabase") {
		t.Fatal("LevelOf classification is wrong")
	}
	for _, m := range []string{"incomeComplete", "incomeRevert", "salePay", "saleRefund", "saleIssue", "saleCancel"} {
		lvl, ok := LevelOf(m)
		if !ok || lvl != LevelCritical {
			t.Errorf("%s must be WRITE_CRITICAL, got %v %v", m, lvl, ok)
		}
	}
	for _, m := range WriteMethods() {
		lvl, ok := LevelOf(m)
		if !ok || lvl != LevelWrite {
			t.Errorf("WRITE %s misclassified %v", m, lvl)
		}
	}
	for _, m := range CriticalMethods() {
		lvl, ok := LevelOf(m)
		if !ok || lvl != LevelCritical {
			t.Errorf("WRITE_CRITICAL %s misclassified %v", m, lvl)
		}
	}
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) { okJSON(w, `{}`) })
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, nil)
	_, err := c.Call(context.Background(), Session{DialogID: "d"}, "hackDatabase", nil)
	if !errors.Is(err, ErrUnknownMethod) {
		t.Fatalf("unknown method err = %v, want ErrUnknownMethod", err)
	}
	_, err = c.Read(context.Background(), Session{DialogID: "d"}, "saleCreate", nil)
	if !errors.Is(err, ErrUnknownMethod) {
		t.Fatalf("Read(write method) err = %v", err)
	}
	if m.count() != 0 {
		t.Fatalf("unknown method reached network: %d calls", m.count())
	}
}

func TestNewClientPinsBazonHostAndTokenRequired(t *testing.T) {
	if _, err := NewClientForTest(Config{}, "https://evil.example.com", nil); err == nil {
		t.Fatal("non-loopback test URL accepted")
	}
	if _, err := NewClient(Config{}, nil); !errors.Is(err, ErrMissingToken) {
		t.Fatalf("NewClient without token err = %v, want ErrMissingToken", err)
	}
	if _, err := NewClient(Config{Token: testToken}, nil); !errors.Is(err, ErrMissingBaseURL) {
		t.Fatalf("NewClient without base URL err = %v, want ErrMissingBaseURL", err)
	}
	for _, raw := range []string{
		"http://triaparts.baz-on.ru/external-api/v2",
		"https://evil.example.com/external-api/v2",
		"https://triaparts.baz-on.ru:444/external-api/v2",
		"https://triaparts.baz-on.ru/external-api/v2/",
		"https://triaparts.baz-on.ru/external-api/v2?x=1",
		"https://triaparts.baz-on.ru/external-api/v2#frag",
		"https://user:pass@triaparts.baz-on.ru/external-api/v2",
		"not a url",
	} {
		_, err := NewClient(Config{Token: testToken, BaseURL: raw}, nil)
		if !errors.Is(err, ErrInvalidBaseURL) {
			t.Errorf("NewClient base %q err = %v, want ErrInvalidBaseURL", raw, err)
		}
		if err != nil && strings.Contains(err.Error(), testToken) {
			t.Fatalf("NewClient error leaked token: %v", err)
		}
	}
	c, err := NewClient(Config{Token: testToken, BaseURL: DefaultBaseURL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.base.String() != DefaultBaseURL {
		t.Fatalf("base = %s, want %s", c.base, DefaultBaseURL)
	}
}

func TestLoadConfigRequiresDocumentedBaseURLWhenEnabled(t *testing.T) {
	env := map[string]string{}
	cfg, err := LoadConfigFrom(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("disabled config: %v", err)
	}
	if cfg.Enabled() || cfg.BaseURL != "" {
		t.Fatalf("disabled config = %+v, want no token/base URL", cfg)
	}

	env["BAZON_TOKEN"] = testToken
	_, err = LoadConfigFrom(func(k string) string { return env[k] })
	if !errors.Is(err, ErrMissingBaseURL) {
		t.Fatalf("enabled without BAZON_BASE_URL err = %v, want ErrMissingBaseURL", err)
	}
	if err != nil && (strings.Contains(err.Error(), testToken) || !strings.Contains(err.Error(), "BAZON_BASE_URL")) {
		t.Fatalf("unclear or leaky config error: %v", err)
	}

	for _, raw := range []string{
		"http://triaparts.baz-on.ru/external-api/v2",
		"https://triaparts.baz-on.ru/external-api/v2/",
		"https://triaparts.baz-on.ru/external-api/v1",
		"https://other.baz-on.ru/external-api/v2",
		"https://triaparts.baz-on.ru:444/external-api/v2",
		"https://triaparts.baz-on.ru/external-api/v2?x=1",
	} {
		env["BAZON_BASE_URL"] = raw
		_, err := LoadConfigFrom(func(k string) string { return env[k] })
		if !errors.Is(err, ErrInvalidBaseURL) {
			t.Errorf("BAZON_BASE_URL=%q err = %v, want ErrInvalidBaseURL", raw, err)
		}
		if err != nil && strings.Contains(err.Error(), testToken) {
			t.Fatalf("config error leaked token: %v", err)
		}
	}

	env["BAZON_BASE_URL"] = "  " + DefaultBaseURL + "  "
	cfg, err = LoadConfigFrom(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("valid enabled config: %v", err)
	}
	if !cfg.Enabled() || cfg.BaseURL != DefaultBaseURL {
		t.Fatalf("enabled config = token:%v base:%q", cfg.Enabled(), cfg.BaseURL)
	}
}

func TestReadonlyBlocksAllWritesAndCritical(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) { okJSON(w, `{"ok":true}`) })
	sess := Session{DialogID: "chat-1", UserText: "создай приход 5", DBWriteAllowed: true, AllowPII: true}
	// Even if the caller would pass every other gate, readonly must win.
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly, WriteChats: map[string]struct{}{"chat-1": {}}, CriticalEnabled: true}, nil)
	for _, method := range append(WriteMethods(), CriticalMethods()...) {
		_, err := c.Call(context.Background(), sess, method, map[string]any{"id": 1})
		if !errors.Is(err, ErrReadOnly) {
			t.Errorf("%s: err = %v, want ErrReadOnly", method, err)
		}
	}
	c2 := newTestClient(t, m.srv, Config{Mode: "", WriteChats: map[string]struct{}{"chat-1": {}}, CriticalEnabled: true}, nil)
	if c2.Config().Mode != ModeReadOnly {
		t.Fatalf("default mode must be readonly, got %q", c2.Config().Mode)
	}
	if m.count() != 0 {
		t.Fatalf("readonly writes hit network: %d", m.count())
	}
}

func TestWriteGatesInOrder(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) { okJSON(w, `{"ok":true}`) })
	// No allowlist.
	c := newTestClient(t, m.srv, Config{Mode: ModeReadWrite, WriteChats: map[string]struct{}{}, CriticalEnabled: true}, nil)
	_, err := c.Call(context.Background(), Session{DialogID: "chat-1", UserText: "создай приход 5", DBWriteAllowed: true}, "incomeCreate", map[string]any{})
	if !errors.Is(err, ErrChatNotAllowed) {
		t.Fatalf("err = %v, want ErrChatNotAllowed", err)
	}
	// Allowlisted but profile denies writes.
	c = newTestClient(t, m.srv, Config{Mode: ModeReadWrite, WriteChats: map[string]struct{}{"chat-1": {}}, CriticalEnabled: true}, nil)
	_, err = c.Call(context.Background(), Session{DialogID: "chat-1", UserText: "создай приход 5", DBWriteAllowed: false}, "incomeCreate", map[string]any{})
	if !errors.Is(err, ErrProfileWriteDenied) {
		t.Fatalf("err = %v, want ErrProfileWriteDenied", err)
	}
	// No explicit request.
	_, err = c.Call(context.Background(), Session{DialogID: "chat-1", UserText: "как создать приход?", DBWriteAllowed: true}, "incomeCreate", map[string]any{})
	if !errors.Is(err, ErrNoExplicitRequest) {
		t.Fatalf("err = %v, want ErrNoExplicitRequest", err)
	}
	// Critical without switch.
	c = newTestClient(t, m.srv, Config{Mode: ModeReadWrite, WriteChats: map[string]struct{}{"chat-1": {}}, CriticalEnabled: false}, nil)
	_, err = c.Call(context.Background(), Session{DialogID: "chat-1", UserText: "оплати продажу 5", DBWriteAllowed: true}, "salePay", map[string]any{"document_id": 5})
	if !errors.Is(err, ErrCriticalDisabled) {
		t.Fatalf("err = %v, want ErrCriticalDisabled", err)
	}
	// Critical with switch still needs confirmation.
	c = newTestClient(t, m.srv, Config{Mode: ModeReadWrite, WriteChats: map[string]struct{}{"chat-1": {}}, CriticalEnabled: true}, nil)
	_, err = c.Call(context.Background(), Session{DialogID: "chat-1", UserText: "оплати продажу 5", DBWriteAllowed: true}, "salePay", map[string]any{"document_id": 5})
	if !errors.Is(err, ErrConfirmationRequired) {
		t.Fatalf("err = %v, want ErrConfirmationRequired", err)
	}
	// setProducts without dry_run=true.
	c = newTestClient(t, m.srv, Config{Mode: ModeReadWrite, WriteChats: map[string]struct{}{"chat-1": {}}}, nil)
	_, err = c.Call(context.Background(), Session{DialogID: "chat-1", UserText: "загрузи товары", DBWriteAllowed: true}, "setProducts", map[string]any{"ids": []int{1}, "fields": []any{}})
	if !errors.Is(err, ErrDryRunRequired) {
		t.Fatalf("err = %v, want ErrDryRunRequired", err)
	}
	if m.count() != 0 {
		t.Fatalf("blocked writes reached network: %d", m.count())
	}
}

func TestExplicitWriteRequest(t *testing.T) {
	yes := []string{"Создай приход №5", "пожалуйста, оплати продажу 12", "загрузи товары из файла"}
	no := []string{"как создать приход?", "можно ли оплатить продажу 5", "расскажи про доставку", "создать приход"}
	for _, s := range yes {
		if !ExplicitWriteRequest(s) {
			t.Errorf("ExplicitWriteRequest(%q) = false, want true", s)
		}
	}
	for _, s := range no {
		if ExplicitWriteRequest(s) {
			t.Errorf("ExplicitWriteRequest(%q) = true, want false", s)
		}
	}
}

func TestBatchOnlyReadMethodsAndRejectsPOST(t *testing.T) {
	good, err := BatchMethods(map[string]any{"request": []any{
		map[string]any{"method": "getProducts", "params": map[string]any{"limit": 10}},
		map[string]any{"method": "getStorages", "httpMethod": "GET"},
	}})
	if err != nil || len(good) != 2 {
		t.Fatalf("good batch = %v, %v", good, err)
	}
	bad := []any{
		map[string]any{"request": []any{map[string]any{"method": "saleCreate"}}},
		map[string]any{"request": []any{map[string]any{"method": "getProducts", "httpMethod": "POST"}}},
		map[string]any{"request": []any{map[string]any{"method": "batch"}}},
		map[string]any{"request": []any{map[string]any{"method": "unknownMethod"}}},
		map[string]any{"request": []any{map[string]any{"method": "getProducts", "httpMethod": "POST"}}},
		map[string]any{"saleCreate": map[string]any{}},
	}
	big := make([]any, MaxBatchCalls+1)
	for i := range big {
		big[i] = map[string]any{"method": "getProducts"}
	}
	bad = append(bad, map[string]any{"request": big})
	for i, params := range bad {
		if _, err := BatchMethods(params); !errors.Is(err, ErrInvalidBatch) {
			t.Errorf("bad batch %d accepted or wrong err: %v", i, err)
		}
	}
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		okJSON(w, `{"response":[{"offset":0,"limit":10,"found":0,"products":[]},{"storages":[]}]}`)
	})
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, nil)
	_, err = c.Call(context.Background(), Session{DialogID: "d"}, "batch", map[string]any{
		"request": []any{map[string]any{"method": "getProducts", "httpMethod": "POST"}},
	})
	if !errors.Is(err, ErrInvalidBatch) {
		t.Fatalf("batch POST err = %v", err)
	}
	if m.count() != 0 {
		t.Fatal("invalid batch reached network")
	}
	if _, err := c.Call(context.Background(), Session{DialogID: "d"}, "batch", map[string]any{
		"request": []any{map[string]any{"method": "getProducts"}},
	}); err != nil {
		t.Fatalf("valid batch failed: %v", err)
	}
	last := m.last()
	if last.Method != http.MethodPost || !strings.HasSuffix(last.Path, "/batch") {
		t.Fatalf("batch request = %s %s", last.Method, last.Path)
	}
	reqs, ok := last.Body["request"].([]any)
	if !ok || len(reqs) != 1 {
		t.Fatalf("batch body must use documented request array, got %v", last.Body)
	}
	item, _ := reqs[0].(map[string]any)
	if item["method"] != "getProducts" {
		t.Fatalf("batch item = %v", item)
	}
}

func TestReadIsGETWithQueryAndBatchShape(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		okJSON(w, `{"offset":0,"limit":2,"found":0,"products":[]}`)
	})
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, nil)
	_, err := c.Read(context.Background(), Session{DialogID: "d"}, "getProducts", map[string]any{
		"limit":        2,
		"ids":          []int{1, 2},
		"with":         []string{"chars"},
		"char_filters": []any{map[string]any{"field": "oldbarcode", "value": "220100"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	last := m.last()
	if last.Method != http.MethodGet || !strings.HasSuffix(last.Path, "/getProducts") {
		t.Fatalf("read request = %s %s", last.Method, last.Path)
	}
	if len(last.Raw) != 0 || last.ContentType != "" {
		t.Fatalf("GET must not have body/content-type: body=%q ct=%q", last.Raw, last.ContentType)
	}
	if last.Query.Get("limit") != "2" {
		t.Errorf("limit = %q", last.Query.Get("limit"))
	}
	if got := last.Query["ids"]; len(got) != 2 || got[0] != "1" || got[1] != "2" {
		t.Errorf("ids query = %v", got)
	}
	if got := last.Query["with"]; len(got) != 1 || got[0] != "chars" {
		t.Errorf("with query = %v", got)
	}
	if last.Query.Get("char_filters[0][field]") != "oldbarcode" || last.Query.Get("char_filters[0][value]") != "220100" {
		t.Errorf("char_filters query = %v", last.Query)
	}
	if last.Auth != "Bearer "+testToken {
		t.Errorf("auth = %q", last.Auth)
	}
	if _, err := c.Read(context.Background(), Session{DialogID: "d"}, "getCompanySettings", nil); err != nil {
		t.Fatal(err)
	}
	if last := m.last(); last.Method != http.MethodGet || len(last.Raw) != 0 || len(last.Query) != 0 {
		t.Fatalf("getCompanySettings request = %+v", last)
	}
}

func TestAddProductPicturesMultipart(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		okJSON(w, `{"product_id":7,"pictures":[{"picture_id":1,"url":"http://example/1.jpg"}]}`)
	})
	c := newTestClient(t, m.srv, Config{Mode: ModeReadWrite, WriteChats: map[string]struct{}{"chat-1": {}}}, nil)
	sess := Session{DialogID: "chat-1", UserText: "загрузи фото товара 7", DBWriteAllowed: true}
	photo := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0xFF, 0xD9}
	_, err := c.Call(context.Background(), sess, "addProductPictures", map[string]any{
		"product_id": 7,
		"photos":     []PhotoFile{{Name: "front.jpg", Data: photo}},
	})
	if err != nil {
		t.Fatalf("addProductPictures: %v", err)
	}
	last := m.last()
	if last.Method != http.MethodPost || !strings.HasSuffix(last.Path, "/addProductPictures") {
		t.Fatalf("request = %s %s", last.Method, last.Path)
	}
	if !strings.HasPrefix(last.ContentType, "multipart/form-data; boundary=") {
		t.Fatalf("content type = %q", last.ContentType)
	}
	raw := last.Raw
	for _, want := range []string{
		`name="product_id"`, "\r\n\r\n7\r\n",
		`name="photos[]"; filename="front.jpg"`, "Content-Type: image/jpeg",
	} {
		if !bytes.Contains(raw, []byte(want)) {
			t.Errorf("multipart body missing %q: %q", want, raw)
		}
	}
	if !bytes.Contains(raw, photo) {
		t.Error("multipart body missing photo bytes")
	}
	if bytes.Contains(raw, []byte(testToken)) {
		t.Error("multipart body leaked token")
	}
	// Missing photos is rejected before any network call.
	before := m.count()
	if _, err := c.Call(context.Background(), sess, "addProductPictures", map[string]any{"product_id": 7}); err == nil {
		t.Fatal("addProductPictures without photos accepted")
	}
	if m.count() != before {
		t.Fatal("invalid addProductPictures reached network")
	}
}

func TestPaginationLimits(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		okJSON(w, `{"offset":20,"limit":500,"found":0,"products":[]}`)
	})
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, nil)
	if _, err := c.Read(context.Background(), Session{DialogID: "d"}, "getProducts", map[string]any{"limit": 1000, "offset": 20}); err != nil {
		t.Fatal(err)
	}
	last := m.last()
	if last.Method != http.MethodGet {
		t.Fatalf("read method = %s, want GET", last.Method)
	}
	if last.Query.Get("limit") != strconv.Itoa(MaxPageLimit) || last.Query.Get("offset") != "20" {
		t.Fatalf("sent query = %v", last.Query)
	}
	if _, err := c.Read(context.Background(), Session{DialogID: "d"}, "getProducts", map[string]any{"offset": -1}); err == nil {
		t.Fatal("negative offset accepted")
	}
	if got := Page(999, -5); got["limit"] != MaxPageLimit || got["offset"] != 0 {
		t.Fatalf("Page = %v", got)
	}
}

func TestHTTPErrorMapping(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   string
	}{
		{401, `{"code":401,"message":"Unauthorized"}`, "401"},
		{403, `{"error":{"code":"FORBIDDEN","message":"no cost access"}}`, "403"},
		{409, `{"code":409,"message":"conflict"}`, "409"},
		{413, `{"error":{"code":"PAYLOAD_TOO_LARGE","message":"Request body must not exceed 5242880 bytes","details":{"max_bytes":5242880}}}`, "413"},
		{422, `{"error":{"code":"VALIDATION_FAILED","message":"validation failed","details":{}}}`, "422"},
	}
	for _, tc := range cases {
		m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		})
		c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, nil)
		c.maxResponseBytes = 1 << 20
		_, err := c.Read(context.Background(), Session{DialogID: "d"}, "getProducts", nil)
		var ae *APIError
		if !errors.As(err, &ae) || ae.StatusCode != tc.status {
			t.Fatalf("status %d: err = %v", tc.status, err)
		}
		if !strings.Contains(ae.PublicMessage(), tc.want) {
			t.Errorf("status %d: public message = %q", tc.status, ae.PublicMessage())
		}
		if strings.Contains(err.Error(), testToken) {
			t.Errorf("error leaks token: %v", err)
		}
	}
}

func TestResponseSizeLimit(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		okJSON(w, `{"items":[`+strings.Repeat(`"x",`, 100)+`"end"]}`)
	})
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, nil)
	c.maxResponseBytes = 64
	_, err := c.Read(context.Background(), Session{DialogID: "d"}, "getProducts", nil)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("err = %v, want ErrResponseTooLarge", err)
	}
}

func TestRedirectRefused(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		http.Redirect(w, r, "https://evil.example.com/steal", http.StatusFound)
	})
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, nil)
	_, err := c.Read(context.Background(), Session{DialogID: "d"}, "getProducts", nil)
	if !errors.Is(err, ErrRedirectRefused) {
		t.Fatalf("err = %v, want ErrRedirectRefused", err)
	}
	if m.count() != 1 {
		t.Fatalf("redirect was followed: %d calls", m.count())
	}
}

func TestReadRetriesOn409And429ButWriteNeverRetries(t *testing.T) {
	var mu sync.Mutex
	n := 0
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		mu.Lock()
		n++
		cur := n
		mu.Unlock()
		w.Header().Set("Retry-After", "0")
		if cur == 1 {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"message":"busy"}`)
			return
		}
		if cur == 2 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"message":"slow down"}`)
			return
		}
		okJSON(w, `{"items":[{"id":1}]}`)
	})
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, nil)
	if _, err := c.Read(context.Background(), Session{DialogID: "d"}, "getProducts", nil); err != nil {
		t.Fatalf("read after retries failed: %v", err)
	}
	if m.count() != 3 {
		t.Fatalf("read attempts = %d, want 3", m.count())
	}

	n = 0
	m2 := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		n++
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"message":"boom"}`)
	})
	c2 := newTestClient(t, m2.srv, Config{Mode: ModeReadWrite, WriteChats: map[string]struct{}{"chat-1": {}}}, nil)
	sess := Session{DialogID: "chat-1", UserText: "создай приход 5", DBWriteAllowed: true}
	_, err := c2.Call(context.Background(), sess, "incomeCreate", map[string]any{})
	if !errors.Is(err, ErrWriteNotRetried) {
		t.Fatalf("write 500 err = %v, want ErrWriteNotRetried", err)
	}
	if m2.count() != 1 {
		t.Fatalf("write was retried: %d calls", m2.count())
	}
}

func TestLogsContainNoTokenOrPII(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"message":"bad token `+testToken+` for ivan@example.com +7 999 123-45-67"}`)
	})
	var buf bytes.Buffer
	logger := log.New(&buf, "", 0)
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, logger)
	_, err := c.Read(context.Background(), Session{DialogID: "chat-1"}, "getProducts", nil)
	if err == nil {
		t.Fatal("expected error")
	}
	out := buf.String()
	if !strings.Contains(out, "method=getProducts") || !strings.Contains(out, "status=401") {
		t.Fatalf("log missing allowed fields: %q", out)
	}
	for _, secret := range []string{testToken, "ivan@example.com", "+7 999 123-45-67", "Authorization", "Bearer"} {
		if strings.Contains(out, secret) {
			t.Errorf("log leaked %q: %q", secret, out)
		}
	}
	if strings.Contains(c.SafeErrorText(err), testToken) {
		t.Errorf("SafeErrorText leaked token: %s", c.SafeErrorText(err))
	}
	if strings.Contains(c.SafeErrorText(err), "ivan@example.com") {
		t.Errorf("SafeErrorText leaked PII: %s", c.SafeErrorText(err))
	}
	if !strings.Contains(m.last().Auth, "Bearer ") {
		t.Fatal("Authorization header was not sent")
	}
}

func TestFormatContextCompressesAndRedactsPII(t *testing.T) {
	raw := json.RawMessage(`{"users":[
		{"id":1,"name":"Фара","phone":"+7 999 123-45-67","email":"a@b.ru","password":"secret","nested":{"x":1},"price":100},
		{"id":2,"name":"Бампер","phone":"+7 999 000-00-00","email":"c@d.ru","price":200},
		{"id":3,"name":"Капот","phone":"+7 999 111-11-11","price":300}
	]}`)
	ctxBlock := FormatContext("getUsers", raw, ContextOptions{MaxRecords: 2, AllowPII: false})
	if !strings.Contains(ctxBlock, "всего записей: 3") || !strings.Contains(ctxBlock, "показано: 2") {
		t.Fatalf("header wrong: %q", ctxBlock)
	}
	if strings.Contains(ctxBlock, "Капот") {
		t.Fatalf("more than MaxRecords shown: %q", ctxBlock)
	}
	for _, leaked := range []string{"999 123-45-67", "a@b.ru", "secret", "000-00-00", "c@d.ru"} {
		if strings.Contains(ctxBlock, leaked) {
			t.Errorf("context leaked %q: %q", leaked, ctxBlock)
		}
	}
	if !strings.Contains(ctxBlock, "[скрыто]") {
		t.Errorf("no masking marker in %q", ctxBlock)
	}
	allowed := FormatContext("getUsers", raw, ContextOptions{MaxRecords: 1, AllowPII: true})
	if !strings.Contains(allowed, "+7 999 123-45-67") || !strings.Contains(allowed, "a@b.ru") {
		t.Errorf("AllowPII=true did not include PII: %q", allowed)
	}
	if strings.Contains(allowed, "secret") {
		t.Errorf("password-like field leaked even with AllowPII: %q", allowed)
	}
	empty := FormatContext("getProducts", json.RawMessage(`{"offset":0,"limit":5,"found":0,"products":[]}`), ContextOptions{})
	if !strings.Contains(empty, "записей не найдено") {
		t.Errorf("empty context = %q", empty)
	}
	docRaw := json.RawMessage(`{"offset":0,"limit":5,"found":3,"documents":[
		{"id":1,"number":"С-1","type":"sale","state":"draft","sum":100},
		{"id":2,"number":"С-2","type":"sale","state":"issued","sum":200}]}`)
	docCtx := FormatContext("getSales", docRaw, ContextOptions{MaxRecords: 1})
	if !strings.Contains(docCtx, "всего записей: 3") || !strings.Contains(docCtx, "показано: 1") ||
		!strings.Contains(docCtx, "number: С-1") || strings.Contains(docCtx, "С-2") {
		t.Errorf("documents envelope context = %q", docCtx)
	}
	single := FormatContext("getProduct", json.RawMessage(`{"product":{"id":10,"name":"Фара","price":500,"amount":2}}`), ContextOptions{})
	if !strings.Contains(single, "name: Фара") || !strings.Contains(single, "price: 500") || strings.Contains(single, `"product"`) {
		t.Errorf("single product envelope context = %q", single)
	}
	if emptyFound := FormatContext("getSales", json.RawMessage(`{"offset":0,"limit":5,"found":0,"documents":[]}`), ContextOptions{}); !strings.Contains(emptyFound, "записей не найдено") {
		t.Errorf("empty documents context = %q", emptyFound)
	}
	itemsCtx := FormatContext("getSalesItems", json.RawMessage(`{"offset":0,"limit":10,"found":2,"items":[{"id":1,"document_id":5,"document_number":"С-1","product_id":10,"name":"Фара","amount":2,"price":500,"sum":1000}]}`), ContextOptions{})
	if !strings.Contains(itemsCtx, "всего записей: 2") || !strings.Contains(itemsCtx, "document_number: С-1") || !strings.Contains(itemsCtx, "amount: 2") {
		t.Errorf("items envelope context = %q", itemsCtx)
	}
	companyCtx := FormatContext("getCompanySettings", json.RawMessage(`{"company":{"id":1,"name":"Тест","host":"example.baz-on.ru","timezone_name":"Europe/Moscow"}}`), ContextOptions{})
	if !strings.Contains(companyCtx, "name: Тест") || strings.Contains(companyCtx, `"company"`) {
		t.Errorf("company envelope context = %q", companyCtx)
	}
}

func TestServiceReadAddsContextAndRespectsPII(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		okJSON(w, `{"users":[{"id":7,"name":"Иван","fio":"Иван Иванов","phone":"+7 999 123-45-67","email":"ivan@example.com","is_banned":false}]}`)
	})
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, nil)
	svc := NewService(c, nil)

	// No explicit PII request: masked even if AllowPII.
	out := svc.Handle(context.Background(), Message{DialogID: "d1", Text: "покажи список пользователей"})
	if !out.Handled || out.Reply != "" || out.Method != "getUsers" {
		t.Fatalf("out = %+v", out)
	}
	if strings.Contains(out.Context, "123-45-67") || strings.Contains(out.Context, "ivan@example.com") {
		t.Fatalf("PII leaked in context: %q", out.Context)
	}
	if !strings.Contains(out.Context, "Иван") {
		t.Fatalf("safe fields missing: %q", out.Context)
	}
	// getUsers has no documented query parameters: GET, no limit/offset added.
	last := m.last()
	if last.Method != http.MethodGet || !strings.HasSuffix(last.Path, "/getUsers") || len(last.Query) != 0 {
		t.Fatalf("getUsers request = %+v", last)
	}
	// Explicit request but profile denies allowPII: still masked.
	out = svc.Handle(context.Background(), Message{DialogID: "d1", Text: "покажи телефон и email пользователей"})
	if strings.Contains(out.Context, "ivan@example.com") {
		t.Fatalf("PII leaked without allowPII: %q", out.Context)
	}
	if svc.Handle(context.Background(), Message{DialogID: "d1", Text: "привет"}).Handled {
		t.Fatal("greeting must not be handled as Bazon request")
	}
}

func TestServiceReadContextAllowsPIIOnlyWhenExplicitAndAllowed(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		okJSON(w, `{"users":[{"id":7,"name":"Иван","phone":"+7 999 123-45-67","email":"ivan@example.com"}]}`)
	})
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, nil)
	svc := NewService(c, nil)
	out := svc.Handle(context.Background(), Message{DialogID: "d1", Text: "покажи телефон и email пользователей", AllowPII: true})
	if !strings.Contains(out.Context, "+7 999 123-45-67") || !strings.Contains(out.Context, "ivan@example.com") {
		t.Fatalf("explicit allowed PII missing: %q", out.Context)
	}
	out = svc.Handle(context.Background(), Message{DialogID: "d1", Text: "покажи список пользователей", AllowPII: true})
	if strings.Contains(out.Context, "123-45-67") || strings.Contains(out.Context, "ivan@example.com") {
		t.Fatalf("PII shown without explicit ask: %q", out.Context)
	}
	out = svc.Handle(context.Background(), Message{DialogID: "d1", Text: "покажи телефон и email пользователей", AllowPII: false})
	if strings.Contains(out.Context, "123-45-67") || strings.Contains(out.Context, "ivan@example.com") {
		t.Fatalf("PII shown when profile denies allowPII: %q", out.Context)
	}
}

func TestServiceWriteDenials(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) { okJSON(w, `{"ok":true}`) })
	svcFor := func(cfg Config) *Service {
		c := newTestClient(t, m.srv, cfg, nil)
		return NewService(c, nil)
	}
	// Readonly.
	out := svcFor(Config{Mode: ModeReadOnly, WriteChats: map[string]struct{}{"chat-1": {}}}).Handle(context.Background(), Message{DialogID: "chat-1", Text: "создай приход 5"})
	if !out.Handled || !strings.Contains(out.Reply, "только чтения") {
		t.Fatalf("readonly reply = %+v", out)
	}
	// Not allowlisted.
	out = svcFor(Config{Mode: ModeReadWrite}).Handle(context.Background(), Message{DialogID: "chat-1", Text: "создай приход 5"})
	if !strings.Contains(out.Reply, "BAZON_WRITE_CHATS") {
		t.Fatalf("allowlist reply = %+v", out)
	}
	// Profile denies writes (AllowPII-style profile flag is false by default).
	out = svcFor(Config{Mode: ModeReadWrite, WriteChats: map[string]struct{}{"chat-1": {}}}).Handle(context.Background(), Message{DialogID: "chat-1", Text: "создай приход 5"})
	if !strings.Contains(out.Reply, "dbWriteAllowed") {
		t.Fatalf("profile reply = %+v", out)
	}
	// How-to question is not treated as write.
	c := newTestClient(t, m.srv, Config{Mode: ModeReadWrite, WriteChats: map[string]struct{}{"chat-1": {}}, CriticalEnabled: true}, nil)
	svc := NewService(c, nil)
	if out := svc.Handle(context.Background(), Message{DialogID: "chat-1", Text: "как создать продажу?", DBWriteAllowed: true}); out.Handled {
		t.Fatalf("how-to question handled as write: %+v", out)
	}
	// Critical disabled.
	out = svcFor(Config{Mode: ModeReadWrite, WriteChats: map[string]struct{}{"chat-1": {}}, CriticalEnabled: false}).Handle(context.Background(), Message{DialogID: "chat-1", Text: "оплати продажу 5", DBWriteAllowed: true})
	if !strings.Contains(out.Reply, "BAZON_CRITICAL_ENABLED") {
		t.Fatalf("critical disabled reply = %+v", out)
	}
	if m.count() != 0 {
		t.Fatalf("denied writes hit network: %d", m.count())
	}
}

func TestServiceSetProductsDryRunThenConfirm(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if dry, _ := body["dry_run"].(bool); dry {
			okJSON(w, `{"matched_count":42,"updated_count":0}`)
			return
		}
		okJSON(w, `{"matched_count":42,"updated_count":3}`)
	})
	c := newTestClient(t, m.srv, Config{Mode: ModeReadWrite, WriteChats: map[string]struct{}{"chat-1": {}}}, nil)
	svc := NewService(c, nil)
	fixed := "123456"
	svc.newCode = func() (string, error) { return fixed, nil }
	now := time.Unix(1000, 0)
	svc.now = func() time.Time { return now }

	msg := `загрузи товары: {"ids":[1,2],"fields":[{"field":"name","action":"set","value":"Фара"}]}`
	out := svc.Handle(context.Background(), Message{DialogID: "chat-1", Text: msg, DBWriteAllowed: true})
	if !out.Handled || !strings.Contains(out.Reply, "matched_count=42") || !strings.Contains(out.Reply, "подтверждаю "+fixed) {
		t.Fatalf("dryrun reply = %q", out.Reply)
	}
	first := m.last()
	if m.count() != 1 || first.Body["dry_run"] != true || first.Method != http.MethodPost || !strings.HasSuffix(first.Path, "/setProducts") {
		t.Fatalf("expected one dry-run POST call, got %d body=%v", m.count(), first.Body)
	}
	if _, ok := first.Body["ids"].([]any); !ok || first.Body["fields"] == nil {
		t.Fatalf("setProducts body lost documented ids/fields: %v", first.Body)
	}
	if _, legacy := first.Body["dryrun"]; legacy {
		t.Fatalf("legacy dryrun field sent: %v", first.Body)
	}
	// Wrong code keeps pending and makes no call.
	bad := svc.Handle(context.Background(), Message{DialogID: "chat-1", Text: "подтверждаю 000000"})
	if !bad.Handled || !strings.Contains(bad.Reply, "Неверный код") || m.count() != 1 {
		t.Fatalf("wrong code = %+v calls=%d", bad, m.count())
	}
	// Right code executes the real call once with dry_run=false.
	ok := svc.Handle(context.Background(), Message{DialogID: "chat-1", Text: "подтверждаю " + fixed})
	if !ok.Handled || !strings.Contains(ok.Reply, "Выполнено: setProducts") {
		t.Fatalf("confirm reply = %+v", ok)
	}
	if m.count() != 2 || m.last().Body["dry_run"] != false {
		t.Fatalf("real call not executed as expected: calls=%d body=%v", m.count(), m.last().Body)
	}
	// Code is one-time.
	again := svc.Handle(context.Background(), Message{DialogID: "chat-1", Text: "подтверждаю " + fixed})
	if !strings.Contains(again.Reply, "Нет операции") || m.count() != 2 {
		t.Fatalf("code reused: %+v calls=%d", again, m.count())
	}
}

func TestServiceCriticalConfirmationAndExpiry(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		okJSON(w, `{"orders":[],"document":{"id":5,"number":"С-1","state":"paid","sum":1000}}`)
	})
	c := newTestClient(t, m.srv, Config{Mode: ModeReadWrite, WriteChats: map[string]struct{}{"chat-1": {}}, CriticalEnabled: true}, nil)
	svc := NewService(c, nil)
	code := "654321"
	svc.newCode = func() (string, error) { return code, nil }
	now := time.Unix(2000, 0)
	svc.now = func() time.Time { return now }

	out := svc.Handle(context.Background(), Message{DialogID: "chat-1", Text: "оплати продажу 5 на сумму 1000", DBWriteAllowed: true})
	if !out.Handled || !strings.Contains(out.Reply, "salePay") || !strings.Contains(out.Reply, "document_id=5") || !strings.Contains(out.Reply, "1000") || !strings.Contains(out.Reply, "подтверждаю "+code) {
		t.Fatalf("critical prompt = %q", out.Reply)
	}
	if m.count() != 0 {
		t.Fatalf("critical call ran before confirmation: %d", m.count())
	}
	// Expired code is rejected without a call.
	now = now.Add(ConfirmTTL + time.Second)
	expired := svc.Handle(context.Background(), Message{DialogID: "chat-1", Text: "подтверждаю " + code})
	if !strings.Contains(expired.Reply, "истёк") || m.count() != 0 {
		t.Fatalf("expired confirm = %+v calls=%d", expired, m.count())
	}
	// A fresh request gets a fresh code and succeeds within TTL.
	now = now.Add(time.Second)
	_ = svc.Handle(context.Background(), Message{DialogID: "chat-1", Text: "оплати продажу 5 на сумму 1000", DBWriteAllowed: true})
	ok := svc.Handle(context.Background(), Message{DialogID: "chat-1", Text: "подтверждаю " + code})
	if !ok.Handled || !strings.Contains(ok.Reply, "Выполнено: salePay") {
		t.Fatalf("confirm reply = %+v", ok)
	}
	last := m.last()
	if m.count() != 1 || last.Body["document_id"] != float64(5) || last.Body["sum"] != float64(1000) ||
		last.Method != http.MethodPost || !strings.HasSuffix(last.Path, "/salePay") {
		t.Fatalf("call = %+v count=%d", last, m.count())
	}
}

func TestServicePlainWriteReportsAPIErrorWithoutRetry(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, `{"message":"bad amount for user@example.com"}`)
	})
	c := newTestClient(t, m.srv, Config{Mode: ModeReadWrite, WriteChats: map[string]struct{}{"chat-1": {}}}, nil)
	svc := NewService(c, nil)
	out := svc.Handle(context.Background(), Message{DialogID: "chat-1", Text: "создай приход на сумму 500", DBWriteAllowed: true})
	if !out.Handled || !strings.Contains(out.Reply, "Не удалось выполнить incomeCreate") || !strings.Contains(out.Reply, "422") {
		t.Fatalf("reply = %q", out.Reply)
	}
	if strings.Contains(out.Reply, "user@example.com") {
		t.Fatalf("reply leaked PII: %q", out.Reply)
	}
	if m.count() != 1 {
		t.Fatalf("plain write retried or skipped: %d", m.count())
	}
}

func TestServiceReadErrorAddsUnavailableContext(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"message":"bad credentials"}`)
	})
	var buf bytes.Buffer
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, log.New(&buf, "", 0))
	svc := NewService(c, nil)
	out := svc.Handle(context.Background(), Message{DialogID: "d", Text: "покажи список товаров"})
	if !out.Handled || out.Err == nil || !strings.Contains(out.Context, "недоступны") || !strings.Contains(out.Context, "getProducts") {
		t.Fatalf("out = %+v", out)
	}
	if strings.Contains(buf.String(), testToken) {
		t.Fatal("log leaked token")
	}
}

func TestConfirmCodeRegexp(t *testing.T) {
	re := regexp.MustCompile(`\d{6}`)
	if !re.MatchString("123456") {
		t.Fatal("sanity")
	}
	for _, ok := range []string{"подтверждаю 123456", "Подтверждаю   123456!"[:len("Подтверждаю   123456")], " подтверждаю 000001 "} {
		if confirmRe.FindStringSubmatch(ok) == nil {
			t.Errorf("confirmRe did not match %q", ok)
		}
	}
	for _, bad := range []string{"подтверждаю 12345", "подтверждаю abcdef", "да 123456"} {
		if confirmRe.FindStringSubmatch(bad) != nil {
			t.Errorf("confirmRe matched %q", bad)
		}
	}
}
