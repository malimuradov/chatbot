package bazon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// DefaultBaseURL is the endpoint documented in bazon.txt (Servers, lines 6
	// and 33). It is the only production endpoint the client will talk to.
	DefaultBaseURL  = "https://" + allowedHost + allowedBasePath
	allowedHost     = "triaparts.baz-on.ru"
	allowedBasePath = "/external-api/v2"

	maxResponseBytesDefault = 2 << 20 // 2 MiB
	maxReadAttempts         = 3
	defaultRetryBase        = 200 * time.Millisecond
	maxRetryWait            = 30 * time.Second
)

// Sentinel errors. They are wrapped with details, so use errors.Is.
var (
	ErrMissingToken         = errors.New("BAZON_TOKEN не задан")
	ErrMissingBaseURL       = errors.New("BAZON_BASE_URL не задан")
	ErrInvalidBaseURL       = errors.New("BAZON_BASE_URL должен быть " + DefaultBaseURL)
	ErrUnknownMethod        = errors.New("неизвестный метод Bazon")
	ErrReadOnly             = errors.New("запись запрещена: BAZON_MODE=readonly")
	ErrChatNotAllowed       = errors.New("чат не входит в BAZON_WRITE_CHATS")
	ErrProfileWriteDenied   = errors.New("профиль правил запрещает запись (dbWriteAllowed=false)")
	ErrNoExplicitRequest    = errors.New("нет явного запроса пользователя на изменение")
	ErrCriticalDisabled     = errors.New("критические операции отключены (BAZON_CRITICAL_ENABLED=true не задано)")
	ErrConfirmationRequired = errors.New("требуется подтверждение операции")
	ErrDryRunRequired       = errors.New("setProducts сначала выполняется с dry_run=true")
	ErrWriteNotRetried      = errors.New("запись не повторяется автоматически; проверьте состояние чтением")
	ErrResponseTooLarge     = errors.New("ответ Bazon превышает допустимый размер")
	ErrRedirectRefused      = errors.New("перенаправления запрещены")
)

// Logger is the minimal logging surface used by the connector. Log lines only
// contain method, level, dialogId, status and duration.
type Logger interface {
	Printf(format string, args ...any)
}

// Session carries the policy context for one user request.
type Session struct {
	DialogID          string
	Channel           string
	UserText          string
	DBWriteAllowed    bool
	AllowPII          bool
	PhotoRequest      string
	PhotoFollowupOnly bool
}

// APIError is a non-2xx response from Bazon (or a refused redirect). The raw
// response body is never logged.
type APIError struct {
	StatusCode int
	Method     string
	Level      AccessLevel
	Code       string
	Message    string
	RetryAfter time.Duration
	Redirect   bool
}

func (e *APIError) Error() string { return e.PublicMessage() }

// PublicMessage is a safe, Russian description of the API error. It never
// contains the token, and any email/phone-like text from the server is masked.
func (e *APIError) PublicMessage() string {
	if e == nil {
		return "ошибка Bazon"
	}
	var base string
	switch {
	case e.Redirect:
		base = fmt.Sprintf("Bazon вернул перенаправление (%d); перенаправления запрещены", e.StatusCode)
	case e.StatusCode == http.StatusUnauthorized:
		base = "ошибка авторизации Bazon (401). Проверьте BAZON_TOKEN"
	case e.StatusCode == http.StatusForbidden:
		base = "доступ запрещён (403)"
	case e.StatusCode == http.StatusConflict:
		base = "конфликт состояния документа (409)"
	case e.StatusCode == http.StatusRequestEntityTooLarge:
		base = "слишком большой запрос или ответ (413)"
	case e.StatusCode == http.StatusUnprocessableEntity:
		base = "данные не прошли проверку (422)"
	case e.StatusCode == http.StatusTooManyRequests:
		base = "слишком много запросов (429)"
	case e.StatusCode >= 500:
		base = fmt.Sprintf("ошибка сервиса Bazon (%d)", e.StatusCode)
	default:
		base = fmt.Sprintf("ошибка API Bazon (%d)", e.StatusCode)
	}
	if msg := strings.TrimSpace(e.Message); msg != "" && !e.Redirect && e.StatusCode != http.StatusRequestEntityTooLarge {
		msg = truncateRunes(redactPII(msg), 160)
		if msg != "" {
			base += ": " + msg
		}
	}
	return base
}

