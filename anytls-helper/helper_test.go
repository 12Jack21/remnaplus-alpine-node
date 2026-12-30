//go:build linux

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	anytls "github.com/anytls/sing-anytls"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
)

func testCertificate(t *testing.T, valid time.Duration) TLSState {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	template := &x509.Certificate{SerialNumber: serial, DNSNames: []string{"test.example"},
		NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: time.Now().Add(valid)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	must(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	must(t, err)
	lines := func(kind string, b []byte) []string {
		return strings.Split(strings.TrimSpace(string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: b}))), "\n")
	}
	return TLSState{Certificate: lines("CERTIFICATE", der), Key: lines("EC PRIVATE KEY", keyDER)}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type request struct {
	source  netip.AddrPort
	uuid    [16]byte
	command byte
	target  string // port, type and host as on the wire
}

func userN(n int) UserState {
	return UserState{ID: fmt.Sprint(n), UUID: fmt.Sprintf("%08x-0000-4000-8000-000000000000", n)}
}

// fakeXray reads the request like Xray's VLESS inbound does.
func fakeXray(t *testing.T, serve func(request, *bufio.Reader, net.Conn)) string {
	t.Helper()
	name := fmt.Sprintf("@anytls-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	l, err := net.Listen("unix", name)
	must(t, err)
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				r := bufio.NewReaderSize(conn, 64<<10)
				source, err := readProxyV2(r, netip.AddrPort{})
				if err != nil {
					t.Errorf("proxy header: %v", err)
					return
				}
				head := make([]byte, 19)
				io.ReadFull(r, head)
				q := request{source: source, uuid: [16]byte(head[1:17]), command: head[18]}
				if q.command == vlessTCP {
					start, _ := r.Peek(5)
					target := make([]byte, 2+vlessHostSize(start[2:]))
					io.ReadFull(r, target)
					q.target = string(target)
				}
				conn.Write([]byte{0, 0})
				serve(q, r, conn)
			}()
		}
	}()
	return name
}

func TestMain(m *testing.M) {
	loginTimeout = 3 * time.Second
	os.Exit(m.Run())
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func testState(t *testing.T, upstream string, users ...UserState) State {
	return State{ConfigHash: "one", Inbounds: []InboundState{{Tag: "ANYTLS", Listen: "127.0.0.1", Port: freePort(t),
		Upstream: upstream, TLS: testCertificate(t, 48*time.Hour), Decoy: &DecoyState{HTML: "<h1>Hello</h1>"}, Users: users}}}
}

func startServer(t *testing.T, state State) *Server {
	t.Helper()
	s := NewServer(os.Geteuid())
	t.Cleanup(s.Close)
	must(t, s.Apply(state))
	return s
}

func dialTLS(state State) (*tls.Conn, error) {
	return tls.Dial("tcp", state.Inbounds[0].address(), &tls.Config{InsecureSkipVerify: true, ServerName: "test.example", NextProtos: []string{"h2", "http/1.1"}})
}

func testClient(t *testing.T, state State, password string) *anytls.Client {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	client, err := anytls.NewClient(ctx, anytls.ClientConfig{Password: password,
		DialOut: func(context.Context) (net.Conn, error) { return dialTLS(state) }, Logger: logger.NOP()})
	must(t, err)
	t.Cleanup(func() { client.Close(); cancel() })
	return client
}

func echo(_ request, r *bufio.Reader, conn net.Conn) { io.Copy(conn, r) }

func roundTrip(conn net.Conn, message string) error {
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, message); err != nil {
		return err
	}
	got := make([]byte, len(message))
	if _, err := io.ReadFull(conn, got); err != nil {
		return err
	}
	if string(got) != message {
		return fmt.Errorf("got %q", got)
	}
	return nil
}

func TestTCPCarriesUserTargetAndRealAddress(t *testing.T) {
	seen := make(chan request, 1)
	state := testState(t, fakeXray(t, func(q request, r *bufio.Reader, c net.Conn) { seen <- q; echo(q, r, c) }), userN(7))
	startServer(t, state)
	stream, err := testClient(t, state, userN(7).UUID).CreateProxy(context.Background(), M.ParseSocksaddr("example.com:443"))
	must(t, err)
	must(t, roundTrip(stream, "hello"))
	q := <-seen
	if q.uuid[3] != 7 || q.target != "\x01\xbb\x02\x0bexample.com" || q.source.Addr().String() != "127.0.0.1" || q.source.Port() == 0 {
		t.Fatalf("unexpected request %+v", q)
	}
}

