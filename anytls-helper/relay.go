package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/anytls/sing-anytls/session"
)

const (
	upstreamDialTimeout = 5 * time.Second
	streamHeaderTimeout = 10 * time.Second

	socksIPv4   = 0x01
	socksDomain = 0x03
	socksIPv6   = 0x04

	vlessTCP = 0x01
	vlessMux = 0x03 // Carries UDP packets, each with its own target.
	// Xray ends the whole UDP link when one packet is larger than this.
	maxPacket = 8192

	muxNew  = 0x01
	muxKeep = 0x02
	muxUDP  = 0x02

	muxKeepAlive = 0x04

	uotMagic       = "sp.v2.udp-over-tcp.arpa"
	uotLegacyMagic = "sp.udp-over-tcp.arpa"
)

// relayBuffer plus the 7-byte AnyTLS frame header fills exactly three TLS records.
type relayBuffer [3*16<<10 - 7]byte

var bufferPool = sync.Pool{New: func() any { return new(relayBuffer) }}

// socksAddress is an address in SOCKS form: type, host, port.
type socksAddress []byte

func (a socksAddress) domain() string {
	if len(a) > 4 && a[0] == socksDomain {
		return string(a[2 : 2+int(a[1])])
	}
	return ""
}

// readAddress reads type, host and port. kinds maps the type byte on the wire to the SOCKS type.
func readAddress(r io.Reader, kinds func(byte) byte) (socksAddress, error) {
	var b [2 + 255 + 2]byte
	if _, err := io.ReadFull(r, b[:1]); err != nil {
		return nil, err
	}
	b[0] = kinds(b[0])
	var size int
	switch b[0] {
	case socksIPv4:
		size = 1 + 4 + 2
	case socksIPv6:
		size = 1 + 16 + 2
	case socksDomain:
		if _, err := io.ReadFull(r, b[1:2]); err != nil {
			return nil, err
		}
		if b[1] == 0 {
			return nil, errors.New("empty domain")
		}
		size = 2 + int(b[1]) + 2
		_, err := io.ReadFull(r, b[2:size])
		return socksAddress(append([]byte(nil), b[:size]...)), err
	default:
		return nil, errors.New("unknown address type")
	}
	_, err := io.ReadFull(r, b[1:size])
	return socksAddress(append([]byte(nil), b[:size]...)), err
}

// appendVLESS writes the address as VLESS and its mux want it: port, type, host.
func (a socksAddress) appendVLESS(b []byte) []byte {
	kind := byte(1)
	switch a[0] {
	case socksDomain:
		kind = 2
	case socksIPv6:
		kind = 3
	}
	b = append(b, a[len(a)-2:]...)
	return append(append(b, kind), a[1:len(a)-2]...)
}

// appendUoT writes the address as UDP over TCP wants it. host is type and host in VLESS form.
func appendUoT(b, port, host []byte) []byte {
	kinds := [...]byte{1: 0, 2: 2, 3: 1}
	b = append(append(b, kinds[host[0]]), host[1:]...)
	return append(b, port...)
}

func vlessHostSize(b []byte) int {
	if len(b) > 1 {
		switch b[0] {
		case 1:
			return 1 + 4
		case 2:
			return 2 + int(b[1])
		case 3:
			return 1 + 16
		}
	}
	return -1
}

func socksKind(kind byte) byte { return kind }

func uotKind(kind byte) byte {
	switch kind {
	case 0:
		return socksIPv4
	case 1:
		return socksIPv6
	case 2:
		return socksDomain
	}
	return 0xff
}

type origin struct {
	user        account
	upstream    string
	upstreamUID int
	source      netip.AddrPort
	destination netip.AddrPort
}

