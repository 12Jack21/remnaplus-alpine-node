//go:build linux

package main

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	anytls "github.com/anytls/sing-anytls"
	utls "github.com/refraction-networking/utls"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/xtls/reality"
)

const testShortID = "0123456789abcdef"

// borrowedWebsite is what visitors of a REALITY port must see.
func borrowedWebsite(t *testing.T) *httptest.Server {
	t.Helper()
	certificate := testCertificate(t, 48*time.Hour)
	pair, err := tls.X509KeyPair([]byte(strings.Join(certificate.Certificate, "\n")), []byte(strings.Join(certificate.Key, "\n")))
	must(t, err)
	site := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "borrowed")
	}))
	site.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	site.StartTLS()
	t.Cleanup(site.Close)
	return site
}

func realityState(t *testing.T, upstream string, users ...UserState) (State, *ecdh.PublicKey) {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	must(t, err)
	state := testState(t, upstream, users...)
	state.Inbounds[0].TLS, state.Inbounds[0].Decoy = TLSState{}, nil
	state.Inbounds[0].Reality = &RealityState{
		Dest: borrowedWebsite(t).Listener.Addr().String(), ServerNames: []string{"test.example"},
		PrivateKey: base64.RawURLEncoding.EncodeToString(key.Bytes()), ShortIDs: []string{testShortID},
	}
	return state, key.PublicKey()
}

// startReality also waits until the helper knows the website, because logins wait for that in 5 s steps.
func startReality(t *testing.T, state State) *Server {
	t.Helper()
	s := startServer(t, state)
	waitFor(t, func() bool {
		for _, alpn := range []string{" 0", " 1", " 2"} {
			lengths, _ := reality.GlobalPostHandshakeRecordsLens.Load(state.Inbounds[0].Reality.Dest + " test.example" + alpn)
			if _, ready := lengths.([]int); !ready {
				return false
			}
		}
		return true
	})
	return s
}

// dialReality does what sing-box does: the login hides in the session ID of a browser's hello.
func dialReality(address string, publicKey *ecdh.PublicKey, shortID string, before []byte) (net.Conn, error) {
	raw, err := net.Dial("tcp", address)
	if err != nil {
		return nil, err
	}
	raw.Write(before)
	var authKey []byte
	verified := false
	conn := utls.UClient(raw, &utls.Config{
		ServerName: "test.example", InsecureSkipVerify: true, SessionTicketsDisabled: true,
		VerifyPeerCertificate: func(certificates [][]byte, _ [][]*x509.Certificate) error {
			certificate, err := x509.ParseCertificate(certificates[0])
			if err != nil {
				return err
			}
			if public, ok := certificate.PublicKey.(ed25519.PublicKey); ok {
				h := hmac.New(sha512.New, authKey)
				h.Write(public)
				verified = hmac.Equal(h.Sum(nil), certificate.Signature)
			}
			return nil
		},
	}, utls.HelloChrome_Auto)
	if err := conn.BuildHandshakeState(); err != nil {
		return nil, err
	}
	hello := conn.HandshakeState.Hello
	hello.SessionId = make([]byte, 32)
	copy(hello.Raw[39:], hello.SessionId)
	copy(hello.SessionId, []byte{1, 8, 1, 0})
	binary.BigEndian.PutUint32(hello.SessionId[4:], uint32(time.Now().Unix()))
	id, _ := hex.DecodeString(shortID)
	copy(hello.SessionId[8:], id)
	keys := conn.HandshakeState.State13.KeyShareKeys
	private := keys.Ecdhe
	if private == nil {
		private = keys.MlkemEcdhe
	}
	shared, err := private.ECDH(publicKey)
	if err != nil {
		return nil, err
	}
	if authKey, err = hkdf.Key(sha256.New, shared, hello.Random[:20], "REALITY", 32); err != nil {
		return nil, err
	}
	block, _ := aes.NewCipher(authKey)
	aead, _ := cipher.NewGCM(block)
	aead.Seal(hello.SessionId[:0], hello.Random[20:], hello.SessionId[:16], hello.Raw)
	copy(hello.Raw[39:], hello.SessionId)
	if err := conn.Handshake(); err != nil {
		return nil, err
	}
	if !verified {
		conn.Close()
		return nil, errors.New("this is the borrowed website")
	}
	return conn, nil
}

func realityClient(t *testing.T, state State, publicKey *ecdh.PublicKey, password string, before []byte) *anytls.Client {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	client, err := anytls.NewClient(ctx, anytls.ClientConfig{Password: password, Logger: logger.NOP(),
		DialOut: func(context.Context) (net.Conn, error) {
			return dialReality(state.Inbounds[0].address(), publicKey, testShortID, before)
		}})
	must(t, err)
	t.Cleanup(func() { client.Close(); cancel() })
	return client
}

