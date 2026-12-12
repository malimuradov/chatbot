// Package embed provides query embedding: deterministic mock, OpenAI-compatible
// HTTP, and an exec plugin.
package embed

import (
	"math"

	"chatbot.local/bot/internal/text"
)

const (
	fnvOffset   uint64 = 0xCBF29CE484222325
	fnvPrime    uint64 = 0x100000001B3
	ngramWeight        = 0.35
)

// FNV1a64 is the 64-bit FNV-1a hash used by the mock embedder.
func FNV1a64(data []byte) uint64 {
	h := fnvOffset
	for _, b := range data {
		h ^= uint64(b)
		h *= fnvPrime
	}
	return h
}

// MockEmbed mirrors studio/providers/mock.py: signed feature hashing of tokens
// plus character 4-grams, L2-normalised. Deterministic and lexical by design.
func MockEmbed(s string, dim int) []float32 {
	if dim <= 0 {
		return nil
	}
	vec := make([]float64, dim)
	for _, token := range text.Tokenize(s) {
		h := FNV1a64([]byte(token))
		if h>>63 == 1 {
			vec[h%uint64(dim)] -= 1
		} else {
			vec[h%uint64(dim)] += 1
		}
		runes := []rune(token)
		if len(runes) >= 4 {
			for i := 0; i+4 <= len(runes); i++ {
				gram := []byte(string(runes[i : i+4]))
				h2 := FNV1a64(gram)
				sign := 1.0
				if h2>>63 == 1 {
					sign = -1.0
				}
				vec[h2%uint64(dim)] += sign * ngramWeight
			}
		}
	}
	var sum float64
	for _, v := range vec {
		sum += v * v
	}
	norm := math.Sqrt(sum)
	out := make([]float32, dim)
	if norm > 0 {
		inv := 1 / norm
		for i, v := range vec {
			out[i] = float32(v * inv)
		}
	}
	return out
}