// dial opens one VLESS request to Xray. A nil address asks for the mux.
func (o origin) dial(address socksAddress) (*net.UnixConn, error) {
	dialed, err := net.DialTimeout("unix", o.upstream, upstreamDialTimeout)
	if err != nil {
		return nil, err
	}
	conn := dialed.(*net.UnixConn)
	if err := checkPeer(conn, o.upstreamUID); err != nil {
		conn.Close()
		return nil, err
	}
	b := appendProxyV2(make([]byte, 0, 512), o.source, o.destination)
	b = append(b, 0)
	b = append(b, o.user.uuid[:]...)
	b = append(b, 0) // no addons
	if address == nil {
		b = append(b, vlessMux)
	} else {
		b = address.appendVLESS(append(b, vlessTCP))
	}
	if _, err := conn.Write(b); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func (o origin) handle(stream *session.Stream) error {
	defer stream.Close()
	stream.SetReadDeadline(time.Now().Add(streamHeaderTimeout))
	address, err := readAddress(stream, socksKind)
	if err != nil {
		return nil // The app gave up before it named a target.
	}
	switch strings.ToLower(address.domain()) {
	case uotMagic:
		var connect [1]byte
		if _, err := io.ReadFull(stream, connect[:]); err != nil {
			return nil
		}
		target, err := readAddress(stream, socksKind)
		if err != nil {
			return nil
		}
		if connect[0] == 0 {
			target = nil
		}
		return o.relayUDP(stream, target)
	case uotLegacyMagic:
		return o.relayUDP(stream, nil)
	}
	return o.relayTCP(stream, address)
}

func (o origin) open(stream *session.Stream, address socksAddress) (*net.UnixConn, error) {
	upstream, err := o.dial(address)
	if err != nil {
		stream.HandshakeFailure(errors.New("server is not ready"))
		return nil, err
	}
	stream.SetReadDeadline(time.Time{})
	stream.HandshakeSuccess()
	return upstream, nil
}

func (o origin) relayTCP(stream *session.Stream, address socksAddress) error {
	upstream, err := o.open(stream, address)
	if err != nil {
		return err
	}
	var uploads sync.WaitGroup
	uploads.Go(func() {
		if copyUp(upstream, stream) {
			upstream.Close() // The app closed the stream.
		}
		// Otherwise Xray closed first. The download below still delivers what is left.
	})
	if skipResponseHeader(upstream) == nil {
		copyDown(stream, upstream)
	}
	stream.Close()
	upstream.Close()
	uploads.Wait()
	return nil
}

// copyUp reports whether the app ended the stream. An idle stream holds only a small buffer.
func copyUp(upstream io.Writer, stream io.Reader) bool {
	var small [2 << 10]byte
	for {
		n, err := stream.Read(small[:])
		if n > 0 {
			if _, werr := upstream.Write(small[:n]); werr != nil {
				return false
			}
		}
		if n == len(small) && err == nil {
			var ok bool
			if ok, err = copyBurst(upstream, stream); !ok {
				return false
			}
		}
		if err != nil {
			return true
		}
	}
}

func copyBurst(upstream io.Writer, stream io.Reader) (ok bool, err error) {
	buffer := bufferPool.Get().(*relayBuffer)
	defer bufferPool.Put(buffer)
	for {
		n, err := stream.Read(buffer[:])
		if n > 0 {
			if _, werr := upstream.Write(buffer[:n]); werr != nil {
				return false, nil
			}
		}
		if err != nil || n < 2<<10 {
			return true, err
		}
	}
}

// copyDown takes a buffer only when Xray has sent something, so idle streams hold none.
func copyDown(stream io.Writer, upstream *net.UnixConn) {
	raw, err := upstream.SyscallConn()
	if err != nil {
		return
	}
	var pace pacer
	for {
		pace.wait()
		var buffer *relayBuffer
		var n int
		var readErr error
		err := raw.Read(func(fd uintptr) bool {
			buffer = bufferPool.Get().(*relayBuffer)
			for {
				n, readErr = syscall.Read(int(fd), buffer[:])
				if readErr != syscall.EINTR {
					break
				}
			}
			if readErr == syscall.EAGAIN {
				bufferPool.Put(buffer)
				buffer = nil
				return false
			}
			return true
		})
		if buffer == nil {
			return
		}
		pace.read(max(n, 0), len(buffer))
		if err == nil && readErr == nil && n > 0 {
			_, err = stream.Write(buffer[:n])
		} else {
			err = io.EOF
		}
		bufferPool.Put(buffer)
		if err != nil {
			return
		}
	}
}

// skipResponseHeader reads the VLESS answer that comes before the data: version, addons.
func skipResponseHeader(r io.Reader) error {
	var head [2]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return err
	}
	_, err := io.CopyN(io.Discard, r, int64(head[1]))
	return err
}

