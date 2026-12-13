// Command bench measures the two runtime budgets that need a real bundle and a
// real HTTP server: in-process hybrid retrieval latency at scale and end-to-end
// `/chat` throughput under concurrent conversations.
//
// It is intentionally dependency-free and deterministic in what it sends. The
// stored corpus is synthetic (`studio bench-data`), so the query set is derived
// from chunk text and a reference marker instead of a hand-written list.
//
//	make bench-data
//	go run ./cmd/bench -mode retrieval -bundle ../build/bench/kb10k.reab
//	go run ./cmd/bench -mode chat -url http://127.0.0.1:8080 -concurrency 200
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"chatbot.local/bot/internal/bundle"
	"chatbot.local/bot/internal/embed"
	"chatbot.local/bot/internal/retrieve"
	"chatbot.local/bot/internal/text"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "bench:", err)
		os.Exit(1)
	}
}

func run() error {
	mode := flag.String("mode", "retrieval", "retrieval | chat")
	bundlePath := flag.String("bundle", "build/bench/kb10k.reab", "bundle to load")
	queries := flag.Int("queries", 500, "retrieval queries (retrieval mode)")
	warmup := flag.Int("warmup", 50, "warm-up queries (retrieval mode)")
	url := flag.String("url", "http://127.0.0.1:8080", "bot base URL (chat mode)")
	concurrency := flag.Int("concurrency", 200, "concurrent conversations (chat mode)")
	turns := flag.Int("turns", 3, "turns per conversation (chat mode)")
	ramp := flag.Duration(
		"ramp",
		500*time.Millisecond,
		"spread worker starts over this window so the first-turn burst does not masquerade as per-turn overhead (chat mode)",
	)
	timeout := flag.Duration("timeout", 60*time.Second, "per-request timeout (chat mode)")
	flag.Parse()

	switch strings.ToLower(*mode) {
	case "retrieval":
		return runRetrieval(*bundlePath, *queries, *warmup)
	case "chat":
		return runChat(*url, *concurrency, *turns, *ramp, *timeout)
	default:
		return fmt.Errorf("unknown -mode %q (want retrieval or chat)", *mode)
	}
}

// ---------------------------------------------------------------------------
// retrieval
// ---------------------------------------------------------------------------

type latency struct {
	N    int     `json:"n"`
	Mean float64 `json:"mean_ms"`
	P50  float64 `json:"p50_ms"`
	P90  float64 `json:"p90_ms"`
	P95  float64 `json:"p95_ms"`
	P99  float64 `json:"p99_ms"`
	Max  float64 `json:"max_ms"`
}

func summarize(samples []float64) latency {
	out := latency{N: len(samples)}
	if len(samples) == 0 {
		return out
	}
	sorted := append([]float64(nil), samples...)
	sort.Float64s(sorted)
	var sum float64
	for _, v := range sorted {
		sum += v
	}
	out.Mean = sum / float64(len(sorted))
	out.P50 = percentile(sorted, 50)
	out.P90 = percentile(sorted, 90)
	out.P95 = percentile(sorted, 95)
	out.P99 = percentile(sorted, 99)
	out.Max = sorted[len(sorted)-1]
	return out
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	index := int(math.Ceil(p/100*float64(len(sorted)))) - 1
	if index < 0 {
		index = 0
	}
	if index >= len(sorted) {
		index = len(sorted) - 1
	}
	return sorted[index]
}

type retrievalQuery struct {
	index  int
	query  string
	tokens []string
}

type retrievalReport struct {
	Mode          string  `json:"mode"`
	Bundle        string  `json:"bundle"`
	Chunks        int     `json:"chunks"`
	Dim           int     `json:"dim"`
	Queries       int     `json:"queries"`
	Warmup        int     `json:"warmup"`
	Latency       latency `json:"latency_ms"`
	Embedding     latency `json:"embedding_ms"`
	HitAt1        float64 `json:"hit_at_1"`
	HitAtK        float64 `json:"hit_at_k"`
	MRR           float64 `json:"mrr"`
	LowConfidence float64 `json:"low_confidence_rate"`
	Errors        int     `json:"errors"`
}

func loadQueries(b *bundle.Bundle, count int) []retrievalQuery {
	chunks := b.Manifest.Chunks
	if count <= 0 || len(chunks) == 0 {
		return nil
	}
	if count > len(chunks) {
		count = len(chunks)
	}
	step := coprimeStep(len(chunks)/count, len(chunks))
	out := make([]retrievalQuery, 0, count)
	for i := 0; i < len(chunks) && len(out) < count; i++ {
		index := (i * step) % len(chunks)
		chunk := &chunks[index]
		body := b.ChunkText(chunk)
		query := strings.TrimSpace(chunk.Section + " " + referenceCode(body))
		if query == "" {
			query = body
		}
		out = append(out, retrievalQuery{
			index:  index,
			query:  query,
			tokens: text.Tokenize(query),
		})
	}
	return out
}

