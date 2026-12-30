// Package anytls runs the AnyTLS helper beside rw-core. The helper owns the public AnyTLS ports,
// checks the login and hands every stream to an ordinary VLESS inbound on a local socket.
package anytls

import (
	"encoding/json"
	"slices"
)

// Config is `internals.anytls` of a start request. It holds private keys: never log or return it.
type Config struct {
	ConfigHash string    `json:"configHash"`
	Inbounds   []Inbound `json:"inbounds"`
}

type Inbound struct {
	Tag                 string `json:"tag"`
	Listen              string `json:"listen"`
	Port                int    `json:"port"`
	AcceptProxyProtocol bool   `json:"acceptProxyProtocol"`
	Upstream            string `json:"upstream"`
	// An empty certificate means the panel cannot read a usable one now: the node keeps its own.
	TLS TLS `json:"tls"`
	// Only the helper reads these two.
	Reality json.RawMessage `json:"reality,omitempty"`
	Decoy   json.RawMessage `json:"decoy,omitempty"`
}

type TLS struct {
	Certificate []string `json:"certificate"`
	Key         []string `json:"key"`
	ALPN        []string `json:"alpn,omitempty"`
}

type user struct {
	ID   string `json:"id"`
	UUID string `json:"uuid"`
}

type helperInbound struct {
	Inbound
	Users []user `json:"users"`
}

type helperState struct {
	ConfigHash string          `json:"configHash"`
	Inbounds   []helperInbound `json:"inbounds"`
}

func (in Inbound) hasReality() bool { return len(in.Reality) > 0 && string(in.Reality) != "null" }

func (in Inbound) usable() bool { return in.hasReality() || len(in.TLS.Certificate) > 0 }

// sameListener tells whether the running helper can serve next without opening a port. A helper
// without root cannot open a low port.
func (in Inbound) sameListener(next Inbound) bool {
	return in.Tag == next.Tag && in.Listen == next.Listen && in.Port == next.Port &&
		in.AcceptProxyProtocol == next.AcceptProxyProtocol
}

// withKnownCertificates fills in the certificates the panel could not read from the last state.
func (c *Config) withKnownCertificates(known helperState) *Config {
	if c == nil {
		return nil
	}
	next := &Config{ConfigHash: c.ConfigHash, Inbounds: slices.Clone(c.Inbounds)}
	for i, in := range next.Inbounds {
		if in.usable() {
			continue
		}
		for _, old := range known.Inbounds {
			if old.Tag == in.Tag && !old.hasReality() {
				next.Inbounds[i].TLS = old.TLS
			}
		}
	}
	return next
}

// newState takes the users from the clients of the generated VLESS inbounds. An inbound without
// any certificate is left out, and the panel sees its tag missing from the status.
func newState(config *Config, xrayConfig map[string]any) helperState {
	if config == nil {
		return helperState{}
	}
	users := map[string][]user{}
	sources, _ := xrayConfig["inbounds"].([]any)
	for _, item := range sources {
		source, _ := item.(map[string]any)
		tag, _ := source["tag"].(string)
		settings, _ := source["settings"].(map[string]any)
		clients, _ := settings["clients"].([]any)
		if source["protocol"] != "vless" {
			continue
		}
		for _, item := range clients {
			client, _ := item.(map[string]any)
			id, _ := client["email"].(string)
			uuid, _ := client["id"].(string)
			if id != "" && uuid != "" {
				users[tag] = append(users[tag], user{ID: id, UUID: uuid})
			}
		}
	}
	state := helperState{ConfigHash: config.ConfigHash}
	for _, in := range config.Inbounds {
		if in.usable() {
			state.Inbounds = append(state.Inbounds, helperInbound{Inbound: in, Users: append([]user{}, users[in.Tag]...)})
		}
	}
	return state
}

// Changes collects what one panel request did to users in Xray. A touched user loses all earlier
// AnyTLS logins, also when Xray refused the cleanup.
type Changes struct {
	grants map[string]map[string]string
}

func (c *Changes) Touch(id string) {
	if c.grants == nil {
		c.grants = map[string]map[string]string{}
	}
	c.grants[id] = map[string]string{}
}

// Grant follows a successful Xray call for a touched user.
func (c *Changes) Grant(id, tag, uuid string) {
	if c.grants[id] == nil {
		c.Touch(id)
	}
	c.grants[id][tag] = uuid
}

func (c *Changes) apply(state helperState) (next helperState, changed bool) {
	next = helperState{ConfigHash: state.ConfigHash, Inbounds: slices.Clone(state.Inbounds)}
	for i, in := range next.Inbounds {
		users := slices.DeleteFunc(slices.Clone(in.Users), func(u user) bool { return c.grants[u.ID] != nil })
		changed = changed || len(users) != len(in.Users)
		for id, tags := range c.grants {
			if uuid := tags[in.Tag]; uuid != "" {
				users = append(users, user{ID: id, UUID: uuid})
				changed = true
			}
		}
		next.Inbounds[i].Users = users
	}
	return next, changed
}
