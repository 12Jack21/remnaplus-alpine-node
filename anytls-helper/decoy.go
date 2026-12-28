package main

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// decoy is the small website a visitor without a password sees.
type decoy struct {
	html   atomic.Pointer[string]
	conns  chan net.Conn
	done   chan struct{}
	once   sync.Once
	server *http.Server
}

func newDecoy() *decoy {
	d := &decoy{conns: make(chan net.Conn), done: make(chan struct{})}
	d.server = &http.Server{
		Handler:           d,
		ReadHeaderTimeout: 15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       65 * time.Second,
		MaxHeaderBytes:    8 << 10,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	go d.server.Serve(d)
	return d
}

func (d *decoy) setPage(page *DecoyState) {
	if page == nil || page.HTML == "" {
		d.html.Store(nil)
		return
	}
	d.html.Store(&page.HTML)
}

func (d *decoy) serve(conn net.Conn) {
	select {
	case d.conns <- conn:
	case <-d.done:
		conn.Close()
	}
}

func (d *decoy) Accept() (net.Conn, error) {
	select {
	case conn := <-d.conns:
		return conn, nil
	case <-d.done:
		return nil, net.ErrClosed
	}
}

func (d *decoy) Close() error {
	d.once.Do(func() { close(d.done) })
	return nil
}

func (d *decoy) Addr() net.Addr { return &net.TCPAddr{} }

func (d *decoy) stop() {
	d.Close()
	d.server.Close()
}

func (d *decoy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	status, body := http.StatusNotFound, ""
	page := d.html.Load()
	switch {
	case r.Method != http.MethodGet && r.Method != http.MethodHead:
		status = http.StatusMethodNotAllowed
	case page != nil && (r.URL.Path == "/" || r.URL.Path == "/index.html"):
		status, body = http.StatusOK, *page
	}
	if body == "" {
		body = errorPage(status)
	}
	w.Header().Set("Server", "nginx")
	w.Header().Set("Content-Type", "text/html")
	w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		io.WriteString(w, body)
	}
}

func errorPage(status int) string {
	title := fmt.Sprintf("%d %s", status, http.StatusText(status))
	if status == http.StatusMethodNotAllowed {
		title = "405 Not Allowed"
	}
	return "<html>\r\n<head><title>" + title + "</title></head>\r\n<body>\r\n<center><h1>" + title +
		"</h1></center>\r\n<hr><center>nginx</center>\r\n</body>\r\n</html>\r\n"
}

// plainHTTPAnswer is what a web server says to plain HTTP on its TLS port.
func plainHTTPAnswer() string {
	body := strings.Replace(errorPage(http.StatusBadRequest), "<center><h1>400 Bad Request</h1></center>",
		"<center><h1>400 Bad Request</h1></center>\r\n<center>The plain HTTP request was sent to HTTPS port</center>", 1)
	return fmt.Sprintf("HTTP/1.1 400 Bad Request\r\nServer: nginx\r\nDate: %s\r\nContent-Type: text/html\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		time.Now().UTC().Format(http.TimeFormat), len(body), body)
}

// looksLikeHTTP decides early, so a visitor gets an answer without waiting for 32 bytes.
// A password hash passes this test by chance less than once in 10^15 logins.
func looksLikeHTTP(prefix []byte) bool {
	if startsWithMethod(string(prefix), false) {
		return true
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

var httpStarts = []string{"GET /", "HEAD /", "POST /", "PUT /", "OPTIONS ", "DELETE /", "PATCH /", "CONNECT ", "TRACE /", "PRI * HTTP/2"}

// startsWithMethod also accepts a cut-off start when only a few bytes were read.
func startsWithMethod(prefix string, cut bool) bool {
	for _, start := range httpStarts {
		if strings.HasPrefix(prefix, start) || cut && strings.HasPrefix(start, prefix) {
			return true
		}
	}
	return false
}

// bufferedConn keeps bytes that were read ahead.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(b []byte) (int, error) { return c.r.Read(b) }
