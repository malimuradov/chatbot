package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// botState is the only local persistence the bridge keeps: the ID of the bot it
// registered, so a restart never creates a second bot for the same code.
type botState struct {
	BotID int64 `json:"botId"`
}

// readBotID returns the saved bot ID, or 0 when no state file exists yet.
func readBotID(path string) (int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	var st botState
	if err := json.Unmarshal(data, &st); err != nil {
		return 0, err
	}
	if st.BotID < 0 {
		return 0, errors.New("state file has a negative botId")
	}
	return st.BotID, nil
}

// writeBotID stores the bot ID atomically (write temp file, then rename).
func writeBotID(path string, id int64) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	payload, err := json.MarshalIndent(botState{BotID: id}, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	tmp, err := os.CreateTemp(dir, ".bot-state-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.Write(payload); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil && !errors.Is(err, os.ErrPermission) {
		return err
	}
	return os.Rename(tmpName, path)
}
