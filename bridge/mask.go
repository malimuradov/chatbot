package main

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Masker removes secrets, tokens, phone numbers and e-mail addresses from
// anything that goes to logs or the admin stream. Stored history and drafts are
// not altered: only their displayed/logged copies pass through Masker.
type Masker struct {
	mu      sync.RWMutex
	secrets []string
}

var (
	reEmail     = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	rePhone     = regexp.MustCompile(`\+?\d[\d\s().\-]{7,}\d`)
	reBearer    = regexp.MustCompile(`(?i)\b(bearer\s+)[A-Za-z0-9._~+/=\-]{6,}`)
	reKeyAssign = regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|refresh[_-]?token|token|secret|password|passwd|authorization|admin[_-]?token|x-api-key)(\s*[:=]\s*["']?)[^\s"',;]{4,}`)
	reKnownKey  = regexp.MustCompile(`\b(?:vibe_api_[A-Za-z0-9_\-]{4,}|sk-[A-Za-z0-9_\-]{8,}|gh[pousr]_[A-Za-z0-9_\-]{8,}|eyJ[A-Za-z0-9_\-]{6,}\.[A-Za-z0-9_\-]{6,}\.[A-Za-z0-9_\-]{4,})\b`)
	reLongHex   = regexp.MustCompile(`\b[0-9a-fA-F]{32,}\b`)
)

func NewMasker(secrets ...string) *Masker {
	m := &Masker{}
	for _, s := range secrets {
		m.AddSecret(s)
	}
	return m
}

// AddSecret registers an exact value to redact. Empty and very short values
// are ignored so ordinary words are not mangled.
func (m *Masker) AddSecret(secret string) {
	secret = strings.TrimSpace(secret)
	if m == nil || len(secret) < 4 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, old := range m.secrets {
		if old == secret {
			return
		}
	}
	m.secrets = append(m.secrets, secret)
	sort.Slice(m.secrets, func(i, j int) bool { return len(m.secrets[i]) > len(m.secrets[j]) })
}

// Mask returns a copy safe for logs and the admin stream.
func (m *Masker) Mask(s string) string {
	if s == "" {
		return s
	}
	if m != nil {
		m.mu.RLock()
		for _, secret := range m.secrets {
			if strings.Contains(s, secret) {
				s = strings.ReplaceAll(s, secret, "***")
			}
		}
		m.mu.RUnlock()
	}
	s = reEmail.ReplaceAllString(s, "***@***")
	s = reBearer.ReplaceAllString(s, "${1}***")
	s = reKeyAssign.ReplaceAllString(s, "${1}${2}***")
	s = reKnownKey.ReplaceAllString(s, "***")
	s = reLongHex.ReplaceAllString(s, "***")
	s = maskPhones(s)
	return s
}

func maskPhones(s string) string {
	return rePhone.ReplaceAllStringFunc(s, func(candidate string) string {
		digits := 0
		for _, r := range candidate {
			if r >= '0' && r <= '9' {
				digits++
			}
		}
		if digits < 10 || digits > 15 {
			return candidate
		}
		// Keep only the last two digits so the operator can still correlate a
		// masked number without seeing it.
		last := ""
		for i := len(candidate) - 1; i >= 0 && len(last) < 2; i-- {
			if candidate[i] >= '0' && candidate[i] <= '9' {
				last = string(candidate[i]) + last
			}
		}
		return "***" + last
	})
}

// maskJSONValue masks every string inside a JSON-compatible value.
func (m *Masker) maskJSONValue(v any) any {
	if v == nil || m == nil {
		return v
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return "***"
	}
	masked := m.Mask(string(raw))
	var out any
	if err := json.Unmarshal([]byte(masked), &out); err != nil {
		return m.Mask(string(raw))
	}
	return out
}

// Shorten trims a string for compact display and masks it first.
func (m *Masker) Shorten(s string, max int) string {
	s = m.Mask(s)
	s = strings.Join(strings.Fields(s), " ")
	if max > 0 && len(s) > max {
		r := []rune(s)
		if len(r) > max {
			s = string(r[:max]) + "…"
		}
	}
	return s
}
