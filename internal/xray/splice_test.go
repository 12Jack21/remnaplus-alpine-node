package xray

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// recordingCore is an rw-core stand-in that logs its splice environment and exits, so the
// manager sees a start that never becomes healthy.
func recordingCore(t *testing.T) (bin, record string) {
	t.Helper()
	dir := t.TempDir()
	bin = filepath.Join(dir, "rw-core")
	record = filepath.Join(dir, "starts.log")
	script := "#!/bin/sh\nif [ \"$1\" = version ]; then echo 'Xray 26.3.27'; exit 0; fi\n" +
		"echo \"$XRAY_BUF_SPLICE\" >> '" + record + "'\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, record
}

func spliceManager(t *testing.T) (*Manager, string) {
	t.Helper()
	bin, record := recordingCore(t)
	manager, err := NewManager(Options{
		XrayBin: bin, GeoDir: t.TempDir(), LogDir: t.TempDir(), DataDir: t.TempDir(),
		InternalSocketPath: "/run/remnawave.sock", InternalRESTToken: "token",
	})
	if err != nil {
		t.Fatal(err)
	}
	return manager, record
}

func startsSeen(t *testing.T, record string) string {
	t.Helper()
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(strings.Fields(string(raw)), ",")
}

func TestSpliceDefaultsToOnAndFollowsContainerEnvironment(t *testing.T) {
	manager, _ := spliceManager(t)
	if !manager.SpliceEnabled() {
		t.Fatal("splice must stay on without a choice")
	}
	t.Setenv(spliceEnvVar, "disable")
	manager, _ = spliceManager(t)
	if manager.SpliceEnabled() {
		t.Fatal("an inherited disable must be reported")
	}
}

func TestStartPassesSpliceChoiceToCore(t *testing.T) {
	ctx := context.Background()
	manager, record := spliceManager(t)
	off := false
	response := manager.Start(ctx, StartRequest{
		XrayConfig: map[string]any{"inbounds": []any{}},
		Internals:  StartInternals{SpliceEnabled: &off},
	})
	if response.NodeInformation.SpliceEnabled || manager.SpliceEnabled() {
		t.Fatal("the choice must be kept and reported after a cold start")
	}
	// An older dashboard omits the field: the choice stays.
	manager.Start(ctx, StartRequest{XrayConfig: map[string]any{"inbounds": []any{}}})
	if manager.SpliceEnabled() {
		t.Fatal("an omitted choice must not change the setting")
	}
	if got := startsSeen(t, record); got != "disable,disable" {
		t.Fatalf("core starts saw %q", got)
	}
}

func TestStartRestoresSpliceWhenRunningCoreFailsToRestart(t *testing.T) {
	ctx := context.Background()
	manager, record := spliceManager(t)
	manager.xrayOnline = true
	off := false
	response := manager.Start(ctx, StartRequest{
		XrayConfig: map[string]any{"inbounds": []any{}},
		Internals:  StartInternals{SpliceEnabled: &off},
	})
	if response.IsStarted || !response.NodeInformation.SpliceEnabled || !manager.SpliceEnabled() {
		t.Fatalf("previous splice choice was not restored: %#v", response.NodeInformation)
	}
	if got := startsSeen(t, record); got != "disable,enable" {
		t.Fatalf("core starts saw %q", got)
	}
}

func TestPersistedStartKeepsSpliceChoice(t *testing.T) {
	dir := t.TempDir()
	off := false
	req := StartRequest{XrayConfig: map[string]any{"inbounds": []any{}}, Internals: StartInternals{SpliceEnabled: &off}}
	if err := savePersistedStart(dir, req); err != nil {
		t.Fatal(err)
	}
	restored, err := loadPersistedStart(dir)
	if err != nil || restored == nil || restored.Internals.SpliceEnabled == nil || *restored.Internals.SpliceEnabled {
		t.Fatalf("splice choice lost across a reboot: %#v, %v", restored, err)
	}
}

func TestStopSupersedesDelayedSpliceRollback(t *testing.T) {
	m, record := spliceManager(t)
	origin := m.startOrigin()
	m.Stop(true)
	req := StartRequest{XrayConfig: clientConfig()}
	req.Internals.ForceRestart = true
	if result, _ := m.startOnce(context.Background(), req, origin); result.IsStarted || result.Error == nil {
		t.Fatal("stale rollback admitted")
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatal("stale rollback spawned a process")
	}
	m.Start(context.Background(), req)
	if startsSeen(t, record) == "" {
		t.Fatal("new panel request was not admitted")
	}
}
