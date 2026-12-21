package bazon

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

type fakeAdResolver struct {
	productID int
	found     bool
	err       error
	calls     []string
}

func (f *fakeAdResolver) ResolveProductID(_ context.Context, autoloadID string) (int, bool, error) {
	f.calls = append(f.calls, autoloadID)
	return f.productID, f.found, f.err
}

func TestNewAdResolverModes(t *testing.T) {
	for _, mode := range []string{"", "none", " NONE "} {
		r, err := NewAdResolver(mode)
		if err != nil || r == nil {
			t.Fatalf("NewAdResolver(%q) = %v, %v", mode, r, err)
		}
		id, found, err := r.ResolveProductID(context.Background(), "517112973")
		if id != 0 || found || err != nil {
			t.Fatalf("none resolver(%q) = %d, %v, %v; want 0,false,nil", mode, id, found, err)
		}
	}
	if _, err := NewAdResolver(AdResolverModeDocumented); !errors.Is(err, ErrAdResolverNotDocumented) {
		t.Fatalf("documented mode err = %v, want ErrAdResolverNotDocumented", err)
	}
	if _, err := NewAdResolver("auto"); err == nil {
		t.Fatal("unknown resolver mode accepted")
	}
}

func TestServiceAutoloadNoneNeedsAdminWithoutNetwork(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		okJSON(w, `{"products":[]}`)
	})
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, nil)
	svc := NewService(c, nil)

	// Even a generic read-looking phrase must not fall through to the chatbot
	// or make a request when the autoload ID cannot be resolved.
	out := svc.Handle(context.Background(), Message{
		DialogID:   "chat-ad",
		Text:       "покажи список товаров",
		AutoloadID: " 517112973 ",
	})
	if !out.Handled || out.Method != "ad_resolver" {
		t.Fatalf("out = %+v, want handled ad_resolver", out)
	}
	if !out.NeedsAdmin || out.AdminReason != AdminReasonAutoloadUndetermined {
		t.Fatalf("admin fallback = %+v, want reason %q", out, AdminReasonAutoloadUndetermined)
	}
	if out.Reply != "" || out.Context != "" || len(out.Photos) != 0 || out.Err != nil {
		t.Fatalf("unresolved autoload prepared output: %+v", out)
	}
	if m.count() != 0 {
		t.Fatalf("unresolved autoload hit network: %d", m.count())
	}
}

func TestServiceAutoloadResolverReceivesTrimmedIDAndErrorNeedsAdmin(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		okJSON(w, `{"product":{"id":1,"name":"Фара"}}`)
	})
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, nil)
	svc := NewService(c, nil)
	res := &fakeAdResolver{err: errors.New("lookup failed")}
	svc.SetAdResolver(res)

	out := svc.Handle(context.Background(), Message{
		DialogID:   "chat-ad",
		Text:       "Есть фара?",
		AutoloadID: " 517112973 ",
	})
	if !out.Handled || !out.NeedsAdmin || out.AdminReason != AdminReasonAutoloadUndetermined || out.Reply != "" {
		t.Fatalf("resolver error out = %+v", out)
	}
	if len(res.calls) != 1 || res.calls[0] != "517112973" {
		t.Fatalf("resolver calls = %v, want trimmed id", res.calls)
	}
	if m.count() != 0 {
		t.Fatalf("resolver error hit network: %d", m.count())
	}

	// nil restores the safe default resolver.
	svc.SetAdResolver(nil)
	if _, ok := svc.adResolverSnapshot().(noneAdResolver); !ok {
		t.Fatalf("nil resolver did not restore noneAdResolver: %T", svc.adResolverSnapshot())
	}
}

