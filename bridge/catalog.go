package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The bridge treats the catalog as a database: it sends a text query and gets
// structured rows back. It never reads the CSV itself.

// CatalogAPI is the single read operation of the catalog service.
type CatalogAPI interface {
	Lookup(ctx context.Context, text string, limit int) (CatalogResult, error)
}

// CatalogStock is the stock of one warehouse.
type CatalogStock struct {
	Free     int `json:"free"`
	Reserved int `json:"reserved"`
	Expected int `json:"expected"`
}

// CatalogWarehouses groups the three warehouses.
type CatalogWarehouses struct {
	Moscow      CatalogStock `json:"moscow"`
	Mka92       CatalogStock `json:"mka92"`
	Voskresensk CatalogStock `json:"voskresensk"`
}

// CatalogItem is one catalog row.
type CatalogItem struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Brand        string            `json:"brand"`
	Model        string            `json:"model"`
	Body         string            `json:"body"`
	Year         string            `json:"year"`
	Side         string            `json:"side"`
	Position     string            `json:"position"`
	Price        int               `json:"price"`
	PriceLabel   string            `json:"price_label"`
	Manufacturer string            `json:"manufacturer"`
	OEM          string            `json:"oem"`
	Cross        string            `json:"cross"`
	Donor        string            `json:"donor"`
	Image        string            `json:"image"`
	Stock        CatalogWarehouses `json:"stock"`
	Free         int               `json:"free"`
	Expected     int               `json:"expected"`
	Available    bool              `json:"available"`
}

// CatalogTerm is a colloquial term the catalog recognised, plus whether it was
// known. Unknown ones become synonym candidates for a human to review.
type CatalogTerm struct {
	Term      string `json:"term"`
	Canonical string `json:"canonical"`
	Known     bool   `json:"known"`
}

// CatalogQuery is the parsed question reported by the catalog.
type CatalogQuery struct {
	Text      string        `json:"text"`
	Parts     []string      `json:"parts"`
	Brand     string        `json:"brand"`
	Brands    []string      `json:"brands"`
	Model     string        `json:"model"`
	Models    []string      `json:"models"`
	Year      int           `json:"year"`
	Side      string        `json:"side"`
	Position  string        `json:"position"`
	Warehouse string        `json:"warehouse"`
	Terms     []CatalogTerm `json:"terms"`
}

// CatalogResult is the /v1/lookup answer.
type CatalogResult struct {
	Found   bool          `json:"found"`
	Exact   bool          `json:"exact"`
	Reason  string        `json:"reason"`
	Query   CatalogQuery  `json:"query"`
	Items   []CatalogItem `json:"items"`
	Total   int           `json:"total"`
	Relaxed []string      `json:"relaxed"`
	Near    []string      `json:"near"`
}

// CatalogClient calls the local catalog service.
type CatalogClient struct {
	base *url.URL
	http *http.Client
}

// NewCatalogClient builds a client for CATALOG_URL.
func NewCatalogClient(baseURL string) (*CatalogClient, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return nil, fmt.Errorf("parse catalog url: %w", err)
	}
	if u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("catalog url must be absolute http(s)")
	}
	return &CatalogClient{
		base: u,
		http: &http.Client{Timeout: 10 * time.Second},
	}, nil
}

type catalogRequest struct {
	Text  string `json:"text"`
	Limit int    `json:"limit,omitempty"`
}

// Lookup asks the catalog for parts matching text.
func (c *CatalogClient) Lookup(ctx context.Context, text string, limit int) (CatalogResult, error) {
	payload, err := json.Marshal(catalogRequest{Text: text, Limit: limit})
	if err != nil {
		return CatalogResult{}, err
	}

	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + "/v1/lookup"
	u.RawPath = ""
	u.RawQuery = ""

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(payload))
	if err != nil {
		return CatalogResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return CatalogResult{}, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIBody))
	if err != nil {
		return CatalogResult{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return CatalogResult{}, fmt.Errorf("catalog: http %d: %s", resp.StatusCode, truncateText(string(body), 200))
	}
	var res CatalogResult
	if err := json.Unmarshal(body, &res); err != nil {
		return CatalogResult{}, fmt.Errorf("decode catalog response: %w", err)
	}
	return res, nil
}

// renderCatalogAnswer turns structured rows into a support-style reply. The
// wording is deliberately plain: availability, condition of the part, price and
// where it is, then the item number the customer should quote.
func renderCatalogAnswer(res CatalogResult) string {
	return renderCatalogAnswerFor(res, false)
}

