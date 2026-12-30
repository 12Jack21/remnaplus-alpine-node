package xray

import (
	"context"

	"github.com/12Jack21/remnaplus-alpine-node/internal/anytls"
)

// A switch and both kinds of rollback share the admission of the original
// request. A later stop invalidates every remaining attempt in that request.
type startOrigin struct {
	boot           bool
	stopGeneration uint64
}

func (m *Manager) startOrigin() startOrigin {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return startOrigin{stopGeneration: m.stopGeneration}
}

func (m *Manager) supersededLocked(ctx context.Context, origin startOrigin) bool {
	return origin.stopGeneration != m.stopGeneration || (origin.boot && (m.bootRetired || ctx.Err() != nil))
}

// Start applies the dashboard configuration to Xray and to the AnyTLS helper.
func (m *Manager) Start(ctx context.Context, req StartRequest) StartResponse {
	return m.start(ctx, req, m.startOrigin())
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
		if m.xrayOnline || m.supersededLocked(ctx, origin) {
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