func TestLargeDownloadIsCompleteWhenServerClosesFirst(t *testing.T) {
	const size = 32 << 20
	state := testState(t, fakeXray(t, func(_ request, r *bufio.Reader, c net.Conn) {
		sum := sha256.New()
		block := bytes.Repeat([]byte("0123456789abcdef"), 4096)
		for sent := 0; sent < size; sent += len(block) {
			sum.Write(block)
			c.Write(block)
		}
		c.Write(sum.Sum(nil))
	}), userN(7))
	startServer(t, state)
	stream, err := testClient(t, state, userN(7).UUID).CreateProxy(context.Background(), M.ParseSocksaddr("1.2.3.4:80"))
	must(t, err)
	go func() { // An upload that Xray no longer reads must not cut the download.
		for stream != nil {
			if _, err := stream.Write(make([]byte, 1024)); err != nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	data, _ := io.ReadAll(stream)
	if len(data) != size+32 {
		t.Fatalf("got %d bytes", len(data))
	}
	if sum := sha256.Sum256(data[:size]); !bytes.Equal(sum[:], data[size:]) {
		t.Fatal("data changed on the way")
	}
}

// pieces writes the content the way it arrives from a network: small and spread out.
func pieces(w io.Writer, content []byte) error {
	for len(content) > 0 {
		n := min(2900, len(content))
		if _, err := w.Write(content[:n]); err != nil {
			return err
		}
		content = content[n:]
		time.Sleep(200 * time.Microsecond)
	}
	return nil
}

func TestSlowBulkTransfersAreComplete(t *testing.T) {
	content := make([]byte, 1<<20+7)
	rand.Read(content)
	uploaded := make(chan []byte, 1)
	state := testState(t, fakeXray(t, func(q request, r *bufio.Reader, c net.Conn) {
		if strings.HasSuffix(q.target, "up.example") {
			b, _ := io.ReadAll(io.LimitReader(r, int64(len(content))))
			uploaded <- b
			c.Write([]byte("ok"))
			return
		}
		pieces(c, content) // Xray closes right after the last piece.
	}), userN(7))
	startServer(t, state)
	client := testClient(t, state, userN(7).UUID)
	down, err := client.CreateProxy(context.Background(), M.ParseSocksaddr("down.example:80"))
	must(t, err)
	io.WriteString(down, "x")
	down.SetReadDeadline(time.Now().Add(10 * time.Second))
	// The library reports the end of a stream as an error too.
	if got, err := io.ReadAll(down); errors.Is(err, os.ErrDeadlineExceeded) || !bytes.Equal(got, content) {
		t.Errorf("download: got %d of %d bytes and %v", len(got), len(content), err)
	}
	up, err := client.CreateProxy(context.Background(), M.ParseSocksaddr("up.example:80"))
	must(t, err)
	must(t, pieces(up, content))
	up.SetReadDeadline(time.Now().Add(10 * time.Second))
	var answer [2]byte
	if _, err := io.ReadFull(up, answer[:]); err != nil {
		t.Fatal(err)
	}
	if got := <-uploaded; !bytes.Equal(got, content) {
		t.Errorf("upload: got %d of %d bytes", len(got), len(content))
	}
}

func TestBulkTransfersEndWithTheirUserAndTheirApp(t *testing.T) {
	endless := make([]byte, 16<<20)
	ended := make(chan struct{}, 2)
	state := testState(t, fakeXray(t, func(_ request, _ *bufio.Reader, c net.Conn) {
		if pieces(c, endless) != nil {
			ended <- struct{}{}
		}
	}), userN(1), userN(2))
	s := startServer(t, state)
	before := runtime.NumGoroutine()
	var streams [3]net.Conn
	for n := 1; n <= 2; n++ {
		stream, err := testClient(t, state, userN(n).UUID).CreateProxy(context.Background(), M.ParseSocksaddr("1.2.3.4:80"))
		must(t, err)
		io.WriteString(stream, "x")
		_, err = io.ReadFull(stream, make([]byte, 200<<10)) // It is a paced bulk transfer now.
		must(t, err)
		go io.Copy(io.Discard, stream)
		streams[n] = stream
	}
	state.Inbounds[0].Users = []UserState{userN(1)}
	must(t, s.Apply(state))
	streams[1].Close()
	for range 2 {
		select {
		case <-ended:
		case <-time.After(3 * time.Second):
			t.Fatal("Xray still sends")
		}
	}
	waitFor(t, func() bool { return s.Status().Inbounds[0].Streams == 0 })
	// What is left belongs to the two test clients and the open session of user 1.
	waitFor(t, func() bool { return runtime.NumGoroutine() <= before+8 })
}

func uotPacket(b []byte, address []byte, payload []byte) []byte {
	b = append(b, address...)
	b = binary.BigEndian.AppendUint16(b, uint16(len(payload)))
	return append(b, payload...)
}

func TestUDPBothModes(t *testing.T) {
	state := testState(t, fakeXray(t, func(q request, r *bufio.Reader, c net.Conn) {
		if q.command != vlessMux {
			t.Errorf("command %d", q.command)
		}
		for status := byte(muxNew); ; status = muxKeep {
			var meta [14]byte // An IPv4 target: port, type, host.
			if _, err := io.ReadFull(r, meta[:]); err != nil {
				return
			}
			if want := [14]byte{0, 12, 0, 0, status, 1, muxUDP, 0, 53, 1, 8, 8, 8, 8}; meta != want {
				t.Errorf("meta %v want %v", meta, want)
			}
			var size [2]byte
			io.ReadFull(r, size[:])
			payload := make([]byte, binary.BigEndian.Uint16(size[:]))
			io.ReadFull(r, payload)
			meta[4] = muxKeep
			c.Write(append(append(meta[:], size[:]...), payload...))
		}
	}), userN(7))
	startServer(t, state)
	client := testClient(t, state, userN(7).UUID)
	target := []byte{8, 8, 8, 8, 0, 53}
	for _, connected := range []bool{true, false} {
		stream, err := client.CreateProxy(context.Background(), M.Socksaddr{Fqdn: uotMagic})
		must(t, err)
		stream.SetDeadline(time.Now().Add(5 * time.Second))
		head, address := []byte{1, socksIPv4}, []byte(nil)
		if !connected {
			head[0], address = 0, append([]byte{0}, target...)
		}
		b := append(head, target...)
		b = uotPacket(b, address, []byte("first"))
		b = uotPacket(b, address, make([]byte, 9000)) // Too large for Xray: dropped, link lives on.
		b = uotPacket(b, address, []byte("second"))
		_, err = stream.Write(b)
		must(t, err)
		want := uotPacket(uotPacket(nil, address, []byte("first")), address, []byte("second"))
		got := make([]byte, len(want))
		_, err = io.ReadFull(stream, got)
		must(t, err)
		if !bytes.Equal(got, want) {
			t.Fatalf("connected=%v: got %q want %q", connected, got, want)
		}
		stream.Close()
	}
}

func TestLoginSplitOverManyPackets(t *testing.T) {
	state := testState(t, fakeXray(t, echo), userN(7))
	s := startServer(t, state)
	conn, err := dialTLS(state)
	must(t, err)
	defer conn.Close()
	hash := sha256.Sum256([]byte(userN(7).UUID))
	for _, b := range append(append(hash[:], 0, 5), 1, 2, 3, 4, 5) {
		conn.Write([]byte{b})
	}
	waitFor(t, func() bool { return s.Status().Inbounds[0].Sessions == 1 })
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for range 300 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition was not reached")
}

func ask(t *testing.T, conn net.Conn, raw string) (*http.Response, string) {
	t.Helper()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, err := io.WriteString(conn, raw)
	must(t, err)
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	must(t, err)
	body, err := io.ReadAll(response.Body)
	must(t, err)
	return response, string(body)
}

func TestVisitorsSeeAWebsite(t *testing.T) {
	state := testState(t, "@nothing", userN(7))
	s := startServer(t, state)
	for _, c := range []struct {
		raw, body string
		status    int
	}{
		{"GET / HTTP/1.1\r\nHost: a\r\n\r\n", "<h1>Hello</h1>", 200},
		{"GET /x HTTP/1.1\r\nHost: a\r\n\r\n", "404 Not Found", 404},
		{"POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 0\r\n\r\n", "405 Not Allowed", 405},
		{"GET http://a/index.html HTTP/1.1\r\nHost: a\r\n\r\n", "<h1>Hello</h1>", 200},
		{"GET /a/../..%2f HTTP/1.1\r\nHost: a\r\n\r\n", "400 Bad Request", 400},
		{"GET / HTTP/1.1\r\nHost: a\r\nRange: bytes=1-2\r\n\r\n", "h1", 206},
		{"GET / HTTP/1.1\r\nHost: a\r\nRange: bytes=99-\r\n\r\n", "416 Requested", 416},
		{"GET /" + strings.Repeat("a", 9000) + " HTTP/1.1\r\nHost: a\r\n\r\n", "414 Request-URI", 414},
		{"nonsense\r\n\r\n", "", 400},
		{"\x01\xff\x02", "", 400},                              // Shorter than a password.
		{strings.Repeat("\x01\xff", 20) + "\r\n\r\n", "", 400}, // A wrong password.
	} {
		conn, err := dialTLS(state)
		must(t, err)
		if p := conn.ConnectionState().NegotiatedProtocol; p != "http/1.1" {
			t.Fatalf("protocol %q", p)
		}
		response, body := ask(t, conn, c.raw)
		if response.StatusCode != c.status || !strings.Contains(body, c.body) {
			t.Errorf("%q: got %d %q", c.raw, response.StatusCode, body)
		}
		conn.Close()
	}
	if n := s.Status().Inbounds[0].RejectedLogins; n != 1 {
		t.Errorf("rejected logins %d", n)
	}
	plain, err := net.Dial("tcp", state.Inbounds[0].address())
	must(t, err)
	defer plain.Close()
	if response, _ := ask(t, plain, "GET / HTTP/1.1\r\nHost: a\r\n\r\n"); response.StatusCode != 400 {
		t.Errorf("plain HTTP got %d", response.StatusCode)
	}
}

// About one password in 450,000 has a hash that starts like a line of text.
func TestAPasswordHashThatLooksLikeText(t *testing.T) {
	hash := passwordHash([]byte("readable\n" + strings.Repeat("x", 23)))
	client, server := net.Pipe()
	defer client.Close()
	go client.Write(hash[:])
	got, http, err := readLogin(server, bufio.NewReader(server))
	if err != nil || got != hash || !http {
		t.Errorf("got %q %v %v", got, http, err)
	}
}

func TestSilentConnectionIsClosed(t *testing.T) {
	t.Parallel()
	state := testState(t, "@nothing", userN(7))
	startServer(t, state)
	plain, err := net.Dial("tcp", state.Inbounds[0].address())
	must(t, err)
	encrypted, err := dialTLS(state)
	must(t, err)
	start := time.Now()
	for _, conn := range []net.Conn{plain, encrypted} {
		conn.SetReadDeadline(start.Add(loginTimeout + 5*time.Second))
		_, err := io.Copy(io.Discard, conn)
		if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
			t.Error("still open")
		}
		if took := time.Since(start); took < loginTimeout-time.Second {
			t.Errorf("closed after only %v", took)
		}
		conn.Close()
	}
}

func TestUserChangesTouchOnlyThatUser(t *testing.T) {
	state := testState(t, fakeXray(t, echo), userN(1), userN(2), userN(3))
	s := startServer(t, state)
	var streams [4]net.Conn
	for n := 1; n <= 3; n++ {
		stream, err := testClient(t, state, userN(n).UUID).CreateProxy(context.Background(), M.ParseSocksaddr("1.2.3.4:80"))
		must(t, err)
		must(t, roundTrip(stream, "x"))
		streams[n] = stream
	}
	// User 1 stays, user 2 gets a new UUID, user 3 is gone.
	state.Inbounds[0].Users = []UserState{userN(1), {"2", userN(9).UUID}}
	must(t, s.Apply(state))
	must(t, roundTrip(streams[1], "still here"))
	for n := 2; n <= 3; n++ {
		if roundTrip(streams[n], "x") == nil {
			t.Errorf("session of user %d is still open", n)
		}
	}
	waitFor(t, func() bool { return s.Status().Inbounds[0].Sessions == 1 })
}

func TestSharedPasswordIsRefused(t *testing.T) {
	same := userN(5).UUID
	table := buildUserTable([]UserState{{"1", same}, {"2", same}, {"3", same}, userN(4), userN(4), {"6", "no-uuid"}})
	if len(table.accounts) != 1 || table.duplicates != 3 || table.invalid != 1 {
		t.Fatalf("%+v", table)
	}
}

func TestCertificateChangesWithoutDroppingConnections(t *testing.T) {
	state := testState(t, fakeXray(t, echo), userN(1))
	s := startServer(t, state)
	stream, err := testClient(t, state, userN(1).UUID).CreateProxy(context.Background(), M.ParseSocksaddr("1.2.3.4:80"))
	must(t, err)
	must(t, roundTrip(stream, "x"))
	serial := func() string {
		conn, err := dialTLS(state)
		must(t, err)
		defer conn.Close()
		return conn.ConnectionState().PeerCertificates[0].SerialNumber.String()
	}
	before := serial()
	state.Inbounds[0].TLS = testCertificate(t, -time.Hour)
	if s.Apply(state) == nil || s.Status().Error == nil || serial() != before {
		t.Fatal("an expired certificate must be refused and the old one kept")
	}
	state.Inbounds[0].TLS = testCertificate(t, 90*24*time.Hour)
	must(t, s.Apply(state))
	if serial() == before || s.Status().Error != nil {
		t.Fatal("the new certificate is not used")
	}
	must(t, roundTrip(stream, "still here"))
}

func TestOneBrokenInboundDoesNotStopTheOthers(t *testing.T) {
	state := testState(t, "@nothing", userN(1))
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer taken.Close()
	broken := state.Inbounds[0]
	broken.Tag, broken.Port = "BROKEN", taken.Addr().(*net.TCPAddr).Port
	state.Inbounds = append([]InboundState{broken}, state.Inbounds...)
	s := NewServer(os.Geteuid())
	defer s.Close()
	if s.Apply(state) == nil {
		t.Fatal("a taken port must be reported")
	}
	status := s.Status()
	if status.Error == nil || len(status.Inbounds) != 2 || !status.Inbounds[0].Listening || status.Inbounds[1].Listening {
		t.Fatalf("unexpected status %+v", status)
	}
}

func TestForwarderHeaderGivesTheClientAddress(t *testing.T) {
	seen := make(chan request, 1)
	state := testState(t, fakeXray(t, func(q request, r *bufio.Reader, c net.Conn) { seen <- q; echo(q, r, c) }), userN(1))
	state.Inbounds[0].AcceptProxyProtocol = true
	startServer(t, state)
	client := netip.MustParseAddrPort("[2001:db8::5]:4000")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, err := anytls.NewClient(ctx, anytls.ClientConfig{Password: userN(1).UUID, Logger: logger.NOP(),
		DialOut: func(context.Context) (net.Conn, error) {
			conn, err := net.Dial("tcp", state.Inbounds[0].address())
			if err != nil {
				return nil, err
			}
			conn.Write(appendProxyV2(nil, client, netip.MustParseAddrPort("[2001:db8::1]:443")))
			return tls.Client(conn, &tls.Config{InsecureSkipVerify: true}), nil
		}})
	must(t, err)
	defer c.Close()
	stream, err := c.CreateProxy(context.Background(), M.ParseSocksaddr("1.2.3.4:80"))
	must(t, err)
	must(t, roundTrip(stream, "x"))
	if q := <-seen; q.source != client {
		t.Fatalf("source %v", q.source)
	}
}

func TestSocketOfAnotherUserIsRefused(t *testing.T) {
	l, err := net.Listen("unix", fmt.Sprintf("@anytls-test-peer-%d", os.Getpid()))
	must(t, err)
	defer l.Close()
	conn, err := net.Dial("unix", l.Addr().String())
	must(t, err)
	defer conn.Close()
	if checkPeer(conn.(*net.UnixConn), os.Geteuid()+1) == nil {
		t.Fatal("a foreign socket was accepted")
	}
	must(t, checkPeer(conn.(*net.UnixConn), os.Geteuid()))
}

func TestControlSocketNeverShowsSecrets(t *testing.T) {
	state := testState(t, "@nothing", userN(77))
	s := startServer(t, state)
	path := filepath.Join(t.TempDir(), "control.sock")
	api, err := serveControl(path, s)
	must(t, err)
	defer api.Close()
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode %v %v", info.Mode(), err)
	}
	client := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return net.Dial("unix", path) }}}
	send := func(body []byte) (int, string) {
		q, _ := http.NewRequest(http.MethodPut, "http://x/state", bytes.NewReader(body))
		r, err := client.Do(q)
		must(t, err)
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return r.StatusCode, string(b)
	}
	state.ConfigHash = "two"
	good, _ := json.Marshal(state)
	code, body := send(good)
	if code != 200 || !strings.Contains(body, `"configHash":"two"`) || strings.Contains(body, userN(77).UUID) || strings.Contains(body, "PRIVATE") {
		t.Fatalf("%d %s", code, body)
	}
	if code, body = send([]byte(`{"inbounds":[{"users":"top-secret"}]}`)); code != 400 || strings.Contains(body, "top-secret") {
		t.Fatalf("%d %s", code, body)
	}
}