func TestServiceAutoloadResolvedProductChainUsesGetProductWithChars(t *testing.T) {
	const productJSON = `{
		"product": {
			"id": 162326,
			"name": "Фара левая",
			"price": 9500,
			"amount": 3,
			"reserved": 1,
			"in_storages": "Основной",
			"by_storages": [
				{"storage_id": 50, "amount": 2, "reserved": 1, "moving_amount": 0, "moving_reserved": 0},
				{"storage_id": 60, "amount": 1, "reserved": 0, "moving_amount": 0, "moving_reserved": 0}
			],
			"pictures_urls": [
				"https://cdn.example/1.jpg",
				"https://cdn.example/2.jpg",
				"https://cdn.example/3.jpg"
			],
			"chars": {
				"condition": "Б/у, оригинал",
				"chars_part": {"partname_id": 2, "partname_name": "Фара левая", "mfrnumber": "81150-33A70"}
			}
		}
	}`
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/getProduct") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		okJSON(w, productJSON)
	})
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, nil)
	svc := NewService(c, nil)
	res := &fakeAdResolver{productID: 162326, found: true}
	svc.SetAdResolver(res)

	out := svc.Handle(context.Background(), Message{
		DialogID:     "chat-ad",
		Text:         "Есть фара?",
		AutoloadID:   "517112973",
		PhotoRequest: PhotoRequestPreview,
	})
	if !out.Handled || out.Method != "getProduct" || out.NeedsAdmin || out.Err != nil {
		t.Fatalf("resolved out = %+v", out)
	}
	if len(res.calls) != 1 || res.calls[0] != "517112973" {
		t.Fatalf("resolver calls = %v", res.calls)
	}
	if m.count() != 1 {
		t.Fatalf("network calls = %d, want 1 getProduct", m.count())
	}
	last := m.last()
	if last.Method != http.MethodGet || !strings.HasSuffix(last.Path, "/getProduct") {
		t.Fatalf("request = %s %s, want GET /getProduct", last.Method, last.Path)
	}
	if last.Query.Get("id") != "162326" {
		t.Fatalf("getProduct id = %q, want 162326", last.Query.Get("id"))
	}
	if got := last.Query["with"]; len(got) != 1 || got[0] != "chars" {
		t.Fatalf("getProduct with = %v, want [chars]", got)
	}
	for _, want := range []string{
		"Фара левая",
		"Состояние: Б/у, оригинал.",
		"Цена: 9 500 ₽.",
		"В наличии: 3 шт. (свободно 2 шт.).",
		"склад #50 — свободно 1 шт.",
		"склад #60 — свободно 1 шт.",
		"Склады: Основной.",
		"Фото прикрепляю к сообщению.",
	} {
		if !strings.Contains(out.Reply, want) {
			t.Errorf("reply missing %q:\n%s", want, out.Reply)
		}
	}
	if len(out.Photos) != 2 || out.Photos[0] != "https://cdn.example/1.jpg" || out.Photos[1] != "https://cdn.example/2.jpg" {
		t.Fatalf("preview photos = %v, want first 2 URLs", out.Photos)
	}

	// "all" passes through the same existing photo pipeline without the
	// per-option preview cap.
	out = svc.Handle(context.Background(), Message{
		DialogID:     "chat-ad",
		Text:         "покажи все фото",
		AutoloadID:   "517112973",
		PhotoRequest: PhotoRequestAll,
	})
	if !out.Handled || len(out.Photos) != 3 {
		t.Fatalf("all photos = %+v, want 3", out)
	}
	if m.count() != 2 {
		t.Fatalf("network calls after all-photo request = %d, want 2", m.count())
	}
}

func TestServiceAutoloadGetProductFailureNeedsAdminNoDraft(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		w.WriteHeader(http.StatusNotFound)
		okJSON(w, `{"message":"product not found"}`)
	})
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, nil)
	svc := NewService(c, nil)
	svc.SetAdResolver(&fakeAdResolver{productID: 162326, found: true})

	out := svc.Handle(context.Background(), Message{
		DialogID:   "chat-ad",
		Text:       "Есть фара?",
		AutoloadID: "517112973",
	})
	if !out.Handled || out.Method != "getProduct" || !out.NeedsAdmin {
		t.Fatalf("getProduct failure out = %+v", out)
	}
	if out.AdminReason != AdminReasonAutoloadUndetermined || out.Reply != "" || out.Err == nil || len(out.Photos) != 0 {
		t.Fatalf("getProduct failure fallback = %+v", out)
	}
	if m.count() != 1 {
		t.Fatalf("network calls = %d, want 1", m.count())
	}
}

