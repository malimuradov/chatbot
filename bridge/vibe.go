package main

import (
	"bytes"
	"context"
	"encoding/base64"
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

// Vibe API endpoint paths. The host and scheme come from VIBE_API_BASE_URL.
const (
	pathBots         = "/v1/bots"
	pathBotEvents    = "/v1/bots/%d/events"
	pathBotMessage   = "/v1/bots/%d/messages"
	pathBotFiles     = "/v1/bots/%d/files"
	pathBotChats     = "/v1/bots/%d/chats"
	pathBotChat      = "/v1/bots/%d/chats/%s"
	pathBotChatUsers = "/v1/bots/%d/chats/%s/users"
)

// maxAPIBody bounds every response body the client reads.
const maxAPIBody = 1 << 20

// VibeClient talks to the VibeCode bot platform. The API key is attached only
// to requests whose host matches the configured base URL, and redirects are
// never followed, so the key cannot leak to another host.
type VibeClient struct {
	base   *url.URL
	apiKey string
	http   *http.Client
}

// BotRegistration is the POST /v1/bots request body.
type BotRegistration struct {
	Code string
	Name string
	Type string
}

// Event is one item from GET /v1/bots/:botId/events.
type Event struct {
	EventID int64     `json:"eventId"`
	Type    string    `json:"type"`
	Date    string    `json:"date"`
	Data    EventData `json:"data"`
	// RawData keeps the exact data object received from the platform. It is
	// used only for debug key discovery; the bridge never guesses listing
	// fields from it. It is not serialized into outgoing test payloads.
	RawData json.RawMessage `json:"-"`
}

// UnmarshalJSON decodes the known Event fields and preserves data verbatim so
// EVENT_DEBUG can report which keys a real Bitrix24/VibeCode event actually
// contains (for example whether any ad/listing/article/link fields exist).
func (e *Event) UnmarshalJSON(raw []byte) error {
	var wire struct {
		EventID int64           `json:"eventId"`
		Type    string          `json:"type"`
		Date    string          `json:"date"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	e.EventID = wire.EventID
	e.Type = wire.Type
	e.Date = wire.Date
	e.RawData = append(e.RawData[:0], wire.Data...)
	if len(wire.Data) > 0 && string(wire.Data) != "null" {
		if err := json.Unmarshal(wire.Data, &e.Data); err != nil {
			return err
		}
	}
	return nil
}

// EventData mirrors the camelCase event payload documented for ONIMBOTV2*.
type EventData struct {
	Bot struct {
		ID        int64  `json:"id"`
		Code      string `json:"code"`
		Type      string `json:"type"`
		EventMode string `json:"eventMode"`
	} `json:"bot"`
	Message struct {
		ID       int64  `json:"id"`
		ChatID   int64  `json:"chatId"`
		AuthorID int64  `json:"authorId"`
		Date     string `json:"date"`
		Text     string `json:"text"`
		IsSystem bool   `json:"isSystem"`
	} `json:"message"`
	Chat struct {
		ID       int64  `json:"id"`
		DialogID string `json:"dialogId"`
		Type     string `json:"type"`
		Name     string `json:"name"`
	} `json:"chat"`
	User     eventUser `json:"user"`
	Language string    `json:"language"`
}

// UnmarshalJSON decodes each known EventData field independently and tolerates
// both object and array wrappers (Bitrix24 sometimes wraps an entity in an
// array). A field with an unexpected shape is left zero instead of failing the
// whole events batch: one odd non-message event must never consume and break
// message delivery for the entire poll.
func (d *EventData) UnmarshalJSON(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] != '{' {
		return nil
	}
	var wire struct {
		Bot      json.RawMessage `json:"bot"`
		Message  json.RawMessage `json:"message"`
		Chat     json.RawMessage `json:"chat"`
		User     json.RawMessage `json:"user"`
		Language json.RawMessage `json:"language"`
	}
	if err := json.Unmarshal(trimmed, &wire); err != nil {
		return err
	}
	decodeTolerant := func(field json.RawMessage, dst any) {
		if part := firstJSONValue(field); len(part) > 0 {
			_ = json.Unmarshal(part, dst)
		}
	}
	decodeTolerant(wire.Bot, &d.Bot)
	decodeTolerant(wire.Message, &d.Message)
	decodeTolerant(wire.Chat, &d.Chat)
	decodeTolerant(wire.User, &d.User)
	if len(wire.Language) > 0 {
		var lang string
		if json.Unmarshal(wire.Language, &lang) == nil {
			d.Language = lang
		}
	}
	return nil
}

// firstJSONValue returns the object itself, or the first element when the
// field is wrapped in an array. Scalars are returned only for string fields
// such as language; object decoders reject them harmlessly.
func firstJSONValue(raw []byte) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] != '[' {
		return trimmed
	}
	var list []json.RawMessage
	if err := json.Unmarshal(trimmed, &list); err != nil || len(list) == 0 {
		return nil
	}
	return bytes.TrimSpace(list[0])
}

// eventUser is the author object of a bot event. Bitrix24/VibeCode normally
// sends it as an object, but some openline/connector events wrap the author in
// an array. Accept both shapes (and null/empty array) so one unusual event does
// not break decoding for the whole poll batch.
type eventUser struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	FirstName string `json:"firstName"`
	LastName  string `json:"lastName"`
}

func (u *eventUser) UnmarshalJSON(raw []byte) error {
	part := firstJSONValue(raw)
	if len(part) == 0 {
		*u = eventUser{}
		return nil
	}
	type plain eventUser
	var p plain
	if err := json.Unmarshal(part, &p); err != nil {
		*u = eventUser{}
		return nil
	}
	*u = eventUser(p)
	return nil
}

// PollResult is a decoded events response.
type PollResult struct {
	Events        []Event
	NextOffset    int64
	HasMore       bool
	NextPollAfter time.Duration
}

// APIError is a non-2xx response from the Vibe API, carrying the fields the
// retry policy needs.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
	RetryAfter time.Duration
	// BotID comes from data.botId (e.g. 409 BOT_ALREADY_EXISTS).
	BotID int64
}

func (e *APIError) Error() string {
	code := e.Code
	if code == "" {
		code = "UNKNOWN"
	}
	return fmt.Sprintf("vibe api: %s (http %d): %s", code, e.StatusCode, e.Message)
}

// Retryable reports whether the error is a transient delivery failure that the
// polling loop may repeat after the documented pause.
func (e *APIError) Retryable() bool {
	switch e.StatusCode {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return true
	case http.StatusConflict:
		switch e.Code {
		case "BOT_EVENTS_BUSY", "BOT_RECOVERY_IN_PROGRESS",
			"BOT_EFFECT_IN_PROGRESS", "BOT_EFFECT_DESIRED_STATE_NOT_PROVED":
			return true
		}
	case http.StatusInternalServerError:
		return e.Code == "INTERNAL_ERROR" || e.Code == ""
	}
	return false
}

type apiEnvelope struct {
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data"`
	Error   *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// NewVibeClient validates the base URL and builds a client that never follows
// redirects.
func NewVibeClient(baseURL, apiKey string) (*VibeClient, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, errors.New("api key is empty")
	}
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return nil, fmt.Errorf("parse api base url: %w", err)
	}
	if u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("api base url must be absolute http(s)")
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, errors.New("api base url must not contain credentials, query or fragment")
	}
	return &VibeClient{
		base:   u,
		apiKey: apiKey,
		http: &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (c *VibeClient) do(ctx context.Context, method, path string, query url.Values, body any) ([]byte, error) {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.ContainsAny(path, "\r\n") {
		return nil, fmt.Errorf("invalid api path %q", path)
	}
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawPath = ""
	if query != nil {
		u.RawQuery = query.Encode()
	}

	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encode request: %w", err)
		}
		payload = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), payload)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Belt and braces: the key goes only to the configured host.
	if !strings.EqualFold(req.URL.Host, c.base.Host) {
		return nil, fmt.Errorf("refusing to send the api key to %s", req.URL.Host)
	}
	req.Header.Set("X-Api-Key", c.apiKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIBody))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return data, parseAPIError(resp, data)
	}
	return data, nil
}

