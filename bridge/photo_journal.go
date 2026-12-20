package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// PhotoJournal is the durable per-dialog record of successfully uploaded
// product photos. Entries are keyed by the normalized photo URL (without
// query signatures or fragments) plus the SHA-256 hash of the uploaded bytes,
// so repeated "все фото" / "ещё фото" requests and restarts never resend the
// same image. A URL is recorded only after its upload succeeded.
type PhotoJournal struct {
	dir string

	mu     sync.Mutex
	loaded map[string]*photoJournalData
}

type photoJournalData struct {
	urls   map[string]string
	hashes map[string]struct{}
}

type photoJournalDoc struct {
	DialogID string              `json:"dialog_id"`
	Photos   []photoJournalEntry `json:"photos"`
}

type photoJournalEntry struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

// NewPhotoJournal creates the journal directory under the dialog data dir.
func NewPhotoJournal(dataDir string) (*PhotoJournal, error) {
	dataDir = strings.TrimSpace(dataDir)
	if dataDir == "" {
		return nil, errors.New("photo journal data dir is empty")
	}
	dir := filepath.Join(dataDir, "photos")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create photo journal dir: %w", err)
	}
	return &PhotoJournal{dir: dir, loaded: make(map[string]*photoJournalData)}, nil
}

func (j *PhotoJournal) path(dialogID string) string {
	return filepath.Join(j.dir, safeDialogFile(dialogID)+".json")
}

func (j *PhotoJournal) loadLocked(dialogID string) *photoJournalData {
	key := safeDialogFile(dialogID)
	if d, ok := j.loaded[key]; ok {
		return d
	}
	d := &photoJournalData{
		urls:   make(map[string]string),
		hashes: make(map[string]struct{}),
	}
	j.loaded[key] = d
	raw, err := os.ReadFile(j.path(dialogID))
	if err != nil {
		return d
	}
	var doc photoJournalDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return d
	}
	for _, e := range doc.Photos {
		key := strings.TrimSpace(e.URL)
		hash := strings.ToLower(strings.TrimSpace(e.SHA256))
		if key == "" || hash == "" {
			continue
		}
		d.urls[key] = hash
		d.hashes[hash] = struct{}{}
	}
	return d
}

// HasURL reports whether a photo with this normalized URL was already sent to
// the dialog (used to skip it before any download attempt).
func (j *PhotoJournal) HasURL(dialogID, key string) bool {
	if j == nil || strings.TrimSpace(key) == "" {
		return false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	d := j.loadLocked(dialogID)
	_, ok := d.urls[strings.TrimSpace(key)]
	return ok
}

// Has reports whether this normalized URL or this exact content hash was
// already uploaded to the dialog.
func (j *PhotoJournal) Has(dialogID, key, hash string) bool {
	if j == nil {
		return false
	}
	key = strings.TrimSpace(key)
	hash = strings.ToLower(strings.TrimSpace(hash))
	j.mu.Lock()
	defer j.mu.Unlock()
	d := j.loadLocked(dialogID)
	if key != "" {
		if _, ok := d.urls[key]; ok {
			return true
		}
	}
	if hash != "" {
		_, ok := d.hashes[hash]
		return ok
	}
	return false
}

// Record durably adds a successfully uploaded photo to the dialog journal.
func (j *PhotoJournal) Record(dialogID, key, hash string) error {
	if j == nil {
		return errors.New("photo journal is not configured")
	}
	key = strings.TrimSpace(key)
	hash = strings.ToLower(strings.TrimSpace(hash))
	if key == "" || hash == "" {
		return errors.New("photo journal entry requires normalized URL and content hash")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	d := j.loadLocked(dialogID)
	oldHash, hadURL := d.urls[key]
	_, hadHash := d.hashes[hash]
	if hadURL && oldHash == hash {
		return nil
	}
	d.urls[key] = hash
	d.hashes[hash] = struct{}{}
	doc := photoJournalDoc{DialogID: dialogID}
	keys := make([]string, 0, len(d.urls))
	for k := range d.urls {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		doc.Photos = append(doc.Photos, photoJournalEntry{URL: k, SHA256: d.urls[k]})
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err == nil {
		err = writeFileAtomic(j.path(dialogID), append(data, '\n'), 0o600)
	}
	if err != nil {
		// Do not leave an in-memory entry that was not persisted.
		if hadURL {
			d.urls[key] = oldHash
		} else {
			delete(d.urls, key)
		}
		if !hadHash {
			delete(d.hashes, hash)
		}
		return fmt.Errorf("save photo journal: %w", err)
	}
	return nil
}

// normalizedPhotoURL strips query signatures and fragments and normalizes the
// scheme, host case and default port. It never returns raw error details.
func normalizedPhotoURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		if i := strings.IndexAny(raw, "?#"); i >= 0 {
			raw = raw[:i]
		}
		return raw
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port != "" && !((scheme == "https" && port == "443") || (scheme == "http" && port == "80")) {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	clean := url.URL{Scheme: scheme, Host: host, Path: u.Path, RawPath: u.RawPath}
	if u.RawPath != "" && clean.EscapedPath() != u.RawPath {
		clean.RawPath = ""
	}
	return clean.String()
}

func photoContentHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
