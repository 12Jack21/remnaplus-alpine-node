package anytls

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeHelper keeps what the real one would serve.
type fakeHelper struct {
	mu      sync.Mutex
	running bool
	broken  bool
	calls   []string
	state   helperState
	closed  map[string]bool // Tags whose port cannot be opened.
}

func (f *fakeHelper) alive() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running
}

func (f *fakeHelper) launch(state helperState, _ time.Time) (Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "launch")
	f.running = !f.broken
	return f.answer(state)
}

func (f *fakeHelper) control(put bool, state helperState, _ time.Time) (Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !put {
		f.calls = append(f.calls, "get")
		return f.answer(f.state)
	}
	f.calls = append(f.calls, "put")
	return f.answer(state)
}

func (f *fakeHelper) answer(state helperState) (Status, error) {
	if f.broken || !f.running {
		return Status{}, errors.New("no answer")
	}
	f.state = state
	status := Status{ConfigHash: &state.ConfigHash}
	for _, in := range state.Inbounds {
		status.Inbounds = append(status.Inbounds, InboundStatus{Tag: in.Tag, Listening: !f.closed[in.Tag], Users: len(in.Users)})
	}
	return status, status.check(state)
}

func (f *fakeHelper) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "stop")
	f.running = false
}

func (f *fakeHelper) take() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := strings.Join(f.calls, " ")
	f.calls = nil
	return calls
}

func (f *fakeHelper) users(tag string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	users := map[string]string{}
	for _, in := range f.state.Inbounds {
		if in.Tag == tag {
			for _, u := range in.Users {
				users[u.ID] = u.UUID
			}
		}
	}
	return users
}

func testService(t *testing.T) (*Service, *fakeHelper) {
	t.Helper()
	helper := &fakeHelper{closed: map[string]bool{}}
	service := &Service{version: "test+reality", helper: helper}
	t.Cleanup(func() { service.Stop(func() {}) })
	return service, helper
}

func certified(tag string, port int) Inbound {
	return Inbound{Tag: tag, Listen: "0.0.0.0", Port: port, Upstream: "@x", TLS: TLS{Certificate: []string{"cert"}, Key: []string{"key"}}}
}

func xrayWith(tag string, clients ...string) map[string]any {
	var list []any
	for _, id := range clients {
		list = append(list, map[string]any{"email": id, "id": "uuid-" + id})
	}
	return map[string]any{"inbounds": []any{
		map[string]any{"tag": "OTHER", "protocol": "trojan", "settings": map[string]any{"clients": []any{map[string]any{"email": "9", "id": "no"}}}},
		map[string]any{"tag": tag, "protocol": "vless", "settings": map[string]any{"clients": list}},
	}}
}

func started(*Config) Outcome { return Started }

func TestStartGivesTheHelperTheUsersOfItsInbound(t *testing.T) {
	service, helper := testService(t)
	reality := Inbound{Tag: "A", Listen: "0.0.0.0", Port: 9443, Reality: []byte(`{"dest":"example.com:443"}`)}
	service.Start(&Config{ConfigHash: "one", Inbounds: []Inbound{reality}}, xrayWith("A", "1", "2"), started)
	if got := helper.users("A"); !reflect.DeepEqual(got, map[string]string{"1": "uuid-1", "2": "uuid-2"}) {
		t.Fatalf("users %v", got)
	}
	if calls := helper.take(); calls != "launch" {
		t.Fatalf("calls %q", calls)
	}
	status := service.Status()
	if !status.Running || status.Version != "test+reality" || status.Error != nil || *status.ConfigHash != "one" || !status.Inbounds[0].Listening {
		t.Fatalf("status %+v", status)
	}
	helper.take()

	// The same port needs no restart; another one does.
	service.Start(&Config{ConfigHash: "two", Inbounds: []Inbound{reality}}, xrayWith("A", "1"), started)
	if calls := helper.take(); calls != "put" {
		t.Fatalf("calls %q", calls)
	}
	reality.Port = 9444
	service.Start(&Config{ConfigHash: "three", Inbounds: []Inbound{reality}}, xrayWith("A", "1"), started)
	if calls := helper.take(); calls != "launch" {
		t.Fatalf("calls %q", calls)
	}
	service.Start(nil, xrayWith("A", "1"), started)
	if calls := helper.take(); calls != "stop" || service.active() {
		t.Fatalf("calls %q", calls)
	}
}

func TestAMissingCertificateKeepsTheLastOne(t *testing.T) {
	service, helper := testService(t)
	service.Start(&Config{ConfigHash: "one", Inbounds: []Inbound{certified("A", 1)}}, xrayWith("A", "1"), started)
	without, unknown := certified("A", 1), certified("B", 2)
	without.TLS, unknown.TLS = TLS{}, TLS{}
	var remembered *Config
	service.Start(&Config{ConfigHash: "two", Inbounds: []Inbound{without, unknown}}, xrayWith("A", "1"), func(config *Config) Outcome {
		remembered = config
		return Started
	})
	if len(remembered.Inbounds) != 2 || remembered.Inbounds[0].TLS.Certificate[0] != "cert" {
		t.Fatalf("a reboot would lose the certificate: %+v", remembered)
	}
	if len(helper.state.Inbounds) != 1 || helper.state.Inbounds[0].TLS.Key[0] != "key" {
		t.Fatalf("state %+v", helper.state)
	}
}

