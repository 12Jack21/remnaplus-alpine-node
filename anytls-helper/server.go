package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anytls/sing-anytls/padding"
	"github.com/anytls/sing-anytls/session"
	singatomic "github.com/sagernet/sing/common/atomic"
	"github.com/sagernet/sing/common/logger"
)

const (
	// The limit for silent connections while many of them wait.
	busyTimeout = 10 * time.Second
	// The whole password hash arrives in one TLS record, so the rest of a shorter start is late.
	loginRest  = 300 * time.Millisecond
	maxPending = 1024
)

// A client sends its password at once. A visitor may stay silent as long as nginx allows.
var loginTimeout = visitorTimeout

// Server runs all AnyTLS inbounds of a node.
type Server struct {
	upstreamUID int
	padding     singatomic.TypedValue[*padding.PaddingFactory]

	mu         sync.Mutex
	configHash string
	inbounds   map[string]*inbound
	errors     map[string]string
}

func NewServer(upstreamUID int) *Server {
	s := &Server{upstreamUID: upstreamUID, inbounds: map[string]*inbound{}, errors: map[string]string{}}
	padding.UpdatePaddingScheme(padding.DefaultPaddingScheme, &s.padding)
	return s
}

type inbound struct {
	server   *Server
	tag      string
	address  string
	proxied  bool
	listener net.Listener
	upstream atomic.Pointer[string]
	security atomic.Pointer[security]
	users    atomic.Pointer[userTable]
	decoy    *decoy
	pending  chan struct{}
	streams  atomic.Int64
	failures atomic.Int64

	mu       sync.Mutex
	closed   bool
	sessions map[*login]struct{}
}

type login struct {
	hash    passwordHash
	account account
	conn    net.Conn
}

// Apply replaces the whole state. A broken inbound keeps what it had and never stops the others.
func (s *Server) Apply(state State) error {
	if err := state.validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	wanted := map[string]InboundState{}
	for _, in := range state.Inbounds {
		wanted[in.Tag] = in
	}
	for tag, running := range s.inbounds {
		if next, keep := wanted[tag]; !keep || next.address() != running.address || next.AcceptProxyProtocol != running.proxied {
			running.stop()
			delete(s.inbounds, tag)
		}
	}
	s.errors = map[string]string{}
	var failed []error
	for _, in := range state.Inbounds {
		if err := s.applyInbound(in); err != nil {
			s.errors[in.Tag] = err.Error()
			failed = append(failed, fmt.Errorf("inbound %q: %w", in.Tag, err))
		}
	}
	s.configHash = state.ConfigHash
	return errors.Join(failed...)
}

func (s *Server) applyInbound(in InboundState) error {
	running := s.inbounds[in.Tag]
	var next *security
	var securityErr error
	if running == nil || running.security.Load().fingerprint != in.fingerprint() {
		next, securityErr = in.security()
	}
	if running == nil {
		if securityErr != nil {
			return securityErr
		}
		listener, err := net.Listen("tcp", in.address())
		if err != nil {
			return err
		}
		running = &inbound{
			server: s, tag: in.Tag, address: in.address(), proxied: in.AcceptProxyProtocol,
			listener: listener, decoy: newDecoy(), pending: make(chan struct{}, maxPending),
			sessions: map[*login]struct{}{},
		}
		s.inbounds[in.Tag] = running
		defer func() { go running.accept() }()
	}
	if next != nil {
		running.security.Store(next)
	}
	running.upstream.Store(&in.Upstream)
	running.decoy.setPage(in.Decoy)
	running.setUsers(buildUserTable(in.Users))
	return securityErr
}

// setUsers swaps the table and closes only sessions whose user or password is gone.
func (in *inbound) setUsers(table *userTable) {
	in.mu.Lock()
	in.users.Store(table)
	var stale []net.Conn
	for l := range in.sessions {
		if table.accounts[l.hash] != l.account {
			stale = append(stale, l.conn)
		}
	}
	in.mu.Unlock()
	for _, conn := range stale {
		abort(conn)
	}
}

func (in *inbound) stop() {
	in.listener.Close()
	in.decoy.stop()
	in.mu.Lock()
	in.closed = true
	var open []net.Conn
	for l := range in.sessions {
		open = append(open, l.conn)
	}
	in.mu.Unlock()
	for _, conn := range open {
		abort(conn)
	}
}

// abort closes at once. A normal TLS close would first wait for a slow peer.
func abort(conn net.Conn) {
	conn.SetDeadline(time.Now())
	if t, ok := conn.(interface{ NetConn() net.Conn }); ok {
		conn = t.NetConn()
	}
	conn.Close()
}

