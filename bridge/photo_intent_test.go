package main

import (
	"testing"

	"chatbot/bazon"
)

func TestDetectPhotoRequestSeparatesAllMoreAndPreview(t *testing.T) {
	cases := []struct {
		text string
		want string
	}{
		{"Покажи ВСЕ ФОТО", bazon.PhotoRequestAll},
		{"покажи все фотографии, пожалуйста", bazon.PhotoRequestAll},
		{"нужны все фото и ещё фото", bazon.PhotoRequestAll}, // all wins over more
		{"а есть ещё фото?", bazon.PhotoRequestMore},
		{"еще фотки", bazon.PhotoRequestMore},
		{"покажи фото", bazon.PhotoRequestPreview},
		{"как выглядит фара?", bazon.PhotoRequestPreview},
		{"ещё раз посмотреть", bazon.PhotoRequestNone},
		{"здравствуйте", bazon.PhotoRequestNone},
		{"", bazon.PhotoRequestNone},
	}
	for _, tc := range cases {
		if got := detectPhotoRequest(tc.text, defaultPhotoRequestWords, defaultPhotoAllWords, defaultPhotoMoreWords); got != tc.want {
			t.Errorf("detectPhotoRequest(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

func TestPhotoFollowupOnlyRequiresOnlyPhotoWording(t *testing.T) {
	b := &Bridge{}
	cases := map[string]bool{
		"покажи все фото":      true,
		"все фото, пожалуйста": true,
		"ещё фото":             true,
		"можно ещё фото?":      true,
		"покажи все фото: нужна фара левая на донор 1001": false,
		"нужна фара, все фото":                            false,
		"фото заказа":                                     false,
	}
	for text, want := range cases {
		if got := b.photoFollowupOnly(text); got != want {
			t.Errorf("photoFollowupOnly(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestPhotoRequestCustomListsReplaceDefaults(t *testing.T) {
	b := &Bridge{
		PhotoRequestWords: []string{"снимок"},
		PhotoAllWords:     []string{"все снимки"},
		PhotoMoreWords:    []string{"ещё снимки"},
	}
	if got := b.photoRequestFor("покажи все фото"); got != bazon.PhotoRequestNone {
		t.Fatalf("default all-photo cue still matched custom lists: %q", got)
	}
	if got := b.photoRequestFor("пришли снимок"); got != bazon.PhotoRequestPreview {
		t.Fatalf("custom preview cue = %q", got)
	}
	if got := b.photoRequestFor("давай все снимки"); got != bazon.PhotoRequestAll {
		t.Fatalf("custom all cue = %q", got)
	}
	if got := b.photoRequestFor("нужны ещё снимки"); got != bazon.PhotoRequestMore {
		t.Fatalf("custom more cue = %q", got)
	}
	if !b.photoFollowupOnly("покажи все снимки") {
		t.Fatal("custom follow-up cue was not recognized as photo-only")
	}
}
