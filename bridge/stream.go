package main

import (
	"encoding/json"
	"log"
	"strings"
	"sync"
	"time"
)

// StreamEvent is one step of the bot's work shown in the admin panel SSE feed
// and mirrored to the console. Text and Data are always masked before being
// stored or broadcast.
type StreamEvent struct {
	ID       uint64         `json:"id"`
	Time     time.Time      `json:"time"`
	DialogID string         `json:"dialog_id,omitempty"`
	Type     string         `json:"type"`
	Step     string         `json:"step,omitempty"`
	Message  string         `json:"message,omitempty"`
	Data     map[string]any `json:"data,omitempty"`
}

// Hub fans events out to SSE subscribers and keeps a short in-memory tail.
type Hub struct {
	mu      sync.Mutex
	seq     uint64
	subs    map[chan StreamEvent]struct{}
	tail    []StreamEvent
	maxTail int
	Masker  *Masker
	Log     *log.Logger
	now     func() time.Time
}

func NewHub(masker *Masker, logger *log.Logger, maxTail int) *Hub {
	if maxTail <= 0 {
		maxTail = 500
	}
	return &Hub{
		subs:    make(map[chan StreamEvent]struct{}),
		maxTail: maxTail,
		Masker:  masker,
		Log:     logger,
		now:     time.Now,
	}
}

// Emit masks, stores, logs and broadcasts one event. It never blocks on slow
// subscribers: a full subscriber channel drops the event (the panel can reload
// the full snapshot via /api/state).
func (h *Hub) Emit(ev StreamEvent) StreamEvent {
	if h == nil {
		return ev
	}
	if ev.Time.IsZero() {
		if h.now != nil {
			ev.Time = h.now().UTC()
		} else {
			ev.Time = time.Now().UTC()
		}
	}
	if h.Masker != nil {
		ev.Message = h.Masker.Mask(ev.Message)
		if ev.Data != nil {
			if masked, ok := h.Masker.maskJSONValue(ev.Data).(map[string]any); ok {
				ev.Data = masked
			}
		}
	}
	h.mu.Lock()
	h.seq++
	ev.ID = h.seq
	h.tail = append(h.tail, ev)
	if len(h.tail) > h.maxTail {
		h.tail = h.tail[len(h.tail)-h.maxTail:]
	}
	for ch := range h.subs {
		select {
		case ch <- ev:
		default:
		}
	}
	h.mu.Unlock()

	if h.Log != nil {
		var b strings.Builder
		b.WriteString("stream ")
		b.WriteString(ev.Time.Format("15:04:05"))
		if ev.DialogID != "" {
			b.WriteString(" dialog=")
			b.WriteString(ev.DialogID)
		}
		if ev.Step != "" {
			b.WriteString(" step=")
			b.WriteString(ev.Step)
		}
		if ev.Type != "" {
			b.WriteString(" type=")
			b.WriteString(ev.Type)
		}
		if ev.Message != "" {
			b.WriteString(" — ")
			b.WriteString(ev.Message)
		}
		h.Log.Print(b.String())
	}
	return ev
}

// Subscribe returns a buffered channel and a cancel function.
func (h *Hub) Subscribe() (<-chan StreamEvent, func()) {
	ch := make(chan StreamEvent, 128)
	if h == nil {
		close(ch)
		return ch, func() {}
	}
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subs, ch)
			h.mu.Unlock()
		})
	}
	return ch, cancel
}

// Recent returns a copy of the tail, oldest first.
func (h *Hub) Recent() []StreamEvent {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]StreamEvent(nil), h.tail...)
}

// EmitState is a convenience wrapper used by the engine.
func (h *Hub) EmitState(dialogID, step, message string, data map[string]any) {
	h.Emit(StreamEvent{DialogID: dialogID, Type: "step", Step: step, Message: message, Data: data})
}

func mustJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(raw)
}
