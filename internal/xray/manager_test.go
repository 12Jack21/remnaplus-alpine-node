package xray

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	statscommand "github.com/xtls/xray-core/app/stats/command"
	"google.golang.org/grpc"
)

func TestBuildCommandArgs(t *testing.T) {
	args := BuildCommandArgs("/run/remnawave.sock")

	if len(args) != 4 {
		t.Fatalf("unexpected args: %#v", args)
	}
	if args[0] != "-config" || args[2] != "-format" || args[3] != "json" {
		t.Fatalf("unexpected args: %#v", args)
	}
	if got := args[1]; got != "http+unix:///run/remnawave.sock/internal/get-config" {
		t.Fatalf("unexpected config URL: %s", got)
	}
}

func TestGenerateAPIConfigInjectsRemnawaveAPI(t *testing.T) {
	config := generateAPIConfig(map[string]any{
		"inbounds": []any{map[string]any{"tag": "public"}},
		"routing": map[string]any{
			"rules": []any{map[string]any{"outboundTag": "direct"}},
		},
	}, "remnanode-xtls-test", TorrentBlockerOptions{})

	inbounds, ok := config["inbounds"].([]any)
	if !ok || len(inbounds) != 2 {
		t.Fatalf("expected API inbound plus original inbound, got %#v", config["inbounds"])
	}
	apiInbound, ok := inbounds[0].(map[string]any)
	if !ok {
		t.Fatalf("unexpected API inbound type: %#v", inbounds[0])
	}
	if apiInbound["tag"] != apiInboundTag || apiInbound["listen"] != "@remnanode-xtls-test" || apiInbound["protocol"] != "tunnel" {
		t.Fatalf("unexpected API inbound: %#v", apiInbound)
	}
	if _, ok := config["stats"].(map[string]any); !ok {
		t.Fatalf("expected stats object")
	}

	api, ok := config["api"].(map[string]any)
	if !ok || api["tag"] != apiTag {
		t.Fatalf("expected API model, got %#v", config["api"])
	}

	routing, ok := config["routing"].(map[string]any)
	if !ok {
		t.Fatalf("expected routing object")
	}
	rules, ok := routing["rules"].([]any)
	if !ok || len(rules) != 2 {
		t.Fatalf("expected injected routing rule plus original rules, got %#v", routing["rules"])
	}
}

func TestStartStoresFullConfigWhenCommandFails(t *testing.T) {
	manager, err := NewManager(Options{
		XrayBin:            "definitely-missing-rw-core",
		GeoDir:             "/tmp",
		LogDir:             t.TempDir(),
		InternalSocketPath: "/run/remnawave.sock",
		InternalRESTToken:  "token"})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	response := manager.Start(context.Background(), StartRequest{
		XrayConfig: map[string]any{
			"inbounds": []any{"one"},
		},
	})

	if response.IsStarted {
		t.Fatal("start with missing rw-core must not report Xray as started")
	}
	if response.Error == nil || !strings.Contains(*response.Error, "start rw-core") {
		t.Fatalf("expected start error, got %#v", response.Error)
	}

	config := manager.CurrentConfig()
	inbounds, ok := config["inbounds"].([]any)
	if !ok || len(inbounds) != 2 {
		t.Fatalf("expected generated config to be saved, got %#v", config)
	}
}

func TestStopClearsConfig(t *testing.T) {
	manager, err := NewManager(Options{
		XrayBin:            "definitely-missing-rw-core",
		GeoDir:             "/tmp",
		LogDir:             t.TempDir(),
		InternalSocketPath: "/run/remnawave.sock",
		InternalRESTToken:  "token"})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	manager.Start(context.Background(), StartRequest{XrayConfig: map[string]any{"a": "b"}})
	manager.Stop(true)

	if len(manager.CurrentConfig()) != 0 {
		t.Fatalf("expected config to be cleared")
	}
}

func TestCurrentConfigJSONCachedAndCleared(t *testing.T) {
	manager, err := NewManager(Options{
		XrayBin:            "definitely-missing-rw-core",
		GeoDir:             "/tmp",
		LogDir:             t.TempDir(),
		InternalSocketPath: "/run/remnawave.sock",
		InternalRESTToken:  "token"})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	if got := string(manager.CurrentConfigJSON()); got != "{}" {
		t.Fatalf("expected empty object before start, got %s", got)
	}

	manager.Start(context.Background(), StartRequest{XrayConfig: map[string]any{
		"inbounds": []any{map[string]any{"tag": "public"}},
	}})

	raw := manager.CurrentConfigJSON()
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("cached JSON must be valid: %v", err)
	}
	if _, ok := decoded["inbounds"]; !ok {
		t.Fatalf("expected inbounds in cached JSON, got %s", raw)
	}

	manager.Stop(true)
	if got := string(manager.CurrentConfigJSON()); got != "{}" {
		t.Fatalf("expected cache cleared after stop, got %s", got)
	}
}

