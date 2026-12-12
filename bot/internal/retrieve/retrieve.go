package retrieve

import (
	"math"
	"sort"

	"chatbot.local/bot/internal/bundle"
	"chatbot.local/bot/internal/text"
)

// Hit is one fused retrieval result.
type Hit struct {
	Chunk     int
	Fused     float64
	Vector    float64
	BM25      float64
	Relevance float64
}

// Result is the outcome of a hybrid search.
type Result struct {
	Hits          []Hit
	Confidence    float64
	LowConfidence bool
	Terms         int
}

// Retriever binds a bundle to its retrieval configuration.
type Retriever struct {
	b    *bundle.Bundle
	cfg  bundle.RetrievalConfig
	topK int
	cand int
}

// New builds a Retriever with sane defaults for missing config values.
func New(b *bundle.Bundle) *Retriever {
	cfg := b.Manifest.Retrieval
	if cfg.TopK <= 0 {
		cfg.TopK = 6
	}
	if cfg.CandidateK < cfg.TopK {
		cfg.CandidateK = maxInt(cfg.TopK, 40)
	}
	if cfg.Fusion.Strategy == "" {
		cfg.Fusion.Strategy = "rrf"
	}
	if cfg.Fusion.RRFK <= 0 {
		cfg.Fusion.RRFK = 60
	}
	if len(cfg.Fusion.Weights) != 2 {
		cfg.Fusion.Weights = []float64{0.55, 0.45}
	}
	if cfg.Reranker.Weight <= 0 || cfg.Reranker.Weight > 1 {
		cfg.Reranker.Weight = 0.35
	}
	if cfg.ConfidenceThreshold <= 0 {
		cfg.ConfidenceThreshold = 0.2
	}
	return &Retriever{b: b, cfg: cfg, topK: cfg.TopK, cand: cfg.CandidateK}
}

// Search performs the hybrid retrieval. tokens are the normalized query terms
// (already stemmed); queryVec may be nil when embeddings are unavailable, in
// which case only BM25 runs.
func (r *Retriever) Search(tokens []string, queryVec []float32) Result {
	terms := distinct(tokens)
	bm := BM25Search(r.b, tokens, r.cand)
	vec := VectorSearch(r.b, queryVec, r.cand)

	weights := r.cfg.Fusion.Weights
	if weights[0]+weights[1] <= 0 {
		weights = []float64{0.55, 0.45}
	}
	fused := make(map[int]*Hit, len(bm)+len(vec))
	add := func(chunk int) *Hit {
		h, ok := fused[chunk]
		if !ok {
			h = &Hit{Chunk: chunk}
			fused[chunk] = h
		}
		return h
	}
	maxBM := 0.0
	if len(bm) > 0 {
		maxBM = bm[0].Score
	}
	switch r.cfg.Fusion.Strategy {
	case "weighted":
		for _, s := range bm {
			h := add(s.Chunk)
			h.BM25 = s.Score
			norm := 0.0
			if maxBM > 0 {
				norm = s.Score / maxBM
			}
			h.Fused += weights[0] * norm
			h.Relevance = maxFloat(h.Relevance, bm25Confidence(s.Score, len(terms)))
		}
		for _, s := range vec {
			h := add(s.Chunk)
			h.Vector = s.Score
			sim := clamp01(s.Score)
			h.Fused += weights[1] * sim
			h.Relevance = maxFloat(h.Relevance, sim)
		}
	default: // rrf
		k := float64(r.cfg.Fusion.RRFK)
		for rank, s := range bm {
			h := add(s.Chunk)
			h.BM25 = s.Score
			h.Fused += weights[0] / (k + float64(rank) + 1)
			h.Relevance = maxFloat(h.Relevance, bm25Confidence(s.Score, len(terms)))
		}
		for rank, s := range vec {
			h := add(s.Chunk)
			h.Vector = s.Score
			h.Fused += weights[1] / (k + float64(rank) + 1)
			h.Relevance = maxFloat(h.Relevance, clamp01(s.Score))
		}
	}

	hits := make([]Hit, 0, len(fused))
	for _, h := range fused {
		if h.Relevance < r.cfg.MinScore {
			continue
		}
		hits = append(hits, *h)
	}
	if len(hits) == 0 {
		return Result{Terms: len(terms)}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Fused == hits[j].Fused {
			return hits[i].Chunk < hits[j].Chunk
		}
		return hits[i].Fused > hits[j].Fused
	})

	confidence := 0.0
	for i := range hits {
		confidence = maxFloat(confidence, hits[i].Relevance)
	}
	confidence = clamp01(confidence)

	if r.cfg.Reranker.Enabled && len(terms) > 0 {
		rerank(r.b, hits, terms, r.cfg.Reranker.Weight)
	}

	if len(hits) > r.topK {
		hits = hits[:r.topK]
	}
	return Result{
		Hits:          hits,
		Confidence:    confidence,
		LowConfidence: confidence < r.cfg.ConfidenceThreshold,
		Terms:         len(terms),
	}
}

// rerank blends normalized fused score with query-term coverage of the chunk.
func rerank(b *bundle.Bundle, hits []Hit, terms []string, weight float64) {
	if len(hits) == 0 {
		return
	}
	maxFused := 0.0
	for _, h := range hits {
		maxFused = maxFloat(maxFused, h.Fused)
	}
	querySet := make(map[string]struct{}, len(terms))
	for _, t := range terms {
		querySet[t] = struct{}{}
	}
	for i := range hits {
		chunk := b.Manifest.Chunks[hits[i].Chunk]
		chunkTokens := text.Tokenize(b.ChunkText(&chunk))
		matched := 0
		seen := make(map[string]struct{}, len(chunkTokens))
		for _, t := range chunkTokens {
			if _, dup := seen[t]; dup {
				continue
			}
			seen[t] = struct{}{}
			if _, ok := querySet[t]; ok {
				matched++
			}
		}
		coverage := float64(matched) / float64(len(querySet))
		base := 0.0
		if maxFused > 0 {
			base = hits[i].Fused / maxFused
		}
		hits[i].Fused = (1-weight)*base + weight*coverage
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Fused == hits[j].Fused {
			return hits[i].Chunk < hits[j].Chunk
		}
		return hits[i].Fused > hits[j].Fused
	})
}

// bm25Confidence maps an absolute BM25 score to [0,1) using the number of query
// terms. Calibrated against the sample KB; documented in docs/bench.md.
func bm25Confidence(score float64, terms int) float64 {
	if terms <= 0 || score <= 0 {
		return 0
	}
	perTerm := score / float64(terms)
	return perTerm / (perTerm + 4)
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	if math.IsNaN(v) {
		return 0
	}
	return v
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func distinct(tokens []string) []string {
	if len(tokens) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(tokens))
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
