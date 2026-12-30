// Command anytls-helper speaks AnyTLS for a node and hands every stream to the node's own Xray
// as a local VLESS connection. Routing, quotas and logs stay in Xray.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var version = "dev"

const (
	// features follow the version, so the panel knows what this build can serve.
	features      = "+reality"
	maxStateBytes = 32 << 20
)

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	log.SetPrefix("anytls-helper: ")
	stateFile := flag.String("state", "", "read the first state from this file")
	agentSocket := flag.String("agent-socket", "", "read the first state from the node agent on this Unix socket")
	agentPath := flag.String("agent-path", "/internal/anytls-state", "path on the agent socket; the token comes from INTERNAL_REST_TOKEN")
	control := flag.String("control", "", "Unix socket for new states and the status")
	upstreamUID := flag.Int("xray-uid", os.Geteuid(), "user id Xray runs as")
	runAs := flag.String("run-as", "", "uid:gid to continue as after the ports are open")
	withParent := flag.Bool("with-parent", false, "end when the process that started this one is gone")
	showVersion := flag.Bool("version", false, "print the version")
	flag.Parse()
	if *showVersion {
		fmt.Println(version + features)
		return
	}
	parent := 0
	if *withParent {
		parent = os.Getppid()
	}
	if err := run(*stateFile, *agentSocket, *agentPath, *control, *upstreamUID, *runAs, parent); err != nil {
		log.Fatal(err)
	}
}

func run(stateFile, agentSocket, agentPath, control string, upstreamUID int, runAs string, parent int) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	state, err := firstState(ctx, stateFile, agentSocket, agentPath)
	if err != nil {
		return err
	}
	server := NewServer(upstreamUID)
	defer server.Close()
	if err := server.Apply(state); err != nil {
		// Stay up: the status tells the agent what is wrong, and the other inbounds work.
		log.Print(err)
	}
	if control != "" {
		api, err := serveControl(control, server)
		if err != nil {
			return err
		}
		defer api.Close()
	}
	if err := dropRoot(runAs); err != nil {
		return err
	}
	log.Printf("version %s is ready with %d inbounds", version+features, len(state.Inbounds))
	if parent != 0 {
		return follow(ctx, parent)
	}
	<-ctx.Done()
	return nil
}

// follow waits for the end of the parent. An agent that was killed cannot stop the helper, and its
// successor needs the ports.
func follow(ctx context.Context, parent int) error {
	every := time.NewTicker(time.Second)
	defer every.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-every.C:
			if os.Getppid() != parent {
				return errors.New("the node agent is gone")
			}
		}
	}
}

func firstState(ctx context.Context, file, socket, path string) (State, error) {
	switch {
	case file != "":
		f, err := os.Open(file)
		if err != nil {
			return State{}, err
		}
		defer f.Close()
		return decodeState(f)
	case socket != "":
		var err error
		for attempt := range 10 {
			if attempt > 0 {
				select {
				case <-ctx.Done():
					return State{}, ctx.Err()
				case <-time.After(time.Second):
				}
			}
			var state State
			if state, err = fetchState(ctx, socket, path); err == nil {
				return state, nil
			}
		}
		return State{}, fmt.Errorf("the node agent gave no state: %w", err)
	}
	return State{}, errors.New("either -state or -agent-socket is needed")
}

func decodeState(r io.Reader) (State, error) {
	var state State
	if err := json.NewDecoder(io.LimitReader(r, maxStateBytes)).Decode(&state); err != nil {
		// Decoder errors can quote input, and the input holds passwords.
		return State{}, errors.New("the state is not valid JSON")
	}
	return state, nil
}

func fetchState(ctx context.Context, socket, path string) (State, error) {
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", socket)
		},
	}}
	target := "http://agent" + path + "?token=" + url.QueryEscape(os.Getenv("INTERNAL_REST_TOKEN"))
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return State{}, errors.New("invalid agent path")
	}
	response, err := client.Do(request)
	if err != nil {
		var wrapped *url.Error
		if errors.As(err, &wrapped) { // The URL holds the token.
			err = wrapped.Err
		}
		return State{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return State{}, fmt.Errorf("status %d", response.StatusCode)
	}
	return decodeState(response.Body)
}

func serveControl(path string, server *Server) (*http.Server, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	previous := syscall.Umask(0o177)
	listener, err := net.Listen("unix", path)
	syscall.Umask(previous)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, code int) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(server.Status())
	}
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK) })
	mux.HandleFunc("PUT /state", func(w http.ResponseWriter, r *http.Request) {
		state, err := decodeState(r.Body)
		if err == nil {
			err = state.validate()
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := server.Apply(state); err != nil {
			log.Print(err)
			reply(w, http.StatusConflict)
			return
		}
		reply(w, http.StatusOK)
	})
	api := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go api.Serve(listener)
	return api, nil
}

func dropRoot(runAs string) error {
	if runAs == "" || os.Geteuid() != 0 {
		return nil
	}
	user, group, ok := strings.Cut(runAs, ":")
	uid, uidErr := strconv.Atoi(user)
	gid, gidErr := strconv.Atoi(group)
	if !ok || uidErr != nil || gidErr != nil || uid <= 0 || gid <= 0 {
		return errors.New("-run-as needs uid:gid")
	}
	if err := syscall.Setgroups([]int{}); err != nil {
		return fmt.Errorf("give up root: %w", err)
	}
	if err := syscall.Setgid(gid); err != nil {
		return fmt.Errorf("give up root: %w", err)
	}
	if err := syscall.Setuid(uid); err != nil {
		return fmt.Errorf("give up root: %w", err)
	}
	return nil
}
