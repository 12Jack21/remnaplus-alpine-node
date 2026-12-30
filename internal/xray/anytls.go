package xray

import (
	"context"

	"github.com/12Jack21/remnaplus-alpine-node/internal/anytls"
)

type startOrigin uint8

const (
	panelStart startOrigin = iota
	bootStart
)

// Start applies the dashboard configuration to Xray and to the AnyTLS helper.
func (m *Manager) Start(ctx context.Context, req StartRequest) StartResponse {
	return m.start(ctx, req, panelStart)
}

func (m *Manager) start(ctx context.Context, req StartRequest, origin startOrigin) (response StartResponse) {
	m.mu.RLock()
	busy := m.startProcessing
	m.mu.RUnlock()
	if busy {
		message := startBusy
		return m.startResponse(false, &message)
	}
	m.anytls.Start(req.Internals.Anytls, req.XrayConfig, func(config *anytls.Config) anytls.Outcome {
		req.Internals.Anytls = config
		response = m.startCore(ctx, req, origin)
		if response.IsStarted {
			return anytls.Started
		}
		m.mu.RLock()
		defer m.mu.RUnlock()
		if m.xrayOnline || (origin == bootStart && (m.bootRetired || ctx.Err() != nil)) {
			return anytls.Unchanged
		}
		return anytls.Stopped
	})
	return response
}

// Anytls is nil on a node without the helper.
func (m *Manager) Anytls() *anytls.Service { return m.anytls }

// AnytlsStatus is part of the system stats.
func (m *Manager) AnytlsStatus() *anytls.Status { return m.anytls.Status() }

func anytlsInformation(version string) *AnytlsInformation {
	if version == "" {
		return nil
	}
	return &AnytlsInformation{Version: version}
}
