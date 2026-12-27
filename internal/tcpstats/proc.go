package tcpstats

import (
	"encoding/hex"
	"fmt"
	"iter"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
)

var procNetTCPFiles = []string{"/proc/net/tcp", "/proc/net/tcp6"}
var procNetUDPFiles = []string{"/proc/net/udp", "/proc/net/udp6"}

const (
	tcpStateEstablished = "01"
	tcpStateTimeWait    = "06"
	tcpStateListen      = "0A"
)

type Stats struct {
	Established int `json:"established"`
	Total       int `json:"total"`
	Listening   int `json:"listening"`
	TimeWait    int `json:"timeWait"`
}

type PeerConnection struct {
	Established int    `json:"established"`
	SourceIP    string `json:"sourceIp"`
	Total       int    `json:"total"`
}

type procRow struct {
	localPort string
	remoteIP  string
	state     string
}

func DecodeHexIPAddress(value string) (string, bool) {
	value = strings.ToUpper(strings.TrimSpace(value))
	if len(value) == 8 {
		bytes, err := hex.DecodeString(value)
		if err != nil {
			return "", false
		}
		return fmt.Sprintf("%d.%d.%d.%d", bytes[3], bytes[2], bytes[1], bytes[0]), true
	}
	if len(value) != 32 {
		return "", false
	}
	if (strings.HasPrefix(value, strings.Repeat("0", 20)+"FFFF") ||
		strings.HasPrefix(value, strings.Repeat("0", 16)+"FFFF0000")) && len(value) >= 8 {
		return DecodeHexIPAddress(value[len(value)-8:])
	}

	raw, err := hex.DecodeString(value)
	if err != nil || len(raw) != net.IPv6len {
		return "", false
	}
	for offset := 0; offset < len(raw); offset += 4 {
		raw[offset], raw[offset+3] = raw[offset+3], raw[offset]
		raw[offset+1], raw[offset+2] = raw[offset+2], raw[offset+1]
	}
	groups := make([]string, 0, 8)
	for offset := 0; offset < len(raw); offset += 2 {
		groups = append(groups, strconv.FormatUint(uint64(raw[offset])<<8|uint64(raw[offset+1]), 16))
	}
	return strings.Join(groups, ":"), true
}

func ParseProcNetTCPStats(content string) Stats {
	var result Stats
	for row := range procRows(content) {
		result.Total++
		switch row.state {
		case tcpStateEstablished:
			result.Established++
		case tcpStateListen:
			result.Listening++
		case tcpStateTimeWait:
			result.TimeWait++
		}
	}
	return result
}

func ParsePeerConnections(contents []string) []PeerConnection {
	// A listener can occur after the connection or in the other address
	// family. Scan the same snapshots twice without retaining socket rows.
	listeners := make(map[string]struct{})
	for _, content := range contents {
		for row := range procRows(content) {
			if row.state == tcpStateListen {
				listeners[row.localPort] = struct{}{}
			}
		}
	}

	index := make(map[string]int)
	result := make([]PeerConnection, 0)
	for _, content := range contents {
		for row := range procRows(content) {
			if _, ok := listeners[row.localPort]; !ok {
				continue
			}
			ip, ok := DecodeHexIPAddress(row.remoteIP)
			if !ok || isLoopbackOrUnspecified(ip) {
				continue
			}
			i, exists := index[ip]
			if !exists {
				i = len(result)
				index[ip] = i
				result = append(result, PeerConnection{SourceIP: ip})
			}
			result[i].Total++
			if row.state == tcpStateEstablished {
				result[i].Established++
			}
		}
	}
	sort.SliceStable(result, func(left, right int) bool {
		return result[left].Established > result[right].Established
	})
	return result
}

func ReadPeerConnections(paths []string) []PeerConnection {
	contents := readProcFiles(paths)
	if len(contents) == 0 {
		return []PeerConnection{}
	}
	return ParsePeerConnections(contents)
}

func GetPeerConnections() []PeerConnection {
	return ReadPeerConnections(procNetTCPFiles)
}

func ReadStats(paths []string) Stats {
	var result Stats
	for _, content := range readProcFiles(paths) {
		stats := ParseProcNetTCPStats(content)
		result.Established += stats.Established
		result.Total += stats.Total
		result.Listening += stats.Listening
		result.TimeWait += stats.TimeWait
	}
	return result
}

func GetStats() Stats {
	return ReadStats(procNetTCPFiles)
}

// ParseProcNetUDPCount counts bound UDP sockets. /proc/net/udp uses the same
// row layout as /proc/net/tcp, so the shared row parser rejects short lines.
func ParseProcNetUDPCount(content string) int {
	count := 0
	for range procRows(content) {
		count++
	}
	return count
}

func ReadUDPConnectionCount(paths []string) int {
	total := 0
	for _, content := range readProcFiles(paths) {
		total += ParseProcNetUDPCount(content)
	}
	return total
}

func GetUDPConnectionCount() int {
	return ReadUDPConnectionCount(procNetUDPFiles)
}

// The kernel uses ASCII space and tab delimiters. Preserve Fields'
// broader whitespace semantics for nonstandard snapshots.
func leadingFields(line string) (fields [4]string, ok bool) {
	pos := 0
	for i := range fields {
		for pos < len(line) && (line[pos] == ' ' || line[pos] == '\t') {
			pos++
		}
		start := pos
		for pos < len(line) && line[pos] > ' ' && line[pos] < 128 {
			pos++
		}
		if pos < len(line) && line[pos] != ' ' && line[pos] != '\t' {
			n := copy(fields[:], strings.Fields(line))
			return fields, n == len(fields)
		}
		if pos == start {
			return fields, false
		}
		fields[i] = line[start:pos]
	}
	return fields, true
}

// procRows validates the same leading columns for counts and peers.
func procRows(content string) iter.Seq[procRow] {
	return func(yield func(procRow) bool) {
		for line := range strings.SplitSeq(content, "\n") {
			fields, ok := leadingFields(line)
			if !ok {
				continue
			}
			_, port, localOK := strings.Cut(fields[1], ":")
			ip, _, remoteOK := strings.Cut(fields[2], ":")
			if !localOK || !remoteOK {
				continue
			}
			if _, err := strconv.ParseUint(port, 16, 16); err != nil {
				continue
			}
			if !yield(procRow{localPort: strings.ToUpper(port), remoteIP: ip, state: strings.ToUpper(fields[3])}) {
				return
			}
		}
	}
}

func readProcFiles(paths []string) []string {
	contents := make([]string, 0, len(paths))
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err == nil {
			contents = append(contents, string(raw))
		}
	}
	return contents
}

func isLoopbackOrUnspecified(value string) bool {
	ip := net.ParseIP(value)
	return ip == nil || ip.IsLoopback() || ip.IsUnspecified()
}
