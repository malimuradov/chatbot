package main

import (
	"strings"
	"unicode"
)

// cp1251High is the CP1251 mapping for bytes 0x80..0xBF. Bytes below 0x80 are
// ASCII; bytes 0xC0..0xFF map contiguously to U+0410..U+044F (А..я).
var cp1251High = [64]rune{
	'\u0402', '\u0403', '\u201A', '\u0453', '\u201E', '\u2026', '\u2020', '\u2021',
	'\u20AC', '\u2030', '\u0409', '\u2039', '\u040A', '\u040C', '\u040B', '\u040F',
	'\u0452', '\u2018', '\u2019', '\u201C', '\u201D', '\u2022', '\u2013', '\u2014',
	' ', '\u2122', '\u0459', '\u203A', '\u045A', '\u045C', '\u045B', '\u045F',
	'\u00A0', '\u040E', '\u045E', '\u0408', '\u00A4', '\u0490', '\u00A6', '\u00A7',
	'\u0401', '\u00A9', '\u0404', '\u00AB', '\u00AC', '\u00AD', '\u00AE', '\u0407',
	'\u00B0', '\u00B1', '\u0406', '\u0456', '\u0491', '\u00B5', '\u00B6', '\u00B7',
	'\u0451', '\u2116', '\u0454', '\u00BB', '\u0458', '\u0405', '\u0455', '\u0457',
}

// decodeCP1251 converts a CP1251 byte slice to UTF-8. The CSV export is in
// CP1251 and encoding/csv only splits fields, so every field goes through this.
func decodeCP1251(b []byte) string {
	var sb strings.Builder
	sb.Grow(len(b))
	for _, c := range b {
		switch {
		case c < 0x80:
			sb.WriteByte(c)
		case c < 0xC0:
			sb.WriteRune(cp1251High[c-0x80])
		default:
			sb.WriteRune(rune(0x0410 + int(c-0xC0)))
		}
	}
	return sb.String()
}

// normalize lowercases text, converts ё to е, and replaces every run of
// non-letter/non-digit characters with one space. Part names contain commas,
// dots, slashes and mixed case; the normalized form is what search compares.
func normalize(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	space := true
	for _, r := range s {
		r = unicode.ToLower(r)
		if r == 'ё' {
			r = 'е'
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			sb.WriteRune(r)
			space = false
			continue
		}
		if !space {
			sb.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(sb.String())
}

// compactKey is normalize without separators; it is used for brands and model
// codes, where "Mercedes -Benz" and "Mercedes-Benz" must be the same value.
func compactKey(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		if r == 'ё' {
			r = 'е'
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// stemSuffixes is a deliberately small Russian suffix list. It is not a full
// Snowball stemmer: it only needs to make "фару", "фары" and "фара" one token.
var stemSuffixes = []string{
	"иями", "ями", "ами", "ыми", "ими",
	"ов", "ев", "ей", "ой", "ый", "ий", "ая", "яя", "ое", "ее", "ые", "ие",
	"ую", "юю", "ых", "их", "ам", "ям", "ах", "ях", "ом", "ем", "ём",
	"ью", "ье", "ья",
	"а", "я", "ы", "и", "е", "у", "ю", "о", "ь",
}

// stem reduces a normalized word to a comparison stem.
func stem(word string) string {
	r := []rune(word)
	if len(r) <= 3 {
		return word
	}
	for _, suf := range stemSuffixes {
		sr := []rune(suf)
		if len(r)-len(sr) >= 3 && string(r[len(r)-len(sr):]) == suf {
			r = r[:len(r)-len(sr)]
			break
		}
	}
	// "замок"/"замка", "бачок"/"бачка", "подкрылок"/"подкрылки" should meet.
	w := string(r)
	if len(r) >= 4 && (strings.HasSuffix(w, "ок") || strings.HasSuffix(w, "ек")) {
		r = r[:len(r)-2]
	}
	// Suffix removal leaves a stray к in "подкрылки" -> "подкрылк"; drop it so
	// it meets the "подкрылок" -> "подкрыл" form.
	if len(r) >= 4 && r[len(r)-1] == 'к' {
		r = r[:len(r)-1]
	}
	return string(r)
}

// stems returns the comparison stems of every word in a normalized string.
func stems(normalized string) []string {
	words := strings.Fields(normalized)
	out := make([]string, len(words))
	for i, w := range words {
		out[i] = stem(w)
	}
	return out
}

// translitTable makes Russian phonetic spellings and Latin model names
// comparable: "камри" -> kamri, "Camry" -> kamri (c->k, y->i).
var translitTable = map[rune]string{
	'а': "a", 'б': "b", 'в': "v", 'г': "g", 'д': "d", 'е': "e", 'ё': "e",
	'ж': "zh", 'з': "z", 'и': "i", 'й': "i", 'к': "k", 'л': "l", 'м': "m",
	'н': "n", 'о': "o", 'п': "p", 'р': "r", 'с': "s", 'т': "t", 'у': "u",
	'ф': "f", 'х': "ks", 'ц': "ts", 'ч': "ch", 'ш': "sh", 'щ': "sch",
	'ъ': "", 'ы': "i", 'ь': "", 'э': "e", 'ю': "u", 'я': "a",
}

// translitKey converts a model/brand phrase to a comparison key containing
// only Latin letters and digits.
func translitKey(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		if r == 'ё' {
			r = 'е'
		}
		if v, ok := translitTable[r]; ok {
			sb.WriteString(v)
			continue
		}
		switch r {
		case 'c':
			r = 'k'
		case 'w':
			r = 'v'
		case 'y':
			r = 'i'
		case 'x':
			// "X1" and "икс 1" must meet; икс transliterates to iks below.
			sb.WriteString("ks")
			continue
		}
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
		}
	}
	out := sb.String()
	if strings.HasPrefix(out, "iks") {
		out = "ks" + out[3:]
	}
	return out
}

// levenshtein returns the edit distance between two rune slices.
func levenshtein(a, b string) int {
	ar, br := []rune(a), []rune(b)
	if len(ar) == 0 {
		return len(br)
	}
	if len(br) == 0 {
		return len(ar)
	}
	prev := make([]int, len(br)+1)
	cur := make([]int, len(br)+1)
	for j := 0; j <= len(br); j++ {
		prev[j] = j
	}
	for i := 1; i <= len(ar); i++ {
		cur[0] = i
		for j := 1; j <= len(br); j++ {
			cost := 1
			if ar[i-1] == br[j-1] {
				cost = 0
			}
			cur[j] = min3(cur[j-1]+1, prev[j]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(br)]
}

func min3(a, b, c int) int {
	if a < b {
		if a < c {
			return a
		}
		return c
	}
	if b < c {
		return b
	}
	return c
}

// fuzzy reports whether two compact keys are close enough to be the same
// word. Short keys only match exactly; long keys tolerate typos.
func fuzzy(a, b string) bool {
	if a == b {
		return true
	}
	la, lb := len([]rune(a)), len([]rune(b))
	if la < 4 || lb < 4 {
		return false
	}
	d := levenshtein(a, b)
	switch {
	case la >= 8 && lb >= 8:
		return d <= 2
	default:
		return d <= 1
	}
}