// coprimeStep returns the first step at or above want that is coprime with the
// corpus size, so (i*step) mod n visits distinct chunks in a spread-out order
// instead of walking the corpus linearly.
func coprimeStep(want, n int) int {
	if want < 1 {
		want = 1
	}
	for step := want; step < n; step++ {
		if gcd(step, n) == 1 {
			return step
		}
	}
	return 1
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	if a < 0 {
		return -a
	}
	return a
}

func referenceCode(text string) string {
	for _, field := range strings.Fields(text) {
		trimmed := strings.Trim(field, ".,;:!?()[]\"'«»")
		if strings.HasPrefix(trimmed, "ref-") {
			return trimmed
		}
	}
	return ""
}

func runRetrieval(path string, count, warmup int) error {
	started := time.Now()
	b, err := bundle.Load(path)
	if err != nil {
		return fmt.Errorf("load %s: %w", path, err)
	}
	loadMS := time.Since(started).Seconds() * 1000
	r := retrieve.New(b)
	queries := loadQueries(b, count)
	if len(queries) == 0 {
		return fmt.Errorf("bundle %s has no usable chunks", path)
	}
	for i := 0; i < warmup; i++ {
		q := queries[i%len(queries)]
		_ = r.Search(q.tokens, embed.MockEmbed(q.query, b.Manifest.Retrieval.Vector.Dim))
	}

	latencies := make([]float64, 0, len(queries))
	embeddings := make([]float64, 0, len(queries))
	hit1, hitK, mrr, low := 0, 0, 0.0, 0
	// Windows' monotonic clock can quantise at ~0.5 ms, which swamps a
	// sub-millisecond search. Repeating each measurement amortises the
	// quantisation without changing what is measured. Embedding is ~30x faster
	// than a search, so it needs more repetitions.
	const (
		searchRepeats = 20
		embedRepeats  = 400
	)
	for _, q := range queries {
		embStart := time.Now()
		var vec []float32
		for i := 0; i < embedRepeats; i++ {
			vec = embed.MockEmbed(q.query, b.Manifest.Retrieval.Vector.Dim)
		}
		embeddings = append(
			embeddings,
			time.Since(embStart).Seconds()*1000/float64(embedRepeats),
		)

		start := time.Now()
		var result retrieve.Result
		for i := 0; i < searchRepeats; i++ {
			result = r.Search(q.tokens, vec)
		}
		latencies = append(
			latencies,
			time.Since(start).Seconds()*1000/float64(searchRepeats),
		)
		if result.LowConfidence {
			low++
		}
		k := b.Manifest.Retrieval.TopK
		if k <= 0 {
			k = len(result.Hits)
		}
		found := false
		for rank, hit := range result.Hits {
			if hit.Chunk != q.index {
				continue
			}
			found = true
			if rank == 0 {
				hit1++
			}
			if rank < k {
				hitK++
			}
			mrr += 1.0 / float64(rank+1)
			break
		}
		if !found && len(result.Hits) == 0 {
			mrr += 0
		}
	}
	report := retrievalReport{
		Mode:          "retrieval",
		Bundle:        path,
		Chunks:        len(b.Manifest.Chunks),
		Dim:           b.Manifest.Retrieval.Vector.Dim,
		Queries:       len(queries),
		Warmup:        warmup,
		Latency:       summarize(latencies),
		Embedding:     summarize(embeddings),
		HitAt1:        float64(hit1) / float64(len(queries)),
		HitAtK:        float64(hitK) / float64(len(queries)),
		MRR:           mrr / float64(len(queries)),
		LowConfidence: float64(low) / float64(len(queries)),
	}
	fmt.Fprintf(os.Stderr, "bench: loaded %d chunks in %.1f ms\n", report.Chunks, loadMS)
	return writeJSON(report)
}

// ---------------------------------------------------------------------------
// chat load
// ---------------------------------------------------------------------------

type chatRequest struct {
	UserID string `json:"user_id"`
	Text   string `json:"text"`
	Lang   string `json:"lang"`
	Stream bool   `json:"stream"`
}

type chatReply struct {
	Text        string `json:"text"`
	RateLimited bool   `json:"rate_limited"`
	Handoff     bool   `json:"handoff"`
}

