package xray

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const persistedStartFile = "last-start.json"

func savePersistedStart(dataDir string, req StartRequest) error {
	if dataDir == "" {
		return nil
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}

	payload, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("marshal start request: %w", err)
	}

	target := filepath.Join(dataDir, persistedStartFile)
	temp := target + ".tmp"
	if err := os.WriteFile(temp, payload, 0o600); err != nil {
		return fmt.Errorf("write temp start state: %w", err)
	}
	if err := os.Rename(temp, target); err != nil {
		_ = os.Remove(temp)
		return fmt.Errorf("rename start state: %w", err)
	}
	return nil
}

func loadPersistedStart(dataDir string) (*StartRequest, error) {
	if dataDir == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, persistedStartFile))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read start state: %w", err)
	}
	var req StartRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, fmt.Errorf("parse start state: %w", err)
	}
	if len(req.XrayConfig) == 0 {
		return nil, nil
	}
	req.Internals.ForceRestart = false
	return &req, nil
}

func clearPersistedStart(dataDir string) error {
	if dataDir == "" {
		return nil
	}
	err := os.Remove(filepath.Join(dataDir, persistedStartFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// touchedUsersFile lists every (inbound tag, user) the Panel added or removed after the
// last full start. last-start.json still holds that start's client lists, so on a reboot
// those entries are stale: a removed user would come back, and a rotated credential would
// return to its revoked value. RestoreOnBoot drops them; the Panel re-adds current users.
const touchedUsersFile = "touched-since-start.log"

type touchedUser struct {
	Tag      string `json:"t"`
	Username string `json:"u"`
}

func appendTouchedUser(dataDir, tag, username string) error {
	if dataDir == "" {
		return nil
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	line, err := json.Marshal(touchedUser{Tag: tag, Username: username})
	if err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(dataDir, touchedUsersFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open touched users log: %w", err)
	}
	defer file.Close()
	if _, err := file.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("append touched user: %w", err)
	}
	return nil
}

// loadTouchedUsers returns tag -> usernames. A line it cannot parse marks every user on
// every tag as touched ("*"), so a damaged log never restores stale clients.
func loadTouchedUsers(dataDir string) (map[string]map[string]struct{}, error) {
	touched := make(map[string]map[string]struct{})
	if dataDir == "" {
		return touched, nil
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, touchedUsersFile))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return touched, nil
		}
		return nil, fmt.Errorf("read touched users log: %w", err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry touchedUser
		if err := json.Unmarshal([]byte(line), &entry); err != nil || entry.Tag == "" || entry.Username == "" {
			// A torn final write after a power loss is the usual cause; fail closed.
			return map[string]map[string]struct{}{"*": {"*": {}}}, nil
		}
		if touched[entry.Tag] == nil {
			touched[entry.Tag] = make(map[string]struct{})
		}
		touched[entry.Tag][entry.Username] = struct{}{}
	}
	return touched, nil
}

func clearTouchedUsers(dataDir string) error {
	if dataDir == "" {
		return nil
	}
	err := os.Remove(filepath.Join(dataDir, touchedUsersFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// stripTouchedClients removes clients whose email names a touched user from the matching
// inbounds and returns how many it removed.
func stripTouchedClients(config map[string]any, touched map[string]map[string]struct{}) int {
	_, everything := touched["*"]
	inbounds, ok := config["inbounds"].([]any)
	if !ok {
		return 0
	}
	removed := 0
	for _, item := range inbounds {
		inbound, ok := item.(map[string]any)
		if !ok {
			continue
		}
		tag, _ := inbound["tag"].(string)
		users := touched[tag]
		if !everything && len(users) == 0 {
			continue
		}
		settings, ok := inbound["settings"].(map[string]any)
		if !ok {
			continue
		}
		clients, ok := settings["clients"].([]any)
		if !ok {
			continue
		}
		kept := make([]any, 0, len(clients))
		for _, entry := range clients {
			client, ok := entry.(map[string]any)
			email, _ := client["email"].(string)
			if ok && email != "" {
				if _, hit := users[email]; everything || hit {
					removed++
					continue
				}
			}
			kept = append(kept, entry)
		}
		settings["clients"] = kept
	}
	return removed
}
