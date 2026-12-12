package bundle_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"testing"

	"chatbot.local/bot/internal/bundle"
	"chatbot.local/bot/internal/testutil"
)

type expectation struct {
	BundleVersion  string `json:"bundle_version"`
	BuildID        string `json:"build_id"`
	SchemaVersion  int    `json:"schema_version"`
	Dim            int    `json:"dim"`
	EmbeddingModel string `json:"embedding_model"`
	Languages      []string
	Size           int    `json:"size"`
	SHA256         string `json:"sha256"`
	Docs           []struct {
		ID     string `json:"id"`
		Title  string `json:"title"`
		Lang   string `json:"lang"`
		Source string `json:"source"`
	} `json:"docs"`
	Chunks []struct {
		ID        string    `json:"id"`
		DocID     string    `json:"doc_id"`
		DocTitle  string    `json:"doc_title"`
		Section   string    `json:"section"`
		Lang      string    `json:"lang"`
		Text      string    `json:"text"`
		Tokens    int       `json:"tokens"`
		Embedding []float32 `json:"embedding"`
	} `json:"chunks"`
	EmbeddingChecks []struct {
		Text   string    `json:"text"`
		Vector []float32 `json:"vector"`
	} `json:"embedding_checks"`
	Flow struct {
		ID    string   `json:"id"`
		Start string   `json:"start"`
		Nodes []string `json:"nodes"`
	} `json:"flow"`
	UI map[string]map[string]string `json:"ui"`
}

func loadExpectation(t *testing.T) expectation {
	t.Helper()
	raw, err := os.ReadFile(testutil.Expectation(t))
	if err != nil {
		t.Fatalf("read expectation: %v", err)
	}
	var exp expectation
	if err := json.Unmarshal(raw, &exp); err != nil {
		t.Fatalf("parse expectation: %v", err)
	}
	return exp
}

func loadFixture(t *testing.T) (*bundle.Bundle, expectation) {
	t.Helper()
	exp := loadExpectation(t)
	b, err := bundle.Load(testutil.Fixture(t))
	if err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	return b, exp
}

func TestFixtureRoundTrip(t *testing.T) {
	b, exp := loadFixture(t)
	m := b.Manifest

	if got := b.Path; got != testutil.Fixture(t) {
		t.Errorf("path = %q", got)
	}
	if m.SchemaVersion != exp.SchemaVersion || m.SchemaVersion != 1 {
		t.Errorf("schema = %d, want 1", m.SchemaVersion)
	}
	if m.Bundle.Version != exp.BundleVersion {
		t.Errorf("bundle version = %q, want %q", m.Bundle.Version, exp.BundleVersion)
	}
	if m.Bundle.BuildID != exp.BuildID {
		t.Errorf("build id = %q, want %q", m.Bundle.BuildID, exp.BuildID)
	}
	if m.Retrieval.Vector.Model != exp.EmbeddingModel {
		t.Errorf("embedding model = %q, want %q", m.Retrieval.Vector.Model, exp.EmbeddingModel)
	}
	if m.Retrieval.Vector.Dim != exp.Dim || b.EmbeddingDim() != exp.Dim {
		t.Errorf("dim = %d/%d, want %d", m.Retrieval.Vector.Dim, b.EmbeddingDim(), exp.Dim)
	}
	if len(m.Languages) != len(exp.Languages) {
		t.Fatalf("languages = %v, want %v", m.Languages, exp.Languages)
	}
	for i := range exp.Languages {
		if m.Languages[i] != exp.Languages[i] {
			t.Errorf("language[%d] = %q, want %q", i, m.Languages[i], exp.Languages[i])
		}
	}

	if b.NumChunks() != len(exp.Chunks) {
		t.Fatalf("chunks = %d, want %d", b.NumChunks(), len(exp.Chunks))
	}
	if len(m.Docs) != len(exp.Docs) {
		t.Fatalf("docs = %d, want %d", len(m.Docs), len(exp.Docs))
	}
	for i, want := range exp.Docs {
		got := m.Docs[i]
		if got.ID != want.ID || got.Title != want.Title || got.Lang != want.Lang || got.Source != want.Source {
			t.Errorf("doc[%d] = %+v, want %+v", i, got, want)
		}
	}

	for i, want := range exp.Chunks {
		got := m.Chunks[i]
		if got.ID != want.ID || got.DocID != want.DocID || got.Section != want.Section || got.Lang != want.Lang {
			t.Errorf("chunk[%d] meta = %+v, want %+v", i, got, want)
		}
		if b.DocTitle(got.DocID) != want.DocTitle {
			t.Errorf("chunk[%d] doc title = %q, want %q", i, b.DocTitle(got.DocID), want.DocTitle)
		}
		if text := b.ChunkText(&got); text != want.Text {
			t.Errorf("chunk[%d] text = %q, want %q", i, text, want.Text)
		}
		if got.Tokens != want.Tokens {
			t.Errorf("chunk[%d] tokens = %d, want %d", i, got.Tokens, want.Tokens)
		}
		vec := b.Embedding(i)
		if len(vec) != len(want.Embedding) {
			t.Fatalf("chunk[%d] embedding len = %d, want %d", i, len(vec), len(want.Embedding))
		}
		for j, w := range want.Embedding {
			if diff := math.Abs(float64(vec[j] - w)); diff > 2e-6 {
				t.Errorf("chunk[%d] embedding[%d] = %v, want %v (diff %g)", i, j, vec[j], w, diff)
				break
			}
		}
	}

	f := b.Flow(exp.Flow.ID)
	if f == nil {
		t.Fatalf("flow %q missing", exp.Flow.ID)
	}
	if f.Start != exp.Flow.Start {
		t.Errorf("flow start = %q, want %q", f.Start, exp.Flow.Start)
	}
	if len(f.Nodes) != len(exp.Flow.Nodes) {
		t.Fatalf("flow nodes = %d, want %d", len(f.Nodes), len(exp.Flow.Nodes))
	}
	for i, want := range exp.Flow.Nodes {
		if f.Nodes[i].ID != want {
			t.Errorf("flow node[%d] = %q, want %q", i, f.Nodes[i].ID, want)
		}
	}
	for lang, want := range exp.UI {
		if got := m.UIString(lang, "dont_know"); got != want["dont_know"] {
			t.Errorf("UIString(%q, dont_know) = %q, want %q", lang, got, want["dont_know"])
		}
	}
	if got, want := m.UIString("de", "dont_know"), exp.UI["en"]["dont_know"]; got != want {
		t.Errorf("UIString(de) = %q, want English fallback %q", got, want)
	}
}

