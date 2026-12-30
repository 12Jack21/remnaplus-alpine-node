package main

import (
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/xtls/reality"
)

// RealityState borrows the TLS handshake of another website. Only an app that knows the public
// key gets to the AnyTLS login; everybody else is connected to that website.
type RealityState struct {
	Dest        string   `json:"dest"`
	ServerNames []string `json:"serverNames"`
	PrivateKey  string   `json:"privateKey"`
	ShortIDs    []string `json:"shortIds"`
}

func (r RealityState) fingerprint() [sha512.Size256]byte {
	return sha512.Sum512_256([]byte(strings.Join([]string{"reality", r.Dest, strings.Join(r.ServerNames, ","),
		r.PrivateKey, strings.Join(r.ShortIDs, ",")}, "\x00")))
}

// load never puts the private key into an error.
func (r RealityState) load() (*security, error) {
	if host, port, err := net.SplitHostPort(r.Dest); err != nil || host == "" || port == "" {
		return nil, errors.New(`REALITY needs a "dest" with host and port`)
	}
	key, err := base64.RawURLEncoding.DecodeString(r.PrivateKey)
	if err != nil || len(key) != 32 {
		return nil, errors.New("REALITY private key cannot be used")
	}
	config := &reality.Config{
		DialContext:            (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		Type:                   "tcp",
		Dest:                   r.Dest,
		PrivateKey:             key,
		ServerNames:            map[string]bool{},
		ShortIds:               map[[8]byte]bool{},
		SessionTicketsDisabled: true,
	}
	for _, name := range r.ServerNames {
		if name != "" {
			config.ServerNames[name] = true
		}
	}
	for _, text := range r.ShortIDs {
		id, err := hex.DecodeString(text)
		if err != nil || len(id) > 8 {
			return nil, fmt.Errorf("REALITY short ID %q cannot be used", text)
		}
		var padded [8]byte
		copy(padded[:], id)
		config.ShortIds[padded] = true
	}
	if len(config.ServerNames) == 0 || len(config.ShortIds) == 0 {
		return nil, errors.New("REALITY needs a server name and a short ID")
	}
	// Learns in the background what the website sends after its handshake. Logins wait for it.
	reality.DetectPostHandshakeRecordsLens(config)
	return &security{reality: config, fingerprint: r.fingerprint()}, nil
}

// realityConn is the connection below REALITY, which ends a visitor's two directions separately.
type realityConn struct {
	*recordWriter
	raw net.Conn
}

func (c realityConn) CloseWrite() error {
	if tcp, ok := c.raw.(*net.TCPConn); ok {
		return tcp.CloseWrite()
	}
	return c.raw.Close()
}

// acceptReality returns after the handshake of an app. For a visitor it returns an error once the
// connection to the borrowed website has ended.
func acceptReality(output *recordWriter, raw net.Conn, config *reality.Config) (net.Conn, error) {
	conn, err := reality.Server(context.Background(), realityConn{output, raw}, config)
	if err != nil {
		return nil, err // Not a nil *reality.Conn inside an interface.
	}
	return conn, nil
}