// Client is an authenticated Bazon API client. Create it with NewClient; the
// endpoint is pinned to the Bazon host and redirects are never followed.
type Client struct {
	cfg              Config
	base             *url.URL
	token            string
	http             *http.Client
	logger           Logger
	retryBase        time.Duration
	maxResponseBytes int64
	sleep            func(ctx context.Context, d time.Duration) error
	now              func() time.Time
}

// parseConfiguredBaseURL accepts only the HTTPS endpoint documented in
// bazon.txt; BAZON_BASE_URL is validated before any client is built.
func parseConfiguredBaseURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, ErrMissingBaseURL
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Hostname(), allowedHost) ||
		u.Port() != "" || u.User != nil || u.Path != allowedBasePath ||
		u.RawPath != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, ErrInvalidBaseURL
	}
	return u, nil
}

// NewClient creates the production client for the documented Bazon endpoint.
// The token must come from BAZON_TOKEN and the endpoint from BAZON_BASE_URL
// (Config); neither is ever placed in a URL or logged. Without BAZON_BASE_URL
// the enabled connector refuses to start.
func NewClient(cfg Config, logger Logger) (*Client, error) {
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, ErrMissingToken
	}
	base, err := parseConfiguredBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	hc := &http.Client{}
	return newClient(cfg, base, hc, logger, false)
}

// NewClientForTest creates a client for a loopback httptest server. It is used
// by offline tests only; production code calls NewClient. Only 127.0.0.1, ::1
// and localhost are accepted as the host.
func NewClientForTest(cfg Config, baseURL string, hc *http.Client) (*Client, error) {
	base, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return nil, fmt.Errorf("parse test base url: %w", err)
	}
	if base.Scheme != "http" && base.Scheme != "https" {
		return nil, errors.New("test base url must be http(s)")
	}
	switch strings.ToLower(base.Hostname()) {
	case "127.0.0.1", "::1", "localhost":
	default:
		return nil, errors.New("test base url must point to loopback")
	}
	if base.User != nil {
		return nil, errors.New("test base url must not contain credentials")
	}
	if hc == nil {
		hc = &http.Client{}
	}
	return newClient(cfg, base, hc, nil, true)
}