func TestFixtureDigests(t *testing.T) {
	b, exp := loadFixture(t)
	raw, err := os.ReadFile(b.Path)
	if err != nil {
		t.Fatalf("read raw: %v", err)
	}
	if len(raw) != exp.Size {
		t.Errorf("size = %d, want %d", len(raw), exp.Size)
	}
	if got := sha256.Sum256(raw); hex.EncodeToString(got[:]) != exp.SHA256 {
		t.Errorf("sha256 mismatch: bundle bytes differ from the Python writer")
	}
	if err := b.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if err := b.ValidateDeep(); err != nil {
		t.Fatalf("ValidateDeep: %v", err)
	}
}

func TestBM25DictionaryIsSorted(t *testing.T) {
	b, _ := loadFixture(t)
	dictCount := b.Manifest.Retrieval.BM25.DictCount
	if dictCount == 0 {
		t.Fatal("fixture has an empty BM25 dictionary")
	}
	if err := b.ValidateDeep(); err != nil {
		t.Fatalf("ValidateDeep: %v", err)
	}
}

func TestCorruptBundles(t *testing.T) {
	raw, err := os.ReadFile(testutil.Fixture(t))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	t.Run("bad magic", func(t *testing.T) {
		bad := append([]byte(nil), raw...)
		copy(bad, "XXXX")
		if _, err := bundle.LoadBytes(bad); !errors.Is(err, bundle.ErrSchema) {
			t.Fatalf("err = %v, want ErrSchema", err)
		}
	})

	t.Run("truncated", func(t *testing.T) {
		if _, err := bundle.LoadBytes(raw[:8]); !errors.Is(err, bundle.ErrCorrupt) {
			t.Fatalf("err = %v, want ErrCorrupt", err)
		}
	})

	t.Run("future schema", func(t *testing.T) {
		bad := append([]byte(nil), raw...)
		bad[4] = 2
		if _, err := bundle.LoadBytes(bad); !errors.Is(err, bundle.ErrUnsupported) {
			t.Fatalf("err = %v, want ErrUnsupported", err)
		}
	})

	t.Run("section digest", func(t *testing.T) {
		b, err := bundle.LoadBytes(raw)
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		sec, ok := b.Section(b.Manifest.Retrieval.Vector.Section)
		if !ok || len(sec) == 0 {
			t.Fatal("embedding section missing")
		}
		sec[len(sec)/2] ^= 0xFF
		if err := b.Verify(); !errors.Is(err, bundle.ErrCorrupt) {
			t.Fatalf("err = %v, want ErrCorrupt", err)
		}
	})
}

func BenchmarkLoadFixture(b *testing.B) {
	path := testutil.Fixture(b)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := bundle.Load(path); err != nil {
			b.Fatalf("load: %v", err)
		}
	}
}
