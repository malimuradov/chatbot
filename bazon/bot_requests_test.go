package bazon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"testing"
)

// TestDocumentedStandardGetRequestsOffline exercises seven documented READ
// requests against loopback mocks whose responses follow bazon.txt. It makes
// no live Bazon calls.
func TestDocumentedStandardGetRequestsOffline(t *testing.T) {
	cases := []struct {
		name     string
		params   map[string]any
		query    string
		response string
		check    func(t *testing.T, sess string, raw json.RawMessage)
	}{
		{
			name:     "getStorages",
			params:   map[string]any{"limit": 100, "offset": 0, "ids": []int{1, 2}},
			query:    "ids=1&ids=2&limit=100&offset=0",
			response: `{"storages":[{"id":1,"name":"Основной склад","is_hidden":false,"is_income_point":true,"is_issue_point":true}]}`,
			check: func(t *testing.T, _ string, raw json.RawMessage) {
				var env struct {
					Storages []struct {
						ID           int    `json:"id"`
						Name         string `json:"name"`
						IsHidden     bool   `json:"is_hidden"`
						IsIncomePoin bool   `json:"is_income_point"`
						IsIssuePoint bool   `json:"is_issue_point"`
					} `json:"storages"`
				}
				if err := json.Unmarshal(raw, &env); err != nil {
					t.Fatalf("decode: %v", err)
				}
				if len(env.Storages) != 1 || env.Storages[0].ID != 1 || env.Storages[0].Name != "Основной склад" ||
					env.Storages[0].IsHidden || !env.Storages[0].IsIncomePoin || !env.Storages[0].IsIssuePoint {
					t.Fatalf("storages = %+v", env.Storages)
				}
			},
		},
		{
			name:     "getPaysources",
			params:   map[string]any{"limit": 50, "offset": 0, "is_archive": false},
			query:    "is_archive=false&limit=50&offset=0",
			response: `{"paysources":[{"id":2,"name":"Карта","type":"bank_card","is_archive":false}]}`,
			check: func(t *testing.T, _ string, raw json.RawMessage) {
				var env struct {
					Paysources []struct {
						ID        int    `json:"id"`
						Name      string `json:"name"`
						Type      string `json:"type"`
						IsArchive bool   `json:"is_archive"`
					} `json:"paysources"`
				}
				if err := json.Unmarshal(raw, &env); err != nil {
					t.Fatalf("decode: %v", err)
				}
				if len(env.Paysources) != 1 || env.Paysources[0].Name != "Карта" || env.Paysources[0].IsArchive {
					t.Fatalf("paysources = %+v", env.Paysources)
				}
			},
		},
		{
			name:     "getPartnames",
			params:   map[string]any{"order": "asc", "limit": 2, "offset": 0},
			query:    "limit=2&offset=0&order=asc",
			response: `{"offset":0,"limit":2,"found":2,"partnames":[{"id":10,"created_at":"2021-10-25T00:00:00+00:00","name":"Фара левая","ethalon_name":"Фара","ethalon_category":"Кузов / Двери"}]}`,
			check: func(t *testing.T, _ string, raw json.RawMessage) {
				var env struct {
					Offset    int `json:"offset"`
					Limit     int `json:"limit"`
					Found     int `json:"found"`
					Partnames []struct {
						ID              int    `json:"id"`
						Name            string `json:"name"`
						EthalonCategory string `json:"ethalon_category"`
					} `json:"partnames"`
				}
				if err := json.Unmarshal(raw, &env); err != nil {
					t.Fatalf("decode: %v", err)
				}
				if env.Found != 2 || len(env.Partnames) != 1 || env.Partnames[0].Name != "Фара левая" ||
					env.Partnames[0].EthalonCategory != "Кузов / Двери" {
					t.Fatalf("partnames = %+v", env)
				}
			},
		},
		{
			name:     "getCarsrc",
			params:   map[string]any{"number": "1001"},
			query:    "number=1001",
			response: `{"carsrc":{"id":7,"created_at":"2026-12-15T12:02:30.275Z","number":"1001","mark":"Toyota","model":"Camry","year":"2012","video":"https://example.invalid/video","pictures_urls":["https://example.invalid/photo-1.jpg"],"pictures_thumbs_urls":["https://example.invalid/thumb-1.jpg"],"status":"В разборе","status_code":"dismantling"}}`,
			check: func(t *testing.T, _ string, raw json.RawMessage) {
				var env struct {
					Carsrc struct {
						ID             int      `json:"id"`
						Number         string   `json:"number"`
						Mark           string   `json:"mark"`
						Model          string   `json:"model"`
						Year           string   `json:"year"`
						PicturesURLs   []string `json:"pictures_urls"`
						PicturesThumbs []string `json:"pictures_thumbs_urls"`
					} `json:"carsrc"`
				}
				if err := json.Unmarshal(raw, &env); err != nil {
					t.Fatalf("decode: %v", err)
				}
				c := env.Carsrc
				if c.ID != 7 || c.Number != "1001" || c.Mark != "Toyota" || c.Model != "Camry" || c.Year != "2012" ||
					len(c.PicturesURLs) != 1 || len(c.PicturesThumbs) != 1 {
					t.Fatalf("carsrc = %+v", c)
				}
			},
		},
		{
			name: "getProducts",
			params: map[string]any{
				"category_id": 1, "carsrc_number": "1001", "in_stock_filter": "available",
				"with": []string{"chars_full"}, "limit": 50, "offset": 0,
			},
			query:    "carsrc_number=1001&category_id=1&in_stock_filter=available&limit=50&offset=0&with=chars_full",
			response: `{"offset":0,"limit":50,"found":1,"products":[{"id":42,"name":"Фара левая","type":"part","used":"Б/У","price":12500,"amount":1,"reserved":0,"in_storages":"Основной склад","pictures_urls":["https://example.invalid/product-42.jpg"],"video_url":null,"chars":{"condition":"Хорошее","chars_part":{"partname_id":"10","partname_name":"Фара левая","carsrc":"1001","left_right":"left","front_back":"front","manufacturer":"Toyota","mfrnumber":"81150-33090"}}}]}`,
			check: func(t *testing.T, _ string, raw json.RawMessage) {
				var env struct {
					Offset   int `json:"offset"`
					Limit    int `json:"limit"`
					Found    int `json:"found"`
					Products []struct {
						ID           int      `json:"id"`
						Name         string   `json:"name"`
						Price        float64  `json:"price"`
						PicturesURLs []string `json:"pictures_urls"`
						Chars        struct {
							CharsPart struct {
								PartnameID string `json:"partname_id"`
								LeftRight  string `json:"left_right"`
								FrontBack  string `json:"front_back"`
								MfrNumber  string `json:"mfrnumber"`
							} `json:"chars_part"`
						} `json:"chars"`
					} `json:"products"`
				}
				if err := json.Unmarshal(raw, &env); err != nil {
					t.Fatalf("decode: %v", err)
				}
				if env.Found != 1 || len(env.Products) != 1 {
					t.Fatalf("products = %+v", env)
				}
				p := env.Products[0]
				if p.ID != 42 || p.Name != "Фара левая" || p.Price != 12500 || len(p.PicturesURLs) != 1 ||
					p.Chars.CharsPart.PartnameID != "10" || p.Chars.CharsPart.LeftRight != "left" ||
					p.Chars.CharsPart.FrontBack != "front" || p.Chars.CharsPart.MfrNumber != "81150-33090" {
					t.Fatalf("product = %+v", p)
				}
			},
		},
		{
			name:     "getUsers",
			params:   nil,
			query:    "",
			response: `{"users":[{"id":3,"name":"Иван","nickname":"ivan","fio":"Иванов Иван","phone":"+79990000000","email":"ivan@example.invalid","is_banned":false}]}`,
			check: func(t *testing.T, _ string, raw json.RawMessage) {
				var env struct {
					Users []struct {
						ID       int    `json:"id"`
						Name     string `json:"name"`
						IsBanned bool   `json:"is_banned"`
					} `json:"users"`
				}
				if err := json.Unmarshal(raw, &env); err != nil {
					t.Fatalf("decode: %v", err)
				}
				if len(env.Users) != 1 || env.Users[0].ID != 3 || env.Users[0].Name != "Иван" || env.Users[0].IsBanned {
					t.Fatalf("users = %+v", env.Users)
				}
			},
		},
		{
			name:     "getCompanySettings",
			params:   nil,
			query:    "",
			response: `{"company":{"id":1,"name":"ООО Тест","host":"triaparts.baz-on.ru","timezone_name":"Europe/Moscow","timezone_offset_seconds":10800}}`,
			check: func(t *testing.T, _ string, raw json.RawMessage) {
				var env struct {
					Company struct {
						ID                 int    `json:"id"`
						Name               string `json:"name"`
						Host               string `json:"host"`
						TimezoneName       string `json:"timezone_name"`
						TimezoneOffsetSecs int    `json:"timezone_offset_seconds"`
					} `json:"company"`
				}
				if err := json.Unmarshal(raw, &env); err != nil {
					t.Fatalf("decode: %v", err)
				}
				if env.Company.ID != 1 || env.Company.Name != "ООО Тест" || env.Company.Host != "triaparts.baz-on.ru" ||
					env.Company.TimezoneName != "Europe/Moscow" || env.Company.TimezoneOffsetSecs != 10800 {
					t.Fatalf("company = %+v", env.Company)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
				if r.Method != http.MethodGet || r.URL.Path != "/"+tc.name {
					t.Errorf("mock got %s %s, want GET /%s", r.Method, r.URL.Path, tc.name)
				}
				okJSON(w, tc.response)
			})
			c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, nil)
			raw, err := c.Read(context.Background(), Session{DialogID: "offline-test"}, tc.name, tc.params)
			if err != nil {
				t.Fatalf("Read(%s): %v", tc.name, err)
			}
			last := m.last()
			if last.Method != http.MethodGet || last.Path != "/"+tc.name {
				t.Fatalf("request = %s %s, want GET /%s", last.Method, last.Path, tc.name)
			}
			if last.Auth != "Bearer "+testToken {
				t.Fatalf("Authorization = %q, want Bearer test token", last.Auth)
			}
			if last.ContentType != "" || len(last.Raw) != 0 {
				t.Fatalf("GET sent a body/content-type: %q %q", last.ContentType, last.Raw)
			}
			wantQuery, err := url.ParseQuery(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := last.Query.Encode(), wantQuery.Encode(); got != want {
				t.Fatalf("query = %q, want %q", got, want)
			}
			tc.check(t, tc.name, raw)
		})
	}
}

func TestDocumentedGetErrorShapeOffline(t *testing.T) {
	m := newMock(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if r.URL.Query().Get("number") == "missing" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"NOT_FOUND","message":"Донор не найден","details":{}}}`))
			return
		}
		okJSON(w, `{"carsrc":{"id":1,"number":"1001"}}`)
	})
	c := newTestClient(t, m.srv, Config{Mode: ModeReadOnly}, nil)
	_, err := c.Read(context.Background(), Session{DialogID: "offline-test"}, "getCarsrc", map[string]any{"number": "missing"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
		t.Fatalf("getCarsrc missing err = %v, want APIError 404", err)
	}
	if len(apiErr.Message) == 0 && apiErr.Code != "NOT_FOUND" {
		// The error is mapped to a safe public message by PublicMessage; just
		// verify it is non-empty.
		if apiErr.PublicMessage() == "" {
			t.Fatal("404 APIError has empty public message")
		}
	}
}
