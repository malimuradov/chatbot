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
	"strings"
	"time"

	"chatbot/bazon"
)

// The Avito link lookup is isolated behind bazon.AvitoResolver. There is no
// documented official Avito endpoint that searches listings by manufacturer
// part number, so the bridge does not invent one: it calls an explicitly
// configured resolver endpoint that returns the exact avito.ru listing URL.
// The returned URL is validated again by both this client and bazon.Service.
//
// Contract:
//
//	POST <AVITO_RESOLVER_URL>
//	Content-Type: application/json
//	Authorization: Bearer <AVITO_RESOLVER_TOKEN>   (when configured)
//
//	request:  {"product_id":12,"part_number":"81110-33A70","name":"...","donor_number":"1001"}
//	response: {"url":"https://www.avito.ru/..."}

const (
	avitoResolverTimeout     = 10 * time.Second
	avitoResolverMaxResponse = 64 << 10
)

// HTTPAvitoResolver calls a private resolver service and accepts only avito.ru
// links. The token and response body are never logged.
type HTTPAvitoResolver struct {
	endpoint *url.URL
	token    string
	client   *http.Client
}

// NewHTTPAvitoResolver validates the configured resolver endpoint. An empty
// URL disables the resolver (returns nil, nil) so approval replies honestly
// say the link could not be obtained.
func NewHTTPAvitoResolver(rawURL, token string, timeout time.Duration) (*HTTPAvitoResolver, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("AVITO_RESOLVER_URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("AVITO_RESOLVER_URL must be an absolute http(s) URL")
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("AVITO_RESOLVER_URL must have a host and no credentials, query or fragment")
	}
	if timeout <= 0 {
		timeout = avitoResolverTimeout
	}
	return &HTTPAvitoResolver{
		endpoint: u,
		token:    strings.TrimSpace(token),
		client: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

type avitoResolverRequest struct {
	ProductID   int    `json:"product_id"`
	PartNumber  string `json:"part_number"`
	Name        string `json:"name"`
	DonorNumber string `json:"donor_number,omitempty"`
}

// FindItemLink asks the resolver for the listing URL of the approved part.
func (r *HTTPAvitoResolver) FindItemLink(ctx context.Context, q bazon.AvitoQuery) (string, error) {
	if r == nil || r.endpoint == nil || r.client == nil {
		return "", errors.New("avito resolver is not configured")
	}
	partNumber := strings.TrimSpace(q.PartNumber)
	if partNumber == "" {
		return "", errors.New("avito resolver: original part number is required")
	}
	body, err := json.Marshal(avitoResolverRequest{
		ProductID:   q.ProductID,
		PartNumber:  partNumber,
		Name:        strings.TrimSpace(q.Name),
		DonorNumber: strings.TrimSpace(q.DonorNumber),
	})
	if err != nil {
		return "", errors.New("avito resolver: encode request failed")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return "", errors.New("avito resolver: invalid request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if r.token != "" {
		req.Header.Set("Authorization", "Bearer "+r.token)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("avito resolver request failed")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, avitoResolverMaxResponse+1))
	if err != nil {
		return "", errors.New("avito resolver: read response failed")
	}
	if len(raw) > avitoResolverMaxResponse {
		return "", errors.New("avito resolver: response is too large")
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("avito resolver: HTTP %d", resp.StatusCode)
	}
	var out struct {
		URL string `json:"url"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return "", errors.New("avito resolver: invalid JSON response")
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		return "", errors.New("avito resolver: invalid JSON response")
	}
	link := strings.TrimSpace(out.URL)
	if !bazon.IsAvitoLink(link) {
		return "", errors.New("avito resolver returned a non-avito link")
	}
	return link, nil
}
