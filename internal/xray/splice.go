package xray

import (
	"context"
	"log"
	"os"
)

const spliceEnvVar = "XRAY_BUF_SPLICE"

// inheritedSplice is what Xray would use without a dashboard choice.
func inheritedSplice() bool {
	value, found := os.LookupEnv(spliceEnvVar)
	return !found || value == "auto" || value == "enable"
}

// spliceEnv is the environment entry that applies a splice choice. Xray reads it only at
// process start.
func spliceEnv(enabled bool) string {
	if enabled {
		return spliceEnvVar + "=enable"
	}
	return spliceEnvVar + "=disable"
}

// SpliceEnabled reports the kernel splice choice Xray runs with. With splice on, approved
// cores count a connection's download bytes only when it ends.
func (m *Manager) SpliceEnabled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.spliceEnabled
}

// startCore applies the dashboard configuration to Xray. When a running Xray fails to come back
// with another splice choice, it is restarted with the previous one; the response reports the
// choice actually in use.
func (m *Manager) startCore(ctx context.Context, req StartRequest, origin startOrigin) StartResponse {
	m.mu.RLock()
	previous := m.spliceEnabled
	wasOnline := m.xrayOnline
	m.mu.RUnlock()

	response, spliceChanged := m.startOnce(ctx, req, origin)
	if response.IsStarted || !spliceChanged || !wasOnline {
		return response
	}

	log.Printf("xray/start failed after a splice change; restoring the previous setting")
	req.Internals.SpliceEnabled = &previous
	req.Internals.ForceRestart = true
	// The dashboard may have timed out by now; the rollback must still finish.
	response, _ = m.startOnce(context.WithoutCancel(ctx), req, origin)
	return response
}
