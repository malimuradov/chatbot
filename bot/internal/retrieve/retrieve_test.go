package retrieve_test

import (
	"encoding/json"
	"math"
	"os"
	"testing"

	"chatbot.local/bot/internal/bundle"
	"chatbot.local/bot/internal/embed"
	"chatbot.local/bot/internal/retrieve"
	"chatbot.local/bot/internal/testutil"
	"chatbot.local/bot/internal/text"
)

type fixtureExpectation struct {
	Queries []struct {
		Text        string   `json:"text"`
		Lang        string   `json:"lang"`
		ExpectedIDs []string `json:"expected_ids"`
	} `json:"queries"`
	EmbeddingChecks []struct {
		Text   string    `json:"text"`
		Vector []float32 `json:"vector"`
	} `json:"embedding_checks"`
}

func loadFixture(t *testing.T) (*bundle.Bundle, fixtureExpectation) {
	t.Helper()
	raw, err := os.ReadFile(testutil.Expectation(t))
	if err != nil {
		t.Fatalf("read expectation: %v", err)
	}
	var exp fixtureExpectation
	if err := json.Unmarshal(raw, &exp); err != nil {
		t.Fatalf("parse expectation: %v", err)
	}
	if len(exp.Queries) == 0 {
		t.Fatal("fixture has no queries")
	}
	b, err := bundle.Load(testutil.Fixture(t))
	if err != nil {
		t.Fatalf("load bundle: %v", err)
	}
	return b, exp
}

func TestMockEmbeddingParity(t *testing.T) {
	_, exp := loadFixture(t)
	if len(exp.EmbeddingChecks) == 0 {
		t.Fatal("fixture has no embedding checks")
	}
	for _, check := range exp.EmbeddingChecks {
		got := embed.MockEmbed(check.Text, len(check.Vector))
		if len(got) != len(check.Vector) {
			t.Fatalf("%q dim = %d, want %d", check.Text, len(got), len(check.Vector))
		}
		var maxDiff float64
		for i := range got {
			maxDiff = math.Max(maxDiff, math.Abs(float64(got[i]-check.Vector[i])))
		}
		if maxDiff > 2e-6 {
			t.Errorf("%q: max embedding diff %g exceeds 2e-6", check.Text, maxDiff)
		}
	}
}

func TestHybridRetrievalHitAtOne(t *testing.T) {
	b, exp := loadFixture(t)
	r := retrieve.New(b)

	for _, q := range exp.Queries {
		tokens := text.Tokenize(q.Text)
		if len(tokens) == 0 {
			t.Fatalf("%q produced no tokens", q.Text)
		}
		vec := embed.MockEmbed(q.Text, b.EmbeddingDim())
		res := r.Search(tokens, vec)
		if len(res.Hits) == 0 {
			t.Fatalf("%q: no hits", q.Text)
		}
		rank := -1
		for i, h := range res.Hits {
			if b.Manifest.Chunks[h.Chunk].ID == q.ExpectedIDs[0] {
				rank = i
				break
			}
		}
		if rank != 0 {
			var got []string
			for _, h := range res.Hits {
				got = append(got, b.Manifest.Chunks[h.Chunk].ID)
			}
			t.Fatalf("%q: expected %q at rank 0, got %v (rank %d)", q.Text, q.ExpectedIDs[0], got, rank)
		}
		if res.LowConfidence {
			t.Errorf("%q: unexpectedly low confidence %g", q.Text, res.Confidence)
		}
		t.Logf("%q -> %s (confidence %.3f, terms %d, bm25 %.3f, vector %.3f)",
			q.Text, q.ExpectedIDs[0], res.Confidence, res.Terms, res.Hits[0].BM25, res.Hits[0].Vector)
	}
}

func TestBM25OnlyStillFindsAnswers(t *testing.T) {
	b, exp := loadFixture(t)
	for _, q := range exp.Queries {
		hits := retrieve.BM25Search(b, text.Tokenize(q.Text), 5)
		if len(hits) == 0 {
			t.Fatalf("%q: BM25 returned nothing", q.Text)
		}
		found := false
		for _, h := range hits {
			if b.Manifest.Chunks[h.Chunk].ID == q.ExpectedIDs[0] {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%q: BM25 top-5 missed %q", q.Text, q.ExpectedIDs[0])
		}
	}
}

func TestCrossLingualVectorRetrieval(t *testing.T) {
	b, _ := loadFixture(t)
	// The mock embedder is lexical, so cross-lingual recall comes from shared
	// product names and error codes. These queries must still reach the right
	// document family even when the language differs.
	cases := []struct {
		query string
		docID string
	}{
		{"VPN error 789 Windows", "vpn-ru"},
		{"Aurora VPN ошибка 789 Windows", "vpn-ru"},
		{"refund 14 days billing", "billing-ru"},
	}
	for _, c := range cases {
		vec := embed.MockEmbed(c.query, b.EmbeddingDim())
		hits := retrieve.VectorSearch(b, vec, 10)
		if len(hits) == 0 {
			t.Fatalf("%q: no vector hits", c.query)
		}
		found := false
		for _, h := range hits {
			if b.Manifest.Chunks[h.Chunk].DocID == c.docID {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%q: vector top-10 did not include doc %q", c.query, c.docID)
		}
	}
}

func TestUnknownQueryIsLowConfidence(t *testing.T) {
	b, _ := loadFixture(t)
	r := retrieve.New(b)
	// A query about something absent from the fixture should not produce a
	// confident answer.
	q := "quantum chromodynamics lattice gauge"
	res := r.Search(text.Tokenize(q), embed.MockEmbed(q, b.EmbeddingDim()))
	if len(res.Hits) > 0 && res.Confidence > 0.5 {
		t.Errorf("unexpected confidence %g for out-of-domain query", res.Confidence)
	}
	t.Logf("out-of-domain confidence %g, threshold %g, hits %d",
		res.Confidence, b.Manifest.Retrieval.ConfidenceThreshold, len(res.Hits))
}

func TestRRFvsWeightedFusion(t *testing.T) {
	b, exp := loadFixture(t)
	q := exp.Queries[0]
	for _, strategy := range []string{"rrf", "weighted"} {
		b.Manifest.Retrieval.Fusion.Strategy = strategy
		r := retrieve.New(b)
		res := r.Search(text.Tokenize(q.Text), embed.MockEmbed(q.Text, b.EmbeddingDim()))
		if len(res.Hits) == 0 {
			t.Fatalf("%s: no hits", strategy)
		}
		found := false
		for _, h := range res.Hits {
			if b.Manifest.Chunks[h.Chunk].ID == q.ExpectedIDs[0] {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s: expected chunk missing from top-%d", strategy, len(res.Hits))
		}
	}
}

func BenchmarkHybridSearch(b *testing.B) {
	raw, err := os.ReadFile(testutil.Expectation(b))
	if err != nil {
		b.Fatalf("read expectation: %v", err)
	}
	var exp fixtureExpectation
	if err := json.Unmarshal(raw, &exp); err != nil {
		b.Fatalf("parse expectation: %v", err)
	}
	bun, err := bundle.Load(testutil.Fixture(b))
	if err != nil {
		b.Fatalf("load: %v", err)
	}
	q := exp.Queries[0]
	tokens := text.Tokenize(q.Text)
	vec := embed.MockEmbed(q.Text, bun.EmbeddingDim())
	r := retrieve.New(bun)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = r.Search(tokens, vec)
	}
}

func BenchmarkEmbedQuery(b *testing.B) {
	const q = "Windows error 789 L2TP tunnel"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = embed.MockEmbed(q, 384)
	}
}
