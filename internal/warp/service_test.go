package warp

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/12Jack21/remnaplus-alpine-node/internal/xray"
)

func TestCheckWithoutConfigReportsNotConfigured(t *testing.T) {
	manager, err := xray.NewManager(xray.Options{
		XrayBin:            "definitely-missing-rw-core",
		GeoDir:             t.TempDir(),
		LogDir:             t.TempDir(),
		InternalSocketPath: "/run/remnawave.sock",
		InternalRESTToken:  "token",
	})
	if err != nil {
		t.Fatal(err)
	}
	result := NewService(manager, 61001).Check(context.Background())
	if result.State != "not-configured" || result.Reason == nil || *result.Reason != "warp-outbound-missing" {
		t.Fatalf("unexpected result: %#v", result)
	}
}

func TestCheckUsesCurrentWarpAfterFailedStartAndStop(t *testing.T) {
	dir := t.TempDir()
	m, err := xray.NewManager(xray.Options{XrayBin: filepath.Join(dir, "missing-core"), LogDir: dir, GeoDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(m, 0)
	ctx := context.Background()
	check := func(state, reason, observed string) {
		t.Helper()
		got := service.Check(ctx)
		if _, err := time.Parse(time.RFC3339Nano, got.CheckedAt); err != nil ||
			got.Target != targetURL || got.LatencyMS != nil || got.State != state || got.Reason == nil || *got.Reason != reason ||
			(observed == "") != (got.ObservedWARP == nil) || got.ObservedWARP != nil && *got.ObservedWARP != observed {
			t.Fatalf("expected %s/%s, got %+v", state, reason, got)
		}
	}
	for _, endpoint := range []string{"warp-is-disabled-on-this-remnanode.invalid:9", "192.0.2.1:2408"} {
		outbound := map[string]any{
			"tag": "WARP", "protocol": "wireguard",
			"settings": map[string]any{
				"address": []any{"172.16.0.2/32"}, "reserved": []any{1, 2, 3},
				"peers": []any{map[string]any{"endpoint": endpoint}},
			},
		}
		if m.Start(ctx, xray.StartRequest{XrayConfig: map[string]any{"outbounds": []any{outbound}}}).IsStarted {
			t.Fatal("missing core unexpectedly started")
		}
		if endpoint == "192.0.2.1:2408" {
			check("unusable", "xray-not-running", "")
		} else {
			check("disabled", "warp-disabled", "off")
		}
	}
	m.Stop(true)
	check("not-configured", "warp-outbound-missing", "")
}
