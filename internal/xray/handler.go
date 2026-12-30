package xray

import (
	"context"
	"fmt"
	"slices"

	"github.com/12Jack21/remnaplus-alpine-node/internal/xtls"
)

func (m *Manager) handlerAPI(ctx context.Context) (*xtls.HandlerAPI, func(), error) {
	m.mu.RLock()
	online := m.xrayOnline
	socket := m.xtlsSocket
	m.mu.RUnlock()

	if !online {
		return nil, nil, fmt.Errorf("xray is not online")
	}

	client, err := xtls.NewClient(socket)
	if err != nil {
		return nil, nil, err
	}

	api := xtls.NewHandlerAPI(client.Conn())
	return api, func() { _ = client.Close() }, nil
}

func (m *Manager) HandlerAddVlessUser(ctx context.Context, tag, username, uuid, flow string, level uint32) xtls.HandlerResult {
	api, closeFn, err := m.handlerAPI(ctx)
	if err != nil {
		return xtls.HandlerResult{OK: false, Message: err.Error()}
	}
	defer closeFn()
	m.recordTouchedUser(tag, username)
	return api.AddVlessUser(ctx, tag, username, uuid, flow, level)
}

func (m *Manager) HandlerAddTrojanUser(ctx context.Context, tag, username, password string, level uint32) xtls.HandlerResult {
	api, closeFn, err := m.handlerAPI(ctx)
	if err != nil {
		return xtls.HandlerResult{OK: false, Message: err.Error()}
	}
	defer closeFn()
	m.recordTouchedUser(tag, username)
	return api.AddTrojanUser(ctx, tag, username, password, level)
}

func (m *Manager) HandlerAddShadowsocksUser(ctx context.Context, tag, username, password string, cipherType int, ivCheck bool, level uint32) xtls.HandlerResult {
	api, closeFn, err := m.handlerAPI(ctx)
	if err != nil {
		return xtls.HandlerResult{OK: false, Message: err.Error()}
	}
	defer closeFn()
	m.recordTouchedUser(tag, username)
	return api.AddShadowsocksUser(ctx, tag, username, password, cipherType, ivCheck, level)
}

func (m *Manager) HandlerAddShadowsocks2022User(ctx context.Context, tag, username, key string, level uint32) xtls.HandlerResult {
	api, closeFn, err := m.handlerAPI(ctx)
	if err != nil {
		return xtls.HandlerResult{OK: false, Message: err.Error()}
	}
	defer closeFn()
	m.recordTouchedUser(tag, username)
	return api.AddShadowsocks2022User(ctx, tag, username, key, level)
}

func (m *Manager) HandlerAddHysteriaUser(ctx context.Context, tag, username, auth string, level uint32) xtls.HandlerResult {
	api, closeFn, err := m.handlerAPI(ctx)
	if err != nil {
		return xtls.HandlerResult{OK: false, Message: err.Error()}
	}
	defer closeFn()
	m.recordTouchedUser(tag, username)
	return api.AddHysteriaUser(ctx, tag, username, auth, level)
}

func (m *Manager) HandlerRemoveOutbound(ctx context.Context, tag string) error {
	api, closeFn, err := m.handlerAPI(ctx)
	if err != nil {
		return err
	}
	defer closeFn()
	return api.RemoveOutbound(ctx, tag)
}

func (m *Manager) HandlerRemoveUser(ctx context.Context, tag, username string) xtls.HandlerResult {
	api, closeFn, err := m.handlerAPI(ctx)
	if err != nil {
		return xtls.HandlerResult{OK: false, Message: err.Error()}
	}
	defer closeFn()
	m.recordTouchedUser(tag, username)
	return api.RemoveUser(ctx, tag, username)
}

// Only trust the empty-user sentinel on a core and protocol exercised
// against a full listing. Unknown combinations still use exact local filtering.
func verifiedSelectorTags(version string, config map[string]any) []string {
	if version != "26.10.31" {
		return nil
	}
	var tags []string
	for _, raw := range arrayFrom(config["inbounds"]) {
		in, _ := raw.(map[string]any)
		if tag, _ := in["tag"].(string); tag != "" && in["protocol"] == "vless" {
			tags = append(tags, tag)
		}
	}
	return tags
}

func (m *Manager) HandlerGetInboundUsers(ctx context.Context, tag, username string) ([]xtls.InboundUser, xtls.HandlerResult) {
	m.mu.RLock()
	process := m.process
	selective := username != "" && process != nil && slices.Contains(process.selectiveTags, tag)
	m.mu.RUnlock()
	api, closeFn, err := m.handlerAPI(ctx)
	if err != nil {
		return nil, xtls.HandlerResult{OK: false, Message: err.Error()}
	}
	defer closeFn()
	users, result := api.GetInboundUsers(ctx, tag, username, selective)
	if result.OK && username != "" {
		// A replacement core can listen on the same socket. Its answer cannot
		// confirm a mutation on the previous process.
		m.mu.RLock()
		current := process != nil && m.process == process && m.xrayOnline
		if current {
			exited, _ := process.exitStatus()
			current = !exited
		}
		m.mu.RUnlock()
		if !current {
			return nil, xtls.HandlerResult{Message: "xray process changed during user lookup"}
		}
	}
	return users, result
}

func (m *Manager) HandlerGetInboundUsersCount(ctx context.Context, tag string) (int64, xtls.HandlerResult) {
	api, closeFn, err := m.handlerAPI(ctx)
	if err != nil {
		return 0, xtls.HandlerResult{OK: false, Message: err.Error()}
	}
	defer closeFn()
	return api.GetInboundUsersCount(ctx, tag)
}

func (m *Manager) RemoveTorrentBlockerOutbound() error {
	return m.HandlerRemoveOutbound(context.Background(), torrentBlockerOutboundTag)
}

func (m *Manager) StopIfOnline() bool {
	m.mu.RLock()
	online := m.xrayOnline
	m.mu.RUnlock()
	if !online {
		return false
	}
	return m.Stop(false).IsStopped
}