func TestStopWithoutClearPersistKeepsLastStart(t *testing.T) {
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

	req := StartRequest{XrayConfig: map[string]any{"a": "b"}}
	if err := savePersistedStart(dir, req); err != nil {
		t.Fatalf("save: %v", err)
	}

	manager.Stop(false)

	if _, err := os.Stat(filepath.Join(dir, persistedStartFile)); err != nil {
		t.Fatalf("expected persisted file to remain after shutdown stop: %v", err)
	}
}

func TestStopFalseFlushesLastStartRequest(t *testing.T) {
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

	req := StartRequest{
		XrayConfig: map[string]any{"inbounds": []any{"one"}},
		Internals: StartInternals{
			Hashes: ConfigHash{EmptyConfig: "abc"},
		},
	}
	manager.persistStartRequest(req)
	if err := os.Remove(filepath.Join(dir, persistedStartFile)); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove persisted file: %v", err)
	}

	manager.Stop(false)

	if _, err := os.Stat(filepath.Join(dir, persistedStartFile)); err != nil {
		t.Fatalf("expected shutdown flush to recreate persisted file: %v", err)
	}
}

func TestParseVersionLine(t *testing.T) {
	raw := "Xray 26.3.27 (Xray, Penetrates Everything.) d2758a0 (go1.26.1 linux/amd64)\nA unified platform..."
	if got := parseVersionLine(raw); got != "26.3.27" {
		t.Fatalf("parseVersionLine() = %q, want 26.3.27", got)
	}

	t.Setenv("XRAY_CORE_VERSION", "v26.3.27")
	if got := parseVersionLine("ignored"); got != "26.3.27" {
		t.Fatalf("XRAY_CORE_VERSION override = %q, want 26.3.27", got)
	}
}

func TestReadinessRequiresCurrentProcess(t *testing.T) {
	p := &processState{}
	m := &Manager{process: p}
	if !m.processAliveLocked(p) {
		t.Fatal("current process rejected")
	}
	m.process = &processState{}
	if m.processAliveLocked(p) {
		t.Fatal("replaced process accepted")
	}
	m.process = p
	p.markExited(nil)
	if m.processAliveLocked(p) {
		t.Fatal("exited process accepted")
	}
}

func TestHealthIgnoresSupersededPing(t *testing.T) {
	version := "test"
	p := &processState{}
	m := &Manager{xrayVersion: &version, process: p, runningConfigJSON: "{}"}
	for _, current := range []bool{false, true} {
		got := m.health(func(context.Context) bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.process = &processState{}
			m.xrayOnline = current
			return !current
		})
		if got.XrayInternalStatusCached != current || m.xrayOnline != current {
			t.Fatal("ping for previous core overwrote current health")
		}
	}
}

func TestReadinessStopCancelsProbe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := &Manager{cancelReadiness: cancel}
	if !m.Stop(false).IsStopped || ctx.Err() != context.Canceled {
		t.Fatal("stop did not interrupt pending readiness")
	}
}

func TestHealthCannotPublishProvisionalCore(t *testing.T) {
	version := "test"
	m := &Manager{xrayVersion: &version, process: &processState{}}
	got := m.health(func(context.Context) bool {
		t.Fatal("health ping raced the startup probe")
		return true
	})
	if got.XrayInternalStatusCached || m.xrayOnline {
		t.Fatal("health published an unconfirmed process")
	}
}

func probeInbound(tag string) map[string]any {
	return map[string]any{
		"tag": tag,
		"streamSettings": map[string]any{"realitySettings": map[string]any{
			"dest": tag + ".example:443", "serverNames": []any{nil, tag + ".example", 42},
			"privateKey": "synthetic",
		}},
	}
}

