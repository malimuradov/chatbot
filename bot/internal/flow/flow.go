// Package flow implements intent routing into compiled flows and the pure
// parts of the flow state machine: node lookup, answer matching, and
// navigation commands.
package flow

import (
	"context"
	"math"
	"strconv"
	"strings"
	"sync"

	"chatbot.local/bot/internal/bundle"
	"chatbot.local/bot/internal/embed"
	"chatbot.local/bot/internal/text"
)

// Signals explains a routing decision for logs and tests.
type Signals struct {
	Keyword   float64 `json:"keyword"`
	Phrase    float64 `json:"phrase"`
	Embedding float64 `json:"embedding"`
	Score     float64 `json:"score"`
}

// Match is the best flow for a message.
type Match struct {
	Flow    *bundle.Flow
	Score   float64
	Signals Signals
}

// Router scores flow triggers. Trigger embeddings are computed lazily and
// cached; the query vector is supplied by the caller so it can be reused for
// retrieval.
type Router struct {
	b   *bundle.Bundle
	cfg bundle.FlowRoutingConfig
	emb embed.Embedder

	mu       sync.Mutex
	triggers map[string]map[string][]float32
}

// NewRouter builds a router. emb may be nil, in which case the embedding leg
// is unavailable and hybrid routing ignores it.
func NewRouter(b *bundle.Bundle, emb embed.Embedder) *Router {
	return &Router{
		b:        b,
		cfg:      b.Manifest.FlowRouting,
		emb:      emb,
		triggers: make(map[string]map[string][]float32),
	}
}

// Enabled reports whether routing is configured on and flows exist.
func (r *Router) Enabled() bool {
	return r != nil && r.cfg.Enabled && len(r.b.Manifest.Flows) > 0
}

// Threshold returns the configured routing threshold with a sane default.
func (r *Router) Threshold() float64 {
	if r.cfg.Threshold <= 0 {
		return 0.55
	}
	return r.cfg.Threshold
}

// Route picks the best flow. queryVec may be nil when embeddings are
// unavailable.
func (r *Router) Route(ctx context.Context, query, lang string, queryVec []float32) (Match, bool) {
	if !r.Enabled() {
		return Match{}, false
	}
	strategy := strings.ToLower(strings.TrimSpace(r.cfg.Strategy))
	if strategy == "" {
		strategy = "hybrid"
	}
	var best Match
	bestSet := false
	for i := range r.b.Manifest.Flows {
		f := &r.b.Manifest.Flows[i]
		signals := r.score(ctx, f, query, lang, queryVec, strategy)
		if !bestSet || signals.Score > best.Score {
			best = Match{Flow: f, Score: signals.Score, Signals: signals}
			bestSet = true
		}
	}
	if !bestSet || best.Score < r.Threshold() {
		return best, false
	}
	return best, true
}

func (r *Router) score(ctx context.Context, f *bundle.Flow, query, lang string, queryVec []float32, strategy string) Signals {
	langs := []string{lang, r.b.Manifest.DefaultLanguage, "en"}
	seen := map[string]struct{}{}
	var keyword, phrase, embeddingScore float64
	for _, l := range langs {
		if l == "" {
			continue
		}
		if _, dup := seen[l]; dup {
			continue
		}
		seen[l] = struct{}{}
		keyword = maxFloat(keyword, keywordScore(query, f.Triggers.Keywords[l]))
		phrase = maxFloat(phrase, phraseScore(query, f.Triggers.Phrases[l]))
		if r.emb != nil && len(queryVec) > 0 {
			if vec := r.triggerVector(ctx, f, l); len(vec) > 0 && len(vec) == len(queryVec) {
				embeddingScore = maxFloat(embeddingScore, clamp01(dot(queryVec, vec)))
			}
		}
	}
	var combined float64
	switch strategy {
	case "keyword":
		combined = keyword
	case "phrase":
		combined = phrase
	case "embedding":
		combined = embeddingScore
	default:
		base := maxFloat(keyword, phrase)
		if r.emb == nil || len(queryVec) == 0 {
			combined = base
		} else {
			combined = 0.5*base + 0.5*embeddingScore
		}
	}
	return Signals{Keyword: keyword, Phrase: phrase, Embedding: embeddingScore, Score: clamp01(combined)}
}

func (r *Router) triggerVector(ctx context.Context, f *bundle.Flow, lang string) []float32 {
	r.mu.Lock()
	if byLang, ok := r.triggers[f.ID]; ok {
		if vec, ok := byLang[lang]; ok {
			r.mu.Unlock()
			return vec
		}
	}
	r.mu.Unlock()

	trigger := strings.TrimSpace(f.Triggers.EmbeddingQuery[lang])
	if trigger == "" {
		trigger = strings.TrimSpace(f.Triggers.EmbeddingQuery[r.b.Manifest.DefaultLanguage])
	}
	if trigger == "" {
		var parts []string
		parts = append(parts, f.Title[lang], f.Description[lang])
		parts = append(parts, f.Triggers.Keywords[lang]...)
		parts = append(parts, f.Triggers.Phrases[lang]...)
		trigger = strings.Join(parts, " ")
	}
	if strings.TrimSpace(trigger) == "" {
		return nil
	}
	vec, err := r.emb.Embed(ctx, trigger)
	if err != nil || len(vec) == 0 {
		return nil
	}
	r.mu.Lock()
	if r.triggers[f.ID] == nil {
		r.triggers[f.ID] = make(map[string][]float32, 2)
	}
	r.triggers[f.ID][lang] = vec
	r.mu.Unlock()
	return vec
}

