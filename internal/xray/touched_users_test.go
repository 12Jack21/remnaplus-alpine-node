package xray

import (
	"os"
	"path/filepath"
	"testing"
)

func clientConfig() map[string]any {
	return map[string]any{
		"inbounds": []any{
			map[string]any{
				"tag": "vless-a",
				"settings": map[string]any{"clients": []any{
					map[string]any{"id": "uuid-1", "email": "1"},
					map[string]any{"id": "uuid-2", "email": "2"},
				}},
			},
			map[string]any{
				"tag": "trojan-b",
				"settings": map[string]any{"clients": []any{
					map[string]any{"password": "p1", "email": "1"},
					map[string]any{"password": "p3", "email": "3"},
				}},
			},
		},
	}
}

func emails(config map[string]any, tag string) []string {
	var out []string
	for _, item := range config["inbounds"].([]any) {
		inbound := item.(map[string]any)
		if inbound["tag"] != tag {
			continue
		}
		for _, client := range inbound["settings"].(map[string]any)["clients"].([]any) {
			out = append(out, client.(map[string]any)["email"].(string))
		}
	}
	return out
}

func TestRestoreDropsUsersChangedAfterLastStart(t *testing.T) {
	dir := t.TempDir()
	manager, err := NewManager(Options{
		XrayBin:            "definitely-missing-rw-core",
		GeoDir:             "/tmp",
		LogDir:             t.TempDir(),
		DataDir:            dir,
		InternalSocketPath: "/run/remnawave.sock",
		InternalRESTToken:  "token"})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// User 1 lost inbound trojan-b after the last start; it is recorded once.
	manager.recordTouchedUser("trojan-b", "1")
	manager.recordTouchedUser("trojan-b", "1")
	touched, err := loadTouchedUsers(dir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	config := clientConfig()
	if dropped := stripTouchedClients(config, touched); dropped != 1 {
		t.Fatalf("expected 1 dropped client, got %d", dropped)
	}
	if got := emails(config, "trojan-b"); len(got) != 1 || got[0] != "3" {
		t.Fatalf("user 1 must not come back on trojan-b: %v", got)
	}
	if got := emails(config, "vless-a"); len(got) != 2 {
		t.Fatalf("untouched inbound must keep its clients: %v", got)
	}

	// A full Panel start makes the saved request current again.
	manager.persistStartRequest(StartRequest{XrayConfig: clientConfig()})
	if _, err := os.Stat(filepath.Join(dir, touchedUsersFile)); !os.IsNotExist(err) {
		t.Fatalf("change log must be cleared by a full start: %v", err)
	}
	manager.recordTouchedUser("vless-a", "2")
	manager.Stop(true)
	if _, err := os.Stat(filepath.Join(dir, touchedUsersFile)); !os.IsNotExist(err) {
		t.Fatalf("change log must be cleared by a Panel stop: %v", err)
	}
}

func TestDamagedChangeLogRestoresNoClients(t *testing.T) {
	dir := t.TempDir()
	if err := appendTouchedUser(dir, "vless-a", "1"); err != nil {
		t.Fatalf("append: %v", err)
	}
	file, err := os.OpenFile(filepath.Join(dir, touchedUsersFile), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_, _ = file.WriteString(`{"t":"trojan-b","u"`) // torn final write
	_ = file.Close()

	touched, err := loadTouchedUsers(dir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	config := clientConfig()
	if dropped := stripTouchedClients(config, touched); dropped != 4 {
		t.Fatalf("a damaged log must drop every client, dropped %d", dropped)
	}
}
