package main

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"chatbot/bridge/internal/dbapi"
)

// DBContextRequest is what the bridge asks the read-only DB API for before a
// draft is generated. Only display/inspection data is collected here; nothing
// is written and no secret is placed into the query.
type DBContextRequest struct {
	DialogID string
	UserID   string
	Text     string
}

// DBQueryView is the shortened, masked record of one read-only DB query shown
// in the admin stream.
type DBQueryView struct {
	Time       time.Time `json:"time"`
	Path       string    `json:"path"`
	Query      string    `json:"query,omitempty"`
	StatusCode int       `json:"status_code,omitempty"`
	Result     string    `json:"result,omitempty"`
	Error      string    `json:"error,omitempty"`
	DurationMs int64     `json:"duration_ms"`
	Disabled   bool      `json:"disabled,omitempty"`
}

// DBContextProvider is deliberately an interface so the engine can be tested
// offline and so production can use dbapi.Reader without exposing a writer.
type DBContextProvider interface {
	Query(ctx context.Context, req DBContextRequest) DBQueryView
}

type disabledDBContext struct{}

func (disabledDBContext) Query(_ context.Context, _ DBContextRequest) DBQueryView {
	return DBQueryView{Result: "DB context disabled (DB_CONTEXT_PATH is not set)"}
}

// dbapiContext uses the existing read-only dbapi.Reader. The endpoint path is
// never guessed: it must be configured explicitly through DB_CONTEXT_PATH.
type dbapiContext struct {
	reader dbapi.Reader
	path   string
	masker *Masker
	now    func() time.Time
}

func newDBAPIContext(reader dbapi.Reader, path string, masker *Masker) DBContextProvider {
	path = strings.TrimSpace(path)
	if reader == nil || path == "" {
		return disabledDBContext{}
	}
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.ContainsAny(path, "\r\n?#") {
		return disabledDBContext{}
	}
	return &dbapiContext{reader: reader, path: path, masker: masker, now: time.Now}
}

func (c *dbapiContext) Query(ctx context.Context, req DBContextRequest) DBQueryView {
	start := c.now()
	view := DBQueryView{Time: start.UTC(), Path: c.path}
	q := url.Values{}
	q.Set("dialog_id", req.DialogID)
	q.Set("user_id", req.UserID)
	q.Set("q", req.Text)
	encoded := q.Encode()
	if c.masker != nil {
		view.Query = c.masker.Shorten(encoded, 300)
	} else if len(encoded) > 300 {
		view.Query = encoded[:300] + "…"
	} else {
		view.Query = encoded
	}
	queryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := c.reader.Get(queryCtx, c.path, q)
	view.DurationMs = c.now().Sub(start).Milliseconds()
	if err != nil {
		var ae *dbapi.APIError
		if errors.As(err, &ae) {
			view.StatusCode = ae.StatusCode
		}
		view.Error = c.short(err.Error(), 200)
		return view
	}
	view.StatusCode = resp.StatusCode
	view.Result = c.short(string(resp.Body), 300)
	return view
}

func (c *dbapiContext) short(s string, max int) string {
	if c.masker != nil {
		return c.masker.Shorten(s, max)
	}
	return shortenText(s, max)
}

func shortenText(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if max <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