func keywordScore(message string, keywords []string) float64 {
	if len(keywords) == 0 {
		return 0
	}
	msgLower := strings.ToLower(message)
	msgTokens := tokenSet(message)
	matched := 0
	for _, kw := range keywords {
		kw = strings.TrimSpace(strings.ToLower(kw))
		if kw == "" {
			continue
		}
		if strings.Contains(kw, " ") {
			if strings.Contains(msgLower, kw) {
				matched++
			}
			continue
		}
		if _, ok := msgTokens[text.Stem(kw)]; ok {
			matched++
			continue
		}
		if strings.Contains(msgLower, kw) {
			matched++
		}
	}
	if matched == 0 {
		return 0
	}
	// One keyword is a strong signal for short support questions; two or more
	// saturate the leg. The routing threshold still applies.
	return clamp01(0.6 + 0.4*float64(matched-1))
}

func phraseScore(message string, phrases []string) float64 {
	if len(phrases) == 0 {
		return 0
	}
	msgLower := strings.ToLower(strings.Join(strings.Fields(message), " "))
	msgTokens := tokenSet(message)
	best := 0.0
	for _, phrase := range phrases {
		p := strings.ToLower(strings.Join(strings.Fields(phrase), " "))
		if p == "" {
			continue
		}
		if strings.Contains(msgLower, p) {
			return 1
		}
		pt := text.Tokenize(p)
		if len(pt) == 0 {
			continue
		}
		matched := 0
		for _, tok := range pt {
			if _, ok := msgTokens[tok]; ok {
				matched++
			}
		}
		score := float64(matched) / float64(len(pt))
		if score > best {
			best = score
		}
	}
	if best < 0.6 {
		return 0
	}
	return clamp01(best)
}

func tokenSet(s string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, t := range text.Tokenize(s) {
		out[t] = struct{}{}
	}
	return out
}

// Machine indexes a flow's nodes for execution.
type Machine struct {
	Flow  *bundle.Flow
	nodes map[string]*bundle.FlowNode
}

// NewMachine builds a node index.
func NewMachine(f *bundle.Flow) *Machine {
	m := &Machine{Flow: f, nodes: make(map[string]*bundle.FlowNode, len(f.Nodes))}
	for i := range f.Nodes {
		n := &f.Nodes[i]
		m.nodes[n.ID] = n
	}
	return m
}

// Node returns a node by id.
func (m *Machine) Node(id string) (*bundle.FlowNode, bool) {
	n, ok := m.nodes[id]
	return n, ok
}

// Start returns the start node.
func (m *Machine) Start() (*bundle.FlowNode, bool) { return m.Node(m.Flow.Start) }

// MatchOption resolves free-form input to an option by number, id, localized
// label, or label token overlap. It returns the option index in the node's
// list.
func (m *Machine) MatchOption(node *bundle.FlowNode, input, lang, defaultLang string) (*bundle.FlowOption, bool) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return nil, false
	}
	if n, err := strconv.Atoi(trimmed); err == nil && n >= 1 && n <= len(node.Options) {
		return &node.Options[n-1], true
	}
	for i := range node.Options {
		if strings.EqualFold(node.Options[i].ID, trimmed) {
			return &node.Options[i], true
		}
	}
	for i := range node.Options {
		opt := &node.Options[i]
		for _, l := range labelLangs(lang, defaultLang) {
			if label, ok := opt.Label[l]; ok && strings.EqualFold(strings.TrimSpace(label), trimmed) {
				return opt, true
			}
		}
	}
	// Token overlap: "I forgot my password" should select "I forgot my password"
	// or its Russian equivalent when the message has extra words.
	inputTokens := tokenSet(trimmed)
	best := -1
	bestScore := 0.6
	for i := range node.Options {
		opt := &node.Options[i]
		for _, l := range labelLangs(lang, defaultLang) {
			label := opt.Label[l]
			if strings.TrimSpace(label) == "" {
				continue
			}
			labelTokens := text.Tokenize(label)
			if len(labelTokens) == 0 {
				continue
			}
			matched := 0
			for _, tok := range labelTokens {
				if _, ok := inputTokens[tok]; ok {
					matched++
				}
			}
			score := float64(matched) / float64(len(labelTokens))
			if score > bestScore {
				bestScore = score
				best = i
			}
		}
	}
	if best >= 0 {
		return &node.Options[best], true
	}
	return nil, false
}

func labelLangs(lang, defaultLang string) []string {
	out := []string{lang}
	if defaultLang != "" && defaultLang != lang {
		out = append(out, defaultLang)
	}
	return out
}

// Command is a global flow navigation command.
type Command int

const (
	CommandNone Command = iota
	CommandBack
	CommandRestart
	CommandMenu
)

// MatchCommand recognizes navigation commands in the current language and in
// the canonical English/Russian words.
func MatchCommand(input, backLabel, restartLabel, menuLabel string) Command {
	clean := normalizeCommand(input)
	if clean == "" {
		return CommandNone
	}
	checks := []struct {
		cmd   Command
		words []string
	}{
		{CommandBack, []string{"back", "назад", "0", backLabel}},
		{CommandRestart, []string{"restart", "start over", "reset", "заново", "сначала", "перезапустить", restartLabel}},
		{CommandMenu, []string{"menu", "меню", menuLabel}},
	}
	for _, c := range checks {
		for _, word := range c.words {
			if w := normalizeCommand(word); w != "" && w == clean {
				return c.cmd
			}
		}
	}
	return CommandNone
}

func normalizeCommand(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.Trim(s, " .,!?:;\"'«»()[]{}")
	return strings.Join(strings.Fields(s), " ")
}

func dot(a, b []float32) float64 {
	var sum float64
	for i := 0; i < len(a); i++ {
		sum += float64(a[i]) * float64(b[i])
	}
	return sum
}

func clamp01(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
