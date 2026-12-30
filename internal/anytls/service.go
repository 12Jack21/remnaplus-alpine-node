package anytls

import (
	"sync"
	"time"
)

const (
	errUnavailable = "AnyTLS helper unavailable"
	errIncomplete  = "AnyTLS helper did not apply the requested state"
	errNoXray      = "Xray did not start"
)

// Timings are variables for tests.
var (
	reconcileLimit = 12 * time.Second
	readyLimit     = 6 * time.Second
	watchInterval  = 10 * time.Second
	retryInterval  = 2 * time.Second
)

// Status is what the panel reads with the system stats.
type Status struct {
	Running bool `json:"running"`
	// Ends with what this helper can do, for example "+reality".
	Version    string          `json:"version"`
	ConfigHash *string         `json:"configHash"`
	Error      *string         `json:"error"`
	Inbounds   []InboundStatus `json:"inbounds"`
}

type InboundStatus struct {
	Tag                  string  `json:"tag"`
	Listening            bool    `json:"listening"`
	Users                int     `json:"users"`
	CertificateExpiresAt *string `json:"certificateExpiresAt"`
}

// Service keeps the helper equal to what Xray serves. A nil Service is a node without a helper.
type Service struct {
	version string
	helper  runner

	// changes is held across Xray's own changes, so both always see them in the same order.
	// Without AnyTLS inbounds user calls only share it and stay concurrent.
	changes         sync.RWMutex
	restartRequired bool

	mu      sync.Mutex // Guards the fields below, which the stats read without waiting.
	state   helperState
	enabled bool
	problem string
	timer   *time.Timer
}

// runner is the helper process.
type runner interface {
	alive() bool
	launch(state helperState, deadline time.Time) (Status, error)
	control(put bool, state helperState, deadline time.Time) (Status, error)
	stop()
}

// Version is what the panel sees; empty without a helper.
func (s *Service) Version() string {
	if s == nil {
		return ""
	}
	return s.version
}

func (s *Service) snapshot() (state helperState, enabled bool, problem string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state, s.enabled, s.problem
}

func (s *Service) active() bool {
	state, _, _ := s.snapshot()
	return len(state.Inbounds) > 0
}

func (s *Service) set(state helperState, enabled bool) {
	s.mu.Lock()
	s.state, s.enabled = state, enabled
	s.mu.Unlock()
}

func (s *Service) setProblem(problem string) {
	s.mu.Lock()
	s.problem = problem
	s.mu.Unlock()
}

// Outcome is what a start did to Xray.
type Outcome int

const (
	Unchanged Outcome = iota // Refused early: Xray still serves what it served before.
	Started
	Stopped
)

// Start runs an Xray start and then gives the helper the same configuration. start receives the
// config to use and to remember: certificates the panel could not read are filled in.
func (s *Service) Start(config *Config, xrayConfig map[string]any, start func(*Config) Outcome) {
	if s.Version() == "" {
		start(config)
		return
	}
	if (config == nil || len(config.Inbounds) == 0) && !s.active() {
		start(config)
		return
	}
	s.changes.Lock()
	defer s.changes.Unlock()
	previous, _, _ := s.snapshot()
	config = config.withKnownCertificates(previous)
	outcome := start(config)
	if outcome == Unchanged {
		return
	}
	next := newState(config, xrayConfig)
	if len(next.Inbounds) == 0 {
		s.clear()
		return
	}
	for _, in := range next.Inbounds {
		known := false
		for _, old := range previous.Inbounds {
			known = known || old.sameListener(in.Inbound)
		}
		s.restartRequired = s.restartRequired || !known
	}
	s.set(next, outcome == Started)
	s.reconcile(reasonStart)
}

// Stop ends the helper after stop ended Xray.
func (s *Service) Stop(stop func()) {
	if s.Version() == "" || !s.active() {
		stop()
		return
	}
	s.changes.Lock()
	defer s.changes.Unlock()
	stop()
	s.clear()
}

func (s *Service) clear() {
	s.set(helperState{}, false)
	s.reconcile(reasonStart)
}