func (in *inbound) accept() {
	for {
		conn, err := in.listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			log.Printf("inbound %q: accept: %v", in.tag, err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		select {
		case in.pending <- struct{}{}:
			go in.serve(conn)
		default:
			conn.Close()
		}
	}
}

func (in *inbound) serve(raw net.Conn) {
	var once sync.Once
	settled := func() { once.Do(func() { <-in.pending }) }
	defer settled()

	patience := loginTimeout
	if len(in.pending) > maxPending/2 {
		patience = busyTimeout
	}
	raw.SetDeadline(time.Now().Add(patience))
	source, destination := addrPort(raw.RemoteAddr()), addrPort(raw.LocalAddr())
	conn := raw
	if in.proxied {
		r := bufio.NewReaderSize(raw, 1<<10)
		reported, err := readProxyV2(r, source)
		if err != nil {
			raw.Close()
			return
		}
		source, conn = reported, &bufferedConn{Conn: raw, r: r}
	}
	output := &recordWriter{Conn: conn}
	var tlsConn net.Conn
	security := in.security.Load()
	if security.reality != nil {
		if patience == loginTimeout {
			raw.SetDeadline(time.Time{}) // The borrowed website decides how long a visitor may stay.
		}
		var err error
		if tlsConn, err = acceptReality(output, raw, security.reality); err != nil {
			raw.Close()
			return
		}
	} else {
		// Like nginx, answer a visitor who speaks no TLS in plain HTTP.
		first := make([]byte, 4<<10)
		n, _ := conn.Read(first)
		if first = first[:n]; n == 0 {
			raw.Close()
			return
		}
		if first[0] != 0x16 && first[0] < 0x80 {
			answerPlain(conn, first)
			raw.Close()
			return
		}
		output.Conn = &startedConn{Conn: conn, start: first}
		own := tls.Server(output, security.tls)
		if err := own.HandshakeContext(context.Background()); err != nil {
			raw.Close()
			return
		}
		tlsConn = own
	}
	r := bufio.NewReaderSize(tlsConn, 1<<10)
	buffered := &bufferedConn{Conn: tlsConn, r: r}
	tlsConn.SetDeadline(time.Now().Add(patience))
	hash, http, err := readLogin(tlsConn, r)
	if err != nil {
		raw.Close()
		return
	}
	user, known := in.users.Load().accounts[hash]
	if !known && security.reality != nil {
		in.failures.Add(1) // It has our public key, so it is an app and not a visitor.
		abort(tlsConn)
		return
	}
	if !known {
		if !http {
			in.failures.Add(1)
		}
		settled()
		in.decoy.serve(tlsConn, r)
		return
	}
	if err := discardLogin(r); err != nil {
		raw.Close()
		return
	}
	tlsConn.SetDeadline(time.Time{})
	settled()

	l := &login{hash: hash, account: user, conn: tlsConn}
	if !in.register(l) {
		abort(tlsConn)
		return
	}
	defer in.unregister(l)
	output.collect()
	output.session = true
	in.run(&sessionConn{bufferedConn: buffered, output: output}, user, source, destination)
}

func (in *inbound) run(conn net.Conn, user account, source, destination netip.AddrPort) {
	s := session.NewServerSession(conn, func(stream *session.Stream) {
		in.streams.Add(1)
		defer in.streams.Add(-1)
		o := origin{user: user, upstream: *in.upstream.Load(), upstreamUID: in.server.upstreamUID, source: source, destination: destination}
		if err := o.handle(stream); err != nil {
			reportUpstreamFailure(in.tag, err)
		}
	}, &in.server.padding, logger.NOP())
	s.Run()
	s.Close()
}

// recordWriter is the connection below TLS. It sends all TLS records of one write together. crypto/tls makes one system call per
// record, which is a large part of the cost of a fast download.
type recordWriter struct {
	net.Conn
	mu         sync.Mutex
	collecting bool
	pending    []byte

	session bool // Only the session's own goroutine reads, so these two need no lock.
	pace    pacer
}

func (w *recordWriter) Read(b []byte) (int, error) {
	if !w.session {
		return w.Conn.Read(b)
	}
	w.pace.wait()
	n, err := w.Conn.Read(b)
	w.pace.read(n, len(b))
	return n, err
}

func (w *recordWriter) collect() {
	w.mu.Lock()
	w.collecting = true
	w.mu.Unlock()
}

func (w *recordWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.collecting {
		return w.Conn.Write(b)
	}
	if w.pending == nil {
		w.pending = recordPool.Get().(*[56 << 10]byte)[:0]
	}
	if len(w.pending)+len(b) > cap(w.pending) {
		if err := w.flushLocked(true); err != nil {
			return 0, err
		}
	}
	if len(b) > cap(w.pending) {
		return w.Conn.Write(b)
	}
	w.pending = append(w.pending, b...)
	return len(b), nil
}

func (w *recordWriter) flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.flushLocked(false)
}

