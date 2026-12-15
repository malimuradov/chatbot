package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// PartTerm maps a colloquial part name to catalog part names.
type PartTerm struct {
	Term      string   `json:"term"`
	Canonical []string `json:"canonical"`
}

// BrandTerm maps a colloquial brand name to one or more catalog brand values.
type BrandTerm struct {
	Term      string   `json:"term"`
	Canonical []string `json:"canonical"`
}

// ModelTerm maps a colloquial model name to a catalog model and optional brand.
type ModelTerm struct {
	Term  string `json:"term"`
	Model string `json:"model"`
	Brand string `json:"brand,omitempty"`
}

// Dictionary is the editable "how people actually say it" table. It is data,
// not code: support can add a term and restart the catalog service.
type Dictionary struct {
	Version int         `json:"version"`
	Parts   []PartTerm  `json:"parts"`
	Brands  []BrandTerm `json:"brands"`
	Models  []ModelTerm `json:"models"`

	partIndex  []partIndexEntry
	brandIndex []wordIndexEntry
	modelIndex []modelIndexEntry
}

type partIndexEntry struct {
	term      string
	canonical []string
	stems     []string
}

type wordIndexEntry struct {
	term      string
	canonical []string
	stems     []string
}

type modelIndexEntry struct {
	term  string
	model string
	brand string
	stems []string
}

// TermMatch is one colloquial term found in a query.
type TermMatch struct {
	Term      string
	Canonical []string
	Positions []int
}

// ModelMatch is one colloquial model found in a query.
type ModelMatch struct {
	Term      string
	Model     string
	Brand     string
	Positions []int
}

// LoadDictionary reads, validates and indexes the dictionary JSON.
func LoadDictionary(path string) (*Dictionary, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read dictionary: %w", err)
	}
	var d Dictionary
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, fmt.Errorf("parse dictionary %s: %w", path, err)
	}
	if err := d.validateAndIndex(); err != nil {
		return nil, fmt.Errorf("dictionary %s: %w", path, err)
	}
	return &d, nil
}

func (d *Dictionary) validateAndIndex() error {
	seenParts := make(map[string]struct{}, len(d.Parts))
	for i := range d.Parts {
		p := &d.Parts[i]
		p.Term = strings.TrimSpace(p.Term)
		if p.Term == "" {
			return fmt.Errorf("parts[%d]: empty term", i)
		}
		if len(p.Canonical) == 0 {
			return fmt.Errorf("part %q: no canonical names", p.Term)
		}
		key := normalize(p.Term)
		if key == "" {
			return fmt.Errorf("part %q: term has no letters", p.Term)
		}
		if _, dup := seenParts[key]; dup {
			return fmt.Errorf("duplicate part term %q", p.Term)
		}
		seenParts[key] = struct{}{}
		for j := range p.Canonical {
			p.Canonical[j] = strings.TrimSpace(p.Canonical[j])
			if p.Canonical[j] == "" {
				return fmt.Errorf("part %q: empty canonical name", p.Term)
			}
		}
		d.partIndex = append(d.partIndex, partIndexEntry{
			term:      p.Term,
			canonical: p.Canonical,
			stems:     stems(key),
		})
	}

	seenBrands := make(map[string]struct{}, len(d.Brands))
	for i := range d.Brands {
		b := &d.Brands[i]
		b.Term = strings.TrimSpace(b.Term)
		if b.Term == "" || len(b.Canonical) == 0 {
			return fmt.Errorf("brands[%d]: empty term or canonical", i)
		}
		key := normalize(b.Term)
		if _, dup := seenBrands[key]; dup {
			return fmt.Errorf("duplicate brand term %q", b.Term)
		}
		seenBrands[key] = struct{}{}
		for j := range b.Canonical {
			b.Canonical[j] = strings.TrimSpace(b.Canonical[j])
			if b.Canonical[j] == "" {
				return fmt.Errorf("brand %q: empty canonical name", b.Term)
			}
		}
		d.brandIndex = append(d.brandIndex, wordIndexEntry{
			term:      b.Term,
			canonical: b.Canonical,
			stems:     stems(key),
		})
	}

	seenModels := make(map[string]struct{}, len(d.Models))
	for i := range d.Models {
		m := &d.Models[i]
		m.Term = strings.TrimSpace(m.Term)
		m.Model = strings.TrimSpace(m.Model)
		m.Brand = strings.TrimSpace(m.Brand)
		if m.Term == "" || m.Model == "" {
			return fmt.Errorf("models[%d]: empty term or model", i)
		}
		key := normalize(m.Term)
		if _, dup := seenModels[key]; dup {
			return fmt.Errorf("duplicate model term %q", m.Term)
		}
		seenModels[key] = struct{}{}
		d.modelIndex = append(d.modelIndex, modelIndexEntry{
			term:  m.Term,
			model: m.Model,
			brand: m.Brand,
			stems: stems(key),
		})
	}

	// Longest phrases win: "фара противотуманная" must shadow "фара".
	sortPartIndex(d.partIndex)
	sortWordIndex(d.brandIndex)
	sortModelIndex(d.modelIndex)
	return nil
}