// relayUDP converts between UDP over TCP, which apps send, and the VLESS mux, which Xray reads.
// connected is the only target of a connected socket; nil means every packet names its own.
func (o origin) relayUDP(stream *session.Stream, connected socksAddress) error {
	upstream, err := o.open(stream, nil)
	if err != nil {
		return err
	}
	var uploads sync.WaitGroup
	uploads.Go(func() {
		uploadUDP(upstream, stream, connected)
		upstream.Close()
	})
	downloadUDP(stream, upstream, connected != nil)
	stream.Close()
	upstream.Close()
	uploads.Wait()
	return nil
}

func uploadUDP(upstream io.Writer, stream io.Reader, connected socksAddress) {
	r := bufio.NewReaderSize(stream, 4<<10)
	var packet []byte
	status := byte(muxNew)
	for {
		address := connected
		if address == nil {
			var err error
			if address, err = readAddress(r, uotKind); err != nil {
				return
			}
		}
		var size [2]byte
		if _, err := io.ReadFull(r, size[:]); err != nil {
			return
		}
		length := int(binary.BigEndian.Uint16(size[:]))
		if length == 0 || length > maxPacket {
			if _, err := r.Discard(length); err != nil {
				return
			}
			continue
		}
		// Header length, session 0, status, "has data", UDP, target. Then the packet.
		packet = append(packet[:0], 0, 0, 0, 0, status, 1, muxUDP)
		packet = address.appendVLESS(packet)
		binary.BigEndian.PutUint16(packet, uint16(len(packet)-2))
		packet = append(packet, size[:]...)
		head := len(packet)
		packet = append(packet, make([]byte, length)...)
		if _, err := io.ReadFull(r, packet[head:]); err != nil {
			return
		}
		if _, err := upstream.Write(packet); err != nil {
			return
		}
		status = muxKeep
	}
}

func downloadUDP(stream io.Writer, upstream io.Reader, connected bool) {
	r := bufio.NewReaderSize(upstream, 16<<10)
	if skipResponseHeader(r) != nil {
		return
	}
	var packet []byte
	var meta [512]byte
	for {
		var size [2]byte
		if _, err := io.ReadFull(r, size[:]); err != nil {
			return
		}
		n := int(binary.BigEndian.Uint16(size[:]))
		if n < 4 || n > len(meta) {
			return
		}
		if _, err := io.ReadFull(r, meta[:n]); err != nil {
			return
		}
		length := 0
		if meta[3]&1 != 0 {
			if _, err := io.ReadFull(r, size[:]); err != nil {
				return
			}
			length = int(binary.BigEndian.Uint16(size[:]))
		}
		if meta[2] != muxKeep {
			if _, err := r.Discard(length); err != nil || meta[2] != muxKeepAlive {
				return // Xray ended the session.
			}
			continue
		}
		packet = packet[:0]
		if !connected {
			host := meta[min(n, 7):n]
			hostSize := vlessHostSize(host)
			if meta[4] != muxUDP || hostSize < 0 || hostSize > len(host) {
				if _, err := r.Discard(length); err != nil {
					return
				}
				continue
			}
			packet = appendUoT(packet, meta[5:7], host[:hostSize])
		}
		packet = append(packet, size[:]...)
		start := len(packet)
		packet = append(packet, make([]byte, length)...)
		if _, err := io.ReadFull(r, packet[start:]); err != nil {
			return
		}
		if length == 0 {
			continue
		}
		if _, err := stream.Write(packet); err != nil {
			return
		}
	}
}
