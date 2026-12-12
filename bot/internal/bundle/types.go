// Package bundle reads REAB schema-1 bundles. Normative spec:
// docs/bundle-spec.md.
package bundle

// BuildInfo identifies a bundle build.
type BuildInfo struct {
	Version       string         `json:"version"`
	BuildID       string         `json:"build_id"`
	CreatedAt     string         `json:"created_at"`
	StudioVersion string         `json:"studio_version"`
	SourceDigest  string         `json:"source_digest"`
	Generator     string         `json:"generator"`
	Labels        map[string]any `json:"labels"`
}

// Doc is one ingested source document.
type Doc struct {
	ID          string            `json:"id"`
	Title       string            `json:"title"`
	Source      string            `json:"source"`
	Lang        string            `json:"lang"`
	ContentHash string            `json:"content_hash"`
	Metadata    map[string]string `json:"metadata"`
}

// TextSpan addresses the texts section (byte offsets).
type TextSpan struct {
	Off int `json:"off"`
	Len int `json:"len"`
}

// Chunk is a retrievable passage. Index i in Chunks is the embedding row and
// the BM25 document id.
type Chunk struct {
	ID      string   `json:"id"`
	DocID   string   `json:"doc_id"`
	Section string   `json:"section"`
	Lang    string   `json:"lang"`
	Ordinal int      `json:"ordinal"`
	Text    TextSpan `json:"text"`
	Tokens  int      `json:"tokens"`
	Labels  []string `json:"labels,omitempty"`
}

// BM25Sections names the binary sections.
type BM25Sections struct {
	Terms    string `json:"terms"`
	Dict     string `json:"dict"`
	Postings string `json:"postings"`
	DocLen   string `json:"doc_len"`
}

// BM25Config carries index statistics and parameters.
type BM25Config struct {
	K1            float64      `json:"k1"`
	B             float64      `json:"b"`
	AvgDL         float64      `json:"avgdl"`
	DocCount      int          `json:"doc_count"`
	DictCount     int          `json:"dict_count"`
	PostingsCount int          `json:"postings_count"`
	Sections      BM25Sections `json:"sections"`
}

// VectorConfig describes the embeddings section.
type VectorConfig struct {
	Section       string `json:"section"`
	Dtype         string `json:"dtype"`
	Dim           int    `json:"dim"`
	Count         int    `json:"count"`
	Metric        string `json:"metric"`
	Normalized    bool   `json:"normalized"`
	Model         string `json:"model"`
	Provider      string `json:"provider"`
	QueryPrefix   string `json:"query_prefix"`
	PassagePrefix string `json:"passage_prefix"`
}

// FusionConfig selects RRF or weighted score fusion.
type FusionConfig struct {
	Strategy string    `json:"strategy"`
	RRFK     int       `json:"rrf_k"`
	Weights  []float64 `json:"weights"`
}

// RerankerConfig toggles the lightweight lexical reranker.
type RerankerConfig struct {
	Enabled bool    `json:"enabled"`
	Weight  float64 `json:"weight"`
}

// CrossLingualConfig toggles the translated BM25 leg.
type CrossLingualConfig struct {
	TranslateQueryForBM25 bool `json:"translate_query_for_bm25"`
}

// RetrievalConfig is the retrieval parameter block.
type RetrievalConfig struct {
	TopK                int                `json:"top_k"`
	CandidateK          int                `json:"candidate_k"`
	MinScore            float64            `json:"min_score"`
	ConfidenceThreshold float64            `json:"confidence_threshold"`
	Fusion              FusionConfig       `json:"fusion"`
	Reranker            RerankerConfig     `json:"reranker"`
	CrossLingual        CrossLingualConfig `json:"cross_lingual"`
	BM25                BM25Config         `json:"bm25"`
	Vector              VectorConfig       `json:"vector"`
}

// AnswerConfig is the grounded-answer parameter block.
type AnswerConfig struct {
	Temperature       float64             `json:"temperature"`
	MaxTokens         int                 `json:"max_tokens"`
	MaxContextChunks  int                 `json:"max_context_chunks"`
	ContextCharBudget int                 `json:"context_char_budget"`
	HistoryTurns      int                 `json:"history_turns"`
	CitationStyle     string              `json:"citation_style"`
	PromptVersion     string              `json:"prompt_version"`
	SystemPrompts     map[string]string   `json:"system_prompts"`
	RefusalMarkers    map[string][]string `json:"refusal_markers"`
}

// ModelConfig names an OpenAI-compatible chat model. Credentials are env-only.
type ModelConfig struct {
	Model      string `json:"model"`
	BaseURLEnv string `json:"base_url_env"`
	APIKeyEnv  string `json:"api_key_env"`
	TimeoutMS  int    `json:"timeout_ms"`
	MaxRetries int    `json:"max_retries"`
}

// Pricing is expressed in USD per one million tokens.
type Pricing struct {
	InputPer1MUSD  float64 `json:"input_per_1m_usd"`
	OutputPer1MUSD float64 `json:"output_per_1m_usd"`
}

