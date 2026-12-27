package auditlog

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func BenchmarkAudit(b *testing.B) {
	check := func(b *testing.B, e error) {
		if e != nil {
			b.Fatal(e)
		}
	}
	for _, n := range []int{100, 10000, 40000} {
		path := b.TempDir() + "/access.log"
		s := NewService(path, "")
		slash := "2026/12/01 00:00:00"
		iso := "2026-12-01T00:00:00.000Z"
		for _, prefix := range []string{slash, iso, "invalid"} {
			check(b, os.WriteFile(path, []byte(strings.Repeat(prefix+strings.Repeat("x", 99-len(prefix))+"\n", n)), 0600))
			b.Run(fmt.Sprintf("Metadata%d-%d", n, len(prefix)), func(b *testing.B) {
				for b.Loop() {
					m, e := s.SourceMetadata(SourceAccess)
					check(b, e)
					if (m.LatestTimestamp == nil) != (prefix == "invalid") {
						b.Fatal()
					}
				}
			})
		}
		check(b, os.WriteFile(path, []byte(strings.Repeat(slash+strings.Repeat("x", 99-len(slash))+"\n", n)), 0600))
		zero := int64(0)
		t := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		for _, mode := range []string{"Read", "ReadJSON", "FilterJSON"} {
			req := ChunkRequest{Source: SourceAccess, Offset: &zero}
			if mode == "FilterJSON" {
				req.FromTimestamp = &t
			}
			enc := json.NewEncoder(io.Discard)
			b.Run(fmt.Sprintf("%s%d", mode, n), func(b *testing.B) {
				for b.Loop() {
					chunk, e := s.ReadChunk(req)
					check(b, e)
					if len(chunk.Lines) != n {
						b.Fatal()
					}
					if mode != "Read" {
						check(b, enc.Encode(chunk))
					}
				}
			})
		}
	}
}
