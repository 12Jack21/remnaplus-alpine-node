package tcpstats

import (
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

const procHeader = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode"

func TestDecodeHexIPAddress(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"852C1468":                         "104.20.44.133",
		"00000000000000000000FFFF010200C0": "192.0.2.1",
		"B80D0120000000000000000001000000": "2001:db8:0:0:0:0:0:1",
	}
	for encoded, expected := range tests {
		actual, ok := DecodeHexIPAddress(encoded)
		if !ok {
			t.Fatalf("DecodeHexIPAddress(%q) rejected valid address", encoded)
		}
		if actual != expected {
			t.Fatalf("DecodeHexIPAddress(%q) = %q, want %q", encoded, actual, expected)
		}
	}

	if _, ok := DecodeHexIPAddress("not-an-address"); ok {
		t.Fatal("invalid hex address was accepted")
	}
}

func TestParsePeerConnectionsFiltersAndAggregates(t *testing.T) {
	t.Parallel()

	ipv4 := []string{
		procHeader,
		"0: 1643BACD:01BB 00000000:0000 0A 00000000:00000000 00:00000000 00000000 0",
		"1: 1643BACD:01BB 1A70528C:C552 01 00000000:00000000 00:00000000 00000000 0",
		"2: 1643BACD:01BB 1A70528C:C553 01 00000000:00000000 00:00000000 00000000 0",
		"3: 1643BACD:01BB 1A70528C:C554 06 00000000:00000000 00:00000000 00000000 0",
		"4: 1643BACD:A770 E42F1568:01BB 01 00000000:00000000 00:00000000 00000000 0",
		"5: 1643BACD:01BB 0100007F:620E 01 00000000:00000000 00:00000000 00000000 0",
	}
	ipv6 := []string{
		procHeader,
		"0: 00000000000000000000000000000000:01BB 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000 0",
		"1: 00000000000000000000000000000000:01BB B80D0120000000000000000001000000:C552 01 00000000:00000000 00:00000000 00000000 0",
		"2: 00000000000000000000000000000000:01BB 00000000000000000000FFFF010200C0:C553 01 00000000:00000000 00:00000000 00000000 0",
		"3: 00000000000000000000000000000000:01BB 00000000000000000000000001000000:C554 01 00000000:00000000 00:00000000 00000000 0",
		"4: 00000000000000000000000000000000:01BB 00000000000000000000FFFF0100007F:C555 01 00000000:00000000 00:00000000 00000000 0",
	}

	connections := ParsePeerConnections([]string{joinLines(ipv4), joinLines(ipv6)})
	byIP := make(map[string]PeerConnection, len(connections))
	for _, connection := range connections {
		byIP[connection.SourceIP] = connection
	}

	expected := map[string]PeerConnection{
		"140.82.112.26":        {Established: 2, SourceIP: "140.82.112.26", Total: 3},
		"192.0.2.1":            {Established: 1, SourceIP: "192.0.2.1", Total: 1},
		"2001:db8:0:0:0:0:0:1": {Established: 1, SourceIP: "2001:db8:0:0:0:0:0:1", Total: 1},
	}
	if len(byIP) != len(expected) {
		t.Fatalf("connections = %+v, want exactly %+v", connections, expected)
	}
	for sourceIP, want := range expected {
		if got := byIP[sourceIP]; got != want {
			t.Fatalf("connection %s = %+v, want %+v", sourceIP, got, want)
		}
	}
	if connections[0].SourceIP != "140.82.112.26" {
		t.Fatalf("connections are not sorted by established count: %+v", connections)
	}
}

func TestParsePeerConnectionsRequiresListener(t *testing.T) {
	t.Parallel()

	content := joinLines([]string{
		procHeader,
		"1: 1643BACD:A770 1A70528C:01BB 01 00000000:00000000 00:00000000 00000000 0",
	})
	if got := ParsePeerConnections([]string{content}); len(got) != 0 {
		t.Fatalf("connections = %+v, want empty without a listener", got)
	}
}

func TestParseProcNetTCPStats(t *testing.T) {
	t.Parallel()

	content := joinLines([]string{
		procHeader,
		"0: 0100007F:0035 00000000:0000 0A 00000000:00000000 00:00000000 00000000 0",
		"1: 0100007F:1F90 0100007F:D431 01 00000000:00000000 00:00000000 00000000 0",
		"2: 0100007F:1F91 0100007F:D432 01 00000000:00000000 00:00000000 00000000 0",
		"3: 0100007F:1F92 0100007F:D433 06 00000000:00000000 03:00001770 00000000 0",
	})
	if got := ParseProcNetTCPStats(content); got != (Stats{Established: 2, Total: 4, Listening: 1, TimeWait: 1}) {
		t.Fatalf("stats = %+v, want established=2 total=4 listening=1 timeWait=1", got)
	}
}

func TestParseProcNetUDPCount(t *testing.T) {
	t.Parallel()

	content := joinLines([]string{
		"  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode ref pointer drops",
		"   0: 0100007F:0035 00000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 12345 2 0000000000000000 0",
		"   1: 00000000:14E9 00000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 12346 2 0000000000000000 0",
	})
	if got := ParseProcNetUDPCount(content); got != 2 {
		t.Fatalf("udp sockets = %d, want 2", got)
	}
}

func TestReadPeerConnectionsIgnoresMissingProcFiles(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(t.TempDir(), "missing")
	if got := ReadPeerConnections([]string{missing}); len(got) != 0 {
		t.Fatalf("connections = %+v, want empty for missing proc data", got)
	}
}

func joinLines(lines []string) string {
	result := ""
	for index, line := range lines {
		if index > 0 {
			result += "\n"
		}
		result += line
	}
	return result
}

func TestPeerOrderWithLateListenerAndMappedAliases(t *testing.T) {
	got := ParsePeerConnections([]string{
		"1: 00:01bb 0200000A:01 01\n2: 00:01BB 0100000A:02 01\n3: 00:1bb 0300000A:03 01",
		"4: 00:01BB 0000000000000000FFFF00000200000A:04 06\n5: 00:01BB 00:00 0a",
	})
	want := []PeerConnection{{SourceIP: "10.0.0.2", Established: 1, Total: 2}, {SourceIP: "10.0.0.1", Established: 1, Total: 1}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func FuzzSocketCounts(f *testing.F) {
	for _, s := range []string{"", "sl local remote state", "1: 00:00ff\t00:12\u200301 more\r\n2: 00:ffff 00: 0a", "1: 0:10000 : 06\n2: 0:01:00 0: 01", "0 1:1 : 06"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		var want Stats
		for _, line := range strings.Split(input, "\n") {
			fields := strings.Fields(strings.TrimSpace(line))
			if len(fields) < 4 {
				continue
			}
			local := strings.SplitN(fields[1], ":", 2)
			if len(local) != 2 || len(strings.SplitN(fields[2], ":", 2)) != 2 {
				continue
			}
			if _, err := strconv.ParseUint(local[1], 16, 16); err != nil {
				continue
			}
			want.Total++
			switch strings.ToUpper(fields[3]) {
			case "01":
				want.Established++
			case "06":
				want.TimeWait++
			case "0A":
				want.Listening++
			}
		}
		if got := ParseProcNetTCPStats(input); got != want || ParseProcNetUDPCount(input) != want.Total {
			t.Fatalf("got %+v want %+v", got, want)
		}
	})
}
