// Package retrieve implements hybrid BM25 + vector retrieval with RRF or
// weighted fusion, an optional lightweight reranker, and confidence.
package retrieve

import (
	"math"
	"sort"

	"chatbot.local/bot/internal/bundle"
)

// Scored is one ranked candidate from a single retrieval leg.
type Scored struct {
	Chunk int
	Score float64
}

// BM25Search scores chunks for the given query tokens and returns at most limit
// results sorted by descending score (ties by chunk index).
func BM25Search(b *bundle.Bundle, tokens []string, limit int) []Scored {
	if limit <= 0 || len(tokens) == 0 || b.NumChunks() == 0 {
		return nil
	}
	cfg := b.Manifest.Retrieval.BM25
	k1 := cfg.K1
	if k1 <= 0 {
		k1 = 1.2
	}
	bb := cfg.B
	if bb < 0 || bb > 1 {
		bb = 0.75
	}
	avgdl := cfg.AvgDL
	if avgdl <= 0 {
		avgdl = 1
	}
	n := float64(b.NumChunks())

	scores := make(map[int]float64, 64)
	seen := make(map[string]struct{}, len(tokens))
	for _, token := range tokens {
		if token == "" {
			continue
		}
		if _, dup := seen[token]; dup {
			continue
		}
		seen[token] = struct{}{}
		postOff, df, ok := b.BM25Lookup([]byte(token))
		if !ok || df == 0 {
			continue
		}
		idf := math.Log(1 + (n-float64(df)+0.5)/(float64(df)+0.5))
		for j := 0; j < df; j++ {
			docID, tf := b.BM25Posting(postOff + j)
			chunk := int(docID)
			dl := float64(b.BM25DocLen(chunk))
			tfF := float64(tf)
			denom := tfF + k1*(1-bb+bb*dl/avgdl)
			if denom <= 0 {
				continue
			}
			scores[chunk] += idf * (tfF * (k1 + 1)) / denom
		}
	}
	if len(scores) == 0 {
		return nil
	}
	out := make([]Scored, 0, len(scores))
	for chunk, score := range scores {
		out = append(out, Scored{Chunk: chunk, Score: score})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score == out[j].Score {
			return out[i].Chunk < out[j].Chunk
		}
		return out[i].Score > out[j].Score
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Dot returns the dot product of a normalized query and a stored row.
//
// Four independent accumulators keep the loop from serialising on a single
// dependency chain; at 10k chunks x 384 dims this is the retrieval hot path.
func Dot(q, row []float32) float64 {
	var s0, s1, s2, s3 float64
	i := 0
	for ; i+4 <= len(q); i += 4 {
		s0 += float64(q[i]) * float64(row[i])
		s1 += float64(q[i+1]) * float64(row[i+1])
		s2 += float64(q[i+2]) * float64(row[i+2])
		s3 += float64(q[i+3]) * float64(row[i+3])
	}
	sum := (s0 + s1) + (s2 + s3)
	for ; i < len(q); i++ {
		sum += float64(q[i]) * float64(row[i])
	}
	return sum
}

// VectorSearch returns the top-limit chunks by cosine similarity (vectors are
// unit-normalized at build time).
func VectorSearch(b *bundle.Bundle, query []float32, limit int) []Scored {
	dim := b.EmbeddingDim()
	if limit <= 0 || len(query) != dim || b.NumChunks() == 0 {
		return nil
	}
	h := make([]Scored, 0, limit)
	for chunk := 0; chunk < b.NumChunks(); chunk++ {
		score := Dot(query, b.Embedding(chunk))
		if len(h) < limit {
			h = append(h, Scored{Chunk: chunk, Score: score})
			siftUpMin(h, len(h)-1)
			continue
		}
		cand := Scored{Chunk: chunk, Score: score}
		if !better(cand, h[0]) {
			continue
		}
		h[0] = cand
		siftDownMin(h, 0)
	}
	sort.Slice(h, func(i, j int) bool { return better(h[i], h[j]) })
	return h
}

func better(a, b Scored) bool {
	if a.Score == b.Score {
		return a.Chunk < b.Chunk
	}
	return a.Score > b.Score
}

// less reports whether a is worse than b (min-heap order).
func less(a, b Scored) bool { return better(b, a) }

func siftUpMin(h []Scored, i int) {
	for i > 0 {
		parent := (i - 1) / 2
		if !less(h[i], h[parent]) {
			return
		}
		h[i], h[parent] = h[parent], h[i]
		i = parent
	}
}

func siftDownMin(h []Scored, i int) {
	for {
		left := 2*i + 1
		if left >= len(h) {
			return
		}
		smallest := left
		if right := left + 1; right < len(h) && less(h[right], h[left]) {
			smallest = right
		}
		if !less(h[smallest], h[i]) {
			return
		}
		h[i], h[smallest] = h[smallest], h[i]
		i = smallest
	}
}