func TestRealityCarriesUsersAndTheirChanges(t *testing.T) {
	seen := make(chan request, 4)
	state, publicKey := realityState(t, fakeXray(t, func(q request, r *bufio.Reader, c net.Conn) { seen <- q; echo(q, r, c) }), userN(1), userN(2))
	s := startReality(t, state)
	var streams [3]net.Conn
	for n := 1; n <= 2; n++ {
		stream, err := realityClient(t, state, publicKey, userN(n).UUID, nil).CreateProxy(context.Background(), M.ParseSocksaddr("example.com:443"))
		must(t, err)
		must(t, roundTrip(stream, strings.Repeat("0123456789", 100<<10)))
		if q := <-seen; q.uuid[3] != byte(n) || q.source.Addr().String() != "127.0.0.1" {
			t.Fatalf("unexpected request %+v", q)
		}
		streams[n] = stream
	}
	status := s.Status().Inbounds[0]
	if !status.Listening || status.Sessions != 2 || status.CertificateExpiresAt != nil {
		t.Fatalf("unexpected status %+v", status)
	}
	// User 2 is gone, and new connections need another short ID. Neither may touch user 1.
	state.Inbounds[0].Users = []UserState{userN(1)}
	changed := *state.Inbounds[0].Reality
	changed.ShortIDs = []string{"ff"}
	state.Inbounds[0].Reality = &changed
	must(t, s.Apply(state))
	must(t, roundTrip(streams[1], "still here"))
	if roundTrip(streams[2], "x") == nil {
		t.Error("the session of a removed user is still open")
	}
	if _, err := dialReality(state.Inbounds[0].address(), publicKey, testShortID, nil); err == nil {
		t.Error("the old short ID still works")
	}
	conn, err := dialReality(state.Inbounds[0].address(), publicKey, "ff", nil)
	must(t, err)
	conn.Close()
}

func TestRealityUnknownPasswordIsClosed(t *testing.T) {
	state, publicKey := realityState(t, "@nothing", userN(1))
	s := startReality(t, state)
	conn, err := dialReality(state.Inbounds[0].address(), publicKey, testShortID, nil)
	must(t, err)
	defer conn.Close()
	hash := sha256.Sum256([]byte(userN(9).UUID))
	conn.Write(append(hash[:], 0, 0))
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, err := conn.Read(make([]byte, 64)); n != 0 || err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %d bytes and %v", n, err)
	}
	if status := s.Status().Inbounds[0]; status.RejectedLogins != 1 || status.Sessions != 0 {
		t.Fatalf("unexpected status %+v", status)
	}
}

func TestRealityVisitorsSeeTheBorrowedWebsite(t *testing.T) {
	state, _ := realityState(t, "@nothing", userN(1))
	s := startReality(t, state)
	stranger, err := ecdh.X25519().GenerateKey(rand.Reader)
	must(t, err)
	if _, err := dialReality(state.Inbounds[0].address(), stranger.PublicKey(), testShortID, nil); err == nil || !strings.Contains(err.Error(), "borrowed") {
		t.Errorf("a wrong public key got %v", err)
	}
	conn, err := dialTLS(state)
	must(t, err)
	defer conn.Close()
	if response, body := ask(t, conn, "GET / HTTP/1.1\r\nHost: test.example\r\nConnection: close\r\n\r\n"); response.StatusCode != 200 || body != "borrowed" {
		t.Errorf("a visitor got %d %q", response.StatusCode, body)
	}
	plain, err := net.Dial("tcp", state.Inbounds[0].address())
	must(t, err)
	defer plain.Close()
	if response, _ := ask(t, plain, "GET / HTTP/1.1\r\nHost: a\r\n\r\n"); response.StatusCode != 400 {
		t.Errorf("plain HTTP got %d", response.StatusCode)
	}
	if n := s.Status().Inbounds[0].RejectedLogins; n != 0 {
		t.Errorf("rejected logins %d", n)
	}
}

func TestRealityBehindAForwarder(t *testing.T) {
	seen := make(chan request, 1)
	state, publicKey := realityState(t, fakeXray(t, func(q request, r *bufio.Reader, c net.Conn) { seen <- q; echo(q, r, c) }), userN(1))
	state.Inbounds[0].AcceptProxyProtocol = true
	startReality(t, state)
	client := netip.MustParseAddrPort("192.0.2.5:4000")
	header := appendProxyV2(nil, client, netip.MustParseAddrPort("192.0.2.1:443"))
	stream, err := realityClient(t, state, publicKey, userN(1).UUID, header).CreateProxy(context.Background(), M.ParseSocksaddr("1.2.3.4:80"))
	must(t, err)
	must(t, roundTrip(stream, "x"))
	if q := <-seen; q.source != client {
		t.Fatalf("source %v", q.source)
	}
}

func TestBrokenRealitySettingsAreRefusedWithoutTheKey(t *testing.T) {
	state, _ := realityState(t, "@nothing", userN(1))
	good := *state.Inbounds[0].Reality
	for name, change := range map[string]func(*RealityState){
		"dest":     func(r *RealityState) { r.Dest = "test.example" },
		"key":      func(r *RealityState) { r.PrivateKey = good.PrivateKey[:20] },
		"names":    func(r *RealityState) { r.ServerNames = []string{""} },
		"short ID": func(r *RealityState) { r.ShortIDs = []string{"0123456789abcdef00"} },
		"none":     func(r *RealityState) { r.ShortIDs = nil },
	} {
		broken := good
		change(&broken)
		_, err := broken.load()
		if err == nil || strings.Contains(err.Error(), good.PrivateKey[:20]) {
			t.Errorf("%s: %v", name, err)
		}
	}
	s := startReality(t, state)
	status, _ := json.Marshal(s.Status())
	if strings.Contains(string(status), good.PrivateKey) || !strings.Contains(string(status), features) {
		t.Errorf("unexpected status %s", status)
	}
}

func TestTheHelperEndsWithItsParent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	if err := follow(ctx, -1); err == nil {
		t.Error("another parent must end the helper")
	}
	time.AfterFunc(1500*time.Millisecond, cancel)
	if err := follow(ctx, os.Getppid()); err != nil {
		t.Error(err)
	}
}