func parseAPIError(resp *http.Response, body []byte) *APIError {
	ae := &APIError{StatusCode: resp.StatusCode}
	var env apiEnvelope
	if err := json.Unmarshal(body, &env); err == nil {
		if env.Error != nil {
			ae.Code = env.Error.Code
			ae.Message = env.Error.Message
		}
		if len(env.Data) > 0 && string(env.Data) != "null" {
			var d struct {
				BotID int64 `json:"botId"`
			}
			if err := json.Unmarshal(env.Data, &d); err == nil {
				ae.BotID = d.BotID
			}
		}
	}
	if ae.Message == "" {
		ae.Message = truncateText(string(body), 200)
	}
	if raw := strings.TrimSpace(resp.Header.Get("Retry-After")); raw != "" {
		if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
			ae.RetryAfter = time.Duration(secs) * time.Second
		}
	}
	return ae
}

// RegisterBot registers a fetch-mode bot. When the code is already registered
// the API answers 409 BOT_ALREADY_EXISTS with data.botId; that ID is returned
// with reused=true so the caller never creates a duplicate.
func (c *VibeClient) RegisterBot(ctx context.Context, reg BotRegistration) (botID int64, reused bool, err error) {
	payload := struct {
		Code              string `json:"code"`
		Name              string `json:"name"`
		Type              string `json:"type"`
		EventMode         string `json:"eventMode"`
		IsSupportOpenline bool   `json:"isSupportOpenline,omitempty"`
	}{
		Code:      reg.Code,
		Name:      reg.Name,
		Type:      reg.Type,
		EventMode: "fetch",
		// Open-line bots require Open Channels support according to the API docs.
		IsSupportOpenline: reg.Type == "openline",
	}

	data, err := c.do(ctx, http.MethodPost, pathBots, nil, payload)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.StatusCode == http.StatusConflict && ae.Code == "BOT_ALREADY_EXISTS" && ae.BotID > 0 {
			return ae.BotID, true, nil
		}
		return 0, false, err
	}

	var env struct {
		Data struct {
			BotID int64 `json:"botId"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return 0, false, fmt.Errorf("decode registration response: %w", err)
	}
	if env.Data.BotID <= 0 {
		return 0, false, errors.New("registration response has no botId")
	}
	return env.Data.BotID, false, nil
}

// Poll fetches one batch of events. offset == 0 means "let the platform use its
// stored position", which is how a restarted bridge resumes.
func (c *VibeClient) Poll(ctx context.Context, botID, offset int64) (PollResult, error) {
	var query url.Values
	if offset > 0 {
		query = url.Values{"offset": []string{strconv.FormatInt(offset, 10)}}
	}
	data, err := c.do(ctx, http.MethodGet, fmt.Sprintf(pathBotEvents, botID), query, nil)
	if err != nil {
		return PollResult{}, err
	}

	var env struct {
		Data struct {
			Events          []Event `json:"events"`
			NextOffset      int64   `json:"nextOffset"`
			HasMore         bool    `json:"hasMore"`
			NextPollAfterMs *int64  `json:"nextPollAfterMs"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return PollResult{}, fmt.Errorf("decode events: %w", err)
	}
	res := PollResult{
		Events:     env.Data.Events,
		NextOffset: env.Data.NextOffset,
		HasMore:    env.Data.HasMore,
	}
	if env.Data.NextPollAfterMs != nil && *env.Data.NextPollAfterMs > 0 {
		res.NextPollAfter = time.Duration(*env.Data.NextPollAfterMs) * time.Millisecond
	}
	return res, nil
}