func newClient(cfg Config, base *url.URL, hc *http.Client, logger Logger, test bool) (*Client, error) {
	cfg.Token = strings.TrimSpace(cfg.Token)
	if cfg.Token == "" {
		return nil, ErrMissingToken
	}
	if cfg.Mode == "" {
		cfg.Mode = ModeReadOnly
	}
	if cfg.Mode != ModeReadOnly && cfg.Mode != ModeReadWrite {
		return nil, fmt.Errorf("invalid BAZON_MODE %q", cfg.Mode)
	}
	if cfg.WriteChats == nil {
		cfg.WriteChats = make(map[string]struct{})
	}
	if cfg.MaxContextRecords <= 0 {
		cfg.MaxContextRecords = defaultMaxRecords
	}
	if cfg.MaxContextRecords > maxContextRecords {
		cfg.MaxContextRecords = maxContextRecords
	}
	if cfg.Timeout <= 0 {
		if hc.Timeout > 0 {
			cfg.Timeout = hc.Timeout
		} else {
			cfg.Timeout = defaultTimeout
		}
	}
	if !test {
		if base.Scheme != "https" || !strings.EqualFold(base.Hostname(), allowedHost) ||
			base.Port() != "" || base.User != nil || base.Path != allowedBasePath || base.RawPath != "" {
			return nil, fmt.Errorf("Bazon endpoint must be %s", DefaultBaseURL)
		}
	}
	// Clone the supplied client: timeout and no-redirect policy are owned here.
	httpClient := &http.Client{
		Transport:     hc.Transport,
		Timeout:       cfg.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse },
	}
	c := &Client{
		cfg:              cfg,
		base:             base,
		token:            cfg.Token,
		http:             httpClient,
		logger:           logger,
		retryBase:        defaultRetryBase,
		maxResponseBytes: maxResponseBytesDefault,
		now:              time.Now,
	}
	c.sleep = sleepContext
	if test {
		c.sleep = func(ctx context.Context, d time.Duration) error {
			if d <= 0 {
				return ctx.Err()
			}
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	return c, nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// SetLogger attaches a logger for calls made by this client.
func (c *Client) SetLogger(logger Logger) {
	if c != nil {
		c.logger = logger
	}
}

// Config returns a copy of the effective configuration (including the token,
// so never log it).
func (c *Client) Config() Config {
	cfg := c.cfg
	cfg.WriteChats = make(map[string]struct{}, len(c.cfg.WriteChats))
	for k := range c.cfg.WriteChats {
		cfg.WriteChats[k] = struct{}{}
	}
	return cfg
}

// Call performs one Bazon API method. The hard-coded allowlist is checked
// before any network I/O, writes are gated by policy and critical methods /
// real setProducts calls additionally require confirmation through Service.
func (c *Client) Call(ctx context.Context, sess Session, method string, params any) (json.RawMessage, error) {
	return c.call(ctx, sess, method, params, false)
}

// Read is Call restricted to READ methods.
func (c *Client) Read(ctx context.Context, sess Session, method string, params any) (json.RawMessage, error) {
	lvl, ok := LevelOf(method)
	if !ok || lvl != LevelRead {
		c.logCall(method, LevelUnknown, sess.DialogID, 0, 0)
		return nil, fmt.Errorf("%w: %q", ErrUnknownMethod, method)
	}
	return c.call(ctx, sess, method, params, false)
}

func (c *Client) call(ctx context.Context, sess Session, method string, params any, confirmed bool) (json.RawMessage, error) {
	level, ok := LevelOf(method)
	if !ok {
		c.logCall(method, LevelUnknown, sess.DialogID, 0, 0)
		return nil, fmt.Errorf("%w: %q", ErrUnknownMethod, method)
	}
	if method == "batch" {
		if _, err := BatchMethods(params); err != nil {
			c.logCall(method, level, sess.DialogID, 0, 0)
			return nil, err
		}
	}
	if method != "batch" && level == LevelRead {
		if m, ok := params.(map[string]any); ok {
			norm, err := NormalizePage(m)
			if err != nil {
				c.logCall(method, level, sess.DialogID, 0, 0)
				return nil, fmt.Errorf("%s: %w", method, err)
			}
			params = norm
		}
	}
	if level.IsWrite() {
		if err := c.checkWrite(sess, level, method, params, confirmed); err != nil {
			c.logCall(method, level, sess.DialogID, 0, 0)
			return nil, err
		}
	}
	return c.doHTTP(ctx, sess, method, level, params)
}

// checkWriteGates checks the first four hard gates shared by writes and
// critical writes, plus the critical switch for WRITE_CRITICAL methods.
func (c *Client) checkWriteGates(sess Session, level AccessLevel) error {
	if c.cfg.Mode != ModeReadWrite {
		return ErrReadOnly
	}
	if _, ok := c.cfg.WriteChats[sess.DialogID]; !ok {
		return ErrChatNotAllowed
	}
	if !sess.DBWriteAllowed {
		return ErrProfileWriteDenied
	}
	if !ExplicitWriteRequest(sess.UserText) {
		return ErrNoExplicitRequest
	}
	if level == LevelCritical && !c.cfg.CriticalEnabled {
		return ErrCriticalDisabled
	}
	return nil
}

func (c *Client) checkWrite(sess Session, level AccessLevel, method string, params any, confirmed bool) error {
	if err := c.checkWriteGates(sess, level); err != nil {
		return err
	}
	if confirmed {
		return nil
	}
	if level == LevelCritical {
		return ErrConfirmationRequired
	}
	if method == "setProducts" && !dryRunTrue(params) {
		return ErrDryRunRequired
	}
	return nil
}

func dryRunTrue(params any) bool {
	m, ok := params.(map[string]any)
	if !ok {
		return false
	}
	for _, key := range []string{"dry_run", "dryrun", "dryRun"} {
		if v, ok := m[key]; ok {
			if b, ok := v.(bool); ok && b {
				return true
			}
		}
	}
	return false
}

type attemptResult struct {
	raw        json.RawMessage
	err        error
	retryable  bool
	retryAfter time.Duration
}

// requestSpec is the wire form of one API call. READ methods use GET with
// query parameters; batch, addProductPictures and other writes use POST.
type requestSpec struct {
	httpMethod  string
	body        []byte
	contentType string
	query       string
}

func prepareRequest(method string, level AccessLevel, params any) (requestSpec, error) {
	switch {
	case method == "batch":
		body, err := encodeBatch(params)
		if err != nil {
			return requestSpec{}, err
		}
		return requestSpec{httpMethod: http.MethodPost, body: body, contentType: "application/json"}, nil
	case level == LevelRead:
		query, err := encodeQueryParams(params)
		if err != nil {
			return requestSpec{}, fmt.Errorf("%s: encode query: %w", method, err)
		}
		return requestSpec{httpMethod: http.MethodGet, query: query}, nil
	case method == "addProductPictures":
		body, contentType, err := encodePhotoMultipart(params)
		if err != nil {
			return requestSpec{}, fmt.Errorf("%s: %w", method, err)
		}
		return requestSpec{httpMethod: http.MethodPost, body: body, contentType: contentType}, nil
	default:
		body, err := encodeParams(params)
		if err != nil {
			return requestSpec{}, fmt.Errorf("%s: encode params: %w", method, err)
		}
		return requestSpec{httpMethod: http.MethodPost, body: body, contentType: "application/json"}, nil
	}
}

func (c *Client) doHTTP(ctx context.Context, sess Session, method string, level AccessLevel, params any) (json.RawMessage, error) {
	spec, err := prepareRequest(method, level, params)
	if err != nil {
		c.logCall(method, level, sess.DialogID, 0, 0)
		return nil, err
	}

	attempts := 1
	if level == LevelRead {
		attempts = maxReadAttempts
	}
	base := c.retryBase
	if base <= 0 {
		base = defaultRetryBase
	}
	var last error
	for attempt := 1; attempt <= attempts; attempt++ {
		res := c.attempt(ctx, sess, method, level, spec)
		if res.err == nil {
			return res.raw, nil
		}
		last = res.err
		if attempt >= attempts || !res.retryable {
			return nil, last
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		wait := base << (attempt - 1)
		if wait > maxRetryWait {
			wait = maxRetryWait
		}
		if res.retryAfter > wait {
			wait = res.retryAfter
		}
		if wait > maxRetryWait {
			wait = maxRetryWait
		}
		if err := c.sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
	return nil, last
}

// encodeQueryParams converts READ parameters into a query string. Scalars
// become key=value, arrays of scalars are repeated keys (OAS3 form/explode),
// arrays of objects use indexed brackets as in the documentation:
// char_filters[0][field]=oldbarcode&char_filters[0][value]=220100.
func encodeQueryParams(params any) (string, error) {
	if params == nil {
		return "", nil
	}
	switch raw := params.(type) {
	case json.RawMessage:
		if len(bytes.TrimSpace(raw)) == 0 {
			return "", nil
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return "", errors.New("некорректный JSON параметров")
		}
		params = v
	case []byte:
		return encodeQueryParams(json.RawMessage(raw))
	}
	vals := url.Values{}
	if err := addQueryValue(vals, "", reflect.ValueOf(params)); err != nil {
		return "", err
	}
	return vals.Encode(), nil
}

func addQueryValue(vals url.Values, key string, v reflect.Value) error {
	for v.IsValid() && (v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer) {
		if v.IsNil() {
			return nil
		}
		v = v.Elem()
	}
	if !v.IsValid() {
		return nil
	}
	switch v.Kind() {
	case reflect.Map:
		if v.IsNil() {
			return nil
		}
		if v.Type().Key().Kind() != reflect.String {
			return fmt.Errorf("параметр %q: ключи объекта должны быть строками", key)
		}
		keys := v.MapKeys()
		sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
		for _, kv := range keys {
			k := kv.String()
			sub := k
			if key != "" {
				sub = key + "[" + k + "]"
			}
			if err := addQueryValue(vals, sub, v.MapIndex(kv)); err != nil {
				return err
			}
		}
		return nil
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8 {
			return fmt.Errorf("параметр %q: []byte не поддерживается в query", key)
		}
		for i := 0; i < v.Len(); i++ {
			elem := v.Index(i)
			ev := elem
			for ev.IsValid() && (ev.Kind() == reflect.Interface || ev.Kind() == reflect.Pointer) {
				if ev.IsNil() {
					ev = reflect.Value{}
					break
				}
				ev = ev.Elem()
			}
			if !ev.IsValid() {
				continue
			}
			switch ev.Kind() {
			case reflect.Map, reflect.Struct:
				sub := fmt.Sprintf("%s[%d]", key, i)
				if key == "" {
					sub = fmt.Sprintf("[%d]", i)
				}
				if err := addQueryValue(vals, sub, ev); err != nil {
					return err
				}
			case reflect.Slice, reflect.Array:
				if err := addQueryValue(vals, fmt.Sprintf("%s[%d]", key, i), ev); err != nil {
					return err
				}
			default:
				s, ok, err := queryScalar(ev)
				if err != nil {
					return fmt.Errorf("параметр %q[%d]: %w", key, i, err)
				}
				if ok {
					if key == "" {
						return errors.New("параметр без имени")
					}
					vals.Add(key, s)
				}
			}
		}
		return nil
	default:
		s, ok, err := queryScalar(v)
		if err != nil {
			return fmt.Errorf("параметр %q: %w", key, err)
		}
		if !ok {
			return nil
		}
		if key == "" {
			return fmt.Errorf("параметры должны быть объектом, получено %s", v.Type())
		}
		vals.Add(key, s)
		return nil
	}
}

func queryScalar(v reflect.Value) (string, bool, error) {
	for v.IsValid() && (v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer) {
		if v.IsNil() {
			return "", false, nil
		}
		v = v.Elem()
	}
	if !v.IsValid() {
		return "", false, nil
	}
	switch v.Kind() {
	case reflect.String:
		return v.String(), true, nil
	case reflect.Bool:
		return strconv.FormatBool(v.Bool()), true, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10), true, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.FormatUint(v.Uint(), 10), true, nil
	case reflect.Float32, reflect.Float64:
		return strconv.FormatFloat(v.Float(), 'f', -1, 64), true, nil
	default:
		return "", false, fmt.Errorf("неподдерживаемый тип %s", v.Type())
	}
}

// PhotoFile is one JPEG photo for addProductPictures (multipart/form-data).
// Filename is optional; Data must contain the file bytes.
type PhotoFile struct {
	Name string
	Data []byte
}

// encodePhotoMultipart builds the documented multipart/form-data body for
// addProductPictures: the product_id field and 1..30 photos[] file parts.
func encodePhotoMultipart(params any) ([]byte, string, error) {
	m, ok := params.(map[string]any)
	if !ok || m == nil {
		return nil, "", errors.New("нужен объект параметров: product_id и photos[]")
	}
	rawID, ok := m["product_id"]
	if !ok {
		return nil, "", errors.New("нужен product_id")
	}
	pid, ok, err := queryScalar(reflect.ValueOf(rawID))
	if err != nil || !ok || strings.TrimSpace(pid) == "" {
		return nil, "", errors.New("нужен числовой product_id")
	}
	rawPhotos, ok := m["photos"]
	if !ok {
		rawPhotos, ok = m["photos[]"]
	}
	if !ok {
		return nil, "", errors.New("нужен хотя бы один файл в photos[]")
	}
	photos, err := toPhotoFiles(rawPhotos)
	if err != nil {
		return nil, "", err
	}
	if len(photos) < 1 || len(photos) > 30 {
		return nil, "", fmt.Errorf("photos[]: файлов %d, допустимо 1..30", len(photos))
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if err := w.WriteField("product_id", strings.TrimSpace(pid)); err != nil {
		return nil, "", err
	}
	for i, ph := range photos {
		if len(ph.Data) == 0 {
			return nil, "", fmt.Errorf("photos[%d]: пустой файл", i)
		}
		name := sanitizeMultipartFilename(ph.Name, i)
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="photos[]"; filename="%s"`, name))
		h.Set("Content-Type", "image/jpeg")
		part, err := w.CreatePart(h)
		if err != nil {
			return nil, "", err
		}
		if _, err := part.Write(ph.Data); err != nil {
			return nil, "", err
		}
	}
	if err := w.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), w.FormDataContentType(), nil
}

func sanitizeMultipartFilename(name string, idx int) string {
	name = strings.TrimSpace(name)
	name = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == 0 {
			return ' '
		}
		return r
	}, name)
	name = strings.ReplaceAll(name, `\`, "_")
	name = strings.ReplaceAll(name, `"`, "_")
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Sprintf("photo-%d.jpg", idx+1)
	}
	return name
}

func toPhotoFiles(raw any) ([]PhotoFile, error) {
	switch v := raw.(type) {
	case nil:
		return nil, nil
	case PhotoFile:
		return []PhotoFile{v}, nil
	case *PhotoFile:
		if v == nil {
			return nil, errors.New("photos[]: пустой элемент")
		}
		return []PhotoFile{*v}, nil
	case []PhotoFile:
		return append([]PhotoFile(nil), v...), nil
	case []*PhotoFile:
		out := make([]PhotoFile, 0, len(v))
		for i, p := range v {
			if p == nil {
				return nil, fmt.Errorf("photos[%d]: пустой элемент", i)
			}
			out = append(out, *p)
		}
		return out, nil
	case []any:
		out := make([]PhotoFile, 0, len(v))
		for i, item := range v {
			switch e := item.(type) {
			case PhotoFile:
				out = append(out, e)
			case *PhotoFile:
				if e == nil {
					return nil, fmt.Errorf("photos[%d]: пустой элемент", i)
				}
				out = append(out, *e)
			case map[string]any:
				ph, err := photoFromMap(e, i)
				if err != nil {
					return nil, err
				}
				out = append(out, ph)
			default:
				return nil, fmt.Errorf("photos[%d]: ожидается PhotoFile", i)
			}
		}
		return out, nil
	default:
		return nil, errors.New("photos[] должен быть срезом PhotoFile")
	}
}

func photoFromMap(m map[string]any, i int) (PhotoFile, error) {
	var ph PhotoFile
	for _, k := range []string{"name", "filename"} {
		if s, ok := m[k].(string); ok && s != "" {
			ph.Name = s
			break
		}
	}
	switch d := m["data"].(type) {
	case []byte:
		ph.Data = d
	case string:
		if d != "" {
			ph.Data = []byte(d)
		}
	default:
		if d, ok := m["content"]; ok {
			if b, ok := d.([]byte); ok {
				ph.Data = b
			}
		}
	}
	if len(ph.Data) == 0 {
		return ph, fmt.Errorf("photos[%d]: нужны данные файла (data []byte)", i)
	}
	return ph, nil
}

func encodeParams(params any) ([]byte, error) {
	switch p := params.(type) {
	case nil:
		return []byte("{}"), nil
	case json.RawMessage:
		if len(bytes.TrimSpace(p)) == 0 {
			return []byte("{}"), nil
		}
		if !json.Valid(p) {
			return nil, errors.New("invalid raw JSON params")
		}
		return p, nil
	case []byte:
		if len(bytes.TrimSpace(p)) == 0 {
			return []byte("{}"), nil
		}
		if !json.Valid(p) {
			return nil, errors.New("invalid JSON params")
		}
		return p, nil
	default:
		return json.Marshal(params)
	}
}

func (c *Client) attempt(ctx context.Context, sess Session, method string, level AccessLevel, spec requestSpec) attemptResult {
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + "/" + method
	u.RawPath = ""
	u.RawQuery = spec.query
	u.Fragment = ""

	start := time.Now()
	var bodyReader io.Reader
	if spec.body != nil {
		bodyReader = bytes.NewReader(spec.body)
	}
	req, err := http.NewRequestWithContext(ctx, spec.httpMethod, u.String(), bodyReader)
	if err != nil {
		c.logCall(method, level, sess.DialogID, 0, 0)
		return attemptResult{err: err}
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if spec.contentType != "" {
		req.Header.Set("Content-Type", spec.contentType)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		c.logCall(method, level, sess.DialogID, 0, time.Since(start))
		if ctx.Err() != nil {
			return attemptResult{err: ctx.Err()}
		}
		if level.IsWrite() {
			return attemptResult{err: fmt.Errorf("%w: %v", ErrWriteNotRetried, err)}
		}
		return attemptResult{err: fmt.Errorf("bazon %s: %w", method, err), retryable: true}
	}

	limit := c.maxResponseBytes
	if limit <= 0 {
		limit = maxResponseBytesDefault
	}
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	_ = resp.Body.Close()
	status := resp.StatusCode
	if readErr != nil {
		c.logCall(method, level, sess.DialogID, status, time.Since(start))
		if ctx.Err() != nil {
			return attemptResult{err: ctx.Err()}
		}
		if level.IsWrite() {
			return attemptResult{err: fmt.Errorf("%w: %v", ErrWriteNotRetried, readErr)}
		}
		return attemptResult{err: fmt.Errorf("bazon %s: read response: %w", method, readErr), retryable: true}
	}
	c.logCall(method, level, sess.DialogID, status, time.Since(start))

	if int64(len(data)) > limit {
		return attemptResult{err: fmt.Errorf("%w (лимит %d байт)", ErrResponseTooLarge, limit)}
	}
	if status >= 200 && status <= 299 {
		return attemptResult{raw: json.RawMessage(bytes.TrimSpace(data))}
	}
	if status >= 300 && status <= 399 {
		apiErr := &APIError{StatusCode: status, Method: method, Level: level, Redirect: true}
		return attemptResult{err: fmt.Errorf("%w: %w", ErrRedirectRefused, apiErr)}
	}

	apiErr := parseAPIError(resp.Header, data, status, method, level)
	if level.IsWrite() {
		if status == http.StatusRequestTimeout || status == http.StatusConflict ||
			status == http.StatusTooManyRequests || status >= 500 {
			return attemptResult{err: fmt.Errorf("%w: %w", ErrWriteNotRetried, apiErr)}
		}
		return attemptResult{err: apiErr}
	}
	retryable := status == http.StatusRequestTimeout || status == http.StatusConflict ||
		status == http.StatusTooEarly || status == http.StatusTooManyRequests || status >= 500
	return attemptResult{err: apiErr, retryable: retryable, retryAfter: apiErr.RetryAfter}
}

func parseAPIError(h http.Header, body []byte, status int, method string, level AccessLevel) *APIError {
	e := &APIError{StatusCode: status, Method: method, Level: level}
	if ra := parseRetryAfter(h.Get("Retry-After")); ra > 0 {
		e.RetryAfter = ra
	}
	var obj map[string]any
	if json.Unmarshal(body, &obj) == nil {
		e.Code = scalarString(obj["code"])
		e.Message = scalarString(obj["message"])
		if e.Message == "" {
			e.Message = scalarString(obj["error"])
		}
		if inner, ok := obj["error"].(map[string]any); ok {
			if e.Code == "" {
				e.Code = scalarString(inner["code"])
			}
			if m := scalarString(inner["message"]); m != "" {
				e.Message = m
			}
		}
	} else {
		e.Message = strings.TrimSpace(string(body))
	}
	e.Message = truncateRunes(strings.TrimSpace(e.Message), 500)
	return e
}

func scalarString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return x.String()
	case nil:
		return ""
	default:
		return ""
	}
}

func parseRetryAfter(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// logCall writes exactly the allowed fields: method, level, dialogId, status
// and duration. Never call it with a token, body, params or PII.
func (c *Client) logCall(method string, level AccessLevel, dialogID string, status int, d time.Duration) {
	if c == nil || c.logger == nil {
		return
	}
	ms := d.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	c.logger.Printf("bazon: method=%s level=%s dialog_id=%s status=%d duration_ms=%d",
		sanitizeLogToken(method, 64), level, sanitizeLogToken(dialogID, 64), status, ms)
}

func sanitizeLogToken(s string, max int) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		if r == '\r' || r == '\n' || r == '\t' || r == ' ' {
			b.WriteByte('_')
			continue
		}
		if unicodeIsControl(r) {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= max*4 {
			break
		}
	}
	return truncateRunes(b.String(), max)
}

func unicodeIsControl(r rune) bool {
	return r < 0x20 || r == 0x7f
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max]) + "…"
}
