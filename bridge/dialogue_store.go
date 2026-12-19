package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Dialog history and state are stored on disk so a restart never loses an
// unanswered client message and never resends a part that was already sent.
//
//   <data>/dialogs/<safe dialog id>.jsonl  — durable message history
//   <data>/sessions/<safe dialog id>.json  — current draft, pending batch, timers
//
// The history file is the human-readable contract required by the task: one
// JSON object per line with id, role, text, time, status and draft_id.

const (
	historyRoleClient = "client"
	historyRoleBot    = "bot"
	historyRoleAdmin  = "admin"

	historyStatusUnanswered = "unanswered"
	historyStatusAnswered   = "answered"
)

// HistoryEntry is one durable dialog message.
type HistoryEntry struct {
	ID       string    `json:"id"`
	Role     string    `json:"role"`
	Text     string    `json:"text"`
	Time     time.Time `json:"time"`
	Status   string    `json:"status"`
	DraftID  string    `json:"draft_id,omitempty"`
	PartID   string    `json:"part_id,omitempty"`
	EventID  int64     `json:"event_id,omitempty"`
	Message  int64     `json:"message_id,omitempty"`
	AuthorID int64     `json:"author_id,omitempty"`
}

// HistoryStore owns data/dialogs/<id>.jsonl files.
type HistoryStore struct {
	dir string

	mu      sync.Mutex
	entries map[string][]HistoryEntry
	loaded  map[string]bool
}

// NewHistoryStore creates <dataDir>/dialogs if needed.
func NewHistoryStore(dataDir string) (*HistoryStore, error) {
	dataDir = strings.TrimSpace(dataDir)
	if dataDir == "" {
		return nil, errors.New("dialog data dir is empty")
	}
	dir := filepath.Join(dataDir, "dialogs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create dialog history dir: %w", err)
	}
	return &HistoryStore{
		dir:     dir,
		entries: make(map[string][]HistoryEntry),
		loaded:  make(map[string]bool),
	}, nil
}

// safeDialogFile maps a Bitrix dialogId to a single safe filename. Normal ids
// ("chat87", "1") stay readable; anything else is sanitized and suffixed with a
// hash so two ids can never share a file.
func safeDialogFile(dialogID string) string {
	id := strings.TrimSpace(dialogID)
	if id == "" {
		id = "empty"
	}
	ok := true
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			continue
		}
		ok = false
		break
	}
	if ok && id != "." && id != ".." && !strings.HasPrefix(id, ".") && len(id) <= 80 {
		return id
	}
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 48 {
			break
		}
	}
	sum := sha256.Sum256([]byte(id))
	return b.String() + "-" + hex.EncodeToString(sum[:6])
}

func (s *HistoryStore) historyPath(dialogID string) string {
	return filepath.Join(s.dir, safeDialogFile(dialogID)+".jsonl")
}

func (s *HistoryStore) loadLocked(dialogID string) error {
	if s.loaded[dialogID] {
		return nil
	}
	s.loaded[dialogID] = true
	f, err := os.Open(s.historyPath(dialogID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open dialog history: %w", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	var out []HistoryEntry
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e HistoryEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			// One damaged line must not hide the rest of the dialog.
			continue
		}
		if e.ID == "" || e.Role == "" {
			continue
		}
		if e.Time.IsZero() {
			e.Time = time.Now().UTC()
		}
		if e.Status == "" {
			e.Status = historyStatusAnswered
		}
		out = append(out, e)
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("read dialog history: %w", err)
	}
	s.entries[dialogID] = out
	return nil
}

// appendLocked is the single persistence path for history mutations.
func (s *HistoryStore) appendLocked(dialogID string, e HistoryEntry) (HistoryEntry, error) {
	if err := s.loadLocked(dialogID); err != nil {
		return e, err
	}
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	if e.Status == "" {
		e.Status = historyStatusAnswered
	}
	s.entries[dialogID] = append(s.entries[dialogID], e)
	if err := s.persistLocked(dialogID); err != nil {
		return e, err
	}
	return e, nil
}

