package main

import "testing"

func TestNormalizedPhotoURLStripsQueryFragmentAndNormalizesHost(t *testing.T) {
	cases := map[string]string{
		"":    "",
		"   ": "",
		"https://cdn.baz-on.ru/pub/c1884/productphoto/a.jpg":                   "https://cdn.baz-on.ru/pub/c1884/productphoto/a.jpg",
		"https://cdn.baz-on.ru/pub/c1884/productphoto/a.jpg?sig=1":             "https://cdn.baz-on.ru/pub/c1884/productphoto/a.jpg",
		"https://cdn.baz-on.ru/pub/c1884/productphoto/a.jpg#frag":              "https://cdn.baz-on.ru/pub/c1884/productphoto/a.jpg",
		"HTTPS://CDN.Baz-On.ru:443/pub/c1884/productphoto/a.jpg?token=secret":  "https://cdn.baz-on.ru/pub/c1884/productphoto/a.jpg",
		"https://cdn.baz-on.ru:8443/pub/c1884/productphoto/a.jpg?token=secret": "https://cdn.baz-on.ru:8443/pub/c1884/productphoto/a.jpg",
		"http://cdn.baz-on.ru:80/a.jpg?x=1":                                    "http://cdn.baz-on.ru/a.jpg",
		"/relative/a.jpg?token=secret":                                         "/relative/a.jpg",
		"not a url?token=secret":                                               "not a url",
	}
	for raw, want := range cases {
		if got := normalizedPhotoURL(raw); got != want {
			t.Errorf("normalizedPhotoURL(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestPhotoJournalPersistsNormalizedURLsAndHashesPerDialog(t *testing.T) {
	dir := t.TempDir()
	j, err := NewPhotoJournal(dir)
	if err != nil {
		t.Fatalf("NewPhotoJournal: %v", err)
	}
	key := normalizedPhotoURL("https://cdn.baz-on.ru/pub/c1884/productphoto/a.jpg?token=secretA")
	hash := photoContentHash(testPhotoJPEG)
	if j.HasURL("dialog-1", key) || j.Has("dialog-1", key, hash) {
		t.Fatal("empty journal reported a photo as sent")
	}
	if err := j.Record("dialog-1", key, hash); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := j.Record("dialog-1", key, hash); err != nil {
		t.Fatalf("duplicate Record: %v", err)
	}
	if !j.HasURL("dialog-1", key) || !j.Has("dialog-1", key, hash) {
		t.Fatal("recorded photo missing from journal")
	}
	// The same photo content under another URL is also recognized as sent.
	if !j.Has("dialog-1", normalizedPhotoURL("https://cdn.baz-on.ru/pub/c1884/productphoto/other.jpg"), hash) {
		t.Fatal("content hash was not deduplicated within the dialog")
	}
	// Another dialog has its own journal.
	if j.HasURL("dialog-2", key) || j.Has("dialog-2", key, hash) {
		t.Fatal("dialog-1 journal entry leaked into dialog-2")
	}

	// Reopen from disk: the normalized URL (without query signature) and hash
	// survive a process restart.
	j2, err := NewPhotoJournal(dir)
	if err != nil {
		t.Fatalf("NewPhotoJournal reopen: %v", err)
	}
	if !j2.HasURL("dialog-1", key) || !j2.Has("dialog-1", key, hash) {
		t.Fatal("journal entry did not survive reopen")
	}
	// A fresh signed query for the same URL still matches after reopen.
	if !j2.HasURL("dialog-1", normalizedPhotoURL("https://cdn.baz-on.ru/pub/c1884/productphoto/a.jpg?token=secretB")) {
		t.Fatal("normalized URL with a new query did not match after reopen")
	}
	if j2.HasURL("dialog-1", "https://cdn.baz-on.ru/pub/c1884/productphoto/b.jpg") {
		t.Fatal("unrelated URL reported as sent")
	}

	for _, tc := range []struct{ key, hash string }{{"", hash}, {key, ""}, {"   ", hash}, {key, "  "}} {
		if err := j2.Record("dialog-1", tc.key, tc.hash); err == nil {
			t.Fatalf("Record(%q, %q) succeeded, want validation error", tc.key, tc.hash)
		}
	}
}
