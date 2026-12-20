package main

import (
	"encoding/json"
	"sort"
	"strings"
)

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
	return ctx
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