// PostMessage posts a plain text reply into dialogID.
func (c *VibeClient) SendMessage(ctx context.Context, botID int64, dialogID, text string) error {
	payload := struct {
		DialogID string `json:"dialogId"`
		Fields   struct {
			Message string `json:"message"`
		} `json:"fields"`
	}{DialogID: dialogID}
	payload.Fields.Message = text

	_, err := c.do(ctx, http.MethodPost, fmt.Sprintf(pathBotMessage, botID), nil, payload)
	return err
}

// ChatCreateFields is the "fields" object of POST /v1/bots/:botId/chats.
type ChatCreateFields struct {
	Title       string  `json:"title,omitempty"`
	Description string  `json:"description,omitempty"`
	Color       string  `json:"color,omitempty"`
	Avatar      string  `json:"avatar,omitempty"`
	UserIDs     []int64 `json:"userIds,omitempty"`
	OwnerID     int64   `json:"ownerId,omitempty"`
	Message     string  `json:"message,omitempty"`
}

// BotChat is the chat object returned by the bot chat endpoints.
type BotChat struct {
	ID          int64             `json:"id"`
	DialogID    string            `json:"dialogId"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Owner       int64             `json:"owner"`
	Type        string            `json:"type"`
	Role        string            `json:"role"`
	Color       string            `json:"color"`
	ManagerList []int64           `json:"managerList"`
	UserCounter int               `json:"userCounter"`
	Permissions map[string]string `json:"permissions"`
}

// ChatUsersWarning is the non-fatal warning returned when Bitrix24 did not
// add every requested user to a group chat. A successful response without
// this warning still does not prove every user was added; verify with
// ListChatUsers when the roster matters.
type ChatUsersWarning struct {
	Code         string  `json:"code"`
	Message      string  `json:"message"`
	NotAdded     []int64 `json:"notAdded"`
	AddedAtLeast int     `json:"addedAtLeast"`
}

// ChatAddUsersResult is the decoded result of adding users to a bot chat.
type ChatAddUsersResult struct {
	Result  bool
	Warning *ChatUsersWarning
}

// BotChatUser is one participant from GET /v1/bots/:botId/chats/:dialogId/users.
type BotChatUser struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Active   bool   `json:"active"`
	Extranet bool   `json:"extranet"`
	Bot      bool   `json:"bot"`
	Type     string `json:"type"`
	Status   string `json:"status"`
}

type chatAPIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func decodeChatAPIError(e *chatAPIError) error {
	if e == nil || (strings.TrimSpace(e.Code) == "" && strings.TrimSpace(e.Message) == "") {
		return nil
	}
	return fmt.Errorf("vibe api: %s: %s", e.Code, e.Message)
}

// chatDialogPathID accepts the dialogId forms documented for bot chats
// (group "chatXXX" and numeric personal dialogs) and rejects path syntax.
func chatDialogPathID(dialogID string) (string, error) {
	dialogID = strings.TrimSpace(dialogID)
	if dialogID == "" || len(dialogID) > 100 {
		return "", errors.New("dialogId is required")
	}
	for _, r := range dialogID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return "", fmt.Errorf("dialogId %q has invalid characters", dialogID)
	}
	return dialogID, nil
}

// normalizePositiveIDs validates and de-duplicates user IDs in order.
func normalizePositiveIDs(ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return nil, errors.New("userIds is required")
	}
	seen := make(map[int64]struct{}, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return nil, fmt.Errorf("userIds must contain positive integers, got %d", id)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

// CreateChat creates a group chat on behalf of the bot (POST /v1/bots/:botId/chats).
// Without OwnerID the bot becomes the chat owner with full owner rights. The
// returned warning reports requested users Bitrix24 did not add, when present.
func (c *VibeClient) CreateChat(ctx context.Context, botID int64, fields ChatCreateFields) (BotChat, *ChatUsersWarning, error) {
	if botID <= 0 {
		return BotChat{}, nil, errors.New("botId must be positive")
	}
	if len(fields.UserIDs) > 0 {
		ids, err := normalizePositiveIDs(fields.UserIDs)
		if err != nil {
			return BotChat{}, nil, err
		}
		fields.UserIDs = ids
	}
	if fields.OwnerID < 0 {
		return BotChat{}, nil, errors.New("ownerId must be positive")
	}
	payload := struct {
		Fields ChatCreateFields `json:"fields"`
	}{Fields: fields}
	data, err := c.do(ctx, http.MethodPost, fmt.Sprintf(pathBotChats, botID), nil, payload)
	if err != nil {
		return BotChat{}, nil, err
	}
	var env struct {
		Success bool `json:"success"`
		Data    struct {
			Chat BotChat `json:"chat"`
		} `json:"data"`
		Warning *ChatUsersWarning `json:"warning"`
		Error   *chatAPIError     `json:"error"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return BotChat{}, nil, fmt.Errorf("decode chat response: %w", err)
	}
	if err := decodeChatAPIError(env.Error); err != nil {
		return BotChat{}, nil, err
	}
	if strings.TrimSpace(env.Data.Chat.DialogID) == "" {
		return BotChat{}, nil, errors.New("create chat response has no data.chat.dialogId")
	}
	return env.Data.Chat, env.Warning, nil
}

