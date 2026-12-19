package dbapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ApprovalTokenTTL is how long a human approval stays valid.
const ApprovalTokenTTL = 5 * time.Minute

// ApprovalRequest is what the human approves: the exact method, path and body
// bytes, bound by ContentHash.
type ApprovalRequest struct {
	Method      string
	Path        string
	Body        []byte
	ContentHash string
}

// Approval is the one-time approval returned by an ApprovalGate. The Writer
// re-validates the hash, the 5 minute lifetime and single use; a gate cannot
// widen or forge an approval without failing these checks.
type Approval struct {
	Token       string
	Approver    string
	ContentHash string
	IssuedAt    time.Time
	ExpiresAt   time.Time
}

// ApprovalGate asks a human to approve one exact write. The stdin stub is the
// only implementation shipped for now.
type ApprovalGate interface {
	Approve(ctx context.Context, req ApprovalRequest) (Approval, error)
}

// IssueApproval creates a one-time token bound to req.ContentHash and valid
// for exactly ApprovalTokenTTL. It is used by gates (including the stdin stub)
// and by tests.
func IssueApproval(req ApprovalRequest, approver string, now time.Time) (Approval, error) {
	hash := strings.TrimSpace(req.ContentHash)
	if hash == "" {
		return Approval{}, fmt.Errorf("%w: approval request has no content hash", ErrApprovalInvalid)
	}
	approver = strings.TrimSpace(approver)
	if approver == "" {
		return Approval{}, fmt.Errorf("%w: approver is required", ErrApprovalInvalid)
	}
	if now.IsZero() {
		now = time.Now()
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Approval{}, fmt.Errorf("db api: generate approval token: %w", err)
	}
	return Approval{
		Token:       hex.EncodeToString(raw[:]),
		Approver:    approver,
		ContentHash: hash,
		IssuedAt:    now,
		ExpiresAt:   now.Add(ApprovalTokenTTL),
	}, nil
}

// StdinApprovalGate is the interactive approval stub: it prints the exact
// write and accepts only "yes"/"y"/"да" from in. It never sees DB_API_KEY.
type StdinApprovalGate struct {
	In       io.Reader
	Out      io.Writer
	Approver string
}

// NewStdinApprovalGate builds the interactive gate.
func NewStdinApprovalGate(in io.Reader, out io.Writer, approver string) *StdinApprovalGate {
	if in == nil {
		in = os.Stdin
	}
	if out == nil {
		out = os.Stdout
	}
	approver = strings.TrimSpace(approver)
	if approver == "" {
		approver = "stdin"
	}
	return &StdinApprovalGate{In: in, Out: out, Approver: approver}
}

// Approve prints the write details and asks for explicit confirmation.
func (g *StdinApprovalGate) Approve(ctx context.Context, req ApprovalRequest) (Approval, error) {
	if err := ctx.Err(); err != nil {
		return Approval{}, err
	}
	if g == nil || g.In == nil || g.Out == nil {
		return Approval{}, fmt.Errorf("%w: stdin approval gate is not configured", ErrApprovalDenied)
	}
	fmt.Fprintf(g.Out, "Требуется подтверждение записи в БД\n")
	fmt.Fprintf(g.Out, "Метод: %s\n", req.Method)
	fmt.Fprintf(g.Out, "Путь: %s\n", req.Path)
	fmt.Fprintf(g.Out, "SHA-256 содержимого: %s\n", req.ContentHash)
	fmt.Fprintf(g.Out, "Содержимое запроса:\n%s\n", string(req.Body))
	fmt.Fprintf(g.Out, "Подтвердить запись? Введите yes: ")
	sc := bufio.NewScanner(g.In)
	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return Approval{}, err
		}
		return Approval{}, ErrApprovalDenied
	}
	switch strings.ToLower(strings.TrimSpace(sc.Text())) {
	case "yes", "y", "да", "д":
	default:
		return Approval{}, ErrApprovalDenied
	}
	if err := ctx.Err(); err != nil {
		return Approval{}, err
	}
	return IssueApproval(req, g.Approver, time.Now())
}

