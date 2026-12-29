package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// decoy is the small website a visitor without a password sees. It answers byte for byte like
// nginx with one page (deploy/tests/check_anytls_decoy.sh compares them), because net/http has
// its own header order and its own error texts, which give it away.
type decoy struct {
	page atomic.Pointer[decoyPage]

	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
}

type decoyPage struct{ html, etag, modified string }

const (
	visitorTimeout  = 60 * time.Second // nginx waits this long for a request
	keepAlive       = 65 * time.Second // and this long for the next one.
	visitorRequests = 1000
	visitorLine     = 8 << 10
	visitorHeaders  = 32 << 10
	visitorBody     = 1 << 20

	// Codes nginx uses inside and shows as 400.
	headerTooLarge = 494
	plainToTLS     = 497
)

var errVisitor = errors.New("the visitor left")

func newDecoy() *decoy { return &decoy{conns: map[net.Conn]struct{}{}} }

func (d *decoy) setPage(page *DecoyState) {
	if page == nil || page.HTML == "" {
		d.page.Store(nil)
		return
	}
	// The page has no file date. This one follows its text, so it is the same after a restart.
	sum := sha256.Sum256([]byte(page.HTML))
	changed := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(binary.BigEndian.Uint32(sum[:])%(365*24*3600)) * time.Second)
	d.page.Store(&decoyPage{
		html:     page.HTML,
		etag:     fmt.Sprintf(`"%x-%x"`, changed.Unix(), len(page.HTML)),
		modified: changed.Format(http.TimeFormat),
	})
}

func (d *decoy) serve(conn net.Conn, r *bufio.Reader) {
	defer conn.Close()
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.conns[conn] = struct{}{}
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.conns, conn)
		d.mu.Unlock()
	}()
	for n := 1; ; n++ {
		if n > 1 {
			conn.SetDeadline(time.Now().Add(keepAlive))
			if _, err := r.Peek(1); err != nil {
				return
			}
		}
		conn.SetDeadline(time.Now().Add(visitorTimeout))
		v, status, err := readVisit(r)
		if err != nil {
			return
		}
		v.keep = v.keep && n < visitorRequests
		if _, err := io.WriteString(conn, d.answer(v, status)); err != nil {
			return
		}
		if !v.keep {
			if v.length > 0 || v.chunked {
				linger(conn, r)
			}
			return
		}
		if v.discardBody(r) != nil {
			return
		}
	}
}

// linger reads on for a while, as nginx does, so a visitor who still sends gets the answer.
func linger(conn net.Conn, r io.Reader) {
	end := time.Now().Add(30 * time.Second)
	for buffer := make([]byte, 4<<10); time.Now().Before(end); {
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := r.Read(buffer); err != nil {
			return
		}
	}
}

// answerPlain tells a visitor who speaks no TLS what is wrong. The start was read already.
func answerPlain(conn net.Conn, start []byte) {
	v, status, err := readVisit(bufio.NewReader(io.MultiReader(bytes.NewReader(start), conn)))
	if err != nil {
		return
	}
	if status == 0 {
		status = plainToTLS
	}
	v.keep = false
	io.WriteString(conn, errorAnswer(v, status, ""))
}

func (d *decoy) stop() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	for conn := range d.conns {
		go abort(conn)
	}
}

// visit is one request, as far as a small website looks at it.
type visit struct {
	method, path  string
	bare          bool // HTTP/0.9: a page without headers.
	keep, chunked bool
	length        int64
	headers       map[string]string
}

