// Package metrics exposes a tiny, dependency-free Prometheus text exposition.
//
// The runtime intentionally avoids third-party modules, so counters and a fixed
// latency histogram are rendered by hand. The output is compatible with the
// Prometheus text format version 0.0.4.
package metrics

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Labels is a metric label set. Keys must be valid Prometheus label names.
type Labels map[string]string

// DefaultBuckets are latency buckets in seconds.
var DefaultBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

type counterSample struct {
	labels string
	value  float64
}

type histogramSample struct {
	labels  string
	buckets []float64
	counts  []uint64
	sum     float64
	count   uint64
}

// Metrics is safe for concurrent use. A nil *Metrics ignores writes and emits
// nothing.
type Metrics struct {
	mu         sync.Mutex
	counters   map[string]map[string]*counterSample
	histograms map[string]map[string]*histogramSample
}

// New creates an empty registry.
func New() *Metrics {
	return &Metrics{
		counters:   make(map[string]map[string]*counterSample),
		histograms: make(map[string]map[string]*histogramSample),
	}
}

// Inc adds one to a counter.
func (m *Metrics) Inc(name string, labels Labels) { m.Add(name, labels, 1) }

// Add adds delta to a counter.
func (m *Metrics) Add(name string, labels Labels, delta float64) {
	if m == nil || name == "" {
		return
	}
	key, rendered := labelKey(labels)
	m.mu.Lock()
	defer m.mu.Unlock()
	family := m.counters[name]
	if family == nil {
		family = make(map[string]*counterSample)
		m.counters[name] = family
	}
	s := family[key]
	if s == nil {
		s = &counterSample{labels: rendered}
		family[key] = s
	}
	s.value += delta
}

// Observe records v in a histogram with DefaultBuckets.
func (m *Metrics) Observe(name string, labels Labels, v float64) {
	m.ObserveWithBuckets(name, labels, v, DefaultBuckets)
}

// ObserveWithBuckets records v using explicit upper bounds.
func (m *Metrics) ObserveWithBuckets(name string, labels Labels, v float64, bounds []float64) {
	if m == nil || name == "" || math.IsNaN(v) {
		return
	}
	if len(bounds) == 0 {
		bounds = DefaultBuckets
	}
	if !sort.Float64sAreSorted(bounds) {
		bounds = append([]float64(nil), bounds...)
		sort.Float64s(bounds)
	}
	key, rendered := labelKey(labels)
	m.mu.Lock()
	defer m.mu.Unlock()
	family := m.histograms[name]
	if family == nil {
		family = make(map[string]*histogramSample)
		m.histograms[name] = family
	}
	s := family[key]
	if s == nil {
		s = &histogramSample{
			labels:  rendered,
			buckets: append([]float64(nil), bounds...),
			counts:  make([]uint64, len(bounds)),
		}
		family[key] = s
	}
	for i, bound := range s.buckets {
		if v <= bound {
			s.counts[i]++
		}
	}
	s.sum += v
	s.count++
}

// WritePrometheus renders all metrics. The output is stable for a given state:
// metric names, label sets, and buckets are sorted.
func (m *Metrics) WritePrometheus(w io.Writer) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	names := make([]string, 0, len(m.counters))
	for name := range m.counters {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, err := fmt.Fprintf(w, "# TYPE %s counter\n", name); err != nil {
			return err
		}
		family := m.counters[name]
		keys := sortedKeys(family)
		for _, key := range keys {
			s := family[key]
			if _, err := fmt.Fprintf(w, "%s%s %s\n", name, s.labels, formatFloat(s.value)); err != nil {
				return err
			}
		}
	}

	hnames := make([]string, 0, len(m.histograms))
	for name := range m.histograms {
		hnames = append(hnames, name)
	}
	sort.Strings(hnames)
	for _, name := range hnames {
		if _, err := fmt.Fprintf(w, "# TYPE %s histogram\n", name); err != nil {
			return err
		}
		family := m.histograms[name]
		for _, key := range sortedKeys(family) {
			s := family[key]
			var cumulative uint64
			for i, bound := range s.buckets {
				cumulative += s.counts[i]
				labels := mergeLabels(s.labels, "le", formatFloat(bound))
				if _, err := fmt.Fprintf(w, "%s_bucket%s %d\n", name, labels, cumulative); err != nil {
					return err
				}
			}
			labels := mergeLabels(s.labels, "le", "+Inf")
			if _, err := fmt.Fprintf(w, "%s_bucket%s %d\n", name, labels, s.count); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(w, "%s_sum%s %s\n", name, s.labels, formatFloat(s.sum)); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(w, "%s_count%s %d\n", name, s.labels, s.count); err != nil {
				return err
			}
		}
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func labelKey(labels Labels) (key, rendered string) {
	if len(labels) == 0 {
		return "", ""
	}
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteString(`="`)
		b.WriteString(escapeLabel(labels[k]))
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String(), b.String()
}

func mergeLabels(rendered, key, value string) string {
	pair := key + `="` + escapeLabel(value) + `"`
	if rendered == "" {
		return "{" + pair + "}"
	}
	return rendered[:len(rendered)-1] + "," + pair + "}"
}

func escapeLabel(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, "\n", `\n`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	return v
}

func formatFloat(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}