type chatReport struct {
	Mode        string  `json:"mode"`
	URL         string  `json:"url"`
	Concurrency int     `json:"concurrency"`
	Turns       int     `json:"turns"`
	RampMS      float64 `json:"ramp_ms"`
	Requests    int     `json:"requests"`
	Errors      int     `json:"errors"`
	RateLimited int     `json:"rate_limited"`
	DurationS   float64 `json:"duration_s"`
	Throughput  float64 `json:"throughput_rps"`
	Latency     latency `json:"latency_ms"`
	FirstError  string  `json:"first_error,omitempty"`
}

var chatQuestions = []string{
	"Windows error 789 L2TP tunnel",
	"how do I request a refund for a purchase",
	"cannot connect to the VPN from my phone",
	"Ошибка 789 в Windows, не подключается VPN",
	"как вернуть деньги за покупку",
	"не приходит письмо для сброса пароля",
	"file storage quota is full",
	"update the mobile application",
	"security policy audit export",
	"счёт и квитанция по оплате",
	"настройка профиля туннеля",
	"share a folder with a colleague",
}

func runChat(baseURL string, concurrency, turns int, ramp, timeout time.Duration) error {
	if concurrency <= 0 || turns <= 0 {
		return fmt.Errorf("concurrency and turns must be > 0")
	}
	var startOffset time.Duration
	if ramp > 0 && concurrency > 1 {
		startOffset = ramp / time.Duration(concurrency)
	}
	base := strings.TrimRight(baseURL, "/")
	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			MaxIdleConns:        concurrency * 2,
			MaxIdleConnsPerHost: concurrency * 2,
			IdleConnTimeout:     30 * time.Second,
		},
	}
	start := time.Now()
	var wg sync.WaitGroup
	var mu sync.Mutex
	latencies := make([]float64, 0, concurrency*turns)
	errorsCount := 0
	rateLimited := 0
	var requests int64
	firstError := ""
	for worker := 0; worker < concurrency; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			if startOffset > 0 {
				// Spread first turns over -ramp so a simultaneous cold-start
				// burst of 200 connections does not masquerade as per-turn
				// transport overhead.
				time.Sleep(time.Duration(worker) * startOffset)
			}
			user := fmt.Sprintf("bench-%05d", worker)
			for turn := 0; turn < turns; turn++ {
				question := chatQuestions[(worker+turn)%len(chatQuestions)]
				payload, _ := json.Marshal(chatRequest{UserID: user, Text: question})
				req, err := http.NewRequest(http.MethodPost, base+"/chat", bytes.NewReader(payload))
				if err != nil {
					record(&mu, &errorsCount, &firstError, err.Error())
					return
				}
				req.Header.Set("Content-Type", "application/json")
				began := time.Now()
				resp, err := client.Do(req)
				if err != nil {
					record(&mu, &errorsCount, &firstError, err.Error())
					continue
				}
				body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
				resp.Body.Close()
				elapsed := time.Since(began).Seconds() * 1000
				atomic.AddInt64(&requests, 1)
				if readErr != nil {
					record(&mu, &errorsCount, &firstError, readErr.Error())
					continue
				}
				if resp.StatusCode != http.StatusOK {
					record(&mu, &errorsCount, &firstError, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
					continue
				}
				var reply chatReply
				if err := json.Unmarshal(body, &reply); err != nil {
					record(&mu, &errorsCount, &firstError, "invalid JSON: "+err.Error())
					continue
				}
				if strings.TrimSpace(reply.Text) == "" {
					record(&mu, &errorsCount, &firstError, "empty answer text")
					continue
				}
				if reply.RateLimited {
					mu.Lock()
					rateLimited++
					mu.Unlock()
				}
				mu.Lock()
				latencies = append(latencies, elapsed)
				mu.Unlock()
			}
		}(worker)
	}
	wg.Wait()
	duration := time.Since(start).Seconds()
	report := chatReport{
		Mode:        "chat",
		URL:         base,
		Concurrency: concurrency,
		Turns:       turns,
		RampMS:      float64(ramp) / float64(time.Millisecond),
		Requests:    int(requests),
		Errors:      errorsCount,
		RateLimited: rateLimited,
		DurationS:   duration,
		Throughput:  float64(requests) / duration,
		Latency:     summarize(latencies),
		FirstError:  firstError,
	}
	return writeJSON(report)
}

func record(mu *sync.Mutex, count *int, first *string, message string) {
	mu.Lock()
	defer mu.Unlock()
	*count = *count + 1
	if *first == "" {
		*first = message
	}
}

func writeJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