func TestReadonlyForbidsNamedWritesAndMixedBatch(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		okJSON(w, `{"response":[{"product":{"id":1}},{"storages":[]}]}`)
	})
	cfg := Config{Mode: ModeReadOnly, WriteChats: map[string]struct{}{"chat-1": {}}, CriticalEnabled: true}
	c := newTestClient(t, m.srv, cfg, nil)
	sess := Session{DialogID: "chat-1", UserText: "создай приход 5", DBWriteAllowed: true, AllowPII: true}

	named := append([]string{"addProductPictures", "setProducts", "setContractor"}, WriteMethods()...)
	named = append(named, CriticalMethods()...)
	for _, method := range named {
		_, err := c.Call(context.Background(), sess, method, map[string]any{"id": 1})
		if !errors.Is(err, ErrReadOnly) {
			t.Errorf("%s: err = %v, want ErrReadOnly", method, err)
		}
	}

	// Mixed POST /batch is rejected before any network I/O, even when one
	// nested call is an allowlisted GET.
	badBatches := []map[string]any{
		{"request": []any{
			map[string]any{"method": "getProduct", "params": map[string]any{"id": 1}},
			map[string]any{"method": "addProductPictures"},
		}},
		{"request": []any{
			map[string]any{"method": "getProducts", "params": map[string]any{"limit": 1}},
			map[string]any{"method": "setProducts"},
		}},
		{"request": []any{
			map[string]any{"method": "getStorages"},
			map[string]any{"method": "setContractor"},
		}},
		{"request": []any{
			map[string]any{"method": "getProduct", "params": map[string]any{"id": 1}, "httpMethod": "POST"},
		}},
		{"request": []any{
			map[string]any{"method": "getProduct", "params": map[string]any{"id": 1}, "verb": "post"},
		}},
		{"request": []any{
			map[string]any{"method": "getProduct", "params": map[string]any{"id": 1}},
			map[string]any{"method": "salePay", "params": map[string]any{"document_id": 1}},
		}},
		{"request": []any{
			map[string]any{"method": "getProduct", "params": map[string]any{"id": 1}},
			map[string]any{"method": "batch"},
		}},
	}
	for i, params := range badBatches {
		if _, err := c.Call(context.Background(), sess, "batch", params); !errors.Is(err, ErrInvalidBatch) {
			t.Errorf("bad mixed batch %d err = %v, want ErrInvalidBatch", i, err)
		}
	}
	if m.count() != 0 {
		t.Fatalf("forbidden writes/mixed batches hit network: %d", m.count())
	}

	// A batch where every nested call is an allowlisted GET is allowed in
	// readonly mode and still goes over POST /batch.
	good := map[string]any{"request": []any{
		map[string]any{"method": "getProduct", "params": map[string]any{"id": 1, "with": []string{"chars"}}},
		map[string]any{"method": "getStorages", "httpMethod": "GET"},
	}}
	if _, err := c.Call(context.Background(), sess, "batch", good); err != nil {
		t.Fatalf("valid GET-only batch failed: %v", err)
	}
	if m.count() != 1 {
		t.Fatalf("valid batch calls = %d, want 1", m.count())
	}
	last := m.last()
	if last.Method != http.MethodPost || !strings.HasSuffix(last.Path, "/batch") {
		t.Fatalf("batch request = %s %s, want POST /batch", last.Method, last.Path)
	}
	reqs, _ := last.Body["request"].([]any)
	if len(reqs) != 2 {
		t.Fatalf("batch request body = %v, want 2 calls", last.Body)
	}
	for i, want := range []string{"getProduct", "getStorages"} {
		item, _ := reqs[i].(map[string]any)
		if item["method"] != want {
			t.Fatalf("batch item %d = %v, want %s", i, item, want)
		}
		if _, exists := item["httpMethod"]; exists {
			t.Fatalf("batch item %d leaked httpMethod into wire body: %v", i, item)
		}
	}

	// Undocumented ad lookup methods are unknown and rejected before network.
	for _, method := range []string{"getAd", "getAutoload", "searchByAdID"} {
		if _, err := c.Call(context.Background(), sess, method, map[string]any{"id": 517112973}); !errors.Is(err, ErrUnknownMethod) {
			t.Errorf("%s: err = %v, want ErrUnknownMethod", method, err)
		}
	}
	if m.count() != 1 {
		t.Fatalf("unknown methods hit network: %d", m.count())
	}
}

func TestServiceReadonlyDeniesNamedWriteCommands(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		okJSON(w, `{"ok":true}`)
	})
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly, WriteChats: map[string]struct{}{"chat-1": {}}, CriticalEnabled: true}, nil)
	svc := NewService(c, nil)
	cases := []struct {
		name string
		text string
	}{
		{"addProductPictures", "добавь фото товара 5"},
		{"setProducts", `загрузи товары: {"ids":[1],"fields":[{"field":"name","action":"set","value":"Фара"}]}`},
		{"setContractor", "измени контрагента 5"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wi, ok := detectWriteIntent(tc.text)
			if !ok || wi.Method != tc.name {
				t.Fatalf("detectWriteIntent(%q) = %+v, %v; want %s", tc.text, wi, ok, tc.name)
			}
			out := svc.Handle(context.Background(), Message{DialogID: "chat-1", Text: tc.text, DBWriteAllowed: true})
			if !out.Handled || !strings.Contains(out.Reply, "только чтения") {
				t.Fatalf("readonly reply = %+v, want denial", out)
			}
		})
	}
	if m.count() != 0 {
		t.Fatalf("readonly write commands hit network: %d", m.count())
	}
}