// WriteRequest is one exact write. Body is hashed and sent as-is; the Writer
// never retries it.
type WriteRequest struct {
	Method      string
	Path        string
	Body        []byte
	ContentType string
}

// AuditEntry is one JSONL line of the write audit. It never contains the API
// key, approval token, request body, response body or headers.
type AuditEntry struct {
	Time        time.Time `json:"time"`
	Approver    string    `json:"approver"`
	ContentHash string    `json:"content_hash"`
	Result      string    `json:"result"`
}

// Writer is the only type that can perform a DB write. It is created only when
// DB_MODE=read_write, always requires an ApprovalGate and always audits.
type Writer struct {
	client    *client
	gate      ApprovalGate
	auditPath string
	now       func() time.Time

	mu   sync.Mutex
	used map[string]struct{}
}

// NewWriter creates the gated writer. It refuses DB_MODE=read_only (and an
// empty mode, which means read_only), a missing approval gate and an
// incomplete endpoint configuration.
func NewWriter(cfg Config, gate ApprovalGate) (*Writer, error) {
	cfg, err := normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	if cfg.Mode != ModeReadWrite {
		return nil, ErrReadOnly
	}
	if gate == nil {
		return nil, fmt.Errorf("%w: approval gate is not configured", ErrApprovalRequired)
	}
	c, err := newClient(cfg)
	if err != nil {
		return nil, err
	}
	return &Writer{
		client:    c,
		gate:      gate,
		auditPath: cfg.AuditPath,
		now:       time.Now,
		used:      make(map[string]struct{}),
	}, nil
}

// Write requests human approval for the exact content, validates the returned
// token (hash, 5 minute lifetime, single use), performs exactly one HTTP
// request without retries and audits the attempt.
func (w *Writer) Write(ctx context.Context, req WriteRequest) (Response, error) {
	if w == nil || w.client == nil {
		return Response{}, ErrMissingConfig
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return Response{}, fmt.Errorf("%w: method %q is not an allowed write method", ErrInvalidRequest, method)
	}
	path := strings.TrimSpace(req.Path)
	if _, err := w.client.buildURL(path, nil); err != nil {
		return Response{}, err
	}
	if int64(len(req.Body)) > MaxWriteBodyBytes {
		return Response{}, fmt.Errorf("%w: write body exceeds %d bytes", ErrInvalidRequest, MaxWriteBodyBytes)
	}
	body := append([]byte(nil), req.Body...)
	hash := ContentHash(method, path, body)
	approvalReq := ApprovalRequest{Method: method, Path: path, Body: body, ContentHash: hash}

	approval, gateErr := w.gate.Approve(ctx, approvalReq)
	if gateErr != nil {
		result := "approval_error"
		switch {
		case errors.Is(gateErr, ErrApprovalDenied):
			result = "approval_denied"
		case errors.Is(gateErr, ErrApprovalRequired):
			result = "approval_missing"
		}
		auditErr := w.audit("", hash, result)
		if errors.Is(gateErr, ErrApprovalDenied) || errors.Is(gateErr, ErrApprovalRequired) {
			if auditErr != nil {
				return Response{}, errors.Join(gateErr, auditErr)
			}
			return Response{}, gateErr
		}
		err := fmt.Errorf("db api: approval: %w", gateErr)
		if auditErr != nil {
			return Response{}, errors.Join(err, auditErr)
		}
		return Response{}, err
	}

	now := w.now()
	if err := validateApproval(approval, hash, now); err != nil {
		auditErr := w.audit(approval.Approver, hash, approvalResult(err))
		if auditErr != nil {
			return Response{}, errors.Join(err, auditErr)
		}
		return Response{}, err
	}

	w.mu.Lock()
	if _, used := w.used[approval.Token]; used {
		w.mu.Unlock()
		auditErr := w.audit(approval.Approver, hash, "approval_reused")
		if auditErr != nil {
			return Response{}, errors.Join(ErrApprovalUsed, auditErr)
		}
		return Response{}, ErrApprovalUsed
	}
	// Mark the token used before the network call: even a failed write must
	// not turn the approval into a reusable token.
	w.used[approval.Token] = struct{}{}
	w.mu.Unlock()

	resp, result, execErr := w.execute(ctx, method, path, body, req.ContentType)
	auditErr := w.audit(approval.Approver, hash, result)
	if execErr != nil {
		if auditErr != nil {
			return Response{}, errors.Join(execErr, auditErr)
		}
		return Response{}, execErr
	}
	if auditErr != nil {
		return Response{}, auditErr
	}
	return resp, nil
}

