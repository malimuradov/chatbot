// Package engine orchestrates one chat turn: language detection, flow routing
// and execution, retrieval, caching, grounded answering, and session updates.
//
// Channels call Chat and render the returned text, options, and sources. The
// engine never talks to a channel API and never reads secrets from disk.
package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"chatbot.local/bot/internal/answer"
	"chatbot.local/bot/internal/bundle"
	"chatbot.local/bot/internal/cache"
	"chatbot.local/bot/internal/config"
	"chatbot.local/bot/internal/embed"
	"chatbot.local/bot/internal/flow"
	"chatbot.local/bot/internal/llm"
	"chatbot.local/bot/internal/logging"
	"chatbot.local/bot/internal/ratelimit"
	"chatbot.local/bot/internal/retrieve"
	"chatbot.local/bot/internal/session"
	"chatbot.local/bot/internal/text"
)

// Request is one inbound user message.
type Request struct {
	Channel string
	UserID  string
	Text    string
	// Lang is only a fallback for messages without letters (for example "2" or
	// "ok"). Detection always wins when the message contains letters.
	Lang string
	// Stream asks for token streaming on stateless knowledge-base answers.
	// Flow node text is never streamed.
	Stream  bool
	OnDelta func(delta, full string) error
}

// Option is one choice for a question node.
type Option struct {
	Index int    `json:"index"`
	ID    string `json:"id"`
	Label string `json:"label"`
}

// Response is the complete turn result.
type Response struct {
	Text      string          `json:"text"`
	Lang      string          `json:"lang"`
	Sources   []answer.Source `json:"sources,omitempty"`
	Citations []int           `json:"citations,omitempty"`
	Options   []Option        `json:"options,omitempty"`
	Handoff   bool            `json:"handoff"`
	Ended     bool            `json:"ended"`
	Degraded  bool            `json:"degraded"`
	Cached    bool            `json:"cached"`
	// RateLimited reports that the per-user limiter dropped this turn. The text
	// is already localized; adapters should surface it without calling the
	// model.
	RateLimited bool `json:"rate_limited,omitempty"`
	// Streamed reports that deltas were already delivered through
	// Request.OnDelta. Adapters must not re-send Text from scratch without
	// accounting for those deltas.
	Streamed bool `json:"streamed,omitempty"`
	// StreamSuffix is the text that follows the streamed deltas (the Sources
	// block). It is empty when nothing needs to be appended.
	StreamSuffix string    `json:"-"`
	FlowID       string    `json:"flow_id,omitempty"`
	NodeID       string    `json:"node_id,omitempty"`
	Model        string    `json:"model,omitempty"`
	Usage        llm.Usage `json:"usage,omitempty"`
	LatencyMS    float64   `json:"latency_ms"`
	LLMLatencyMS float64   `json:"llm_latency_ms,omitempty"`
	TTFTMS       float64   `json:"ttft_ms,omitempty"`
}

// Options configures an Engine. Zero values are replaced by production
// defaults derived from the bundle and deployment config.
type Options struct {
	Config *config.Config
	LLM    llm.Client
	// Fallback is the secondary chat model. When nil the bundle's fallback
	// model is used (if it differs from the primary).
	Fallback llm.Client
	// Translator translates non-English BM25 queries when the bundle enables
	// cross-lingual retrieval. When nil the primary chat model is reused.
	Translator llm.Client
	Embedder   embed.Embedder
	Sessions   session.Store
	Cache      *cache.Cache
	Logger     *logging.Logger
	// Env supplies credentials and endpoints. nil reads the process
	// environment.
	Env map[string]string
	Now func() time.Time
}

// Engine is safe for concurrent use.
type Engine struct {
	b             *bundle.Bundle
	cfg           *config.Config
	retriever     *retrieve.Retriever
	router        *flow.Router
	llm           llm.Client
	translator    llm.Client
	bm25Translate bool
	embedder      embed.Embedder
	sessions      session.Store
	cache         *cache.Cache
	limiter       *ratelimit.Limiter
	log           *logging.Logger
	now           func() time.Time
}

const (
	maxStoredTurns = 40
	maxFlowSteps   = 32
)