// GetChat fetches one bot chat (GET /v1/bots/:botId/chats/:dialogId).
func (c *VibeClient) GetChat(ctx context.Context, botID int64, dialogID string) (BotChat, error) {
	if botID <= 0 {
		return BotChat{}, errors.New("botId must be positive")
	}
	pathID, err := chatDialogPathID(dialogID)
	if err != nil {
		return BotChat{}, err
	}
	data, err := c.do(ctx, http.MethodGet, fmt.Sprintf(pathBotChat, botID, pathID), nil, nil)
	if err != nil {
		return BotChat{}, err
	}
	var env struct {
		Success bool `json:"success"`
		Data    struct {
			Chat BotChat `json:"chat"`
		} `json:"data"`
		Error *chatAPIError `json:"error"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return BotChat{}, fmt.Errorf("decode chat response: %w", err)
	}
	if err := decodeChatAPIError(env.Error); err != nil {
		return BotChat{}, err
	}
	if strings.TrimSpace(env.Data.Chat.DialogID) == "" {
		return BotChat{}, errors.New("chat response has no data.chat.dialogId")
	}
	return env.Data.Chat, nil
}

// AddChatUsers adds users to a group chat (POST /v1/bots/:botId/chats/:dialogId/users).
// A nil-error response can still carry Warning with the users Bitrix24 did not add.
func (c *VibeClient) AddChatUsers(ctx context.Context, botID int64, dialogID string, userIDs []int64) (ChatAddUsersResult, error) {
	if botID <= 0 {
		return ChatAddUsersResult{}, errors.New("botId must be positive")
	}
	pathID, err := chatDialogPathID(dialogID)
	if err != nil {
		return ChatAddUsersResult{}, err
	}
	ids, err := normalizePositiveIDs(userIDs)
	if err != nil {
		return ChatAddUsersResult{}, err
	}
	payload := struct {
		UserIDs []int64 `json:"userIds"`
	}{UserIDs: ids}
	data, err := c.do(ctx, http.MethodPost, fmt.Sprintf(pathBotChatUsers, botID, pathID), nil, payload)
	if err != nil {
		return ChatAddUsersResult{}, err
	}
	var env struct {
		Success bool `json:"success"`
		Data    struct {
			Result bool `json:"result"`
		} `json:"data"`
		Warning *ChatUsersWarning `json:"warning"`
		Error   *chatAPIError     `json:"error"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return ChatAddUsersResult{}, fmt.Errorf("decode add users response: %w", err)
	}
	if err := decodeChatAPIError(env.Error); err != nil {
		return ChatAddUsersResult{}, err
	}
	res := ChatAddUsersResult{Result: env.Data.Result, Warning: env.Warning}
	if env.Warning == nil && !env.Data.Result {
		return res, errors.New("add chat users response has data.result=false without warning")
	}
	return res, nil
}