// readVisit reads one request with nginx's rules. A status other than 0 is the error to answer. It
// comes with the first wrong byte: waiting for the rest of a line would tell nginx and this apart.
func readVisit(r *bufio.Reader) (*visit, int, error) {
	v := &visit{headers: map[string]string{}}
	minor, status, err := v.readLine(r)
	if err != nil || status != 0 || v.bare {
		v.keep = false
		return v, status, err
	}
	for total := 0; ; {
		line, err := r.ReadSlice('\n')
		whole := string(line)
		for errors.Is(err, bufio.ErrBufferFull) && len(whole) <= visitorLine {
			line, err = r.ReadSlice('\n')
			whole += string(line)
		}
		total += len(whole)
		if len(whole) > visitorLine || total > visitorHeaders {
			return v, headerTooLarge, nil
		}
		if err != nil {
			return v, 0, errVisitor
		}
		whole = strings.TrimSuffix(strings.TrimSuffix(whole, "\n"), "\r")
		if whole == "" {
			break
		}
		if strings.Contains(whole, "\x00") {
			return v, http.StatusBadRequest, nil
		}
		name, value, _ := strings.Cut(whole, ":")
		name = strings.ToLower(name)
		if _, twice := v.headers[name]; twice && (name == "host" || name == "content-length" || name == "transfer-encoding") {
			return v, http.StatusBadRequest, nil
		}
		v.headers[name] = strings.TrimSpace(value)
	}
	host, named := v.headers["host"]
	if minor > 0 && !named || named && (host == "" || strings.ContainsAny(host, "/ \t") || strings.Contains(host, "..")) {
		return v, http.StatusBadRequest, nil
	}
	if length, given := v.headers["content-length"]; given {
		if v.length, err = strconv.ParseInt(length, 10, 64); err != nil || length[0] < '0' || length[0] > '9' {
			return v, http.StatusBadRequest, nil
		}
	}
	if coding, given := v.headers["transfer-encoding"]; given {
		if _, both := v.headers["content-length"]; both || minor == 0 {
			return v, http.StatusBadRequest, nil
		}
		if !strings.EqualFold(coding, "chunked") {
			return v, http.StatusNotImplemented, nil
		}
		v.chunked = true
	}
	connection := strings.ToLower(v.headers["connection"])
	v.keep = minor > 0 && !strings.Contains(connection, "close") || minor == 0 && strings.Contains(connection, "keep-alive")
	switch {
	case v.method == http.MethodTrace:
		v.keep = false
		return v, http.StatusMethodNotAllowed, nil
	case v.length > visitorBody:
		v.keep = false
		return v, http.StatusRequestEntityTooLarge, nil
	}
	return v, 0, nil
}

// readLine reads the request line and returns the second digit of the HTTP version.
func (v *visit) readLine(r *bufio.Reader) (minor, status int, err error) {
	size := 0
	next := func() (byte, bool) {
		var c byte
		if err == nil {
			c, err = r.ReadByte()
		}
		if size++; err == nil && size > visitorLine {
			status = http.StatusRequestURITooLong
		}
		return c, err == nil && status == 0
	}
	bad := func() (int, int, error) {
		if err != nil {
			return 0, 0, errVisitor
		}
		if status == 0 {
			status = http.StatusBadRequest
		}
		return 0, status, nil
	}
	c, ok := next()
	for ok && (c == '\r' || c == '\n') {
		c, ok = next()
	}
	var method, target, protocol strings.Builder
	for ; ok && c != ' '; c, ok = next() {
		if (c < 'A' || c > 'Z') && c != '_' && c != '-' {
			return bad()
		}
		method.WriteByte(c)
	}
	for ok && c == ' ' {
		c, ok = next()
	}
	if !ok || method.Len() == 0 || c != '/' && (c|0x20 < 'a' || c|0x20 > 'z') {
		return bad()
	}
	for ; ok && c != ' ' && c != '\r' && c != '\n'; c, ok = next() {
		if c < 0x20 || c == 0x7f {
			return bad()
		}
		target.WriteByte(c)
	}
	for ok && c == ' ' {
		c, ok = next()
	}
	for ; ok && c != '\n'; c, ok = next() {
		if c != '\r' {
			protocol.WriteByte(c)
		}
		if text := protocol.String(); !strings.HasPrefix("HTTP/", text) && !strings.HasPrefix(text, "HTTP/") {
			return bad()
		}
	}
	if !ok {
		return bad()
	}
	v.method = method.String()
	if v.path, ok = visitPath(target.String()); !ok {
		return bad()
	}
	if protocol.Len() == 0 {
		v.bare = true
		if v.method != http.MethodGet {
			return bad()
		}
		return 0, 0, nil
	}
	major, rest, _ := strings.Cut(strings.TrimRight(protocol.String()[len("HTTP/"):], " "), ".")
	first, firstErr := strconv.ParseUint(major, 10, 16)
	second, secondErr := strconv.ParseUint(rest, 10, 16)
	switch {
	case firstErr != nil || first < 1:
		return bad()
	case first > 1:
		return 0, http.StatusHTTPVersionNotSupported, nil
	case secondErr != nil || second > 99:
		return bad()
	}
	return int(second), 0, nil
}