// New builds an engine. A nil Options or nil Config uses documented defaults.
func New(b *bundle.Bundle, opts Options) (*Engine, error) {
	if b == nil {
		return nil, fmt.Errorf("engine: bundle is required")
	}
	cfg := opts.Config
	if cfg == nil {
		cfg = config.Default()
	}
	log := opts.Logger
	if log == nil {
		log = logging.Discard()
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	e := &Engine{
		b:         b,
		cfg:       cfg,
		retriever: retrieve.New(b),
		log:       log,
		now:       now,
	}
	e.limiter = ratelimit.New(
		cfg.RateLimit.Enabled,
		cfg.RateLimit.PerUserRPS,
		cfg.RateLimit.Burst,
		cfg.RateLimit.MaxUsers,
		now,
	)

	e.embedder = opts.Embedder
	if e.embedder == nil {
		e.embedder = buildEmbedder(b, cfg, opts.Env)
	}
	e.router = flow.NewRouter(b, e.embedder)

	primary := opts.LLM
	if primary == nil {
		primary = buildModel(b.Manifest.Models.Primary, cfg.LLM.Provider, opts.Env)
	}
	fallback := opts.Fallback
	if fallback == nil {
		fallback = defaultFallback(b, cfg, primary, opts.Env)
	}
	if fallback != nil {
		e.llm = &llm.Chain{
			Primary:  primary,
			Fallback: fallback,
			OnFallback: func(err error) {
				log.Warn("llm primary failed; using fallback", logging.Err(err))
			},
		}
	} else {
		e.llm = primary
	}
	e.translator = opts.Translator
	e.bm25Translate = true
	if e.translator == nil {
		e.translator = primary
		// The in-process deterministic mock is not a translator: reusing it for
		// cross-lingual BM25 would inject refusal text into the query. The
		// deployment mock server (provider openai_compatible) does implement
		// translation, so only provider=mock is excluded.
		e.bm25Translate = cfg.LLM.Provider != "mock"
	}
	if tr := b.Manifest.Models.Translation; tr != nil && opts.Translator == nil {
		e.translator = buildModel(*tr, cfg.LLM.Provider, opts.Env)
		if cfg.LLM.Provider == "mock" {
			e.bm25Translate = false
		}
	}

	e.sessions = opts.Sessions
	if e.sessions == nil {
		e.sessions = buildSessions(cfg, opts.Env)
	}
	e.cache = opts.Cache
	if e.cache == nil {
		exact := b.Manifest.Cache.Exact
		sem := b.Manifest.Cache.Semantic
		e.cache = cache.New(
			cfg.Cache.Enabled,
			exact.Enabled, secs(exact.TTLS), exact.MaxEntries,
			sem.Enabled, sem.Threshold, secs(sem.TTLS), sem.MaxEntries,
		)
	}
	return e, nil
}

// Bundle returns the loaded bundle.
func (e *Engine) Bundle() *bundle.Bundle { return e.b }

// Retriever returns the shared retriever (used by benchmarks and adapters).
func (e *Engine) Retriever() *retrieve.Retriever { return e.retriever }

// Router returns the flow router (used by tests and diagnostics).
func (e *Engine) Router() *flow.Router { return e.router }

// Chat handles one user message.
func (e *Engine) Chat(ctx context.Context, req Request) (Response, error) {
	started := time.Now()
	if strings.TrimSpace(req.Text) == "" {
		return Response{Text: e.ui(e.defaultLang(), "error"), Lang: e.defaultLang()}, nil
	}
	if e.limiter.Enabled() && !e.limiter.Allow(rateKey(req)) {
		lang := e.detectLang(req.Text, req.Lang, nil)
		e.log.Info("rate limited",
			logging.String("channel", req.Channel),
			logging.String("user", logging.HashID(req.UserID)),
		)
		return Response{Text: e.ui(lang, "rate_limited"), Lang: lang, RateLimited: true}, nil
	}

	state, ok := e.loadState(ctx, req.UserID)
	if !ok {
		state = session.State{UserID: req.UserID}
	}
	lang := e.detectLang(req.Text, req.Lang, state.History)
	history := toAnswerTurns(state.History)

	var resp Response
	var err error
	if state.ActiveFlow() {
		resp, err = e.handleFlowTurn(ctx, req, &state, lang, history)
	} else {
		resp, err = e.handleFreeTurn(ctx, req, &state, lang, history)
	}
	if err != nil {
		return Response{}, err
	}
	resp.Lang = lang
	resp.LatencyMS = msSince(started)
	resp.Text = strings.TrimSpace(resp.Text)
	e.persist(ctx, req.UserID, &state, req.Text, resp.Text)
	return resp, nil
}

func (e *Engine) handleFreeTurn(ctx context.Context, req Request, state *session.State, lang string, history []answer.Turn) (Response, error) {
	var queryVec []float32
	if e.router.Enabled() || e.embedder != nil {
		queryVec = e.queryVector(ctx, req.Text)
	}
	match, matched := e.router.Route(ctx, req.Text, lang, queryVec)
	if !matched && e.router.Enabled() && e.b.Manifest.FlowRouting.LLMFallback {
		if m, ok := e.llmRoute(ctx, req.Text, lang, history); ok {
			match, matched = m, true
		}
	}
	if matched && match.Flow != nil {
		machine := flow.NewMachine(match.Flow)
		state.FlowID = match.Flow.ID
		state.NodeID = ""
		state.Stack = nil
		run, err := e.executeFlow(ctx, state, machine, machine.Flow.Start, req.Text, lang, history, false, nil)
		if err != nil {
			return Response{}, err
		}
		e.log.Info("flow started",
			logging.String("flow", match.Flow.ID),
			logging.Float("route_score", match.Score),
			logging.String("route", "flow"),
			logging.String("lang", lang),
		)
		return run.response(lang, match.Flow.ID), nil
	}
	resp, err := e.answerKB(ctx, req.Text, lang, history, queryVec, true, req.Stream, req.OnDelta)
	if err != nil {
		return Response{}, err
	}
	return resp, nil
}

// llmRoute asks the chat model to choose a flow id when lexical and embedding
// routing stay below the threshold. It is a bounded, best-effort fallback: any
// malformed answer or provider failure simply leaves the message on the
// knowledge-base path.
func (e *Engine) llmRoute(ctx context.Context, question, lang string, history []answer.Turn) (flow.Match, bool) {
	if e.llm == nil || len(e.b.Manifest.Flows) == 0 {
		return flow.Match{}, false
	}
	var b strings.Builder
	b.WriteString("You are an intent router for a support bot. Return strict json {\"flow\": \"<id>\"} ")
	b.WriteString("or {\"flow\": \"none\"}. Choose a flow only when it clearly matches the request.\n\nFlows:\n")
	ids := make(map[string]*bundle.Flow, len(e.b.Manifest.Flows))
	for i := range e.b.Manifest.Flows {
		f := &e.b.Manifest.Flows[i]
		ids[f.ID] = f
		title := localized(f.Title, lang, e.defaultLang())
		desc := localized(f.Description, lang, e.defaultLang())
		b.WriteString("- id: ")
		b.WriteString(f.ID)
		if title != "" {
			b.WriteString(" | title: ")
			b.WriteString(title)
		}
		if desc != "" && desc != title {
			b.WriteString(" | description: ")
			b.WriteString(desc)
		}
		b.WriteString("\n")
	}
	prompt := b.String()
	callCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	resp, err := e.llm.Chat(callCtx, llm.Request{
		Messages: []llm.Message{
			{Role: "system", Content: prompt},
			{Role: "user", Content: question},
		},
		Temperature: 0,
		MaxTokens:   40,
	})
	if err != nil {
		if ctx.Err() == nil {
			e.log.Warn("llm route failed; answering from the knowledge base", logging.Err(err))
		}
		return flow.Match{}, false
	}
	id := parseRouteID(resp.Text, ids)
	if id == "" {
		return flow.Match{}, false
	}
	e.log.Info("flow started by llm route", logging.String("flow", id), logging.String("lang", lang))
	return flow.Match{Flow: ids[id], Score: 1}, true
}

func parseRouteID(raw string, ids map[string]*bundle.Flow) string {
	clean := strings.TrimSpace(raw)
	clean = strings.Trim(clean, "`")
	var decoded struct {
		Flow string `json:"flow"`
	}
	if err := json.Unmarshal([]byte(clean), &decoded); err == nil {
		if f, ok := ids[decoded.Flow]; ok {
			return f.ID
		}
		return ""
	}
	if f, ok := ids[clean]; ok {
		return f.ID
	}
	return ""
}

func (e *Engine) handleFlowTurn(ctx context.Context, req Request, state *session.State, lang string, history []answer.Turn) (Response, error) {
	f := e.b.Flow(state.FlowID)
	if f == nil {
		state.FlowID, state.NodeID, state.Stack = "", "", nil
		return e.handleFreeTurn(ctx, req, state, lang, history)
	}
	machine := flow.NewMachine(f)
	node, ok := machine.Node(state.NodeID)
	if !ok {
		state.FlowID, state.NodeID, state.Stack = "", "", nil
		return e.handleFreeTurn(ctx, req, state, lang, history)
	}

	if cmd := flow.MatchCommand(req.Text,
		e.ui(lang, "back"), e.ui(lang, "restart"), e.ui(lang, "menu")); cmd != flow.CommandNone {
		switch cmd {
		case flow.CommandBack:
			target := f.Start
			if len(state.Stack) > 0 {
				target = state.Stack[len(state.Stack)-1]
				state.Stack = state.Stack[:len(state.Stack)-1]
			}
			state.NodeID = target
			run, err := e.executeFlow(ctx, state, machine, target, req.Text, lang, history, false, nil)
			if err != nil {
				return Response{}, err
			}
			return run.withPrefix(e.ui(lang, "flow_resumed")).response(lang, f.ID), nil
		case flow.CommandRestart:
			state.NodeID = f.Start
			state.Stack = nil
			run, err := e.executeFlow(ctx, state, machine, f.Start, req.Text, lang, history, false, nil)
			if err != nil {
				return Response{}, err
			}
			return run.withPrefix(e.ui(lang, "flow_resumed")).response(lang, f.ID), nil
		case flow.CommandMenu:
			state.FlowID, state.NodeID, state.Stack = "", "", nil
			return Response{
				Text:      e.ui(lang, "flow_cancelled"),
				Ended:     true,
				LatencyMS: 0,
			}, nil
		}
	}

	if node.Type != "question" {
		run, err := e.executeFlow(ctx, state, machine, node.ID, req.Text, lang, history, req.Stream, req.OnDelta)
		if err != nil {
			return Response{}, err
		}
		return run.response(lang, f.ID), nil
	}

	if opt, ok := machine.MatchOption(node, req.Text, lang, e.defaultLang()); ok {
		if node.AllowBack {
			state.Stack = pushStack(state.Stack, node.ID)
		}
		state.NodeID = opt.Next
		run, err := e.executeFlow(ctx, state, machine, opt.Next, req.Text, lang, history, false, nil)
		if err != nil {
			return Response{}, err
		}
		return run.response(lang, f.ID), nil
	}

	switch node.FreeText {
	case "handoff":
		state.FlowID, state.NodeID, state.Stack = "", "", nil
		return Response{Text: e.ui(lang, "handoff"), Handoff: true}, nil
	case "kb":
		resp, err := e.answerKB(ctx, req.Text, lang, history, nil, false, req.Stream, req.OnDelta)
		if err != nil {
			return Response{}, err
		}
		resp.Text = answer.JoinParts(resp.Text, e.ui(lang, "flow_resumed"), localized(node.Text, lang, e.defaultLang()))
		resp.Options = questionOptions(node, lang, e.defaultLang())
		resp.FlowID = f.ID
		resp.NodeID = node.ID
		return resp, nil
	case "":
		// No free-text escape configured: re-ask the question.
		return Response{
			Text:    localized(node.Text, lang, e.defaultLang()),
			Options: questionOptions(node, lang, e.defaultLang()),
			FlowID:  f.ID,
			NodeID:  node.ID,
		}, nil
	default:
		target, ok := machine.Node(node.FreeText)
		if !ok {
			return Response{
				Text:    localized(node.Text, lang, e.defaultLang()),
				Options: questionOptions(node, lang, e.defaultLang()),
				FlowID:  f.ID,
				NodeID:  node.ID,
			}, nil
		}
		if node.AllowBack {
			state.Stack = pushStack(state.Stack, node.ID)
		}
		state.NodeID = target.ID
		run, err := e.executeFlow(ctx, state, machine, target.ID, req.Text, lang, history, false, nil)
		if err != nil {
			return Response{}, err
		}
		return run.response(lang, f.ID), nil
	}
}

func (e *Engine) answerKB(ctx context.Context, question, lang string, history []answer.Turn, queryVec []float32, useCache, stream bool, onDelta func(delta, full string) error) (Response, error) {
	key := exactKey(question, lang, history)
	if useCache {
		if entry, ok := e.cache.GetExact(key, lang); ok {
			return Response{
				Text:      entry.Text,
				Lang:      lang,
				Sources:   entry.Sources,
				Citations: entry.Citations,
				Handoff:   entry.Handoff,
				Cached:    true,
			}, nil
		}
	}
	if queryVec == nil {
		queryVec = e.queryVector(ctx, question)
	}
	if useCache && len(history) == 0 && len(queryVec) > 0 {
		if entry, ok := e.cache.GetSemantic(queryVec, lang); ok {
			return Response{
				Text:      entry.Text,
				Lang:      lang,
				Sources:   entry.Sources,
				Citations: entry.Citations,
				Handoff:   entry.Handoff,
				Cached:    true,
			}, nil
		}
	}

	tokens := e.queryTokens(ctx, question, lang)
	result := e.retriever.Search(tokens, queryVec)
	if result.LowConfidence || len(result.Hits) == 0 {
		resp := Response{
			Text:    answer.RenderNoAnswer(e.ui(lang, "dont_know"), e.ui(lang, "no_answer_handoff")),
			Lang:    lang,
			Handoff: true,
		}
		if useCache {
			e.cache.PutExact(key, cache.Entry{Text: resp.Text, Lang: lang, Handoff: true})
		}
		return resp, nil
	}

	contextValue := answer.BuildContext(e.b, result.Hits, e.b.Manifest.Answer.MaxContextChunks, e.b.Manifest.Answer.ContextCharBudget)
	if len(contextValue.Passages) == 0 {
		return Response{
			Text:    answer.RenderNoAnswer(e.ui(lang, "dont_know"), e.ui(lang, "no_answer_handoff")),
			Lang:    lang,
			Handoff: true,
		}, nil
	}
	messages := answer.Messages(e.b.Manifest, lang, history,
		contextValue.UserContentFor(question), e.b.Manifest.Answer.HistoryTurns)

	req := llm.Request{
		Messages:    messages,
		Temperature: e.b.Manifest.Answer.Temperature,
		MaxTokens:   e.b.Manifest.Answer.MaxTokens,
		Stream:      stream && onDelta != nil,
	}
	streamed := false
	streamedText := ""
	if req.Stream {
		req.OnDelta = func(delta, full string) error {
			streamed = true
			streamedText = full
			return onDelta(delta, full)
		}
	}
	modelResp, err := e.llm.Chat(ctx, req)
	if err != nil {
		if ctx.Err() != nil {
			return Response{}, ctx.Err()
		}
		e.log.Warn("llm unavailable; degrading to top passage", logging.Err(err))
		top := contextValue.Passages[0]
		notice := answer.RenderDegraded(e.ui(lang, "degraded"), top.Text, e.ui(lang, "handoff"))
		if streamed {
			// The caller already displayed the partial answer; append the
			// notice instead of replacing it.
			return Response{
				Text:         streamedText + "\n\n" + notice,
				StreamSuffix: "\n\n" + notice,
				Lang:         lang,
				Sources:      answer.SourcesFor(contextValue.Passages[:1], nil),
				Citations:    []int{1},
				Handoff:      true,
				Degraded:     true,
				Streamed:     true,
			}, nil
		}
		resp := Response{
			Text:      notice,
			Lang:      lang,
			Sources:   answer.SourcesFor(contextValue.Passages[:1], nil),
			Citations: []int{1},
			Handoff:   true,
			Degraded:  true,
		}
		return resp, nil
	}

	markers := answer.RefusalMarkers(e.b.Manifest, lang)
	clean, cited := answer.NormalizeCitations(strings.TrimSpace(modelResp.Text), len(contextValue.Passages))
	if answer.IsRefusal(clean, markers) {
		// When deltas were already shown, keep the model's refusal text rather
		// than replacing what the user has read.
		resp := Response{
			Lang:         lang,
			Handoff:      true,
			Model:        modelResp.Model,
			Usage:        modelResp.Usage,
			LLMLatencyMS: modelResp.LatencyMS,
			TTFTMS:       modelResp.TTFTMS,
			Streamed:     streamed,
		}
		if streamed {
			resp.Text = streamedText
		} else {
			resp.Text = answer.RenderNoAnswer(e.ui(lang, "dont_know"), e.ui(lang, "no_answer_handoff"))
		}
		if useCache {
			e.cache.PutExact(key, cache.Entry{Text: resp.Text, Lang: lang, Handoff: true})
		}
		return resp, nil
	}
	if clean == "" {
		resp := Response{
			Text:     e.ui(lang, "error"),
			Lang:     lang,
			Handoff:  true,
			Model:    modelResp.Model,
			Usage:    modelResp.Usage,
			Degraded: true,
			Streamed: streamed,
		}
		return resp, nil
	}
	safety := answer.IsSafetyRefusal(clean)
	var sources []answer.Source
	if !safety {
		sources = answer.SourcesFor(contextValue.Passages, cited)
	}
	finalText := clean
	streamSuffix := ""
	if block := answer.FormatSources(e.ui(lang, "sources_header"), sources); block != "" {
		finalText = finalText + "\n\n" + block
		streamSuffix = "\n\n" + block
	}
	resp := Response{
		Text:         finalText,
		Lang:         lang,
		Sources:      sources,
		Citations:    cited,
		Model:        modelResp.Model,
		Usage:        modelResp.Usage,
		LLMLatencyMS: modelResp.LatencyMS,
		TTFTMS:       modelResp.TTFTMS,
		Streamed:     streamed,
		StreamSuffix: streamSuffix,
	}
	if useCache {
		e.cache.PutExact(key, cache.Entry{Text: resp.Text, Sources: resp.Sources, Citations: resp.Citations, Lang: lang})
		if len(history) == 0 && len(queryVec) > 0 {
			e.cache.PutSemantic(queryVec, cache.Entry{Text: resp.Text, Sources: resp.Sources, Citations: resp.Citations, Lang: lang})
		}
	}
	return resp, nil
}

func (e *Engine) queryVector(ctx context.Context, question string) []float32 {
	if e.embedder == nil {
		return nil
	}
	vec, err := e.embedder.Embed(ctx, question)
	if err != nil {
		if ctx.Err() == nil {
			e.log.Warn("query embedding failed; using BM25 only",
				logging.String("provider", e.embedder.Name()), logging.Err(err))
		}
		return nil
	}
	return embed.Normalize(vec)
}

func (e *Engine) queryTokens(ctx context.Context, question, lang string) []string {
	tokens := text.Tokenize(question)
	if !e.b.Manifest.Retrieval.CrossLingual.TranslateQueryForBM25 || lang == "en" || e.translator == nil || !e.bm25Translate {
		return tokens
	}
	translated, err := e.translate(ctx, question)
	if err != nil || strings.TrimSpace(translated) == "" {
		return tokens
	}
	return append(tokens, text.Tokenize(translated)...)
}

func (e *Engine) translate(ctx context.Context, question string) (string, error) {
	callCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	resp, err := e.translator.Chat(callCtx, llm.Request{
		Messages: []llm.Message{
			{Role: "system", Content: "You are a translation engine. Translate the user text into English. Return only the translation."},
			{Role: "user", Content: question},
		},
		Temperature: 0,
		MaxTokens:   200,
	})
	if err != nil {
		e.log.Warn("query translation failed; using original tokens", logging.Err(err))
		return "", err
	}
	return strings.TrimSpace(resp.Text), nil
}

func (e *Engine) loadState(ctx context.Context, userID string) (session.State, bool) {
	if userID == "" || e.sessions == nil {
		return session.State{}, false
	}
	state, ok, err := e.sessions.Get(ctx, userID)
	if err != nil {
		e.log.Warn("session read failed; continuing stateless", logging.Err(err))
		return session.State{}, false
	}
	return state, ok
}

func (e *Engine) persist(ctx context.Context, userID string, state *session.State, userText, answerText string) {
	if e.sessions == nil || userID == "" {
		return
	}
	state.UserID = userID
	state.History = append(state.History,
		session.Turn{Role: "user", Content: userText},
		session.Turn{Role: "assistant", Content: answerText},
	)
	if len(state.History) > maxStoredTurns {
		state.History = append([]session.Turn(nil), state.History[len(state.History)-maxStoredTurns:]...)
	}
	state.UpdatedAt = e.now().UTC()
	if err := e.sessions.Put(ctx, state.Clone()); err != nil {
		e.log.Warn("session write failed", logging.Err(err))
	}
}

func (e *Engine) detectLang(message, hint string, history []session.Turn) string {
	defaultLang := e.defaultLang()
	if text.ScriptLanguage(message) != "und" {
		return e.b.Manifest.Lang(text.DetectLanguage(message, defaultLang))
	}
	if hint != "" && e.b.Manifest.HasLang(hint) {
		return hint
	}
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role != "user" {
			continue
		}
		if text.ScriptLanguage(history[i].Content) != "und" {
			return e.b.Manifest.Lang(text.DetectLanguage(history[i].Content, defaultLang))
		}
	}
	return defaultLang
}

