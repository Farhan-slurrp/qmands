package model

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"qmands/internal/runner"
)

type historyEntry struct {
	Command   string      `json:"command"`
	Mode      runner.Mode `json:"mode"`
	Status    string      `json:"status"`
	Timestamp time.Time   `json:"timestamp"`
}

type persistedState struct {
	History []historyEntry `json:"history"`
}

func statePath() (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(configDir, "qmands", "state.json"), nil
}

func loadState() (persistedState, error) {
	var s persistedState
	path, err := statePath()
	if err != nil {
		return s, err
	}

	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return s, err
	}

	err = json.Unmarshal(b, &s)
	return s, err
}

func saveState(s persistedState) error {
	path, err := statePath()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}

	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(path, b, 0o644)
}
