package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
)

var proxyV2Signature = [12]byte{'\r', '\n', '\r', '\n', 0, '\r', '\n', 'Q', 'U', 'I', 'T', '\n'}

func addrPort(addr net.Addr) netip.AddrPort {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok {
		return netip.AddrPort{}
	}
	value := tcp.AddrPort()
	return netip.AddrPortFrom(value.Addr().Unmap().WithZone(""), value.Port())
}

// appendProxyV2 writes the header Xray reads the client address from.
func appendProxyV2(b []byte, source, destination netip.AddrPort) []byte {
	b = append(b, proxyV2Signature[:]...)
	if !source.IsValid() {
		return append(b, 0x20, 0x00, 0, 0) // LOCAL
	}
	if destination.Addr().Is4() != source.Addr().Is4() || !destination.IsValid() {
		// Both sides must be of one family; only the source matters to Xray.
		unspecified := netip.IPv6Unspecified()
		if source.Addr().Is4() {
			unspecified = netip.IPv4Unspecified()
		}
		destination = netip.AddrPortFrom(unspecified, destination.Port())
	}
	family, size := byte(0x21), uint16(36)
	if source.Addr().Is4() {
		family, size = 0x11, 12
	}
	b = append(b, 0x21, family)
	b = binary.BigEndian.AppendUint16(b, size)
	b = append(b, source.Addr().AsSlice()...)
	b = append(b, destination.Addr().AsSlice()...)
	b = binary.BigEndian.AppendUint16(b, source.Port())
	return binary.BigEndian.AppendUint16(b, destination.Port())
}

// readProxyV2 returns the client address a forwarder reports, or the fallback for LOCAL headers.
func readProxyV2(r *bufio.Reader, fallback netip.AddrPort) (netip.AddrPort, error) {
	var head [16]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return netip.AddrPort{}, err
	}
	if [12]byte(head[:12]) != proxyV2Signature || head[12]>>4 != 2 {
		return netip.AddrPort{}, errors.New("missing PROXY v2 header")
	}
	body := make([]byte, binary.BigEndian.Uint16(head[14:16]))
	if _, err := io.ReadFull(r, body); err != nil {
		return netip.AddrPort{}, err
	}
	if head[12]&0x0f == 0 {
		return fallback, nil
	}
	switch {
	case head[13] == 0x11 && len(body) >= 12:
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte(body[:4])), binary.BigEndian.Uint16(body[8:10])), nil
	case head[13] == 0x21 && len(body) >= 36:
		return netip.AddrPortFrom(netip.AddrFrom16([16]byte(body[:16])).Unmap(), binary.BigEndian.Uint16(body[32:34])), nil
	}
	return netip.AddrPort{}, errors.New("unsupported PROXY v2 address")
}
