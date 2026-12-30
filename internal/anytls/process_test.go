package anytls

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"
)

// The test binary plays the helper when it is started with the helper's flags.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "-version":
			os.Stdout.WriteString("abc123+reality\n")
			return
		case "-state":
			fakeHelperMain()
			return
		}
	}
	os.Exit(m.Run())
}

func fakeHelperMain() {
	input, _ := os.ReadFile(os.Args[2])
	var state helperState
	if json.Unmarshal(input, &state) != nil || strings.Contains(strings.Join(append(os.Environ(), os.Args...), " "), "secret") {
		os.Exit(3)
	}
	if state.ConfigHash == "stubborn" {
		signal.Ignore(syscall.SIGTERM)
	}
	os.Remove(os.Args[4])
	listener, err := net.Listen("unix", os.Args[4])
	if err != nil {
		os.Exit(4)
	}
	http.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			body, _ := io.ReadAll(r.Body)
			if json.Unmarshal(body, &state) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusConflict)
		}
		status := Status{ConfigHash: &state.ConfigHash}
		for _, in := range state.Inbounds {
			status.Inbounds = append(status.Inbounds, InboundStatus{Tag: in.Tag, Listening: true, Users: len(in.Users)})
		}
		json.NewEncoder(w).Encode(status)
	}))
}

func testProcess(t *testing.T) *process {
	t.Helper()
	dir, err := os.MkdirTemp("", "anytls") // Short: a socket path has a limit.
	if err != nil {
		t.Fatal(err)
	}
	p := &process{bin: os.Args[0], controlPath: filepath.Join(dir, "c.sock"), crashed: func() {}}
	t.Cleanup(func() { p.stop(); os.RemoveAll(dir) })
	return p
}

func TestTheHelperProcess(t *testing.T) {
	t.Setenv("SECRET_KEY", "secret")
	p := testProcess(t)
	state := newState(&Config{ConfigHash: "one", Inbounds: []Inbound{certified("A", 1)}}, xrayWith("A", "secret-user"))
	limit := time.Now().Add(20 * time.Second)
	status, err := p.launch(state, limit)
	if err != nil || !status.Running || status.Inbounds[0].Users != 1 || !p.alive() {
		t.Fatalf("%+v %v", status, err)
	}
	next, _ := (&Changes{grants: map[string]map[string]string{"secret-user": {}}}).apply(state)
	if _, err := p.control(false, next, limit); err != nil {
		t.Fatal(err)
	}
	if status, err = p.control(true, next, limit); err != nil || status.Error != nil || status.Inbounds[0].Users != 0 {
		t.Fatalf("%+v %v", status, err)
	}
	next.ConfigHash = "stubborn"
	if _, err := p.launch(next, limit); err != nil {
		t.Fatal(err)
	}
	p.stop()
	if p.alive() {
		t.Fatal("a helper that ignores the first signal must still end")
	}
}

func TestACrashIsNoticed(t *testing.T) {
	p := testProcess(t)
	crashed := make(chan struct{})
	p.crashed = func() { close(crashed) }
	if _, err := p.launch(helperState{ConfigHash: "one"}, time.Now().Add(20*time.Second)); err != nil {
		t.Fatal(err)
	}
	p.command.Process.Kill()
	select {
	case <-crashed:
	case <-time.After(5 * time.Second):
		t.Fatal("nobody noticed")
	}
	if p.alive() {
		t.Fatal("still alive")
	}
}

func TestInstallReplacesOnlyAnotherHelper(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "data", helperName)
	put := func(content string) os.FileInfo {
		file, err := fstest.MapFS{"h": {Data: []byte(content)}}.Open("h")
		if err != nil {
			t.Fatal(err)
		}
		if err := install(file, bin); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(bin)
		if err != nil || info.Mode().Perm() != 0o755 {
			t.Fatalf("%v %v", info, err)
		}
		if got, _ := os.ReadFile(bin); string(got) != content {
			t.Fatalf("got %q", got)
		}
		return info
	}
	first := put(strings.Repeat("a", 100<<10))
	if !os.SameFile(first, put(strings.Repeat("a", 100<<10))) {
		t.Error("the same helper was written again")
	}
	if os.SameFile(first, put(strings.Repeat("a", 100<<10)+"b")) {
		t.Error("a running helper must keep its file")
	}
	if left, _ := filepath.Glob(bin + ".*"); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	if readVersion(os.Args[0]) != "abc123+reality" || readVersion("/bin/ls") != "" {
		t.Error("the version check is wrong")
	}
}
