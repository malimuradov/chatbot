// Package text implements the shared tokenizer, stemmer, and language
// detection defined in docs/bundle-spec.md §7.
//
// This code MUST stay in lockstep with studio/src/studio/text.py: the BM25
// index is built at Studio time and queried at runtime. The shared fixture is
// examples/fixtures/tokenizer_cases.jsonl and is executed by the Go tests.
package text

import (
	"strings"
	"unicode"
)

// MIN_STEM_LEN is the minimum rune length for suffix trimming.
const MIN_STEM_LEN = 5

// Suffix lists are ordered longest-first exactly like the Python implementation
// (`sorted(..., key=len, reverse=True)` with a stable sort).
var enSuffixes = [][]rune{
	[]rune("ations"), []rune("ation"), []rune("ings"), []rune("ment"), []rune("ness"),
	[]rune("ing"), []rune("ers"),
	[]rune("er"), []rune("ed"), []rune("es"), []rune("ly"),
	[]rune("s"),
}

var ruSuffixes = [][]rune{
	[]rune("иями"),
	[]rune("ями"), []rune("ами"), []rune("ого"), []rune("его"), []rune("ими"), []rune("ыми"),
	[]rune("ой"), []rune("ей"), []rune("ах"), []rune("ях"), []rune("ов"), []rune("ев"),
	[]rune("ий"), []rune("ый"), []rune("ые"), []rune("ие"), []rune("ая"), []rune("яя"),
	[]rune("ое"), []rune("ее"),
	[]rune("ы"), []rune("и"), []rune("а"), []rune("я"), []rune("о"), []rune("е"),
	[]rune("у"), []rune("ю"), []rune("ь"),
}

func isCyrillic(r rune) bool { return r >= 0x0400 && r <= 0x04FF }

// IsCyrillicToken reports whether the token contains a Cyrillic rune.
func IsCyrillicToken(token string) bool {
	for _, r := range token {
		if isCyrillic(r) {
			return true
		}
	}
	return false
}

func hasSuffixRunes(runes, suffix []rune) bool {
	if len(suffix) > len(runes) {
		return false
	}
	offset := len(runes) - len(suffix)
	for i, r := range suffix {
		if runes[offset+i] != r {
			return false
		}
	}
	return true
}

// Stem applies one script-aware suffix trim.
func Stem(token string) string {
	runes := []rune(token)
	if len(runes) < MIN_STEM_LEN {
		return token
	}
	suffixes := enSuffixes
	if IsCyrillicToken(token) {
		suffixes = ruSuffixes
	}
	for _, suffix := range suffixes {
		if len(runes) > len(suffix) && hasSuffixRunes(runes, suffix) {
			stemmed := string(runes[:len(runes)-len(suffix)])
			if stemmed != "" {
				return stemmed
			}
			return token
		}
	}
	return token
}

func isTokenRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r)
}

// Tokenize lowercases, splits on non-alphanumerics, drops one-rune non-digits,
// and stems. It returns nil for empty input.
func Tokenize(s string) []string {
	if s == "" {
		return nil
	}
	lower := strings.ToLower(s)
	out := make([]string, 0, len(lower)/5+1)
	var buf []rune
	flush := func() {
		if len(buf) == 0 {
			return
		}
		tok := string(buf)
		buf = buf[:0]
		if len([]rune(tok)) == 1 && !unicode.IsDigit([]rune(tok)[0]) {
			return
		}
		out = append(out, Stem(tok))
	}
	for _, r := range lower {
		if isTokenRune(r) {
			buf = append(buf, r)
			continue
		}
		flush()
	}
	flush()
	return out
}

// TokenCount returns the number of tokens.
func TokenCount(s string) int { return len(Tokenize(s)) }

// DetectLanguage implements the shared 20% Cyrillic rule and returns "ru" or
// "en", falling back to defaultLang when there are no letters.
func DetectLanguage(s, defaultLang string) string {
	if defaultLang == "" {
		defaultLang = "en"
	}
	cyr, lat := 0, 0
	for _, r := range s {
		if !unicode.IsLetter(r) {
			continue
		}
		if isCyrillic(r) {
			cyr++
		} else {
			lat++
		}
	}
	total := cyr + lat
	if total == 0 {
		return defaultLang
	}
	if float64(cyr)/float64(total) >= 0.2 {
		return "ru"
	}
	return "en"
}

// ScriptLanguage tags a document as ru/en/und for the bundle metadata.
func ScriptLanguage(s string) string {
	cyr, lat := 0, 0
	for _, r := range s {
		if !unicode.IsLetter(r) {
			continue
		}
		if isCyrillic(r) {
			cyr++
		} else {
			lat++
		}
	}
	if cyr == 0 && lat == 0 {
		return "und"
	}
	if cyr >= lat {
		return "ru"
	}
	return "en"
}

// CacheKey normalises a query for the exact-match cache (unstemmed).
func CacheKey(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}
