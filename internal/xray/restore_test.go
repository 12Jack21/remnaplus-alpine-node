package xray

import (
	"context"
	"os"
	"testing"
)

func TestBootOrdering(t *testing.T) {
	for _, action := range []string{"apply", "stop", "shutdown"} {
		t.Run(action, func(t *testing.T) {
			m, record := spliceManager(t)
			old := StartRequest{XrayConfig: clientConfig()}
			if err := savePersistedStart(m.dataDir, old); err != nil {
				t.Fatal(err)
			}
			m.startProcessing = true
			if m.restoreAttempt(context.Background(), old) {
				t.Fatal("busy attempt should retry")
			}
			m.startProcessing = false
			switch action {
			case "apply":
				m.persistStartRequest(StartRequest{XrayConfig: map[string]any{"inbounds": []any{}}})
			case "stop":
				m.Stop(true)
			case "shutdown":
				m.Stop(false)
			}
			if !m.restoreAttempt(context.Background(), old) {
				t.Fatal("superseded attempt must terminate")
			}
			if _, err := os.Stat(record); !os.IsNotExist(err) {
				t.Fatal("unexpected stale core start")
			}
			saved, err := loadPersistedStart(m.dataDir)
			if err != nil || (saved == nil) != (action == "stop") {
				t.Fatalf("unexpected persistence after %s: %v", action, err)
			}
			if action == "apply" && len(saved.XrayConfig["inbounds"].([]any)) != 0 {
				t.Fatal("new config overwritten")
			}
		})
	}
}
