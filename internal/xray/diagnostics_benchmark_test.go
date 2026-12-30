package xray_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/12Jack21/remnaplus-alpine-node/internal/snihealth"
	"github.com/12Jack21/remnaplus-alpine-node/internal/warp"
	"github.com/12Jack21/remnaplus-alpine-node/internal/xray"
)

// Keep this fixture usable on the parent revision. A failed spawn retains the
// current config, so neither case needs a running core or a network connection.
func emptyDiagnostics(t testing.TB, userCount int) (*warp.Service, *snihealth.Service) {
	t.Helper()
	dir := t.TempDir()
	m, err := xray.NewManager(xray.Options{
		XrayBin: filepath.Join(dir, "missing-core"), GeoDir: dir, LogDir: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	clients := make([]any, userCount)
	for i := range clients {
		clients[i] = map[string]any{"id": fmt.Sprintf("client-%d", i), "email": fmt.Sprint(i)}
	}
	start := m.Start(context.Background(), xray.StartRequest{
		Internals: xray.StartInternals{Hashes: xray.ConfigHash{
			Inbounds: []xray.InboundHash{{Tag: "main", UsersCount: userCount}},
		}},
		XrayConfig: map[string]any{"inbounds": []any{map[string]any{
			"tag": "main", "protocol": "vless", "settings": map[string]any{"clients": clients},
		}}},
	})
	if start.IsStarted || len(m.InboundTags()) != 1 {
		t.Fatal("fixture did not retain the configured inbound")
	}
	return warp.NewService(m, 0), snihealth.NewService(m, func(context.Context, snihealth.Target) snihealth.Result {
		return snihealth.Result{}
	}, nil)
}

func TestDiagnosticAllocationsIndependentOfUsers(t *testing.T) {
	ctx := context.Background()
	count := func(users int) (float64, float64) {
		w, s := emptyDiagnostics(t, users)
		return testing.AllocsPerRun(5, func() { w.Check(ctx) }),
			testing.AllocsPerRun(5, func() { s.RunActive(ctx) })
	}
	smallWarp, smallSNI := count(10)
	largeWarp, largeSNI := count(10_000)
	// Allow minor runtime noise without tolerating allocations per client.
	if largeWarp > smallWarp+8 || largeSNI > smallSNI+8 {
		t.Fatalf("allocations from 10 to 10,000 users: WARP %.0f -> %.0f, SNI %.0f -> %.0f", smallWarp, largeWarp, smallSNI, largeSNI)
	}
}

func BenchmarkDiagnostics(b *testing.B) {
	ctx := context.Background()
	for _, users := range []int{10, 1_000, 10_000} {
		b.Run(fmt.Sprintf("users=%d", users), func(b *testing.B) {
			w, s := emptyDiagnostics(b, users)
			b.Run("WARP", func(b *testing.B) {
				for b.Loop() {
					if result := w.Check(ctx); result.State != "not-configured" {
						b.Fatal("unexpected WARP state")
					}
				}
			})
			b.Run("SNI", func(b *testing.B) {
				for b.Loop() {
					if results := s.RunActive(ctx); len(results) != 0 {
						b.Fatal("unexpected REALITY target")
					}
				}
			})
		})
	}
}
