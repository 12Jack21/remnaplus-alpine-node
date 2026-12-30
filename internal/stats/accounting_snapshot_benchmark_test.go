package stats

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// BenchmarkAccountingJournal uses the real checkpoint, sync and replay paths.
// journal-B is the final file size, not physical device writes.
func BenchmarkAccountingJournal(b *testing.B) {
	for _, n := range []int{10, 1000} {
		counters := make(map[string]int64, n*2)
		for i := range n {
			for _, dir := range []string{"uplink", "downlink"} {
				counters[fmt.Sprintf("user>>>%d>>>traffic>>>%s", i, dir)] = 999999
			}
		}
		for _, mode := range []string{"Ack", "Replay"} {
			b.Run(fmt.Sprintf("%s%d", mode, n), func(b *testing.B) {
				path := filepath.Join(b.TempDir(), "journal.json")
				reader := &accountingReaderStub{generation: "xray-1", counters: counters}
				service := NewAccountingSnapshotService(reader, path)
				ctx := b.Context()
				sample, err := service.Snapshot(ctx, "")
				if err != nil {
					b.Fatal(err)
				}
				// Seed the acknowledged checkpoint and all three counter maps.
				sample, err = service.Snapshot(ctx, sample.SampleID)
				if err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				for b.Loop() {
					ack := ""
					if mode == "Ack" {
						ack = sample.SampleID
					}
					before := sample.SampleID
					sample, err = service.Snapshot(ctx, ack)
					if err != nil || !sample.Pending || (sample.SampleID == before) != (mode == "Replay") {
						b.Fatalf("unexpected %s result: %v", mode, err)
					}
				}
				info, err := os.Stat(path)
				if err != nil {
					b.Fatal(err)
				}
				b.ReportMetric(float64(info.Size()), "journal-B")
			})
		}
	}
}
