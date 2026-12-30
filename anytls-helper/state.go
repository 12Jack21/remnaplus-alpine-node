package main

import (
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/xtls/reality"
)

const (
	maxDecoyBytes = 64 << 10
	// HTTP/2 is not offered: a real HTTP/2 server speaks first, and that would break AnyTLS.
	defaultALPN = "http/1.1"
)

// State is everything the node agent tells the helper. It is always sent whole.
type State struct {
	ConfigHash string         `json:"configHash"`
	Inbounds   []InboundState `json:"inbounds"`
}

type InboundState struct {
	Tag                 string   `json:"tag"`
	Listen              string   `json:"listen"`
	Port                int      `json:"port"`
	AcceptProxyProtocol bool     `json:"acceptProxyProtocol"`
	Upstream            string   `json:"upstream"`
	TLS                 TLSState `json:"tls"`
	// Reality replaces TLS and the decoy: visitors get a borrowed website.
	Reality *RealityState `json:"reality,omitempty"`
	Decoy   *DecoyState   `json:"decoy,omitempty"`
	Users   []UserState   `json:"users"`
}

type TLSState struct {
	Certificate []string `json:"certificate"`
	Key         []string `json:"key"`
	ALPN        []string `json:"alpn,omitempty"`
}

type DecoyState struct {
	HTML string `json:"html"`
}

// UserState is one VLESS client of the generated Xray inbound. Its UUID is also the AnyTLS password.
type UserState struct {
	ID   string `json:"id"`
	UUID string `json:"uuid"`
}

type passwordHash [sha256.Size]byte

type account struct {
	id   string
	uuid [16]byte
}

// userTable is immutable; a change replaces the whole table.
type userTable struct {
	accounts   map[passwordHash]account
	duplicates int
	invalid    int
}

func buildUserTable(users []UserState) *userTable {
	table := &userTable{accounts: make(map[passwordHash]account, len(users))}
	refused := map[passwordHash]struct{}{}
	for _, user := range users {
		uuid, ok := parseUUID(user.UUID)
		if !ok || user.ID == "" {
			table.invalid++
			continue
		}
		hash := passwordHash(sha256.Sum256([]byte(strings.ToLower(user.UUID))))
		if _, taken := refused[hash]; taken {
			table.duplicates++
			continue
		}
		if existing, taken := table.accounts[hash]; taken {
			if existing.id == user.ID {
				continue
			}
			// AnyTLS knows users by password alone. Guessing would bill the wrong person.
			delete(table.accounts, hash)
			refused[hash] = struct{}{}
			table.duplicates += 2
			continue
		}
		table.accounts[hash] = account{id: user.ID, uuid: uuid}
	}
	return table
}

func parseUUID(text string) (uuid [16]byte, ok bool) {
	if len(text) != 36 || text[8] != '-' || text[13] != '-' || text[18] != '-' || text[23] != '-' {
		return uuid, false
	}
	n, err := hex.Decode(uuid[:], []byte(strings.ReplaceAll(text, "-", "")))
	return uuid, err == nil && n == len(uuid)
}

func (in InboundState) address() string {
	return net.JoinHostPort(in.Listen, strconv.Itoa(in.Port))
}

func (in InboundState) validate() error {
	switch {
	case in.Tag == "":
		return errors.New("inbound without a tag")
	case net.ParseIP(in.Listen) == nil:
		return fmt.Errorf("inbound %q: listen must be an IP address", in.Tag)
	case in.Port < 1 || in.Port > 65535:
		return fmt.Errorf("inbound %q: port is out of range", in.Tag)
	case !strings.HasPrefix(in.Upstream, "@") || len(in.Upstream) < 2 || len(in.Upstream) > 100:
		return fmt.Errorf("inbound %q: upstream must be an abstract socket", in.Tag)
	case in.Decoy != nil && len(in.Decoy.HTML) > maxDecoyBytes:
		return fmt.Errorf("inbound %q: decoy page is larger than 64 KiB", in.Tag)
	}
	return nil
}

func (s State) validate() error {
	tags := map[string]struct{}{}
	for _, in := range s.Inbounds {
		if err := in.validate(); err != nil {
			return err
		}
		if _, taken := tags[in.Tag]; taken {
			return fmt.Errorf("inbound tag %q is used twice", in.Tag)
		}
		tags[in.Tag] = struct{}{}
	}
	return nil
}

// security is what a connection must pass before the AnyTLS login: our own certificate or REALITY.
type security struct {
	tls         *tls.Config
	reality     *reality.Config
	expiresAt   time.Time // Zero for REALITY, which has no certificate of ours.
	fingerprint [sha512.Size256]byte
}

func (in InboundState) fingerprint() [sha512.Size256]byte {
	if in.Reality != nil {
		return in.Reality.fingerprint()
	}
	return in.TLS.fingerprint()
}

func (in InboundState) security() (*security, error) {
	if in.Reality != nil {
		return in.Reality.load()
	}
	return in.TLS.load()
}

func (t TLSState) fingerprint() [sha512.Size256]byte {
	return sha512.Sum512_256([]byte(strings.Join(t.Certificate, "\n") + "\x00" +
		strings.Join(t.Key, "\n") + "\x00" + strings.Join(t.ALPN, ",")))
}

func (t TLSState) load() (*security, error) {
	pair, err := tls.X509KeyPair([]byte(strings.Join(t.Certificate, "\n")), []byte(strings.Join(t.Key, "\n")))
	if err != nil {
		// The error of X509KeyPair names no key material.
		return nil, fmt.Errorf("certificate cannot be used: %w", err)
	}
	leaf := pair.Leaf
	if leaf == nil {
		if leaf, err = x509.ParseCertificate(pair.Certificate[0]); err != nil {
			return nil, fmt.Errorf("certificate cannot be used: %w", err)
		}
	}
	if time.Now().After(leaf.NotAfter) {
		return nil, fmt.Errorf("certificate expired on %s", leaf.NotAfter.UTC().Format(time.DateOnly))
	}
	alpn := t.ALPN
	if len(alpn) == 0 {
		alpn = []string{defaultALPN}
	}
	return &security{
		tls: &tls.Config{
			Certificates: []tls.Certificate{pair},
			MinVersion:   tls.VersionTLS12,
			NextProtos:   alpn,
		},
		expiresAt:   leaf.NotAfter,
		fingerprint: t.fingerprint(),
	}, nil
}