// visitPath resolves an address as nginx does. A path that leaves the root is an error.
func visitPath(target string) (string, bool) {
	if target[0] != '/' {
		_, rest, full := strings.Cut(target, "://")
		host, path, _ := strings.Cut(rest, "/")
		if !full || host == "" {
			return "", false
		}
		target = "/" + path
	}
	target, _, _ = strings.Cut(target, "#")
	target, _, _ = strings.Cut(target, "?")
	decoded, err := url.PathUnescape(target)
	if err != nil || strings.Contains(decoded, "\x00") {
		return "", false
	}
	var parts []string
	folder := false
	for _, part := range strings.Split(decoded, "/") {
		folder = part == "" || part == "." || part == ".."
		switch {
		case part == "..":
			if len(parts) == 0 {
				return "", false
			}
			parts = parts[:len(parts)-1]
		case !folder:
			parts = append(parts, part)
		}
	}
	path := "/" + strings.Join(parts, "/")
	if folder && len(parts) > 0 {
		path += "/"
	}
	return path, true
}

func (v *visit) discardBody(r *bufio.Reader) error {
	if !v.chunked {
		_, err := io.CopyN(io.Discard, r, v.length)
		return err
	}
	if _, err := io.Copy(io.Discard, io.LimitReader(httputil.NewChunkedReader(r), visitorBody)); err != nil {
		return err
	}
	line, err := r.ReadSlice('\n')
	if err == nil && len(line) > 2 {
		err = errVisitor // Trailers. No visitor of a small website sends them.
	}
	return err
}

func (d *decoy) answer(v *visit, status int) string {
	page := d.page.Load()
	found := page != nil && (v.path == "/" || v.path == "/index.html")
	read := v.method == http.MethodGet || v.method == http.MethodHead
	switch {
	case status != 0:
	case found && read:
		return page.answer(v)
	case found || page != nil && !read && v.method != http.MethodPost:
		status = http.StatusMethodNotAllowed
	default:
		status = http.StatusNotFound
	}
	return errorAnswer(v, status, "")
}

// answer gives the page, a part of it, or nothing to a browser that has it.
func (p *decoyPage) answer(v *visit) string {
	if v.bare {
		return p.html
	}
	since, dated := v.headers["if-modified-since"]
	tag, tagged := v.headers["if-none-match"]
	if (dated || tagged) && (!dated || since == p.modified) && (!tagged || tag == "*" || strings.Contains(tag, p.etag)) {
		return head(http.StatusNotModified) + "Last-Modified: " + p.modified + v.connection() + "ETag: " + p.etag + "\r\n\r\n"
	}
	status, body, last := http.StatusOK, p.html, "Accept-Ranges: bytes"
	if part, asked := v.headers["range"]; asked && v.headers["if-range"] == "" {
		from, to, ok := pageRange(part, len(body))
		if ok && from >= to {
			return errorAnswer(v, http.StatusRequestedRangeNotSatisfiable, fmt.Sprintf("Content-Range: bytes */%d\r\n", len(body)))
		}
		if ok {
			status, last = http.StatusPartialContent, fmt.Sprintf("Content-Range: bytes %d-%d/%d", from, to-1, len(body))
			body = body[from:to]
		}
	}
	text := head(status) + fmt.Sprintf("Content-Type: text/html\r\nContent-Length: %d\r\nLast-Modified: %s", len(body), p.modified) +
		v.connection() + "ETag: " + p.etag + "\r\n" + last + "\r\n\r\n"
	if v.method == http.MethodHead {
		return text
	}
	return text + body
}

