package main

import (
	"strings"

	"chatbot/bazon"
)

// Deterministic photo-request detection. The word lists are configurable
// (PHOTO_REQUEST_WORDS, PHOTO_ALL_WORDS, PHOTO_MORE_WORDS) and "все фото"
// / "ещё фото" are separate request modes, not one generic cue.
var (
	defaultPhotoRequestWords = []string{
		"фото", "фотк", "фотограф", "картинк", "изображен", "скриншот",
		"как выглядит", "покажи внешний вид", "визуал",
	}
	defaultPhotoAllWords = []string{
		"все фото", "все фотки", "все фотографии", "все картинки",
		"все изображения", "все снимки", "покажи все фото",
		"покажи все фотки", "покажи все фотографии", "покажи все картинки",
	}
	defaultPhotoMoreWords = []string{
		"еще фото", "ещё фото", "еще фотки", "ещё фотки", "еще фотографии",
		"ещё фотографии", "еще картинки", "ещё картинки", "еще изображения",
		"ещё изображения", "еще снимки", "ещё снимки", "следующие фото",
		"дальше фото", "доп фото", "больше фото", "покажи еще", "покажи ещё",
	}
)

// normalizePhotoText lowercases, maps ё to е and reduces punctuation to single
// spaces. All cue matching is done on this canonical form.
func normalizePhotoText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for _, r := range strings.ToLower(s) {
		if r == 'ё' {
			r = 'е'
		}
		if (r >= 'a' && r <= 'z') || (r >= 'а' && r <= 'я') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			space = false
			continue
		}
		if !space {
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

func matchesPhotoCue(norm string, cues []string) bool {
	for _, cue := range cues {
		c := normalizePhotoText(cue)
		if c != "" && strings.Contains(norm, c) {
			return true
		}
	}
	return false
}

// detectPhotoRequest returns bazon.PhotoRequestAll, bazon.PhotoRequestMore,
// bazon.PhotoRequestPreview or bazon.PhotoRequestNone. "все фото" is checked
// before "ещё фото", and both before generic photo words.
func detectPhotoRequest(text string, requestWords, allWords, moreWords []string) string {
	norm := normalizePhotoText(text)
	if norm == "" {
		return bazon.PhotoRequestNone
	}
	if matchesPhotoCue(norm, allWords) {
		return bazon.PhotoRequestAll
	}
	if matchesPhotoCue(norm, moreWords) {
		return bazon.PhotoRequestMore
	}
	if matchesPhotoCue(norm, requestWords) {
		return bazon.PhotoRequestPreview
	}
	return bazon.PhotoRequestNone
}

func (b *Bridge) photoRequestLists() (request, all, more []string) {
	request = b.PhotoRequestWords
	if len(request) == 0 {
		request = defaultPhotoRequestWords
	}
	all = b.PhotoAllWords
	if len(all) == 0 {
		all = defaultPhotoAllWords
	}
	more = b.PhotoMoreWords
	if len(more) == 0 {
		more = defaultPhotoMoreWords
	}
	return request, all, more
}

// photoRequestFor returns the configured photo mode for one user message.
func (b *Bridge) photoRequestFor(text string) string {
	request, all, more := b.photoRequestLists()
	return detectPhotoRequest(text, request, all, more)
}

func (b *Bridge) wantsPhoto(text string) bool {
	return b.photoRequestFor(text) != bazon.PhotoRequestNone
}

// wantsPhoto is the default-list version used by catalog helpers/tests.
func wantsPhoto(text string) bool {
	return detectPhotoRequest(text, defaultPhotoRequestWords, defaultPhotoAllWords, defaultPhotoMoreWords) != bazon.PhotoRequestNone
}

// photoFollowupOnly reports whether a message consists only of a photo request
// (configured photo wording plus filler) and names no new part/donor details.
// Bazon uses this to continue from the already identified card instead of
// starting a fresh part lookup.
func (b *Bridge) photoFollowupOnly(text string) bool {
	if b.photoRequestFor(text) == bazon.PhotoRequestNone {
		return false
	}
	tokens := strings.Fields(normalizePhotoText(text))
	if len(tokens) == 0 {
		return false
	}
	request, all, more := b.photoRequestLists()
	vocab := make(map[string]struct{})
	for _, list := range [][]string{request, all, more} {
		for _, cue := range list {
			for _, tok := range strings.Fields(normalizePhotoText(cue)) {
				vocab[tok] = struct{}{}
			}
		}
	}
	fillers := map[string]struct{}{
		"все": {}, "еще": {}, "фото": {}, "фотки": {}, "фотографию": {}, "фотографии": {}, "фотография": {},
		"картинку": {}, "картинки": {}, "изображения": {}, "изображение": {}, "снимки": {}, "снимок": {},
		"покажи": {}, "покажите": {}, "дай": {}, "дайте": {}, "пришли": {}, "пришлите": {},
		"скинь": {}, "скиньте": {}, "можно": {}, "а": {}, "ну": {}, "и": {}, "доп": {},
		"дополнительные": {}, "больше": {}, "следующие": {}, "дальше": {}, "есть": {}, "ли": {},
		"же": {}, "те": {}, "эти": {}, "его": {}, "хочу": {}, "увидеть": {}, "посмотреть": {},
		"загрузи": {}, "загрузите": {}, "отправь": {}, "отправьте": {}, "пожалуйста": {},
	}
	hasPhotoCue := false
	for _, tok := range tokens {
		if _, ok := vocab[tok]; ok {
			hasPhotoCue = true
			continue
		}
		if _, ok := fillers[tok]; ok {
			continue
		}
		return false
	}
	return hasPhotoCue
}
