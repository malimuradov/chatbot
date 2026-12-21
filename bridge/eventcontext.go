package main

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
)

// autoloadIDRe matches only the numeric value after the real chat.description
// label "ID товара из Автозагрузки:". Alphanumeric values (for example bz…)
// are deliberately not extracted.
var autoloadIDRe = regexp.MustCompile(`(?i)ID\s+товара\s+из\s+автозагрузки\s*:\s*([0-9]+)([^0-9A-Za-zА-Яа-яЁё]|$)`)

// extractAutoloadID returns the numeric autoload ID from the observed chat
// description label. Conflicting duplicate labels are treated as ambiguous.
func extractAutoloadID(description string) string {
	matches := autoloadIDRe.FindAllStringSubmatch(description, -1)
	if len(matches) == 0 {
		return ""
	}
	id := matches[0][1]
	for _, m := range matches[1:] {
		if m[1] != id {
			return ""
		}
	}
	return id
}

// extractRequestContext returns only fields that are genuinely present in the
// real event payload decoded by Event/EventData. It deliberately does not
// invent ad/listing, article or link fields: those names must come from an
// observed payload before any code reads them.
func extractRequestContext(ev Event, masker *Masker) map[string]any {
	return extractRequestContextFor(ev, masker, channelBitrix)
}

// extractRequestContextFor is extractRequestContext with the locally routed
// channel (bitrix or avito). The channel is configuration, not a payload field.
func extractRequestContextFor(ev Event, masker *Masker, channel string) map[string]any {
	d := ev.Data
	text := d.Message.Text
	if masker != nil {
		text = masker.Mask(text)
	}
	ctx := map[string]any{
		"source":          "event",
		"event_id":        ev.EventID,
		"event_type":      ev.Type,
		"event_date":      ev.Date,
		"bot_id":          d.Bot.ID,
		"bot_code":        d.Bot.Code,
		"bot_type":        d.Bot.Type,
		"message_id":      d.Message.ID,
		"message_chat_id": d.Message.ChatID,
		"author_id":       d.Message.AuthorID,
		"message_date":    d.Message.Date,
		"message_text":    text,
		"chat_id":         d.Chat.ID,
		"dialog_id":       d.Chat.DialogID,
		"chat_type":       d.Chat.Type,
		"chat_name":       d.Chat.Name,
		"user_id":         d.User.ID,
		"user_name":       d.User.Name,
		"language":        d.Language,
		"channel":         channel,
	}
	if keys := rawDataKeys(ev.RawData); len(keys) > 0 {
		ctx["raw_data_keys"] = keys
	}
	// Real observed chat payload fields: Avito/Bitrix chats carry the listing
	// title in chat.name and optional entity/description fields. Only non-empty
	// values present in the payload are exposed; nothing is invented.
	for k, v := range extractRawChatContext(ev.RawData, masker) {
		ctx[k] = v
	}
	return ctx
}

// extractRawChatContext reads the known optional chat fields from the raw
// event data. Values are masked because they are logged/displayed.
func extractRawChatContext(raw json.RawMessage, masker *Masker) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	var env struct {
		Chat map[string]json.RawMessage `json:"chat"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || len(env.Chat) == 0 {
		return nil
	}
	out := make(map[string]string)
	putText := func(key, v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		if masker != nil {
			v = masker.Mask(v)
		}
		out[key] = v
	}
	put := func(key string, raw json.RawMessage) { putText(key, rawChatText(raw)) }
	put("chat_description", env.Chat["description"])
	if id := extractAutoloadID(rawChatText(env.Chat["description"])); id != "" {
		putText("autoload_id", id)
	}
	put("chat_entity_type", env.Chat["entityType"])
	put("chat_entity_id", env.Chat["entityId"])
	putText("chat_entity_link", rawChatLink(env.Chat["entityLink"]))
	put("chat_entity_data1", env.Chat["entityData1"])
	put("chat_entity_data2", env.Chat["entityData2"])
	put("chat_entity_data3", env.Chat["entityData3"])
	return out
}

// rawChatText returns a plain string for JSON string/number/bool scalars and
// ignores objects/arrays.
func rawChatText(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return ""
		}
		return strings.TrimSpace(s)
	}
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		return ""
	}
	return trimmed
}

// rawChatLink formats chat.entityLink when it is an object with url/type/id,
// falling back to a scalar value.
func rawChatLink(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	if strings.HasPrefix(trimmed, "{") {
		var link struct {
			ID   json.RawMessage `json:"id"`
			Type string          `json:"type"`
			URL  string          `json:"url"`
		}
		if json.Unmarshal(raw, &link) == nil {
			parts := make([]string, 0, 3)
			if t := strings.TrimSpace(link.Type); t != "" {
				parts = append(parts, "type="+t)
			}
			if id := rawChatText(link.ID); id != "" {
				parts = append(parts, "id="+id)
			}
			if u := strings.TrimSpace(link.URL); u != "" {
				parts = append(parts, u)
			}
			return strings.Join(parts, " ")
		}
	}
	return rawChatText(raw)
}

// normalizedEventForLog builds the EVENT_DEBUG line for the default channel.
func normalizedEventForLog(ev Event, masker *Masker) map[string]any {
	return normalizedEventForLogFor(ev, masker, channelBitrix)
}

// normalizedEventForLogFor builds the EVENT_DEBUG line with the locally routed
// channel. It contains normalized known fields, masked text, and key paths of
// every unknown/raw payload field, which is enough to discover whether a real
// event carries listing/ad/article/link context without logging raw PII values.
func normalizedEventForLogFor(ev Event, masker *Masker, channel string) map[string]any {
	out := extractRequestContextFor(ev, masker, channel)
	d := ev.Data
	out["message_is_system"] = d.Message.IsSystem
	out["bot_event_mode"] = d.Bot.EventMode
	out["user_first_name"] = d.User.FirstName
	out["user_last_name"] = d.User.LastName
	return out
}

// rawDataKeys lists dotted key paths found in a JSON object, sorted. Arrays are
// traversed with "[]" so keys inside message.params or similar objects show up.
func rawDataKeys(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	set := make(map[string]struct{})
	collectJSONKeys(v, "", set)
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func collectJSONKeys(v any, prefix string, set map[string]struct{}) {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			path := k
			if prefix != "" {
				path = prefix + "." + k
			}
			set[path] = struct{}{}
			collectJSONKeys(val, path, set)
		}
	case []any:
		for _, item := range x {
			collectJSONKeys(item, prefix+"[]", set)
		}
	}
}

func joinKeys(keys []string, max int) string {
	if len(keys) == 0 {
		return "(none)"
	}
	shown := keys
	suffix := ""
	if max > 0 && len(shown) > max {
		shown = shown[:max]
		suffix = " …"
	}
	return strings.Join(shown, ", ") + suffix
}
