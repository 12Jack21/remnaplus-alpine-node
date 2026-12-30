package snihealth

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/12Jack21/remnaplus-alpine-node/internal/xray"
)

type fakeConfigProvider struct {
	inbounds []xray.RealityProbeInbound
}

func (f *fakeConfigProvider) ActiveRealityInbounds() []xray.RealityProbeInbound { return f.inbounds }

func TestRunActiveCurrentConfigAcrossFailedStartTagChangesAndStop(t *testing.T) {
	dir := t.TempDir()
	m, err := xray.NewManager(xray.Options{XrayBin: filepath.Join(dir, "missing-core"), LogDir: dir, GeoDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	config := map[string]any{"inbounds": []any{
		map[string]any{"tag": "a", "streamSettings": map[string]any{"realitySettings": map[string]any{
			"dest": "BÜCHER.example.:8443", "serverNames": []any{1, " bücher.example, XN--BCHER-KVA.example. ", "*.invalid"},
		}}},
		map[string]any{"tag": "bad", "streamSettings": map[string]any{"realitySettings": map[string]any{
			"dest": "https://invalid", "serverNames": []any{"invalid.example"},
		}}},
	}}
	if m.Start(ctx, xray.StartRequest{
		XrayConfig: config,
		Internals:  xray.StartInternals{Hashes: xray.ConfigHash{Inbounds: []xray.InboundHash{{Tag: "bad"}}}},
	}).IsStarted {
		t.Fatal("missing core unexpectedly started")
	}
	service := NewService(m, func(_ context.Context, target Target) Result {
		// Writes must be possible from a probe. The manager lock ends before I/O.
		m.AddInboundTag("other")
		return Result{SNI: target.SNI, InboundTag: target.InboundTag, Dest: target.Dest}
	}, nil)
	if got := service.RunActive(ctx); len(got) != 0 {
		t.Fatalf("unexpected inactive or invalid targets: %+v", got)
	}
	m.AddInboundTag("a")
	got := service.RunActive(ctx)
	if len(got) != 2 || got[0].SNI != "xn--bcher-kva.example" || got[1].SNI != "*.invalid" ||
		got[0].Dest != "BÜCHER.example.:8443" || got[0].InboundTag == nil || *got[0].InboundTag != "a" {
		t.Fatalf("active target order, normalization or deduplication changed: %+v", got)
	}
	m.Stop(true)
	if got := service.RunActive(ctx); len(got) != 0 || len(service.Results()) != 0 {
		t.Fatal("stopped core retained probe targets")
	}
}

func TestServiceCachesOnlyActiveSnapshots(t *testing.T) {
	t.Parallel()

	provider := &fakeConfigProvider{
		inbounds: []xray.RealityProbeInbound{{Tag: "A", Dest: "a.example.com:443", ServerNames: []string{"a.example.com"}}},
	}
	probed := make([]Target, 0)
	service := NewService(provider, func(_ context.Context, target Target) Result {
		probed = append(probed, target)
		return Result{CorrelationID: target.CorrelationID, InboundTag: target.InboundTag, SNI: target.SNI, Dest: target.Dest, Hostname: target.NormalizedSNI, Port: target.Port, Verdict: VerdictUsable, Healthy: true, Checks: []Check{}, Addresses: []Address{}, LatencySamples: []int{}, CheckedAt: time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC)}
	}, time.Now)

	active := service.RunActive(context.Background())
	if len(active) != 1 || active[0].InboundTag == nil || *active[0].InboundTag != "A" {
		t.Fatalf("active results = %+v", active)
	}
	before := service.Results()
	candidates, err := service.RunCandidates(context.Background(), []CandidateTarget{{CorrelationID: "candidate-1", Hostname: "Example.COM.", Port: 8443}})
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || candidates[0].CorrelationID == nil || *candidates[0].CorrelationID != "candidate-1" || candidates[0].InboundTag != nil {
		t.Fatalf("candidate results = %+v", candidates)
	}
	if !reflect.DeepEqual(service.Results(), before) {
		t.Fatal("candidate probe changed active cache")
	}

	provider.inbounds = nil
	if results := service.RunActive(context.Background()); len(results) != 0 || len(service.Results()) != 0 {
		t.Fatalf("empty active results were not published: %+v / %+v", results, service.Results())
	}
}

func TestServiceRejectsInvalidCandidatesAndAggregates(t *testing.T) {
	t.Parallel()

	service := NewService(&fakeConfigProvider{}, func(_ context.Context, target Target) Result {
		verdict := VerdictUsable
		if target.Port == 444 {
			verdict = VerdictWarning
		}
		return Result{CorrelationID: target.CorrelationID, SNI: target.SNI, Dest: target.Dest, Hostname: target.NormalizedSNI, Port: target.Port, Verdict: verdict, Healthy: verdict == VerdictUsable, Checks: []Check{}, Addresses: []Address{}, LatencySamples: []int{}, CheckedAt: time.Now()}
	}, time.Now)

	if _, err := service.RunCandidates(context.Background(), nil); err == nil {
		t.Fatal("empty candidate request succeeded")
	}
	if _, err := service.RunCandidates(context.Background(), []CandidateTarget{{CorrelationID: "bad id", Hostname: "example.com", Port: 443}}); err == nil {
		t.Fatal("invalid correlation ID succeeded")
	}
	results, err := service.RunCandidates(context.Background(), []CandidateTarget{
		{CorrelationID: "one", Hostname: "example.com", Port: 443},
		{CorrelationID: "two", Hostname: "example.com", Port: 444},
	})
	if err != nil {
		t.Fatal(err)
	}
	response := BuildProbeResponse("candidates", results, time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC))
	if response.AggregateVerdict != VerdictWarning || response.Counts.Usable != 1 || response.Counts.Warning != 1 || response.UnhealthyCount != 1 {
		t.Fatalf("response = %+v", response)
	}
}