func (e *Engine) defaultLang() string {
	if e.b.Manifest.DefaultLanguage != "" {
		return e.b.Manifest.DefaultLanguage
	}
	if len(e.b.Manifest.Languages) > 0 {
		return e.b.Manifest.Languages[0]
	}
	return "en"
}

var builtinUI = map[string]string{
	"handoff":           "I'll connect you with a human specialist.",
	"handoff_button":    "Talk to a human",
	"dont_know":         "I couldn't find an answer to that in the documentation.",
	"sources_header":    "Sources",
	"back":              "Back",
	"restart":           "Restart",
	"menu":              "Menu",
	"free_text_hint":    "Type your question at any step to ask freely.",
	"flow_resumed":      "Back to the guided flow.",
	"flow_cancelled":    "Guided flow closed.",
	"rate_limited":      "Too many messages. Please wait a moment.",
	"error":             "Something went wrong. Please try again.",
	"degraded":          "The assistant is temporarily unavailable. Here is the most relevant passage:",
	"no_answer_handoff": "I don't know the answer from the documentation. I can hand you to a human.",
}

func (e *Engine) UIString(lang, key string) string { return e.ui(lang, key) }

func rateKey(req Request) string {
	user := req.UserID
	if user == "" {
		user = "anonymous"
	}
	if req.Channel == "" {
		return user
	}
	return req.Channel + ":" + user
}