// renderCatalogAnswerFor is renderCatalogAnswer with optional photo links. The
// catalog stores one preview URL per row; links are shown only when the customer
// asked for a photo, so ordinary availability answers stay short.
func renderCatalogAnswerFor(res CatalogResult, photos bool) string {
	if !res.Found {
		if len(res.Near) > 0 {
			var b strings.Builder
			b.WriteString("Не нашёл такую позицию в каталоге. Похожие названия: ")
			b.WriteString(strings.Join(res.Near, ", "))
			b.WriteString(". Уточните, пожалуйста, деталь и модель автомобиля.")
			return b.String()
		}
		return ""
	}
	if len(res.Items) == 0 {
		return ""
	}

	var b strings.Builder
	available := 0
	for _, it := range res.Items {
		if it.Available {
			available++
		}
	}
	if available > 0 {
		if res.Exact {
			b.WriteString("Да, есть в наличии")
		} else {
			b.WriteString("Точной позиции по такому названию нет, но есть похожие в наличии")
		}
	} else if res.Exact {
		b.WriteString("Сейчас свободного остатка нет")
	} else {
		b.WriteString("Точной позиции по такому названию нет; свободного остатка у похожих тоже нет")
	}
	if note := relaxedNote(res); note != "" {
		b.WriteString(" (")
		b.WriteString(note)
		b.WriteString(")")
	}
	b.WriteString(":\n")

	for i, it := range res.Items {
		fmt.Fprintf(&b, "%d. %s", i+1, it.Name)
		if desc := describeVehicle(it); desc != "" {
			b.WriteString(" — ")
			b.WriteString(desc)
		}
		b.WriteString("\n   ")
		b.WriteString(it.PriceLabel)
		b.WriteString("; ")
		b.WriteString(stockText(it))
		if it.ID != "" {
			b.WriteString("; номер ")
			b.WriteString(it.ID)
		}
		b.WriteString("\n")
		if photos && it.Image != "" {
			b.WriteString("   фото: ")
			b.WriteString(it.Image)
			b.WriteString("\n")
		}
	}
	if res.Total > len(res.Items) {
		fmt.Fprintf(&b, "Всего подходящих позиций: %d, показал первые %d.\n", res.Total, len(res.Items))
	}
	if photos {
		hasImage := false
		for _, it := range res.Items {
			if it.Image != "" {
				hasImage = true
				break
			}
		}
		if !hasImage {
			b.WriteString("Фото для этой позиции в каталоге нет.\n")
		}
	}
	b.WriteString("Скажите, если нужна другая сторона или год — подберу точнее.")
	return b.String()
}

// wantsPhoto reports whether the message asks to see the part. Such requests
// add the preview link from the catalog row to the answer.
func wantsPhoto(text string) bool {
	low := strings.ToLower(strings.TrimSpace(text))
	for _, cue := range []string{
		"фото", "фотк", "фотограф", "картинк", "изображен", "скриншот",
		"как выглядит", "покажи внешний вид", "визуал",
	} {
		if strings.Contains(low, cue) {
			return true
		}
	}
	return false
}

func describeVehicle(it CatalogItem) string {
	var parts []string
	if it.Brand != "" {
		parts = append(parts, it.Brand)
	}
	if it.Model != "" {
		parts = append(parts, it.Model)
	}
	if it.Year != "" {
		parts = append(parts, it.Year)
	}
	if it.Body != "" {
		parts = append(parts, it.Body)
	}
	switch it.Side {
	case "left":
		parts = append(parts, "левая")
	case "right":
		parts = append(parts, "правая")
	}
	switch it.Position {
	case "front":
		parts = append(parts, "передняя")
	case "rear":
		parts = append(parts, "задняя")
	}
	return strings.Join(parts, ", ")
}

// stockText names the warehouses that actually hold the part. Quantities are
// units, not "in stock" flags.
func stockText(it CatalogItem) string {
	type wh struct {
		name string
		s    CatalogStock
	}
	var out []string
	for _, w := range []wh{
		{"Москва", it.Stock.Moscow},
		{"92 км МКАД", it.Stock.Mka92},
		{"Воскресенск", it.Stock.Voskresensk},
	} {
		if w.s.Free > 0 {
			out = append(out, w.name+": "+strconv.Itoa(w.s.Free)+" шт.")
		} else if w.s.Expected > 0 {
			out = append(out, w.name+": под заказ "+strconv.Itoa(w.s.Expected)+" шт.")
		}
	}
	if len(out) == 0 {
		return "под заказ"
	}
	return strings.Join(out, ", ")
}

func relaxedNote(res CatalogResult) string {
	var labels []string
	for _, r := range res.Relaxed {
		switch r {
		case "year":
			if res.Query.Year > 0 {
				labels = append(labels, "по "+strconv.Itoa(res.Query.Year)+" году точного совпадения нет")
			} else {
				labels = append(labels, "год не совпал")
			}
		case "model":
			labels = append(labels, "точного совпадения по модели нет")
		case "brand":
			labels = append(labels, "точного совпадения по марке нет")
		}
	}
	return strings.Join(labels, "; ")
}
