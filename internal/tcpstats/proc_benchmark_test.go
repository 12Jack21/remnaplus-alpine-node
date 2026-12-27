package tcpstats

import (
	"fmt"
	"strings"
	"testing"
)

func BenchmarkSockets(b *testing.B) {
	for _, n := range []int{0, 50, 1000, 50000} {
		var sb strings.Builder
		sb.WriteString("sl local_address rem_address st tx_queue\n0: 00000000:01BB 00000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 1 1 0\n")
		for i := 0; i < n; i++ {
			fmt.Fprintf(&sb, "%d: 0100007F:01BB %08X:A000 01 00000000:00000000 00:00000000 00000000 0 0 1 1 0\n", i+1, ((i%4096)<<16)|0x010A)
		}
		raw := sb.String()
		out := strings.ReplaceAll(raw, "0100007F:01BB", "0100007F:F000")
		b.Run(fmt.Sprintf("TCP%d", n), func(b *testing.B) {
			for b.Loop() {
				if ParseProcNetTCPStats(raw).Total != n+1 {
					b.Fatal()
				}
			}
		})
		b.Run(fmt.Sprintf("UDP%d", n), func(b *testing.B) {
			for b.Loop() {
				if ParseProcNetUDPCount(raw) != n+1 {
					b.Fatal()
				}
			}
		})
		b.Run(fmt.Sprintf("Peers%d", n), func(b *testing.B) {
			for b.Loop() {
				if len(ParsePeerConnections([]string{raw})) != min(n, 4096) {
					b.Fatal()
				}
			}
		})
		b.Run(fmt.Sprintf("Out%d", n), func(b *testing.B) {
			for b.Loop() {
				if len(ParsePeerConnections([]string{out})) != 0 {
					b.Fatal()
				}
			}
		})
	}
}

func BenchmarkPeerCardinality(b *testing.B) {
	const rows = 50000
	for _, distinct := range []int{1, 128, rows} {
		for _, step := range []int{1, 10} {
			b.Run(fmt.Sprintf("sources%d-every%d", distinct, step), func(b *testing.B) {
				var data strings.Builder
				for i := 0; i < rows; i++ {
					port := "F000"
					if i%step == 0 {
						port = "01BB"
					}
					fmt.Fprintf(&data, "%d: 0100007F:%s %08X:A000 01\n", i, port, (((i/step)%distinct)<<16)|0x010A)
				}
				input := []string{data.String(), "0: 00000000000000000000000000000000:01BB 00000000000000000000000000000000:0000 0A"}
				for b.Loop() {
					if got := len(ParsePeerConnections(input)); got != min(distinct, rows/step) {
						b.Fatalf("got %d peers", got)
					}
				}
			})
		}
	}
}