func (e *Engine) ui(lang, key string) string {
	if v := e.b.Manifest.UIString(lang, key); v != "" {
		return v
	}
	if v, ok := builtinUI[key]; ok {
		return v
	}
	return key
}

func toAnswerTurns(in []session.Turn) []answer.Turn {
	out := make([]answer.Turn, 0, len(in))
	for _, t := range in {
		out = append(out, answer.Turn{Role: t.Role, Content: t.Content})
	}
	return out
}

func exactKey(question, lang string, history []answer.Turn) string {
	h := sha256.New()
	n := 0
	for i := len(history) - 1; i >= 0 && n < 4; i-- {
		h.Write([]byte(history[i].Role))
		h.Write([]byte{0})
		h.Write([]byte(history[i].Content))
		h.Write([]byte{0})
		n++
	}
	sum := h.Sum(nil)
	return text.CacheKey(question) + "\x00" + lang + "\x00" + hex.EncodeToString(sum[:8])
}

func buildModel(mc bundle.ModelConfig, provider string, env map[string]string) llm.Client {
	if provider == "mock" {
		return &llm.Mock{}
	}
	baseURL := envValue(env, mc.BaseURLEnv)
	if provider == "auto" && baseURL == "" {
		return &llm.Mock{}
	}
	return llm.NewHTTP(baseURL, envValue(env, mc.APIKeyEnv), mc.Model, millis(mc.TimeoutMS), mc.MaxRetries)
}