func validateApproval(a Approval, hash string, now time.Time) error {
	if strings.TrimSpace(a.Token) == "" || strings.TrimSpace(a.Approver) == "" {
		return ErrApprovalRequired
	}
	if strings.TrimSpace(a.ContentHash) != hash {
		return ErrApprovalHashMismatch
	}
	if a.IssuedAt.IsZero() || a.ExpiresAt.IsZero() {
		return ErrApprovalInvalid
	}
	if a.ExpiresAt.Sub(a.IssuedAt) <= 0 || a.ExpiresAt.Sub(a.IssuedAt) > ApprovalTokenTTL {
		return ErrApprovalInvalid
	}
	if !now.Before(a.ExpiresAt) {
		return ErrApprovalExpired
	}
	if a.IssuedAt.After(now.Add(ApprovalTokenTTL)) {
		return ErrApprovalInvalid
	}
	return nil
}

func approvalResult(err error) string {
	switch {
	case errors.Is(err, ErrApprovalRequired):
		return "approval_missing"
	case errors.Is(err, ErrApprovalHashMismatch):
		return "approval_hash_mismatch"
	case errors.Is(err, ErrApprovalExpired):
		return "approval_expired"
	default:
		return "approval_invalid"
	}
}

func (w *Writer) execute(ctx context.Context, method, path string, body []byte, contentType string) (Response, string, error) {
	u, err := w.client.buildURL(path, nil)
	if err != nil {
		return Response{}, "invalid_request", err
	}
	callCtx, cancel := withCallTimeout(ctx, w.client.timeout)
	defer cancel()
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	httpReq, err := http.NewRequestWithContext(callCtx, method, u.String(), reader)
	if err != nil {
		return Response{}, "request_error", fmt.Errorf("%w: cannot build %s request", ErrInvalidRequest, method)
	}
	if strings.TrimSpace(contentType) == "" {
		contentType = "application/json"
	}
	httpReq.Header.Set("Content-Type", contentType)
	httpReq.Header.Set("Authorization", "Bearer "+w.client.apiKey)
	httpReq.Header.Set("Accept", "application/json")

	resp, err := w.client.http.Do(httpReq)
	if err != nil {
		result := "network_error"
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			result = "timeout"
		}
		// Writes are never retried, including timeouts and transport errors.
		return Response{}, result, fmt.Errorf("db api: write %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	respBody, readErr := readBounded(resp.Body, w.client.maxBytes)
	if readErr != nil {
		return Response{}, "response_error", readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Response{}, fmt.Sprintf("http_%d", resp.StatusCode), &APIError{StatusCode: resp.StatusCode}
	}
	return Response{
		StatusCode: resp.StatusCode,
		Header:     resp.Header.Clone(),
		Body:       respBody,
	}, "ok", nil
}

func (w *Writer) audit(approver, hash, result string) error {
	entry := AuditEntry{
		Time:        w.now().UTC(),
		Approver:    approver,
		ContentHash: hash,
		Result:      result,
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("db api: audit encode: %w", err)
	}
	line = append(line, '\n')
	path := w.auditPath
	if path == "" {
		path = DefaultAuditPath
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("db api: audit dir: %w", err)
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("db api: audit open: %w", err)
	}
	if _, err := f.Write(line); err != nil {
		f.Close()
		return fmt.Errorf("db api: audit write: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("db api: audit close: %w", err)
	}
	return nil
}