func sortPartIndex(entries []partIndexEntry) {
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0; j-- {
			a, b := entries[j-1], entries[j]
			if len(b.stems) > len(a.stems) ||
				(len(b.stems) == len(a.stems) && len([]rune(b.term)) > len([]rune(a.term))) {
				entries[j-1], entries[j] = b, a
				continue
			}
			break
		}
	}
}

func sortWordIndex(entries []wordIndexEntry) {
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0; j-- {
			a, b := entries[j-1], entries[j]
			if len(b.stems) > len(a.stems) ||
				(len(b.stems) == len(a.stems) && len([]rune(b.term)) > len([]rune(a.term))) {
				entries[j-1], entries[j] = b, a
				continue
			}
			break
		}
	}
}

func sortModelIndex(entries []modelIndexEntry) {
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0; j-- {
			a, b := entries[j-1], entries[j]
			if len(b.stems) > len(a.stems) ||
				(len(b.stems) == len(a.stems) && len([]rune(b.term)) > len([]rune(a.term))) {
				entries[j-1], entries[j] = b, a
				continue
			}
			break
		}
	}
}

// MatchParts finds dictionary part terms in a stemmed query. The returned
// used slice marks query positions consumed by longer terms, so "панель
// передняя" does not also activate a shorter "панель" entry.
func (d *Dictionary) MatchParts(queryStems []string) ([]TermMatch, []bool) {
	used := make([]bool, len(queryStems))
	if d == nil {
		return nil, used
	}
	var out []TermMatch
	for _, e := range d.partIndex {
		start := findStemSequence(queryStems, e.stems, used)
		if start < 0 {
			continue
		}
		pos := make([]int, len(e.stems))
		for i := range pos {
			pos[i] = start + i
			used[start+i] = true
		}
		out = append(out, TermMatch{Term: e.term, Canonical: e.canonical, Positions: pos})
	}
	return out, used
}

func findStemSequence(hay, needle []string, used []bool) int {
	if len(needle) == 0 || len(needle) > len(hay) {
		return -1
	}
	for i := 0; i+len(needle) <= len(hay); i++ {
		ok := true
		for j := range needle {
			if used[i+j] || hay[i+j] != needle[j] {
				ok = false
				break
			}
		}
		if ok {
			return i
		}
	}
	return -1
}

// MatchBrands finds dictionary brand terms in normalized query words.
func (d *Dictionary) MatchBrands(queryStems []string) ([]TermMatch, []bool) {
	used := make([]bool, len(queryStems))
	if d == nil {
		return nil, used
	}
	var out []TermMatch
	for _, e := range d.brandIndex {
		start := findStemSequence(queryStems, e.stems, used)
		if start < 0 {
			continue
		}
		pos := make([]int, len(e.stems))
		for i := range pos {
			pos[i] = start + i
			used[start+i] = true
		}
		out = append(out, TermMatch{Term: e.term, Canonical: e.canonical, Positions: pos})
	}
	return out, used
}

// MatchModels finds dictionary model terms in normalized query words.
func (d *Dictionary) MatchModels(queryStems []string) ([]ModelMatch, []bool) {
	used := make([]bool, len(queryStems))
	if d == nil {
		return nil, used
	}
	var out []ModelMatch
	for _, e := range d.modelIndex {
		start := findStemSequence(queryStems, e.stems, used)
		if start < 0 {
			continue
		}
		pos := make([]int, len(e.stems))
		for i := range pos {
			pos[i] = start + i
			used[start+i] = true
		}
		out = append(out, ModelMatch{Term: e.term, Model: e.model, Brand: e.brand, Positions: pos})
	}
	return out, used
}