func TestProbeInputsFollowActiveTagsAndOwnNames(t *testing.T) {
	m := &Manager{currentConfig: map[string]any{
		"inbounds":  []any{nil, probeInbound("a"), probeInbound("b"), map[string]any{"tag": "plain"}},
		"outbounds": []any{nil, map[string]any{"tag": "other"}, map[string]any{"tag": "WARP", "protocol": "invalid"}, testWarpOutbound(disabledWarpEndpoint)},
	}}
	if got := m.WarpProbeOutbound(); got != (WarpProbeOutbound{Tag: "WARP", Protocol: "invalid"}) {
		t.Fatalf("first WARP outbound changed: %+v", got)
	}
	m.AddInboundTag("plain")
	m.AddUserToInboundHash("b", "id")
	got := m.ActiveRealityInbounds()
	want := []RealityProbeInbound{{Tag: "b", Dest: "b.example:443", ServerNames: []string{"b.example"}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("active REALITY inbounds = %+v", got)
	}
	got[0].ServerNames[0] = "changed.example"
	if !reflect.DeepEqual(m.ActiveRealityInbounds(), want) {
		t.Fatal("probe mutated manager-owned server names")
	}
	m.RemoveUserFromInboundHash("b", "id")
	if got := m.ActiveRealityInbounds(); len(got) != 0 {
		t.Fatalf("inactive probe inputs = %+v", got)
	}
}

func TestProbeInputsDuringProfileReplacement(t *testing.T) {
	m := &Manager{}
	replace := func(tag string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.currentConfig = map[string]any{
			"inbounds":  []any{probeInbound(tag)},
			"outbounds": []any{testWarpOutbound(tag + ".example:2408")},
		}
		m.resetInboundTags([]string{tag})
	}
	replace("a")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 500; i++ {
			replace("b")
			replace("a")
		}
	}()
	defer func() { <-done }()
	for i := 0; i < 1_000; i++ {
		in := m.ActiveRealityInbounds()
		if len(in) != 1 || len(in[0].ServerNames) != 1 ||
			in[0].Dest != in[0].Tag+".example:443" || in[0].ServerNames[0] != in[0].Tag+".example" {
			t.Fatalf("mixed profile and active tags: %+v", in)
		}
		// The two checks are independent and may legitimately see different profiles.
		out := m.WarpProbeOutbound()
		if out.Tag != "WARP" || out.Protocol != "wireguard" || (out.Endpoint != "a.example:2408" && out.Endpoint != "b.example:2408") {
			t.Fatalf("incomplete WARP input: %+v", out)
		}
	}
}

type diagnosticStatsServer struct {
	statscommand.UnimplementedStatsServiceServer
}

func (diagnosticStatsServer) GetSysStats(context.Context, *statscommand.SysStatsRequest) (*statscommand.SysStatsResponse, error) {
	return &statscommand.SysStatsResponse{}, nil
}

func TestProbeInputsAfterSameHashApply(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Xray's abstract Unix socket requires Linux")
	}
	dir := t.TempDir()
	m, err := NewManager(Options{XrayBin: filepath.Join(dir, "missing-core"), GeoDir: dir, LogDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", "@"+m.xtlsSocket)
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	statscommand.RegisterStatsServiceServer(server, diagnosticStatsServer{})
	go server.Serve(listener)
	defer server.Stop()

	// Simulate the core that read the earlier config. A restart would fail.
	hashes := ConfigHash{EmptyConfig: "same", Inbounds: []InboundHash{{Tag: "a", Hash: NewHashedSet().Hash64String()}}}
	m.currentConfig = map[string]any{"inbounds": []any{map[string]any{"tag": "a"}}}
	m.extractUsersFromConfigLocked(hashes, m.currentConfig)
	m.runningConfigJSON = string(marshalConfigJSON(m.currentConfig))
	running := m.runningConfigJSON
	m.xrayOnline = true
	response := m.Start(context.Background(), StartRequest{
		Internals:  StartInternals{Hashes: hashes},
		XrayConfig: map[string]any{"inbounds": []any{probeInbound("a")}, "outbounds": []any{testWarpOutbound(disabledWarpEndpoint)}},
	})
	if !response.IsStarted || m.runningConfigJSON != running {
		t.Fatal("same-hash apply changed the running snapshot or restarted the core")
	}
	if got := m.ActiveRealityInbounds(); len(got) != 1 || got[0].Dest != "a.example:443" || m.WarpProbeOutbound().Endpoint != disabledWarpEndpoint {
		t.Fatal("probes did not use the newly applied current config")
	}
}

func TestVerifiedSelectorTags(t *testing.T) {
	config := map[string]any{"inbounds": []any{
		map[string]any{"tag": "a", "protocol": "vless"},
		map[string]any{"tag": "b", "protocol": "trojan"},
	}}
	for _, version := range []string{"", "26.6.27", "custom"} {
		if tags := verifiedSelectorTags(version, config); len(tags) != 0 {
			t.Fatalf("unverified version %q enabled tags %v", version, tags)
		}
	}
	if tags := verifiedSelectorTags("26.10.31", config); len(tags) != 1 || tags[0] != "a" {
		t.Fatalf("unexpected verified tags %v", tags)
	}
}

func TestHealthIgnoresLatePingAfterStopTimeout(t *testing.T) {
	version := "test"
	m := &Manager{xrayVersion: &version, process: &processState{}, runningConfigJSON: "{}", xrayOnline: true}
	got := m.health(func(context.Context) bool {
		// A stop timeout leaves the child tracked while retiring its published state.
		m.mu.Lock()
		m.runningConfigJSON = ""
		m.xrayOnline = false
		m.mu.Unlock()
		return true
	})
	if got.XrayInternalStatusCached {
		t.Fatal("late ping republished a stopping child")
	}
}
