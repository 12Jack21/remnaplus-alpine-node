package anytls

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/12Jack21/remnaplus-alpine-node/internal/netadmin"
)

const (
	helperName      = "anytls-helper"
	maxControlReply = 256 << 10
	stopLimit       = 2 * time.Second
	// Linux user and group "nobody".
	unprivileged = "65534:65534"
)

//go:embed embedded
var embedded embed.FS

var versionPattern = regexp.MustCompile(`^[\w.+-]{1,128}$`)

type Options struct {
	DataDir string
	// ControlPath is the Unix socket the helper takes new states on.
	ControlPath string
	LowMemory   bool
}

// New installs the helper this binary carries. Nil when there is none or it does not run here:
// the node then works as before and tells the panel nothing about AnyTLS.
func New(opts Options) *Service {
	source, err := embedded.Open("embedded/" + helperName)
	if err != nil {
		return nil
	}
	defer source.Close()
	bin := filepath.Join(opts.DataDir, helperName)
	if err := install(source, bin); err != nil {
		log.Printf("warning: AnyTLS helper cannot be installed: %v", err)
		return nil
	}
	version := readVersion(bin)
	if version == "" {
		log.Printf("warning: AnyTLS helper does not run on this host")
		return nil
	}
	log.Printf("AnyTLS helper %s is available", version)
	service := &Service{version: version}
	service.helper = &process{
		bin: bin, controlPath: opts.ControlPath, lowMemory: opts.LowMemory,
		crashed: func() { service.schedule(retryInterval) },
	}
	return service
}

// install writes the helper unless the same one is already there.
func install(source fs.File, bin string) error {
	seeker, ok := source.(io.ReadSeeker)
	if !ok {
		return errors.New("the embedded helper cannot be read twice")
	}
	if sameContent(seeker, bin) {
		return os.Chmod(bin, 0o755)
	}
	if _, err := seeker.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(bin), helperName+".*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, err = io.Copy(temp, seeker)
	if err == nil {
		err = temp.Chmod(0o755)
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(temp.Name(), bin)
}

func sameContent(source io.Reader, path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	left, right := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		n, err := io.ReadFull(source, left)
		m, otherErr := io.ReadFull(file, right)
		if n != m || !bytes.Equal(left[:n], right[:m]) {
			return false
		}
		if err != nil || otherErr != nil {
			return err == otherErr && (err == io.EOF || err == io.ErrUnexpectedEOF)
		}
	}
}

func readVersion(bin string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, bin, "-version")
	command.Env = []string{}
	output, err := command.Output()
	version := strings.TrimSpace(string(output))
	if err != nil || !versionPattern.MatchString(version) {
		return ""
	}
	return version
}

type process struct {
	bin         string
	controlPath string
	lowMemory   bool
	crashed     func()

	mu      sync.Mutex
	command *exec.Cmd
	done    chan struct{}
}

func (p *process) alive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.command == nil {
		return false
	}
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// launch replaces the process. The first state goes through standard input, so passwords and keys
// are never in an argument, the environment or a file.
func (p *process) launch(state helperState, deadline time.Time) (Status, error) {
	p.stop()
	input, err := json.Marshal(state)
	if err != nil {
		return Status{}, errors.New(errUnavailable)
	}
	args := []string{"-state", "/dev/stdin", "-control", p.controlPath, "-with-parent"}
	if netadmin.CanChangeUser() {
		args = append(args, "-run-as", unprivileged)
	}
	command := exec.Command(p.bin, args...)
	command.Stdin = bytes.NewReader(input)
	command.Stdout, command.Stderr = os.Stdout, os.Stdout
	// Nothing of the node's own environment: it holds the panel secret.
	command.Env = []string{"TZ=UTC"}
	if p.lowMemory {
		command.Env = append(command.Env, "GOMEMLIMIT=64MiB")
	}
	if err := command.Start(); err != nil {
		log.Printf("AnyTLS helper did not start: %v", err)
		return Status{}, errors.New(errUnavailable)
	}
	done := make(chan struct{})
	p.mu.Lock()
	p.command, p.done = command, done
	p.mu.Unlock()
	go func() {
		err := command.Wait()
		close(done)
		p.mu.Lock()
		unexpected := p.command == command
		p.mu.Unlock()
		if unexpected {
			log.Printf("warning: AnyTLS helper ended: %v", err)
			p.crashed()
		}
	}()
	if ready := time.Now().Add(readyLimit); ready.Before(deadline) {
		deadline = ready
	}
	for {
		status, err := p.control(false, state, deadline)
		if err == nil {
			return status, nil
		}
		select {
		case <-done:
			return Status{}, errors.New(errUnavailable)
		case <-time.After(80 * time.Millisecond):
		}
		if !time.Now().Before(deadline) {
			return Status{}, errors.New(errUnavailable)
		}
	}
}

func (p *process) stop() {
	p.mu.Lock()
	command, done := p.command, p.done
	p.command = nil
	p.mu.Unlock()
	if command == nil {
		return
	}
	_ = command.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(stopLimit):
		_ = command.Process.Kill()
		<-done
	}
}

// control asks for the status, or sends a state first. A state that is only partly possible still
// counts: the open ports have the new users.
func (p *process) control(put bool, state helperState, deadline time.Time) (Status, error) {
	limit, method, path, body := time.Second, http.MethodGet, "/status", []byte(nil)
	if put {
		limit, method, path = 2*time.Second, http.MethodPut, "/state"
		var err error
		if body, err = json.Marshal(state); err != nil {
			return Status{}, errors.New(errUnavailable)
		}
	}
	if until := time.Now().Add(limit); until.Before(deadline) {
		deadline = until
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", p.controlPath)
		},
	}}
	request, err := http.NewRequestWithContext(ctx, method, "http://helper"+path, bytes.NewReader(body))
	if err != nil {
		return Status{}, err
	}
	response, err := client.Do(request)
	if err != nil {
		return Status{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK && !(put && response.StatusCode == http.StatusConflict) {
		return Status{}, errors.New(errUnavailable)
	}
	var status Status
	if err := json.NewDecoder(io.LimitReader(response.Body, maxControlReply)).Decode(&status); err != nil {
		return Status{}, errors.New(errUnavailable)
	}
	return status, status.check(state)
}

// check compares the helper's answer with what it should serve. Its own error text and extra
// fields are never passed on.
func (s *Status) check(state helperState) error {
	if s.ConfigHash == nil || *s.ConfigHash != state.ConfigHash || len(s.Inbounds) != len(state.Inbounds) {
		return errors.New(errIncomplete)
	}
	s.Running = true
	complete := s.Error == nil
	for _, in := range state.Inbounds {
		found := false
		for _, reported := range s.Inbounds {
			if reported.Tag == in.Tag {
				found = true
				complete = complete && reported.Listening && reported.Users == len(in.Users)
			}
		}
		if !found {
			return errors.New(errIncomplete)
		}
	}
	if s.Error = nil; !complete {
		problem := errIncomplete
		s.Error = &problem
	}
	return nil
}