// UpdateUsers runs one panel request that changes users in Xray and repeats it in the helper.
// False means the helper may still know a removed user.
func (s *Service) UpdateUsers(work func(*Changes)) bool {
	changes := &Changes{}
	if s.Version() == "" {
		work(changes)
		return true
	}
	if s.shared(func() { work(changes) }) {
		return true
	}
	s.changes.Lock()
	defer s.changes.Unlock()
	work(changes)
	state, enabled, _ := s.snapshot()
	next, changed := changes.apply(state)
	if !changed {
		return true
	}
	s.set(next, enabled)
	return s.reconcile(reasonUsers)
}

// shared runs work beside other user calls, but only while there is no AnyTLS inbound.
func (s *Service) shared(work func()) bool {
	s.changes.RLock()
	defer s.changes.RUnlock()
	if s.active() {
		return false
	}
	work()
	return true
}

// Status never waits for a start or a recovery. Nil without a helper.
func (s *Service) Status() *Status {
	if s.Version() == "" {
		return nil
	}
	state, enabled, problem := s.snapshot()
	if enabled {
		if status, err := s.helper.control(false, state, time.Now().Add(time.Second)); err == nil {
			status.Version = s.version
			return &status
		}
	}
	status := &Status{Version: s.version, Inbounds: make([]InboundStatus, 0, len(state.Inbounds))}
	if problem == "" && len(state.Inbounds) > 0 {
		problem = errUnavailable
	}
	if problem != "" {
		status.Error = &problem
	}
	for _, in := range state.Inbounds {
		status.Inbounds = append(status.Inbounds, InboundStatus{Tag: in.Tag})
	}
	return status
}

type reason int

const (
	reasonStart reason = iota
	reasonUsers
	reasonWatch
)

// reconcile makes the helper match the state. The caller holds changes.
func (s *Service) reconcile(why reason) bool {
	state, enabled, problem := s.snapshot()
	if !enabled {
		s.helper.stop()
		s.restartRequired = false
		if problem = ""; len(state.Inbounds) > 0 {
			problem = errNoXray
		}
		s.setProblem(problem)
		s.schedule(0)
		return true
	}
	deadline := time.Now().Add(reconcileLimit)
	if !s.helper.alive() && why == reasonUsers {
		// Nothing serves the old users, and the retry starts with the new ones.
		s.setProblem(errUnavailable)
		s.schedule(retryInterval)
		return true
	}
	var status Status
	var err error
	if !s.helper.alive() || s.restartRequired {
		status, err = s.helper.launch(state, deadline)
	} else {
		status, err = s.helper.control(why != reasonWatch || problem != "", state, deadline)
		// A helper without root cannot open a low port that failed before, for example because
		// of a bad certificate. A panel start may cost one restart.
		if err != nil || (why == reasonStart && status.count() < len(status.Inbounds)) {
			status, err = s.helper.launch(state, deadline)
		}
	}
	if err != nil {
		// Never leave a process that does not answer with an outdated user table.
		s.helper.stop()
		s.restartRequired = true
		s.setProblem(errUnavailable)
		s.schedule(retryInterval)
		return false
	}
	// Another state retries missing ports. One bad port must not restart the healthy ones.
	s.restartRequired = status.count() == 0
	if status.Error == nil {
		s.setProblem("")
		s.schedule(watchInterval)
	} else {
		s.setProblem(*status.Error)
		s.schedule(retryInterval)
	}
	return true // Also with a problem: every open port has the new users.
}

// count is the number of open ports.
func (s Status) count() (open int) {
	for _, in := range s.Inbounds {
		if in.Listening {
			open++
		}
	}
	return open
}

func (s *Service) schedule(after time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if after > 0 && s.enabled {
		s.timer = time.AfterFunc(after, s.watch)
	}
}

func (s *Service) watch() {
	s.changes.Lock()
	defer s.changes.Unlock()
	if _, enabled, _ := s.snapshot(); enabled {
		s.reconcile(reasonWatch)
	}
}