func (w *recordWriter) flushLocked(keep bool) error {
	if w.pending == nil {
		return nil
	}
	var err error
	if len(w.pending) > 0 {
		_, err = w.Conn.Write(w.pending)
	}
	if keep {
		w.pending = w.pending[:0]
	} else {
		recordPool.Put((*[56 << 10]byte)(w.pending[:cap(w.pending)]))
		w.pending = nil
	}
	return err
}

var recordPool = sync.Pool{New: func() any { return new([56 << 10]byte) }}

// sessionConn is what the AnyTLS session reads and writes. The session writes one frame at a time.
type sessionConn struct {
	*bufferedConn
	output *recordWriter
}

func (c *sessionConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if flushErr := c.output.flush(); err == nil {
		err = flushErr
	}
	return n, err
}

// readLogin looks at the first bytes without consuming them, so the decoy can still read them.
func readLogin(conn net.Conn, r *bufio.Reader) (hash passwordHash, http bool, err error) {
	for n := 1; ; n = r.Buffered() + 1 {
		if n > len(hash) {
			n = len(hash)
		}
		if _, err := r.Peek(n); err != nil {
			var late net.Error
			if r.Buffered() > 0 && errors.As(err, &late) && late.Timeout() {
				return hash, true, nil // Too short for a password: the website answers it.
			}
			return hash, false, err
		}
		if n == 1 {
			conn.SetReadDeadline(time.Now().Add(loginRest))
		}
		prefix, _ := r.Peek(min(r.Buffered(), len(hash)))
		http := looksLikeHTTP(prefix)
		if len(prefix) == len(hash) {
			copy(hash[:], prefix) // Decides first: a hash can look like text by chance.
			return hash, http, nil
		}
		if http {
			return hash, true, nil
		}
	}
}

func discardLogin(r *bufio.Reader) error {
	if _, err := r.Discard(len(passwordHash{})); err != nil {
		return err
	}
	var size [2]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return err
	}
	_, err := r.Discard(int(binary.BigEndian.Uint16(size[:])))
	return err
}

// register checks the table again: the user may have been removed during the login.
func (in *inbound) register(l *login) bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.closed || in.users.Load().accounts[l.hash] != l.account {
		return false
	}
	in.sessions[l] = struct{}{}
	return true
}

func (in *inbound) unregister(l *login) {
	in.mu.Lock()
	delete(in.sessions, l)
	in.mu.Unlock()
}

var lastUpstreamReport atomic.Int64

// reportUpstreamFailure logs at most one line every ten seconds. Xray restarts are normal.
func reportUpstreamFailure(tag string, err error) {
	now := time.Now().Unix()
	last := lastUpstreamReport.Load()
	if now-last < 10 || !lastUpstreamReport.CompareAndSwap(last, now) {
		return
	}
	log.Printf("inbound %q: Xray is not reachable: %v", tag, err)
}

type Status struct {
	Version    string          `json:"version"`
	ConfigHash string          `json:"configHash"`
	Error      *string         `json:"error"`
	Inbounds   []InboundStatus `json:"inbounds"`
}

type InboundStatus struct {
	Tag                  string     `json:"tag"`
	Listening            bool       `json:"listening"`
	Users                int        `json:"users"`
	DuplicatePasswords   int        `json:"duplicatePasswords"`
	InvalidUsers         int        `json:"invalidUsers"`
	Sessions             int        `json:"sessions"`
	Streams              int64      `json:"streams"`
	RejectedLogins       int64      `json:"rejectedLogins"`
	CertificateExpiresAt *time.Time `json:"certificateExpiresAt"`
}

func (s *Server) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	status := Status{Version: version + features, ConfigHash: s.configHash, Inbounds: []InboundStatus{}}
	var problems []string
	for tag, problem := range s.errors {
		problems = append(problems, tag+": "+problem)
		if s.inbounds[tag] == nil {
			status.Inbounds = append(status.Inbounds, InboundStatus{Tag: tag})
		}
	}
	for tag, in := range s.inbounds {
		table := in.users.Load()
		var expires *time.Time
		if at := in.security.Load().expiresAt.UTC(); !at.IsZero() {
			expires = &at
		}
		in.mu.Lock()
		sessions := len(in.sessions)
		in.mu.Unlock()
		status.Inbounds = append(status.Inbounds, InboundStatus{
			Tag: tag, Listening: true, Users: len(table.accounts), DuplicatePasswords: table.duplicates, InvalidUsers: table.invalid,
			Sessions: sessions, Streams: in.streams.Load(), RejectedLogins: in.failures.Load(),
			CertificateExpiresAt: expires,
		})
	}
	sort.Slice(status.Inbounds, func(i, j int) bool { return status.Inbounds[i].Tag < status.Inbounds[j].Tag })
	if len(problems) > 0 {
		sort.Strings(problems)
		joined := strings.Join(problems, "; ")
		status.Error = &joined
	}
	return status
}

func (s *Server) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for tag, in := range s.inbounds {
		in.stop()
		delete(s.inbounds, tag)
	}
}