// AddClient stores one unanswered client message. If the same message id is
// already present it is not appended twice and duplicate=true is returned.
func (s *HistoryStore) AddClient(dialogID string, e HistoryEntry) (entry HistoryEntry, duplicate bool, err error) {
	if s == nil {
		return e, false, errors.New("history store is nil")
	}
	if strings.TrimSpace(e.ID) == "" {
		return e, false, errors.New("client history entry requires id")
	}
	e.Role = historyRoleClient
	e.Status = historyStatusUnanswered
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(dialogID); err != nil {
		return e, false, err
	}
	for _, old := range s.entries[dialogID] {
		if old.Role == historyRoleClient && old.ID == e.ID {
			return old, true, nil
		}
	}
	s.entries[dialogID] = append(s.entries[dialogID], e)
	if err := s.persistLocked(dialogID); err != nil {
		// Keep memory consistent with disk: remove the failed append.
		s.entries[dialogID] = s.entries[dialogID][:len(s.entries[dialogID])-1]
		return e, false, err
	}
	return e, false, nil
}

// AddReply appends a bot/admin part and marks the covered client messages
// answered. The caller must have actually delivered the part before calling
// this; answered status is never set for a draft that was not sent.
func (s *HistoryStore) AddReply(dialogID string, entry HistoryEntry, covers []string) error {
	if s == nil {
		return errors.New("history store is nil")
	}
	entry.Role = strings.TrimSpace(entry.Role)
	if entry.Role != historyRoleAdmin {
		entry.Role = historyRoleBot
	}
	entry.Status = historyStatusAnswered
	if entry.Time.IsZero() {
		entry.Time = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(dialogID); err != nil {
		return err
	}
	s.entries[dialogID] = append(s.entries[dialogID], entry)
	want := make(map[string]struct{}, len(covers))
	for _, id := range covers {
		want[id] = struct{}{}
	}
	for i := range s.entries[dialogID] {
		e := &s.entries[dialogID][i]
		if e.Role != historyRoleClient || e.Status != historyStatusUnanswered {
			continue
		}
		if _, ok := want[e.ID]; ok {
			e.Status = historyStatusAnswered
			if entry.DraftID != "" {
				e.DraftID = entry.DraftID
			}
		}
	}
	if err := s.persistLocked(dialogID); err != nil {
		// The reply was delivered; report the persistence error but keep the
		// in-memory entries so the rest of this process does not resend them.
		return err
	}
	return nil
}

// MarkAnswered flips the covered unanswered client entries to answered and
// records the draft id that answered them.
func (s *HistoryStore) MarkAnswered(dialogID, draftID string, covers []string) error {
	if s == nil || len(covers) == 0 {
		return nil
	}
	want := make(map[string]struct{}, len(covers))
	for _, id := range covers {
		want[id] = struct{}{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(dialogID); err != nil {
		return err
	}
	changed := false
	for i := range s.entries[dialogID] {
		e := &s.entries[dialogID][i]
		if e.Role != historyRoleClient || e.Status != historyStatusUnanswered {
			continue
		}
		if _, ok := want[e.ID]; ok {
			e.Status = historyStatusAnswered
			if draftID != "" {
				e.DraftID = draftID
			}
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return s.persistLocked(dialogID)
}

// List returns a copy of the dialog's history.
func (s *HistoryStore) List(dialogID string) []HistoryEntry {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(dialogID); err != nil {
		return nil
	}
	return append([]HistoryEntry(nil), s.entries[dialogID]...)
}

// HasClient reports whether a client message with this id already exists. It is
// used together with the in-memory deduper so a duplicate event after a restart
// is still recognized.
func (s *HistoryStore) HasClient(dialogID, id string) bool {
	if s == nil || strings.TrimSpace(id) == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(dialogID); err != nil {
		return false
	}
	for _, e := range s.entries[dialogID] {
		if e.Role == historyRoleClient && e.ID == id {
			return true
		}
	}
	return false
}

// IsAnswered reports whether the client message id exists and is answered.
func (s *HistoryStore) IsAnswered(dialogID, id string) bool {
	if s == nil || strings.TrimSpace(id) == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(dialogID); err != nil {
		return false
	}
	for _, e := range s.entries[dialogID] {
		if e.Role == historyRoleClient && e.ID == id {
			return e.Status == historyStatusAnswered
		}
	}
	return false
}

// AllAnswered reports whether every given client message id exists and is
// answered. It is used on restart to detect a part whose delivery was already
// recorded in history.
func (s *HistoryStore) AllAnswered(dialogID string, ids []string) bool {
	if s == nil || len(ids) == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(dialogID); err != nil {
		return false
	}
	for _, id := range ids {
		found := false
		for _, e := range s.entries[dialogID] {
			if e.Role == historyRoleClient && e.ID == id {
				if e.Status != historyStatusAnswered {
					return false
				}
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// AnsweredContext returns up to max latest answered messages in chronological
// order. Only answered client messages and replies to them are included.
func (s *HistoryStore) AnsweredContext(dialogID string, max int) []HistoryEntry {
	if s == nil || max <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(dialogID); err != nil {
		return nil
	}
	var out []HistoryEntry
	for i := len(s.entries[dialogID]) - 1; i >= 0 && len(out) < max; i-- {
		e := s.entries[dialogID][i]
		if e.Status != historyStatusAnswered {
			continue
		}
		if e.Role == historyRoleClient || e.Role == historyRoleBot || e.Role == historyRoleAdmin {
			out = append(out, e)
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

func (s *HistoryStore) persistLocked(dialogID string) error {
	data := make([]byte, 0, 256*len(s.entries[dialogID]))
	for _, e := range s.entries[dialogID] {
		line, err := json.Marshal(e)
		if err != nil {
			return fmt.Errorf("encode history entry: %w", err)
		}
		data = append(data, line...)
		data = append(data, '\n')
	}
	return writeFileAtomic(s.historyPath(dialogID), data, 0o644)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	cleanup = false
	return nil
}

// SessionStore persists per-dialog state as one JSON file.
type SessionStore struct {
	dir string

	mu sync.Mutex
}

func NewSessionStore(dataDir string) (*SessionStore, error) {
	dataDir = strings.TrimSpace(dataDir)
	if dataDir == "" {
		return nil, errors.New("dialog data dir is empty")
	}
	dir := filepath.Join(dataDir, "sessions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create dialog sessions dir: %w", err)
	}
	return &SessionStore{dir: dir}, nil
}

func (s *SessionStore) sessionPath(dialogID string) string {
	return filepath.Join(s.dir, safeDialogFile(dialogID)+".json")
}

func (s *SessionStore) Save(sess *DialogSession) error {
	if s == nil || sess == nil {
		return errors.New("session store is nil")
	}
	data, err := json.MarshalIndent(sess, "", "  ")
	if err != nil {
		return fmt.Errorf("encode dialog session: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeFileAtomic(s.sessionPath(sess.DialogID), append(data, '\n'), 0o600)
}

func (s *SessionStore) LoadAll() ([]*DialogSession, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read dialog sessions: %w", err)
	}
	var out []*DialogSession
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.dir, ent.Name()))
		if err != nil {
			continue
		}
		var sess DialogSession
		if err := json.Unmarshal(data, &sess); err != nil || strings.TrimSpace(sess.DialogID) == "" {
			continue
		}
		out = append(out, &sess)
	}
	return out, nil
}

// EngineSettings is persisted alongside sessions (global manual mode and
// default delay override from the panel).
type EngineSettings struct {
	ManualOnly      bool `json:"manual_only"`
	DefaultDelaySec int  `json:"default_delay_s,omitempty"`
	DefaultDelaySet bool `json:"default_delay_set,omitempty"`
}

func settingsPath(dataDir string) string {
	return filepath.Join(strings.TrimSpace(dataDir), "settings.json")
}

func loadEngineSettings(dataDir string) (EngineSettings, error) {
	var st EngineSettings
	data, err := os.ReadFile(settingsPath(dataDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return st, nil
		}
		return st, err
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return EngineSettings{}, err
	}
	return st, nil
}

func saveEngineSettings(dataDir string, st EngineSettings) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(settingsPath(dataDir), append(data, '\n'), 0o644)
}