// ModelsConfig routes primary/fallback and carries pricing.
type ModelsConfig struct {
	Primary     ModelConfig  `json:"primary"`
	Fallback    ModelConfig  `json:"fallback"`
	Translation *ModelConfig `json:"translation"`
	Pricing     Pricing      `json:"pricing"`
}

// ExactCacheConfig controls the exact-match cache.
type ExactCacheConfig struct {
	Enabled    bool `json:"enabled"`
	TTLS       int  `json:"ttl_s"`
	MaxEntries int  `json:"max_entries"`
}

// SemanticCacheConfig controls the embedding-similarity cache.
type SemanticCacheConfig struct {
	Enabled    bool    `json:"enabled"`
	Threshold  float64 `json:"threshold"`
	TTLS       int     `json:"ttl_s"`
	MaxEntries int     `json:"max_entries"`
}

// CacheConfig groups cache settings.
type CacheConfig struct {
	Exact    ExactCacheConfig    `json:"exact"`
	Semantic SemanticCacheConfig `json:"semantic"`
}

// FlowRoutingConfig controls intent routing into flows.
type FlowRoutingConfig struct {
	Enabled     bool    `json:"enabled"`
	Strategy    string  `json:"strategy"`
	Threshold   float64 `json:"threshold"`
	LLMFallback bool    `json:"llm_fallback"`
}

// FlowTrigger holds localized routing signals.
type FlowTrigger struct {
	Keywords       map[string][]string `json:"keywords"`
	Phrases        map[string][]string `json:"phrases"`
	EmbeddingQuery map[string]string   `json:"embedding_query"`
}

// FlowOption is one answer button.
type FlowOption struct {
	ID    string            `json:"id"`
	Label map[string]string `json:"label"`
	Next  string            `json:"next"`
}

// FlowNode is one decision-graph node.
type FlowNode struct {
	ID        string            `json:"id"`
	Type      string            `json:"type"`
	Text      map[string]string `json:"text"`
	Next      string            `json:"next"`
	Options   []FlowOption      `json:"options"`
	FreeText  string            `json:"free_text"`
	AllowBack bool              `json:"allow_back"`
	Query     map[string]string `json:"query"`
	Sources   []string          `json:"sources"`
	Reason    string            `json:"reason"`
}

// Flow is a compiled troubleshooting flow.
type Flow struct {
	ID          string            `json:"id"`
	Version     int               `json:"version"`
	Title       map[string]string `json:"title"`
	Description map[string]string `json:"description"`
	Start       string            `json:"start"`
	Triggers    FlowTrigger       `json:"triggers"`
	Nodes       []FlowNode        `json:"nodes"`
}

// SectionInfo describes a bundle section.
type SectionInfo struct {
	Name     string `json:"name"`
	Encoding string `json:"encoding"`
	Offset   int64  `json:"offset"`
	Length   int64  `json:"length"`
	SHA256   string `json:"sha256"`
}

// Manifest is the JSON header of a bundle.
type Manifest struct {
	SchemaVersion   int                          `json:"schema_version"`
	Format          string                       `json:"format"`
	Bundle          BuildInfo                    `json:"bundle"`
	Languages       []string                     `json:"languages"`
	DefaultLanguage string                       `json:"default_language"`
	Docs            []Doc                        `json:"docs"`
	Chunks          []Chunk                      `json:"chunks"`
	Retrieval       RetrievalConfig              `json:"retrieval"`
	Answer          AnswerConfig                 `json:"answer"`
	Models          ModelsConfig                 `json:"models"`
	Cache           CacheConfig                  `json:"cache"`
	FlowRouting     FlowRoutingConfig            `json:"flow_routing"`
	UI              map[string]map[string]string `json:"ui"`
	Flows           []Flow                       `json:"flows"`
	Sections        []SectionInfo                `json:"sections"`
}

// Prompt returns the system prompt for lang with default-language and English
// fallbacks.
func (m *Manifest) Prompt(lang string) string {
	if p, ok := m.Answer.SystemPrompts[lang]; ok && p != "" {
		return p
	}
	if p, ok := m.Answer.SystemPrompts[m.DefaultLanguage]; ok && p != "" {
		return p
	}
	return m.Answer.SystemPrompts["en"]
}

// UIString resolves a localized UI string with default-language fallback.
func (m *Manifest) UIString(lang, key string) string {
	if lang == "" {
		lang = m.DefaultLanguage
	}
	if strings, ok := m.UI[lang]; ok {
		if v, ok := strings[key]; ok && v != "" {
			return v
		}
	}
	if strings, ok := m.UI[m.DefaultLanguage]; ok {
		if v, ok := strings[key]; ok && v != "" {
			return v
		}
	}
	if strings, ok := m.UI["en"]; ok {
		return strings[key]
	}
	return ""
}

// Lang returns lang when it is a bundle language, else the default language.
func (m *Manifest) Lang(lang string) string {
	for _, l := range m.Languages {
		if l == lang {
			return lang
		}
	}
	if m.DefaultLanguage != "" {
		return m.DefaultLanguage
	}
	return "en"
}

// HasLang reports whether lang is declared by the bundle.
func (m *Manifest) HasLang(lang string) bool {
	for _, l := range m.Languages {
		if l == lang {
			return true
		}
	}
	return false
}