func TestTheHelperFollowsWhatHappenedToXray(t *testing.T) {
	service, helper := testService(t)
	config := &Config{ConfigHash: "one", Inbounds: []Inbound{certified("A", 1)}}
	service.Start(config, xrayWith("A", "1"), started)
	helper.take()
	service.Start(&Config{ConfigHash: "two", Inbounds: []Inbound{certified("A", 1)}}, xrayWith("A"), func(*Config) Outcome { return Unchanged })
	if calls := helper.take(); calls != "" || len(helper.users("A")) != 1 {
		t.Fatalf("a refused start changed the helper: %q", calls)
	}
	service.Start(config, xrayWith("A", "1"), func(*Config) Outcome { return Stopped })
	if calls := helper.take(); calls != "stop" {
		t.Fatalf("calls %q", calls)
	}
	if status := service.Status(); status.Running || *status.Error != errNoXray || status.Inbounds[0].Listening {
		t.Fatalf("status %+v", status)
	}
}

func TestUserChangesReachTheHelper(t *testing.T) {
	service, helper := testService(t)
	service.Start(&Config{ConfigHash: "one", Inbounds: []Inbound{certified("A", 1)}}, xrayWith("A", "1", "2", "3"), started)
	helper.take()
	confirmed := service.UpdateUsers(func(changes *Changes) {
		changes.Touch("1") // Removed.
		changes.Touch("2") // New password.
		changes.Grant("2", "A", "new")
		changes.Touch("4") // Added, also to an inbound that is not AnyTLS.
		changes.Grant("4", "A", "four")
		changes.Grant("4", "OTHER", "four")
	})
	if want := map[string]string{"2": "new", "3": "uuid-3", "4": "four"}; !confirmed || !reflect.DeepEqual(helper.users("A"), want) {
		t.Fatalf("confirmed %v users %v", confirmed, helper.users("A"))
	}
	if calls := helper.take(); calls != "put" {
		t.Fatalf("calls %q", calls)
	}
	if !service.UpdateUsers(func(changes *Changes) { changes.Touch("77") }) || helper.take() != "" {
		t.Fatal("a user without AnyTLS must not disturb the helper")
	}
	helper.broken = true
	if service.UpdateUsers(func(changes *Changes) { changes.Touch("2") }) {
		t.Fatal("an unconfirmed removal must be reported")
	}
	if calls := helper.take(); !strings.HasSuffix(calls, "stop") || helper.alive() {
		t.Fatalf("the helper may still serve the removed user: %q", calls)
	}
}

func TestAStartWaitsForUserChangesInFlight(t *testing.T) {
	service, helper := testService(t)
	inside, release := make(chan struct{}, 2), make(chan struct{})
	var done sync.WaitGroup
	for range 2 {
		done.Go(func() {
			service.UpdateUsers(func(*Changes) { inside <- struct{}{}; <-release })
		})
	}
	<-inside
	<-inside // Without AnyTLS both run at the same time.
	done.Go(func() {
		service.Start(&Config{ConfigHash: "one", Inbounds: []Inbound{certified("A", 1)}}, xrayWith("A", "1"), started)
	})
	time.Sleep(20 * time.Millisecond)
	if calls := helper.take(); calls != "" {
		t.Fatalf("the start did not wait: %q", calls)
	}
	close(release)
	done.Wait()
	if len(helper.users("A")) != 1 {
		t.Fatal("the start did not finish")
	}
}

func TestACrashedHelperComesBackWithTheCurrentUsers(t *testing.T) {
	previous := retryInterval
	retryInterval = 10 * time.Millisecond
	t.Cleanup(func() { retryInterval = previous })
	service, helper := testService(t)
	service.Start(&Config{ConfigHash: "one", Inbounds: []Inbound{certified("A", 1)}}, xrayWith("A", "1", "2"), started)
	helper.stop()
	if !service.UpdateUsers(func(changes *Changes) { changes.Touch("1") }) {
		t.Fatal("a helper that is not running serves nobody")
	}
	for range 200 {
		if helper.alive() {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := helper.users("A"); !helper.alive() || len(got) != 1 || got["2"] == "" {
		t.Fatalf("alive %v users %v", helper.alive(), got)
	}
}

func TestOneClosedPortDoesNotRestartTheOthersForever(t *testing.T) {
	service, helper := testService(t)
	helper.closed["B"] = true
	config := &Config{ConfigHash: "one", Inbounds: []Inbound{certified("A", 1), certified("B", 2)}}
	service.Start(config, xrayWith("A", "1"), started)
	if status := service.Status(); status.Error == nil || !status.Inbounds[0].Listening || status.Inbounds[1].Listening {
		t.Fatalf("status %+v", status)
	}
	helper.take()
	service.watch()
	if calls := helper.take(); calls != "put" {
		t.Fatalf("calls %q", calls)
	}
}

func TestANodeWithoutAHelperWorksAsBefore(t *testing.T) {
	var service *Service
	ran := 0
	service.Start(&Config{Inbounds: []Inbound{certified("A", 1)}}, nil, func(*Config) Outcome { ran++; return Started })
	service.Stop(func() { ran++ })
	if !service.UpdateUsers(func(changes *Changes) { changes.Touch("1"); changes.Grant("2", "A", "x"); ran++ }) || ran != 3 {
		t.Fatalf("ran %d", ran)
	}
	if service.Status() != nil || service.Version() != "" {
		t.Fatal("a node without a helper must report none")
	}
}