func defaultFallback(b *bundle.Bundle, cfg *config.Config, primary llm.Client, env map[string]string) llm.Client {
	fb := b.Manifest.Models.Fallback
	if fb.Model == "" {
		return nil
	}
	if cfg.LLM.Provider == "mock" {
		return nil
	}
	primaryURL := envValue(env, b.Manifest.Models.Primary.BaseURLEnv)
	fallbackURL := envValue(env, fb.BaseURLEnv)
	if fb.Model == b.Manifest.Models.Primary.Model && fb.BaseURLEnv == b.Manifest.Models.Primary.BaseURLEnv {
		return nil
	}
	if cfg.LLM.Provider == "auto" && fallbackURL == "" {
		return nil
	}
	if primaryURL == fallbackURL && fb.Model == b.Manifest.Models.Primary.Model {
		return nil
	}
	return buildModel(fb, cfg.LLM.Provider, env)
}

func buildEmbedder(b *bundle.Bundle, cfg *config.Config, env map[string]string) embed.Embedder {
	vec := b.Manifest.Retrieval.Vector
	model := vec.Model
	if model == "" {
		model = "mock-hash-v1"
	}
	switch vec.Provider {
	case "openai_compatible":
		return &embed.HTTP{
			BaseURL:    envValue(env, cfg.Embeddings.BaseURLEnv),
			APIKey:     envValue(env, cfg.Embeddings.APIKeyEnv),
			Model:      model,
			Dim:        vec.Dim,
			Prefix:     vec.QueryPrefix,
			Timeout:    millis(cfg.Embeddings.TimeoutMS),
			MaxRetries: cfg.Embeddings.MaxRetries,
		}
	case "exec":
		return &embed.Exec{
			Command: cfg.Embeddings.Exec.Command,
			Timeout: millis(cfg.Embeddings.Exec.TimeoutMS),
			Dim:     vec.Dim,
			Prefix:  vec.QueryPrefix,
			Model:   model,
		}
	default:
		return &embed.Mock{Model: model, Dim: vec.Dim}
	}
}

