package metrics

import (
	"strings"
	"testing"
)

func TestCounterAndHistogramExposition(t *testing.T) {
	m := New()
	m.Inc("chat_requests_total", Labels{"channel": "http"})
	m.Inc("chat_requests_total", Labels{"channel": "http"})
	m.Inc("chat_requests_total", Labels{"channel": "telegram"})
	m.Add("bytes_total", nil, 12.5)
	m.ObserveWithBuckets("latency_seconds", Labels{"channel": "http"}, 0.03, []float64{0.01, 0.05})
	m.ObserveWithBuckets("latency_seconds", Labels{"channel": "http"}, 0.2, []float64{0.01, 0.05})

	var b strings.Builder
	if err := m.WritePrometheus(&b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		"# TYPE chat_requests_total counter",
		`chat_requests_total{channel="http"} 2`,
		`chat_requests_total{channel="telegram"} 1`,
		"bytes_total 12.5",
		"# TYPE latency_seconds histogram",
		`latency_seconds_bucket{channel="http",le="0.01"} 0`,
		`latency_seconds_bucket{channel="http",le="0.05"} 1`,
		`latency_seconds_bucket{channel="http",le="+Inf"} 2`,
		`latency_seconds_sum{channel="http"} 0.23`,
		`latency_seconds_count{channel="http"} 2`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

func TestLabelEscapingAndStableOrder(t *testing.T) {
	m := New()
	m.Inc("x_total", Labels{"b": `q"uote`, "a": "line\nbreak"})
	var b strings.Builder
	_ = m.WritePrometheus(&b)
	got := b.String()
	if !strings.Contains(got, `x_total{a="line\nbreak",b="q\"uote"} 1`) {
		t.Fatalf("escaped output = %q", got)
	}
}

func TestNilMetrics(t *testing.T) {
	var m *Metrics
	m.Inc("x", nil)
	m.Observe("y", nil, 1)
	var b strings.Builder
	if err := m.WritePrometheus(&b); err != nil || b.Len() != 0 {
		t.Fatalf("nil metrics wrote %q err=%v", b.String(), err)
	}
}
