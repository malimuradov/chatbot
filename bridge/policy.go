package main

import (
	"net/url"
	"regexp"
	"strings"
)

// In Avito chats the bridge may send only avito.ru links. The policy is
// enforced in code after every answer source and again before a part leaves
// the engine, so neither the chatbot nor an admin edit can put an external
// link, messenger contact or bare domain into an Avito chat.

const channelAvito = "avito"

const avitoPolicyRefusal = "В чате Авито я могу отправлять только ссылки на avito.ru. Уточните, пожалуйста, какая деталь нужна, марку, модель и год автомобиля или номер донора — подберу вариант и пришлю ссылку на объявление Авито после подтверждения."

var (
	// schemeLinkRe matches explicit link/contact schemes, including
	// scheme://... URLs. It is limited to known schemes so ordinary prose like
	// "Original: ..." is not mistaken for a link. A bare domain is caught by
	// bareDomainRe below.
	schemeLinkRe = regexp.MustCompile(`(?i)\b(?:https?|ftps?|wss?|mailto|tel|sms|whatsapp|wa\.me|t\.me|tg|telegram|viber|skype|javascript|data|file|avito):[^\s<>"')]+`)
	// bareDomainRe matches domain names without a scheme, including
	// subdomains, paths, ports and query strings. The TLD must be at least two
	// Latin letters (or an IDN xn-- label) and the domain must start at a
	// boundary, so prose and numbers like 2.0 or т.е. do not match.
	bareDomainRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_-])((?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+(?:[a-z]{2,24}|xn--[a-z0-9-]{2,60}))(?:[/?#:][^\s<>"')]*)?`)
)

// isAvitoHost reports whether host is avito.ru or one of its subdomains.
// Lookalikes such as avito.ru.evil.example or evilavito.ru are rejected.
func isAvitoHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "" {
		return false
	}
	return host == "avito.ru" || strings.HasSuffix(host, ".avito.ru")
}

func isAvitoURLToken(token string) bool {
	token = strings.TrimSpace(token)
	if token == "" || strings.Contains(token, "@") {
		return false
	}
	raw := token
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.User != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return isAvitoHost(u.Hostname())
}

// containsNonAvitoLink reports whether text contains any link/domain that is
// not an avito.ru URL. It is intentionally conservative: mailto:, messenger
// links, bare domains, www.* and scheme URLs all count.
func containsNonAvitoLink(text string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	for _, m := range schemeLinkRe.FindAllString(text, -1) {
		if !isAvitoURLToken(m) {
			return true
		}
	}
	for _, m := range bareDomainRe.FindAllStringSubmatch(text, -1) {
		if len(m) < 2 {
			continue
		}
		token := strings.TrimLeft(m[1], ".")
		if token == "" {
			continue
		}
		if !isAvitoURLToken(token) {
			return true
		}
	}
	return false
}

// enforceChannelPolicy applies channel-specific hard rules. For Avito the
// whole reply is replaced with an honest refusal if it contains a non-Avito
// link; the blocked flag tells the caller to drop attachments/direct sends.
func enforceChannelPolicy(channel, reply string) (text string, blocked bool) {
	if strings.ToLower(strings.TrimSpace(channel)) != channelAvito {
		return reply, false
	}
	if containsNonAvitoLink(reply) {
		return avitoPolicyRefusal, true
	}
	return reply, false
}

// validAvitoLink reports whether raw is a clean http(s) avito.ru URL (no
// spaces, credentials, or lookalike hosts). It is used for resolver results.
func validAvitoLink(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, " \t\r\n<>\"'") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	return isAvitoHost(u.Hostname())
}
