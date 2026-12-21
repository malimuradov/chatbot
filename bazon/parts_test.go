package bazon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

type fakeAvitoResolver struct {
	query AvitoQuery
	link  string
	err   error
	calls int
}

func (f *fakeAvitoResolver) FindItemLink(ctx context.Context, q AvitoQuery) (string, error) {
	f.calls++
	f.query = q
	return f.link, f.err
}

func partsMock(t *testing.T) (*mockBazon, *fakeAvitoResolver) {
	t.Helper()
	resolver := &fakeAvitoResolver{link: "https://www.avito.ru/moskva/zapchasti_i_aksessuary/fara_levaya_toyota_camry_2012_1234567890"}
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		q := r.URL.Query()
		switch {
		case strings.HasSuffix(r.URL.Path, "/getPartnames"):
			okJSON(w, `{"offset":0,"limit":500,"found":3,"partnames":[
				{"id":1,"name":"Фара левая","ethalon_name":"Фара"},
				{"id":2,"name":"Фара правая","ethalon_name":"Фара"},
				{"id":3,"name":"Бампер передний","ethalon_name":"Бампер"}
			]}`)
		case strings.HasSuffix(r.URL.Path, "/getCarsrc"):
			switch q.Get("number") {
			case "1001":
				okJSON(w, `{"carsrc":{"id":5,"number":"1001","mark":"Toyota","model":"Camry","year":"2012","status":"active"}}`)
			case "1002":
				okJSON(w, `{"carsrc":{"id":6,"number":"1002","mark":"Toyota","model":"Corolla","year":"2012","status":"active"}}`)
			default:
				w.WriteHeader(http.StatusNotFound)
				okJSON(w, `{"error":{"message":"not found"}}`)
			}
		case strings.HasSuffix(r.URL.Path, "/getCarsrcs"):
			okJSON(w, `{"found":2,"carsrcs":[
				{"id":5,"number":"1001","mark":"Toyota","model":"Camry","year":"2012"},
				{"id":6,"number":"1002","mark":"Toyota","model":"Corolla","year":"2012"}
			]}`)
		case strings.HasSuffix(r.URL.Path, "/getProducts"):
			if q.Get("carsrc_number") == "1002" {
				okJSON(w, `{"found":0,"products":[]}`)
				return
			}
			okJSON(w, `{"found":4,"products":[
				{"id":11,"name":"Фара левая Toyota Camry 2012","price":8500,"amount":1,"reserved":0,
				 "pictures_urls":["https://cdn.example.test/photo1.jpg","https://cdn.example.test/photo2.jpg"],
				 "chars":{"condition":"Б/у, оригинал","chars_part":{"partname_id":1,"partname_name":"Фара левая","carsrc":"1001","front_back":"front","left_right":"left","mfrnumber":"81110-33A70","manufacturer":"Toyota"}}},
				{"id":12,"name":"Фара правая Toyota Camry 2012","price":9000,"amount":2,"reserved":0,
				 "pictures_urls":["https://cdn.example.test/photo3.jpg"],
				 "chars":{"condition":"Б/у, оригинал","chars_part":{"partname_id":2,"partname_name":"Фара правая","carsrc":"1001","front_back":"front","left_right":"right","mfrnumber":"81150-33A70","manufacturer":"Toyota"}}},
				{"id":13,"name":"Фара левая Toyota Camry 2012 (резерв)","price":8000,"amount":1,"reserved":1,
				 "chars":{"chars_part":{"partname_id":1,"partname_name":"Фара левая","front_back":"front","left_right":"left","mfrnumber":"81110-33A70"}}},
				{"id":14,"name":"Бампер передний Toyota Camry 2012","price":12000,"amount":1,"reserved":0,
				 "chars":{"chars_part":{"partname_id":3,"partname_name":"Бампер передний","left_right":"","front_back":"front","mfrnumber":"52119-33908"}}}
			]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			okJSON(w, `{"error":{"message":"unexpected method"}}`)
		}
	})
	return m, resolver
}

func newPartsService(t *testing.T, m *mockBazon, resolver AvitoResolver) *Service {
	t.Helper()
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, nil)
	svc := NewService(c, nil)
	if resolver != nil {
		svc.SetAvitoResolver(resolver)
	}
	return svc
}

func TestPartsDonorSideSwitchAndApprovalLink(t *testing.T) {
	m, resolver := partsMock(t)
	svc := newPartsService(t, m, resolver)
	ctx := context.Background()

	out := svc.Handle(ctx, Message{DialogID: "avito-1", Text: "нужна фара левая на донор 1001"})
	if !out.Handled || !strings.Contains(out.Reply, "Фара левая") || !strings.Contains(out.Reply, "8 500") || !strings.Contains(out.Reply, "81110-33A70") {
		t.Fatalf("left headlight reply = %+v", out)
	}
	if strings.Contains(out.Reply, "Фара правая") || strings.Contains(out.Reply, "Бампер") || strings.Contains(out.Reply, "резерв") {
		t.Fatalf("left reply contains filtered option: %q", out.Reply)
	}
	if len(out.Photos) != 2 || out.Photos[0] != "https://cdn.example.test/photo1.jpg" {
		t.Fatalf("photos = %v", out.Photos)
	}
	// getProducts must use documented filters.
	last := m.last()
	if !strings.HasSuffix(last.Path, "/getProducts") || last.Method != http.MethodGet {
		t.Fatalf("last call = %+v", last)
	}
	for k, want := range map[string]string{
		"category_id": "1", "carsrc_number": "1001", "in_stock_filter": "available",
		"with": "chars_full", "limit": "500", "offset": "0",
	} {
		if got := last.Query.Get(k); got != want {
			t.Errorf("getProducts query %s = %q, want %q", k, got, want)
		}
	}

	// "а правая?" must look up the right headlight for the same donor.
	out = svc.Handle(ctx, Message{DialogID: "avito-1", Text: "а правая?"})
	if !out.Handled || !strings.Contains(out.Reply, "Фара правая") || !strings.Contains(out.Reply, "9 000") || !strings.Contains(out.Reply, "81150-33A70") {
		t.Fatalf("right headlight reply = %+v", out)
	}
	// "есть ли права" is the same side follow-up in customer wording.
	out = svc.Handle(ctx, Message{DialogID: "avito-1", Text: "есть ли права"})
	if !out.Handled || !strings.Contains(out.Reply, "Фара правая") || !strings.Contains(out.Reply, "9 000") {
		t.Fatalf("right headlight follow-up reply = %+v", out)
	}
	if strings.Contains(out.Reply, "донор") || strings.Contains(out.Reply, "Донор") {
		t.Fatalf("customer reply leaks donor jargon: %q", out.Reply)
	}
	if strings.Contains(out.Reply, "Фара левая") || strings.Contains(out.Reply, "Бампер") {
		t.Fatalf("right reply contains wrong option: %q", out.Reply)
	}
	if len(out.Photos) != 1 || out.Photos[0] != "https://cdn.example.test/photo3.jpg" {
		t.Fatalf("right photos = %v", out.Photos)
	}
	if q := m.last().Query.Get("carsrc_number"); q != "1001" {
		t.Fatalf("side switch changed donor: %q", q)
	}

	// Approval resolves the Avito link by the original manufacturer number.
	out = svc.Handle(ctx, Message{DialogID: "avito-1", Text: "да"})
	if !out.Handled || !strings.Contains(out.Reply, resolver.link) {
		t.Fatalf("approval reply = %+v", out)
	}
	if resolver.calls != 1 || resolver.query.PartNumber != "81150-33A70" || resolver.query.DonorNumber != "1001" || resolver.query.ProductID != 12 {
		t.Fatalf("resolver query = %+v calls=%d", resolver.query, resolver.calls)
	}
}

func TestPartsMultipleChoicesRequireSelection(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getPartnames"):
			okJSON(w, `{"found":1,"partnames":[{"id":1,"name":"Фара левая"}]}`)
		case strings.HasSuffix(r.URL.Path, "/getCarsrcs"):
			okJSON(w, `{"found":1,"carsrcs":[
				{"id":5,"number":"1001","mark":"Toyota","model":"Camry","year":"2012"}
			]}`)
		case strings.HasSuffix(r.URL.Path, "/getProducts"):
			okJSON(w, `{"found":2,"products":[
				{"id":21,"name":"Фара левая A","price":5000,"amount":1,
				 "chars":{"chars_part":{"partname_id":1,"partname_name":"Фара левая","left_right":"left","mfrnumber":"AAA-1"}}},
				{"id":22,"name":"Фара левая B","price":5200,"amount":1,
				 "chars":{"chars_part":{"partname_id":1,"partname_name":"Фара левая","left_right":"left","mfrnumber":"BBB-2"}}}
			]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	resolver := &fakeAvitoResolver{link: "https://avito.ru/item/2"}
	svc := newPartsService(t, m, resolver)
	ctx := context.Background()

	out := svc.Handle(ctx, Message{DialogID: "d2", Text: "нужна левая фара тойота камри 2012"})
	if !out.Handled || !strings.Contains(out.Reply, "1)") || !strings.Contains(out.Reply, "2)") {
		t.Fatalf("multiple choices reply = %+v", out)
	}
	if resolver.calls != 0 {
		t.Fatalf("resolver called before selection")
	}
	// "да" with several options must ask for the option number, not guess.
	out = svc.Handle(ctx, Message{DialogID: "d2", Text: "да"})
	if !out.Handled || !strings.Contains(out.Reply, "номер") || resolver.calls != 0 {
		t.Fatalf("ambiguous approval = %+v calls=%d", out, resolver.calls)
	}
	out = svc.Handle(ctx, Message{DialogID: "d2", Text: "2"})
	if !out.Handled || !strings.Contains(out.Reply, resolver.link) || resolver.query.PartNumber != "BBB-2" {
		t.Fatalf("selection reply = %+v query=%+v", out, resolver.query)
	}
}

func TestPartsNoStockAndUnavailableResolver(t *testing.T) {
	m, _ := partsMock(t)
	svc := newPartsService(t, m, nil)
	ctx := context.Background()

	out := svc.Handle(ctx, Message{DialogID: "d3", Text: "нужна фара правая донор 1002"})
	if !out.Handled || !strings.Contains(out.Reply, "нет") {
		t.Fatalf("no stock reply = %+v", out)
	}
	if len(out.Photos) != 0 {
		t.Fatalf("no stock photos = %v", out.Photos)
	}

	// With a known product but no Avito resolver, approval is honest: no invented link.
	out = svc.Handle(ctx, Message{DialogID: "d3", Text: "нужна фара левая донор 1001"})
	if !out.Handled || len(out.Photos) == 0 {
		t.Fatalf("available reply = %+v", out)
	}
	out = svc.Handle(ctx, Message{DialogID: "d3", Text: "да"})
	if !out.Handled || strings.Contains(out.Reply, "http") || !strings.Contains(out.Reply, "не удалось") {
		t.Fatalf("missing resolver reply = %+v", out)
	}
}

func TestPartsRejectsNonAvitoLinksFromResolver(t *testing.T) {
	m, _ := partsMock(t)
	bad := &fakeAvitoResolver{link: "https://evil.example/fake-avito"}
	svc := newPartsService(t, m, bad)
	ctx := context.Background()
	if out := svc.Handle(ctx, Message{DialogID: "d4", Text: "нужна фара левая донор 1001"}); !out.Handled {
		t.Fatalf("lookup failed: %+v", out)
	}
	out := svc.Handle(ctx, Message{DialogID: "d4", Text: "да"})
	if !out.Handled || strings.Contains(out.Reply, "evil.example") || !strings.Contains(out.Reply, "не удалось") {
		t.Fatalf("non-avito link was emitted: %+v", out)
	}
	if IsAvitoLink("https://avito.ru.evil.example/item") || IsAvitoLink("https://evilavito.ru/item") || !IsAvitoLink("https://www.avito.ru/item") || !IsAvitoLink("http://avito.ru/item") {
		t.Fatal("IsAvitoLink host validation is wrong")
	}
}

func TestPartsUnknownDonorAndMissingPartNames(t *testing.T) {
	m, _ := partsMock(t)
	svc := newPartsService(t, m, nil)
	ctx := context.Background()
	out := svc.Handle(ctx, Message{DialogID: "d5", Text: "нужна фара левая донор 9999"})
	if !out.Handled || !strings.Contains(out.Reply, "не найден") {
		t.Fatalf("unknown donor reply = %+v", out)
	}
}

func TestPartsYearFilterAndModelOnlyMatch(t *testing.T) {
	var productCalls int
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getPartnames"):
			okJSON(w, `{"found":1,"partnames":[{"id":1,"name":"Фара левая"}]}`)
		case strings.HasSuffix(r.URL.Path, "/getCarsrcs"):
			okJSON(w, `{"found":3,"carsrcs":[
				{"id":1,"number":"2001","mark":"Toyota","model":"Camry","year":"2010"},
				{"id":2,"number":"2002","mark":"Toyota","model":"Camry","year":"2012"},
				{"id":3,"number":"2003","mark":"Kia","model":"Rio","year":"2012"}
			]}`)
		case strings.HasSuffix(r.URL.Path, "/getProducts"):
			productCalls++
			okJSON(w, `{"found":1,"products":[
				{"id":31,"name":"Фара левая Camry 2012","price":7000,"amount":1,
				 "chars":{"chars_part":{"partname_id":1,"partname_name":"Фара левая","left_right":"left","mfrnumber":"CAM-31"}}}
			]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	svc := newPartsService(t, m, nil)
	out := svc.Handle(context.Background(), Message{DialogID: "d6", Text: "фара левая камри 2012"})
	if !out.Handled || !strings.Contains(out.Reply, "7 000") {
		t.Fatalf("model-only reply = %+v", out)
	}
	if productCalls != 1 {
		t.Fatalf("expected one product lookup for the 2012 Camry donor, got %d", productCalls)
	}
	if got := m.last().Query.Get("carsrc_number"); got != "2002" {
		t.Fatalf("year/model filter chose donor %q, want 2002", got)
	}
}

func TestPartsPhotoModesPreviewAllMoreWithoutSixCap(t *testing.T) {
	photosA := make([]string, 0, 8)
	for i := 1; i <= 8; i++ {
		photosA = append(photosA, fmt.Sprintf("https://cdn.example.test/pub/c1884/productphoto/a%d.jpg", i))
	}
	// The second option repeats a1 (deduplicated) and adds two more photos.
	photosB := []string{photosA[0], "https://cdn.example.test/pub/c1884/productphoto/b1.jpg", "https://cdn.example.test/pub/c1884/productphoto/b2.jpg"}
	products := "[" +
		productCardJSON(11, "Фара левая A", "Фара левая", 8500, photosA) + "," +
		productCardJSON(12, "Фара левая B", "Фара левая", 9000, photosB) + "]"
	m := photoPartsMock(t, products)
	ctx := context.Background()

	previewOut := newPartsService(t, m, nil).Handle(ctx, Message{
		DialogID: "photo-preview", Text: "нужна фара левая на донор 1001", PhotoRequest: PhotoRequestPreview,
	})
	wantPreview := []string{photosA[0], photosA[1], photosB[1], photosB[2]}
	if !previewOut.Handled || !strings.Contains(previewOut.Reply, "Фото прикрепляю") || previewOut.NeedsAdmin {
		t.Fatalf("preview outcome = %+v", previewOut)
	}
	if fmt.Sprint(previewOut.Photos) != fmt.Sprint(wantPreview) {
		t.Fatalf("preview photos = %v, want two per option %v", previewOut.Photos, wantPreview)
	}
	for _, raw := range previewOut.Photos {
		if strings.Contains(previewOut.Reply, raw) {
			t.Fatalf("preview reply leaked photo URL %q: %q", raw, previewOut.Reply)
		}
	}

	// Default (no photo mode) also shows up to two photos per option.
	defaultOut := newPartsService(t, m, nil).Handle(ctx, Message{DialogID: "photo-default", Text: "нужна фара левая на донор 1001"})
	if defaultOut.NeedsAdmin || len(defaultOut.Photos) != 4 {
		t.Fatalf("default preview photos = %d (needs_admin=%v), want 4: %+v", len(defaultOut.Photos), defaultOut.NeedsAdmin, defaultOut)
	}

	allWant := append(append([]string(nil), photosA...), photosB[1], photosB[2])
	for _, mode := range []string{PhotoRequestAll, PhotoRequestMore} {
		out := newPartsService(t, m, nil).Handle(ctx, Message{
			DialogID: "photo-" + mode, Text: "нужна фара левая на донор 1001", PhotoRequest: mode,
		})
		if !out.Handled || !strings.Contains(out.Reply, "Фото прикрепляю") || out.NeedsAdmin {
			t.Fatalf("%s outcome = %+v", mode, out)
		}
		if len(out.Photos) != 10 || fmt.Sprint(out.Photos) != fmt.Sprint(allWant) {
			t.Fatalf("%s photos = %v, want all %d unique photos %v (no old cap of 6)", mode, out.Photos, len(allWant), allWant)
		}
		if len(out.Photos) <= 6 {
			t.Fatalf("%s still capped at %d photos", mode, len(out.Photos))
		}
		for _, raw := range out.Photos {
			if strings.Contains(out.Reply, raw) {
				t.Fatalf("%s reply leaked photo URL %q", mode, raw)
			}
		}
	}
}

func TestPartsPhotoContinuationUsesShownCandidatesAndSeparateReplies(t *testing.T) {
	photos := make([]string, 0, 7)
	for i := 1; i <= 7; i++ {
		photos = append(photos, fmt.Sprintf("https://cdn.example.test/pub/c1884/productphoto/c%d.jpg", i))
	}
	m := photoPartsMock(t, "["+productCardJSON(11, "Фара левая", "Фара левая", 8500, photos)+"]")
	svc := newPartsService(t, m, nil)
	ctx := context.Background()

	out := svc.Handle(ctx, Message{DialogID: "cont", Text: "нужна фара левая на донор 1001", PhotoRequest: PhotoRequestPreview})
	if !out.Handled || len(out.Photos) != 2 {
		t.Fatalf("initial preview = %+v, want 2 photos", out)
	}
	callsBefore := m.count()

	// "все фото" continues from the shown candidate without any new Bazon call.
	out = svc.Handle(ctx, Message{DialogID: "cont", Text: "покажи все фото", PhotoRequest: PhotoRequestAll, PhotoFollowupOnly: true})
	if !out.Handled || out.NeedsAdmin || out.Reply != photoContinuationText || len(out.Photos) != 7 {
		t.Fatalf("all continuation = %+v, want all 7 photos and %q", out, photoContinuationText)
	}
	if m.count() != callsBefore {
		t.Fatalf("all continuation ran Bazon lookup: calls %d -> %d", callsBefore, m.count())
	}

	// "ещё фото" is also recognized from the text alone and uses its own reply.
	out = svc.Handle(ctx, Message{DialogID: "cont", Text: "ещё фото", PhotoRequest: PhotoRequestMore})
	if !out.Handled || out.NeedsAdmin || out.Reply != "Дополнительные фото прикрепляю к сообщению." || len(out.Photos) != 7 {
		t.Fatalf("more continuation = %+v", out)
	}
	if m.count() != callsBefore {
		t.Fatalf("more continuation ran Bazon lookup: calls %d -> %d", callsBefore, m.count())
	}
	if out.Reply == photoContinuationText {
		t.Fatal("more continuation reply must differ from all-photo reply")
	}
	for _, raw := range out.Photos {
		if strings.Contains(out.Reply, raw) {
			t.Fatalf("continuation reply leaked photo URL %q", raw)
		}
	}
}

func TestPartsPhotoRequestWithoutIdentifiedCardNeedsAdmin(t *testing.T) {
	m := photoPartsMock(t, "[]")
	ctx := context.Background()
	for _, tc := range []struct {
		text string
		mode string
	}{
		{"покажи все фото", PhotoRequestAll},
		{"ещё фото", PhotoRequestMore},
	} {
		svc := newPartsService(t, m, nil)
		out := svc.Handle(ctx, Message{DialogID: "no-card-" + tc.mode, Text: tc.text, PhotoRequest: tc.mode, PhotoFollowupOnly: true})
		if !out.Handled || !out.NeedsAdmin || out.AdminReason != "no identified Bazon card for photo request" {
			t.Fatalf("%s no-card outcome = %+v, want NeedsAdmin no identified card", tc.mode, out)
		}
		if len(out.Photos) != 0 {
			t.Fatalf("%s no-card photos = %v, want none", tc.mode, out.Photos)
		}
		if strings.Contains(out.Reply, "Фото прикрепляю") || strings.Contains(out.Reply, "http") {
			t.Fatalf("%s no-card reply promises photos: %q", tc.mode, out.Reply)
		}
		if m.count() != 0 {
			t.Fatalf("%s no-card request made %d Bazon calls, want 0", tc.mode, m.count())
		}
	}
}

func TestPartsUnidentifiedCardWithPhotosHandsWholeDraftToAdmin(t *testing.T) {
	photos := []string{
		"https://cdn.example.test/pub/c1884/productphoto/u1.jpg",
		"https://cdn.example.test/pub/c1884/productphoto/u2.jpg",
	}
	ctx := context.Background()

	// Single card without a product id but with real picture URLs.
	m := photoPartsMock(t, "["+productCardJSON(0, "Фара левая без id", "Фара левая", 8500, photos)+"]")
	out := newPartsService(t, m, nil).Handle(ctx, Message{
		DialogID: "unident-1", Text: "нужна фара левая на донор 1001", PhotoRequest: PhotoRequestAll,
	})
	if !out.Handled || !out.NeedsAdmin || out.AdminReason != "Bazon card cannot be identified for photo attachment" {
		t.Fatalf("unidentified single card = %+v", out)
	}
	if len(out.Photos) != 0 {
		t.Fatalf("unidentified card photos = %v, want none", out.Photos)
	}
	if strings.Contains(out.Reply, "Фото прикрепляю") || strings.Contains(out.Reply, "http") {
		t.Fatalf("unidentified card reply promises photos: %q", out.Reply)
	}

	// One identified card plus one unidentifiable card: no partial/guessed set.
	products := "[" +
		productCardJSON(11, "Фара левая A", "Фара левая", 8500, photos) + "," +
		productCardJSON(0, "Фара левая B", "Фара левая", 9000, photos) + "]"
	m2 := photoPartsMock(t, products)
	out = newPartsService(t, m2, nil).Handle(ctx, Message{
		DialogID: "unident-2", Text: "нужна фара левая на донор 1001", PhotoRequest: PhotoRequestPreview,
	})
	if !out.Handled || !out.NeedsAdmin || out.AdminReason != "Bazon card cannot be identified for photo attachment" {
		t.Fatalf("mixed identified/unidentified cards = %+v", out)
	}
	if len(out.Photos) != 0 {
		t.Fatalf("mixed cards sent partial photos = %v, want none", out.Photos)
	}

	// A card identified by its part name (with a positive id) is accepted.
	identified := partCandidate{Product: productInfo{
		ID: 11, PicturesURLs: photos,
		Chars: productChars{CharsPart: partChars{PartnameName: "Фара левая"}},
	}}
	got, unidentified := collectPartPhotosChecked([]partCandidate{identified}, true)
	if unidentified || len(got) != 2 {
		t.Fatalf("identified-by-partname = %v unidentified=%v, want 2/false", got, unidentified)
	}
}

func TestPartsPhotoRequestSkipsInvalidAndMissingPhotoURLs(t *testing.T) {
	ctx := context.Background()
	valid := "https://cdn.example.test/pub/c1884/productphoto/good.jpg?token=secret"
	invalid := []string{
		"",
		"ftp://cdn.example.test/pub/c1884/productphoto/bad1.jpg",
		"/pub/c1884/productphoto/relative.jpg",
		"javascript:alert(1)",
		"not a url",
	}
	mixed := append([]string(nil), invalid...)
	mixed = append(mixed, valid)
	m := photoPartsMock(t, "["+productCardJSON(11, "Фара левая", "Фара левая", 8500, mixed)+"]")
	out := newPartsService(t, m, nil).Handle(ctx, Message{
		DialogID: "ph-invalid-mixed", Text: "нужна фара левая на донор 1001", PhotoRequest: PhotoRequestAll,
	})
	if !out.Handled || out.NeedsAdmin || len(out.Photos) != 1 || out.Photos[0] != valid {
		t.Fatalf("mixed photo URLs outcome = %+v, want only the valid URL", out)
	}
	if !strings.Contains(out.Reply, "Фото прикрепляю") || strings.Contains(out.Reply, valid) {
		t.Fatalf("mixed photo reply = %q", out.Reply)
	}

	// A card whose pictures are all missing/invalid has no photos, is not
	// handed to admin, and its continuation answers honestly.
	mMissing := photoPartsMock(t, "["+productCardJSON(11, "Фара левая", "Фара левая", 8500, invalid)+"]")
	svc := newPartsService(t, mMissing, nil)
	out = svc.Handle(ctx, Message{
		DialogID: "ph-invalid-none", Text: "нужна фара левая на донор 1001", PhotoRequest: PhotoRequestAll,
	})
	if !out.Handled || out.NeedsAdmin || len(out.Photos) != 0 {
		t.Fatalf("all-invalid photos outcome = %+v, want handled, no photos, no admin", out)
	}
	if strings.Contains(out.Reply, "Фото прикрепляю") || strings.Contains(out.Reply, "http") {
		t.Fatalf("all-invalid reply promises photos: %q", out.Reply)
	}
	callsBefore := mMissing.count()
	out = svc.Handle(ctx, Message{DialogID: "ph-invalid-none", Text: "ещё фото", PhotoRequest: PhotoRequestMore})
	if !out.Handled || out.NeedsAdmin || len(out.Photos) != 0 || out.Reply != "У выбранных позиций нет доступных фото." {
		t.Fatalf("missing-photo continuation = %+v", out)
	}
	if mMissing.count() != callsBefore {
		t.Fatalf("missing-photo continuation made %d new Bazon calls", mMissing.count()-callsBefore)
	}

	// Reaching the continuation directly with an unidentifiable candidate also
	// hands to admin instead of sending guessed photos or making a lookup.
	mStored := photoPartsMock(t, "[]")
	svc = newPartsService(t, mStored, nil)
	svc.savePartSession("stored-unident", &partSession{Candidates: []partCandidate{{
		Product: productInfo{ID: 0, Name: "Фара левая", PicturesURLs: []string{valid}},
	}}})
	out = svc.Handle(ctx, Message{DialogID: "stored-unident", Text: "все фото", PhotoRequest: PhotoRequestAll, PhotoFollowupOnly: true})
	if !out.Handled || !out.NeedsAdmin || out.AdminReason != "Bazon card cannot be identified for photo attachment" || len(out.Photos) != 0 {
		t.Fatalf("stored unidentified continuation = %+v", out)
	}
	if strings.Contains(out.Reply, valid) || strings.Contains(out.Reply, "Фото прикрепляю") {
		t.Fatalf("stored unidentified reply promises photos: %q", out.Reply)
	}
	if mStored.count() != 0 {
		t.Fatalf("stored unidentified continuation made %d Bazon calls, want 0", mStored.count())
	}
}

func TestPartsOtherHandledFlowsStillWork(t *testing.T) {
	// A normal greeting/write/read message must not be hijacked by the parts flow.
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		okJSON(w, `{"partnames":[],"users":[]}`)
	})
	svc := newPartsService(t, m, nil)
	if out := svc.Handle(context.Background(), Message{DialogID: "d7", Text: "привет"}); out.Handled {
		t.Fatalf("greeting handled by parts flow: %+v", out)
	}
}

func jsonList(values []string) string {
	b, _ := json.Marshal(values)
	return string(b)
}

// photoPartsMock serves the documented Bazon reads with custom product
// pictures. Both products are identified left headlight options for donor 1001
// unless the JSON overrides them; partnames getPartnames includes a generic
// name so side-less requests resolve deterministically.
func photoPartsMock(t *testing.T, productsJSON string) *mockBazon {
	t.Helper()
	return newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getPartnames"):
			okJSON(w, `{"found":3,"partnames":[
				{"id":1,"name":"Фара"},{"id":2,"name":"Фара левая"},{"id":3,"name":"Фара правая"}
			]}`)
		case strings.HasSuffix(r.URL.Path, "/getCarsrc"):
			okJSON(w, `{"carsrc":{"id":5,"number":"1001","mark":"Toyota","model":"Camry","year":"2012","status":"active"}}`)
		case strings.HasSuffix(r.URL.Path, "/getProducts"):
			okJSON(w, `{"found":0,"products":`+productsJSON+`}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			okJSON(w, `{"error":{"message":"not found"}}`)
		}
	})
}

func TestPartsNoStockReturnsDonorPhotosAndPhotoFollowup(t *testing.T) {
	const car1 = "https://cdn.example.test/pub/c1884/productphoto/car1.jpg"
	const car2 = "https://cdn.example.test/pub/c1884/productphoto/car2.jpg"
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getPartnames"):
			okJSON(w, `{"found":3,"partnames":[
				{"id":1,"name":"Фара левая"},{"id":2,"name":"Фара правая"},{"id":3,"name":"Бампер передний"}
			]}`)
		case strings.HasSuffix(r.URL.Path, "/getCarsrc"):
			okJSON(w, `{"carsrc":{"id":5,"number":"1001","mark":"Toyota","model":"Camry","year":"2012",`+
				`"status":"active","pictures_urls":["`+car1+`","`+car2+`"]}}`)
		case strings.HasSuffix(r.URL.Path, "/getProducts"):
			okJSON(w, `{"found":0,"products":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			okJSON(w, `{"error":{"message":"unexpected method"}}`)
		}
	})
	svc := newPartsService(t, m, nil)
	ctx := context.Background()

	out := svc.Handle(ctx, Message{DialogID: "donor-photo", Text: "нужна фара левая на донор 1001", PhotoRequest: PhotoRequestPreview})
	if !out.Handled || len(out.Photos) != 2 || out.Photos[0] != car1 || out.Photos[1] != car2 {
		t.Fatalf("no-stock donor photos = %+v", out)
	}
	if !strings.Contains(out.Reply, "Фото автомобиля прикрепляю к сообщению.") {
		t.Fatalf("no-stock donor photo reply = %q", out.Reply)
	}
	if strings.Contains(strings.ToLower(out.Reply), "донор") {
		t.Fatalf("no-stock reply leaks donor jargon: %q", out.Reply)
	}

	calls := m.count()
	out = svc.Handle(ctx, Message{DialogID: "donor-photo", Text: "покажи фото донора", PhotoRequest: PhotoRequestPreview})
	if !out.Handled || len(out.Photos) != 2 || out.Photos[0] != car1 {
		t.Fatalf("donor photo follow-up = %+v", out)
	}
	if strings.Contains(out.Reply, "свободных в наличии") {
		t.Fatalf("photo follow-up repeated the no-stock answer: %q", out.Reply)
	}
	if m.count() != calls {
		t.Fatalf("donor photo follow-up made %d new Bazon calls", m.count()-calls)
	}
}

func TestPartsArticleResolvesDonorThenChecksOtherPart(t *testing.T) {
	var searchArticle string
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		q := r.URL.Query()
		switch {
		case strings.HasSuffix(r.URL.Path, "/getPartnames"):
			okJSON(w, `{"found":3,"partnames":[
				{"id":1,"name":"Фара левая"},{"id":2,"name":"Фара правая"},{"id":3,"name":"Бампер передний"}
			]}`)
		case strings.HasSuffix(r.URL.Path, "/getProducts"):
			if q.Get("search_by_part_number") != "" {
				searchArticle = q.Get("search_by_part_number")
				okJSON(w, `{"found":1,"products":[`+rightCardJSON(21, "Фара правая A", 9000)+`]}`)
				return
			}
			okJSON(w, `{"found":1,"products":[`+rightCardJSON(22, "Фара правая B", 9500)+`]}`)
		case strings.HasSuffix(r.URL.Path, "/getCarsrc"):
			if q.Get("number") != "1001" {
				w.WriteHeader(http.StatusNotFound)
				okJSON(w, `{"error":{"message":"not found"}}`)
				return
			}
			okJSON(w, `{"carsrc":{"id":5,"number":"1001","mark":"Toyota","model":"Camry","year":"2012","status":"active"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			okJSON(w, `{"error":{"message":"unexpected method"}}`)
		}
	})
	svc := newPartsService(t, m, nil)
	ctx := context.Background()

	out := svc.Handle(ctx, Message{DialogID: "article-ctx", Text: "есть ли права 81150-33A70", PhotoRequest: PhotoRequestNone})
	if !out.Handled || !strings.Contains(out.Reply, "Фара правая B") || !strings.Contains(out.Reply, "9 500") {
		t.Fatalf("article follow-up reply = %+v", out)
	}
	if strings.ToUpper(searchArticle) != "81150-33A70" {
		t.Fatalf("article lookup search_by_part_number = %q, want 81150-33A70", searchArticle)
	}
	last := m.last()
	if !strings.HasSuffix(last.Path, "/getProducts") || last.Query.Get("carsrc_number") != "1001" {
		t.Fatalf("other-part lookup did not use the donor resolved from the article: %+v", last.Query)
	}
}

func rightCardJSON(id int, name string, price int) string {
	return fmt.Sprintf(`{"id":%d,"name":%s,"price":%d,"amount":1,"reserved":0,"pictures_urls":[],`+
		`"chars":{"condition":"Б/у, оригинал","chars_part":{"partname_id":2,"partname_name":"Фара правая",`+
		`"carsrc":"1001","front_back":"front","left_right":"right","mfrnumber":"81150-33A70","manufacturer":"Toyota"}}}`, id, jsonString(name), price)
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func productCardJSON(id int, name, partName string, price int, photos []string) string {
	return fmt.Sprintf(`{"id":%d,"name":%s,"price":%d,"amount":1,"reserved":0,"pictures_urls":%s,`+
		`"chars":{"condition":"Б/у, оригинал","chars_part":{"partname_id":2,"partname_name":%s,`+
		`"carsrc":"1001","front_back":"front","left_right":"left","mfrnumber":"81110-33A70","manufacturer":"Toyota"}}}`,
		id, jsonString(name), price, jsonList(photos), jsonString(partName))
}