// pageRange understands one range. Anything else gets the whole page, which HTTP allows.
func pageRange(text string, size int) (from, to int, ok bool) {
	text, isBytes := strings.CutPrefix(text, "bytes=")
	first, last, isRange := strings.Cut(text, "-")
	if !isBytes || !isRange {
		return 0, 0, false
	}
	to = size
	if first == "" {
		n, err := strconv.ParseUint(last, 10, 31)
		return max(0, size-int(n)), size, err == nil
	}
	start, err := strconv.ParseUint(first, 10, 31)
	if err == nil && last != "" {
		var end uint64
		end, err = strconv.ParseUint(last, 10, 31)
		to = min(size, int(end)+1)
	}
	return int(start), to, err == nil
}

func (v *visit) connection() string {
	if v.keep {
		return "\r\nConnection: keep-alive\r\n"
	}
	return "\r\nConnection: close\r\n"
}

func head(status int) string {
	return fmt.Sprintf("HTTP/1.1 %s\r\nServer: nginx\r\nDate: %s\r\n", statusText(status), time.Now().UTC().Format(http.TimeFormat))
}

func statusText(status int) string {
	switch status {
	case headerTooLarge, plainToTLS:
		status = http.StatusBadRequest
	case http.StatusMethodNotAllowed:
		return "405 Not Allowed"
	case http.StatusRequestURITooLong:
		return "414 Request-URI Too Large"
	}
	return fmt.Sprintf("%d %s", status, http.StatusText(status))
}

func errorAnswer(v *visit, status int, extra string) string {
	heading, title, detail := statusText(status), statusText(status), ""
	switch status {
	case headerTooLarge:
		title, detail = "400 Request Header Or Cookie Too Large", "Request Header Or Cookie Too Large"
	case plainToTLS:
		title, detail = "400 The plain HTTP request was sent to HTTPS port", "The plain HTTP request was sent to HTTPS port"
	}
	if detail != "" {
		detail = "<center>" + detail + "</center>\r\n"
	}
	body := "<html>\r\n<head><title>" + title + "</title></head>\r\n<body>\r\n<center><h1>" + heading +
		"</h1></center>\r\n" + detail + "<hr><center>nginx</center>\r\n</body>\r\n</html>\r\n"
	if v.bare {
		return body
	}
	text := head(status) + fmt.Sprintf("Content-Type: text/html\r\nContent-Length: %d", len(body)) + v.connection() + extra + "\r\n"
	if v.method == http.MethodHead {
		return text
	}
	return text + body
}

// looksLikeHTTP decides early, so a visitor gets an answer without waiting for 32 bytes.
func looksLikeHTTP(prefix []byte) bool {
	for _, start := range httpStarts {
		if bytes.HasPrefix(prefix, []byte(start)) {
			return true
		}
	}
	line, _, complete := strings.Cut(string(prefix), "\n")
	if !complete || len(line) < 8 {
		return false
	}
	for _, c := range strings.TrimSuffix(line, "\r") {
		if c < 0x20 || c > 0x7e {
			return false
		}
	}
	return true
}

var httpStarts = []string{"GET /", "GET http", "HEAD /", "POST /", "PUT /", "OPTIONS ", "DELETE /", "PATCH /", "CONNECT ", "TRACE /", "PRI * HTTP/2"}

// startedConn gives back the start of a connection that was read already.
type startedConn struct {
	net.Conn
	start []byte
}

func (c *startedConn) Read(b []byte) (int, error) {
	if len(c.start) == 0 {
		return c.Conn.Read(b)
	}
	n := copy(b, c.start)
	if c.start = c.start[n:]; len(c.start) == 0 {
		c.start = nil // Free it: a login can stay for days.
	}
	return n, nil
}

// bufferedConn keeps bytes that were read ahead.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(b []byte) (int, error) { return c.r.Read(b) }