// ListChatUsers lists participants of a bot chat (GET /v1/bots/:botId/chats/:dialogId/users).
// limit 0 uses the API default; otherwise it must be between 1 and 200.
func (c *VibeClient) ListChatUsers(ctx context.Context, botID int64, dialogID string, limit int) ([]BotChatUser, error) {
	if botID <= 0 {
		return nil, errors.New("botId must be positive")
	}
	pathID, err := chatDialogPathID(dialogID)
	if err != nil {
		return nil, err
	}
	if limit < 0 || limit > 200 {
		return nil, fmt.Errorf("limit must be between 0 and 200, got %d", limit)
	}
	var query url.Values
	if limit > 0 {
		query = url.Values{"limit": []string{strconv.Itoa(limit)}}
	}
	data, err := c.do(ctx, http.MethodGet, fmt.Sprintf(pathBotChatUsers, botID, pathID), query, nil)
	if err != nil {
		return nil, err
	}
	var env struct {
		Success bool          `json:"success"`
		Data    []BotChatUser `json:"data"`
		Error   *chatAPIError `json:"error"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("decode chat users response: %w", err)
	}
	if err := decodeChatAPIError(env.Error); err != nil {
		return nil, err
	}
	return env.Data, nil
}

// SendFile uploads one file as a chat message through POST /v1/bots/:botId/files.
// Content is sent as base64 inside the JSON body per the platform docs. It
// implements the optional FileBotAPI surface used for product photos.
func (c *VibeClient) SendFile(ctx context.Context, botID int64, dialogID, name string, content []byte, caption string) error {
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(name, "/\\\r\n") {
		return errors.New("file name is invalid")
	}
	if len(content) == 0 {
		return errors.New("file content is empty")
	}
	if len(content) > 30<<20 {
		return errors.New("file content is too large for the upload endpoint")
	}
	if strings.TrimSpace(dialogID) == "" {
		return errors.New("dialogId is required")
	}
	caption = strings.TrimSpace(caption)
	payload := struct {
		DialogID string `json:"dialogId"`
		File     struct {
			Name    string `json:"name"`
			Content string `json:"content"`
		} `json:"file"`
		Message string `json:"message,omitempty"`
	}{DialogID: dialogID, Message: caption}
	payload.File.Name = name
	payload.File.Content = base64.StdEncoding.EncodeToString(content)

	_, err := c.do(ctx, http.MethodPost, fmt.Sprintf(pathBotFiles, botID), nil, payload)
	return err
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