func buildSessions(cfg *config.Config, env map[string]string) session.Store {
	ttl := secs(cfg.Sessions.TTLS)
	if strings.EqualFold(cfg.Sessions.Store, "redis") {
		return session.NewRedis(
			cfg.Sessions.Redis.Addr,
			envValue(env, cfg.Sessions.Redis.PasswordEnv),
			cfg.Sessions.Redis.Prefix,
			cfg.Sessions.Redis.DB,
			ttl,
			millis(cfg.Sessions.Redis.DialTimeoutMS),
			millis(cfg.Sessions.Redis.IOTimeoutMS),
		)
	}
	return session.NewMemory(ttl, cfg.Sessions.MaxEntries)
}

func envValue(env map[string]string, key string) string {
	if key == "" {
		return ""
	}
	if env != nil {
		return env[key]
	}
	return os.Getenv(key)
}

func millis(ms int) time.Duration {
	if ms <= 0 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}

func secs(s int) time.Duration {
	if s <= 0 {
		return 0
	}
	return time.Duration(s) * time.Second
}

func msSince(start time.Time) float64 {
	return float64(time.Since(start).Microseconds()) / 1000
}

func pushStack(stack []string, id string) []string {
	if id == "" {
		return stack
	}
	if len(stack) > 0 && stack[len(stack)-1] == id {
		return stack
	}
	stack = append(stack, id)
	if len(stack) > maxFlowSteps {
		stack = stack[len(stack)-maxFlowSteps:]
	}
	return stack
}

func localized(textMap map[string]string, lang, defaultLang string) string {
	if textMap == nil {
		return ""
	}
	if v := textMap[lang]; v != "" {
		return v
	}
	if v := textMap[defaultLang]; v != "" {
		return v
	}
	return textMap["en"]
}

func questionOptions(node *bundle.FlowNode, lang, defaultLang string) []Option {
	out := make([]Option, 0, len(node.Options))
	for i := range node.Options {
		opt := &node.Options[i]
		label := localized(opt.Label, lang, defaultLang)
		if label == "" {
			label = opt.ID
		}
		out = append(out, Option{Index: i + 1, ID: opt.ID, Label: label})
	}
	return out
}

// IsFlowError reports a context cancellation as a caller error rather than a
// provider outage. Adapters use it to avoid sending an error message when the
// client hung up.
func IsFlowError(err error) bool {
	return err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}
