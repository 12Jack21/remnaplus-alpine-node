package xray

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/12Jack21/remnaplus-alpine-node/internal/anytls"
	"github.com/12Jack21/remnaplus-alpine-node/internal/system"
	"github.com/12Jack21/remnaplus-alpine-node/internal/unixconfig"
	nodeversion "github.com/12Jack21/remnaplus-alpine-node/internal/version"
)

const startBusy = "Request already in progress"

type Options struct {
	XrayBin            string
	GeoDir             string
	LogDir             string
	DataDir            string
	InternalSocketPath string
	InternalRESTToken  string
	DisableHashCheck   bool
	LowMemory          bool
	WarpProbePort      int
	// Nil on a node without the AnyTLS helper.
	Anytls *anytls.Service
}

type TorrentBlockerConfigProvider interface {
	TorrentBlockerEnabled() bool
	TorrentBlockerIncludeRuleTags() []string
	PreStartCleanupSockets() (bool, []string)
}

type Manager struct {
	lifecycleMu      sync.Mutex
	coreSwitchMu     sync.Mutex
	mu               sync.RWMutex
	xrayBin          string
	geoDir           string
	logDir           string
	dataDir          string
	socketPath       string
	token            string
	xtlsSocket       string
	disableHashCheck bool
	lowMemory        bool
	warpProbePort    int
	spliceEnabled    bool
	torrentBlocker   TorrentBlockerConfigProvider
	coreLoader       *coreLoader
	geodataLoader    *geodataLoader
	anytls           *anytls.Service

	xrayVersion      *string
	xrayOnline       bool
	startProcessing  bool
	bootRetired      bool // A successful apply or stop ends recovery for this process.
	cancelReadiness  context.CancelFunc
	stopGeneration   uint64
	lastStartRequest *StartRequest
	currentConfig    map[string]any
	// currentConfigJSON caches the serialized form served via the internal
	// get-config socket, so each rw-core poll avoids a full re-marshal.
	currentConfigJSON       []byte
	runningConfigJSON       string
	runningConfigCapturedAt string
	emptyConfigHash         string
	inboundHashes           map[string]*HashedSet
	inboundTags             map[string]struct{}
	process                 *processState

	// touchedMu guards touchedSinceStart: (tag, user) pairs changed after the last full
	// start, mirrored on disk so RestoreOnBoot never replays stale clients.
	touchedMu         sync.Mutex
	touchedSinceStart map[string]struct{}
}

type processState struct {
	cmd           *exec.Cmd
	done          chan struct{}
	stdout        io.WriteCloser
	stderr        io.WriteCloser
	managed       []*managedLogPump
	selectiveTags []string // protected by Manager.mu, fixed for this process

	mu      sync.Mutex
	exited  bool
	exitErr error
}

type StartRequest struct {
	Internals  StartInternals `json:"internals"`
	XrayConfig map[string]any `json:"xrayConfig"`
}

type StartInternals struct {
	ForceRestart bool       `json:"forceRestart"`
	Hashes       ConfigHash `json:"hashes"`
	// Kernel splice choice; nil keeps the current one (older dashboards omit it).
	SpliceEnabled *bool `json:"spliceEnabled,omitempty"`
	// Listeners of the AnyTLS helper. Their users are the clients of the VLESS inbounds in XrayConfig.
	Anytls *anytls.Config `json:"anytls,omitempty"`
}

type ConfigHash struct {
	EmptyConfig string        `json:"emptyConfig"`
	Inbounds    []InboundHash `json:"inbounds"`
}

type InboundHash struct {
	UsersCount int    `json:"usersCount"`
	Hash       string `json:"hash"`
	Tag        string `json:"tag"`
}

type StartResponse struct {
	IsStarted       bool            `json:"isStarted"`
	Version         *string         `json:"version"`
	Error           *string         `json:"error"`
	NodeInformation NodeInformation `json:"nodeInformation"`
	System          system.Snapshot `json:"system"`
}

type NodeInformation struct {
	AccountingSnapshot bool    `json:"accountingSnapshot"`
	Version            *string `json:"version"`
	// Selectable Xray cores; omitted when this node cannot switch cores.
	AvailableXrayVersions []string `json:"availableXrayVersions,omitempty"`
	// Release tag of this binary (v1.0.16); the panel compares it with its recommended tag.
	Release *string `json:"release,omitempty"`
	// Splice choice Xray runs with; lets the panel confirm a switch.
	SpliceEnabled bool `json:"spliceEnabled"`
	// Omitted on a node without the AnyTLS helper.
	Anytls *AnytlsInformation `json:"anytls,omitempty"`
}

type AnytlsInformation struct {
	Version string `json:"version"`
}

type StopResponse struct {
	IsStopped bool `json:"isStopped"`
}

type HealthResponse struct {
	IsAlive                  bool    `json:"isAlive"`
	AccountingSnapshot       bool    `json:"accountingSnapshot"`
	XrayInternalStatusCached bool    `json:"xrayInternalStatusCached"`
	XrayVersion              *string `json:"xrayVersion"`
	NodeVersion              string  `json:"nodeVersion"`
}

func NewManager(opts Options) (*Manager, error) {
	socket, err := generateXtlsSocketName()
	if err != nil {
		return nil, fmt.Errorf("generate xtls api socket name: %w", err)
	}
	manager := &Manager{
		xrayBin:          opts.XrayBin,
		geoDir:           opts.GeoDir,
		logDir:           opts.LogDir,
		dataDir:          opts.DataDir,
		socketPath:       opts.InternalSocketPath,
		token:            opts.InternalRESTToken,
		xtlsSocket:       socket,
		disableHashCheck: opts.DisableHashCheck,
		lowMemory:        opts.LowMemory,
		warpProbePort:    opts.WarpProbePort,
		spliceEnabled:    inheritedSplice(),
		coreLoader:       newCoreLoader(opts.XrayBin, opts.DataDir),
		geodataLoader:    newGeodataLoader(opts.GeoDir),
		anytls:           opts.Anytls,
	}
	manager.refreshVersion()
	return manager, nil
}

// generateXtlsSocketName returns a process-unique abstract socket name for the
// Xray gRPC API. The random suffix mirrors upstream 2.8.0 and avoids collisions
// when several nodes share a host.
func generateXtlsSocketName() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "remnanode-xtls-" + hex.EncodeToString(buf), nil
}

func (m *Manager) SetTorrentBlockerProvider(provider TorrentBlockerConfigProvider) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.torrentBlocker = provider
}

func (m *Manager) torrentBlockerOptions() TorrentBlockerOptions {
	m.mu.RLock()
	socketPath := m.socketPath
	token := m.token
	provider := m.torrentBlocker
	m.mu.RUnlock()

	opts := TorrentBlockerOptions{
		SocketPath: socketPath,
		RESTToken:  token,
	}
	if provider != nil {
		opts.Enabled = provider.TorrentBlockerEnabled()
		opts.IncludeRuleTags = provider.TorrentBlockerIncludeRuleTags()
	}
	return opts
}

// startOnce runs one start attempt; spliceChanged reports whether it replaced the splice choice.
func (m *Manager) startOnce(ctx context.Context, req StartRequest, origin startOrigin) (response StartResponse, spliceChanged bool) {
	log.Printf("xray/start received (forceRestart=%v)", req.Internals.ForceRestart)

	if err := os.MkdirAll(m.logDir, 0o755); err != nil {
		message := err.Error()
		log.Printf("xray/start failed: %s", message)
		return m.startResponse(false, &message), spliceChanged
	}

	m.mu.Lock()
	if m.startProcessing {
		m.mu.Unlock()
		message := startBusy
		log.Printf("xray/start rejected: %s", message)
		return m.startResponse(false, &message), spliceChanged
	}
	m.startProcessing = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.startProcessing = false
		m.mu.Unlock()
	}()

	if !m.lifecycleMu.TryLock() {
		message := startBusy
		return m.startResponse(false, &message), spliceChanged
	}
	defer m.lifecycleMu.Unlock()

	// An earlier check cannot cover a stop or full apply while waiting for the helper.
	m.mu.RLock()
	superseded := m.supersededLocked(ctx, origin)
	m.mu.RUnlock()
	if superseded {
		return m.startResponse(false, stringPtr("start superseded")), false
	}

	fullConfig := generateAPIConfig(req.XrayConfig, m.xtlsSocket, m.torrentBlockerOptions(), m.warpProbePort)
	managedPumps := configureManagedLogPaths(fullConfig, m.logDir)
	if warpError, ok := fullConfig["__warpGuardError"].(string); ok && warpError != "" {
		delete(fullConfig, "__warpGuardError")
		log.Printf("xray/start rejected: %s", warpError)
		return m.startResponse(false, &warpError), spliceChanged
	}
	fullConfigJSON := marshalConfigJSON(fullConfig)

	m.mu.RLock()
	online := m.xrayOnline
	disableCheck := m.disableHashCheck
	splice := m.spliceEnabled
	if req.Internals.SpliceEnabled != nil {
		splice = *req.Internals.SpliceEnabled
	}
	// The core reads the splice choice only when its process starts.
	forceRestart := req.Internals.ForceRestart || splice != m.spliceEnabled
	m.mu.RUnlock()

	if online && !disableCheck && !forceRestart {
		if m.PingXrayGRPC(ctx) {
			m.mu.RLock()
			needRestart := m.isNeedRestartCoreLocked(req.Internals.Hashes)
			m.mu.RUnlock()
			if !needRestart {
				m.mu.Lock()
				m.currentConfig = fullConfig
				m.currentConfigJSON = fullConfigJSON
				m.extractUsersFromConfigLocked(req.Internals.Hashes, fullConfig)
				m.mu.Unlock()
				m.persistStartRequest(req)
				log.Printf("xray/start skipped: core already online and config unchanged")
				return m.startResponse(true, nil), spliceChanged
			}
		} else {
			m.mu.Lock()
			m.xrayOnline = false
			m.mu.Unlock()
		}
	}

	geodata := fullConfig["geodata"]
	if err := m.coreLoader.prepare(ctx, geodata); err != nil {
		message := err.Error()
		return m.startResponse(false, &message), spliceChanged
	}
	m.geodataLoader.prepare(ctx, geodata)

	m.mu.Lock()
	m.currentConfig = fullConfig
	m.currentConfigJSON = fullConfigJSON
	m.extractUsersFromConfigLocked(req.Internals.Hashes, fullConfig)
	if err := m.stopProcessLocked(false); err != nil {
		m.mu.Unlock()
		message := err.Error()
		log.Printf("xray/start failed: stop previous rw-core: %s", message)
		return m.startResponse(false, &message), spliceChanged
	}
	spliceChanged = splice != m.spliceEnabled
	m.spliceEnabled = splice
	m.mu.Unlock()

	m.runPreStart()

	m.mu.Lock()
	if origin.stopGeneration != m.stopGeneration {
		if spliceChanged {
			m.spliceEnabled = !splice
		}
		m.mu.Unlock()
		return m.startResponse(false, stringPtr("start superseded")), false
	}
	process, err := m.startProcessLocked(managedPumps)
	if err != nil {
		m.xrayOnline = false
		m.mu.Unlock()
		message := err.Error()
		log.Printf("xray/start failed: spawn rw-core: %s", message)
		return m.startResponse(false, &message), spliceChanged
	}
	m.process = process
	m.xrayOnline = false
	readyCtx, cancel := context.WithTimeout(ctx, m.grpcStartupTimeout())
	m.cancelReadiness = cancel
	m.mu.Unlock()

	started := waitForGRPC(readyCtx, process, m.PingXrayGRPC)

	m.mu.Lock()
	m.cancelReadiness = nil
	ready := started && readyCtx.Err() == nil && m.processAliveLocked(process)
	cancel()
	if ready {
		m.xrayOnline = true
		m.runningConfigJSON = string(fullConfigJSON)
		m.runningConfigCapturedAt = time.Now().UTC().Format(time.RFC3339Nano)
		m.mu.Unlock()
		// Refresh once per successful core (re)start; rw-core may have been upgraded.
		version := m.refreshVersion()
		tags := verifiedSelectorTags(version, fullConfig)
		m.mu.Lock()
		process.selectiveTags = tags
		m.mu.Unlock()
		m.persistStartRequest(req)
		log.Printf("xray/start succeeded: rw-core online on gRPC @%s", m.xtlsSocket)
		return m.startResponse(true, nil), spliceChanged
	}
	if m.process == process {
		_ = m.stopProcessLocked(false)
		m.xrayOnline = false
	}
	// An explicit stop wins over a splice rollback. Preserve the previous
	// setting without starting another child after the stop completes.
	if origin.stopGeneration != m.stopGeneration && spliceChanged {
		m.spliceEnabled = !splice
		spliceChanged = false
	}
	m.mu.Unlock()

	message := fmt.Sprintf("xray gRPC API on @%s did not become reachable within %s (see %s/xray.err.log)", m.xtlsSocket, m.grpcStartupTimeout(), m.logDir)
	if hint := process.exitHint(); hint != "" {
		message += "; " + hint
	}
	if tail := tailLogFile(filepath.Join(m.logDir, "xray.err.log"), 3); tail != "" {
		message += "; xray.err: " + tail
	}
	log.Printf("xray/start failed: %s", message)
	return m.startResponse(false, &message), spliceChanged
}

func (m *Manager) grpcStartupTimeout() time.Duration {
	if m.lowMemory {
		return 90 * time.Second
	}
	return 20 * time.Second
}

func (m *Manager) persistStartRequest(req StartRequest) {
	reqCopy := req
	m.mu.Lock()
	m.bootRetired = true
	m.lastStartRequest = &reqCopy
	m.mu.Unlock()

	if err := savePersistedStart(m.dataDir, req); err != nil {
		log.Printf("warning: save persisted xray config: %v", err)
		return
	}
	// The saved request is now the Panel's full current list; earlier changes are in it.
	m.resetTouchedUsers()
	log.Printf("persisted xray config to %s", filepath.Join(m.dataDir, persistedStartFile))
}

// recordTouchedUser notes that the Panel changed a user on an inbound after the last full
// start, so a reboot does not restore that user's entry from last-start.json.
func (m *Manager) recordTouchedUser(tag, username string) {
	if tag == "" || username == "" {
		return
	}
	key := tag + "\x00" + username
	m.touchedMu.Lock()
	defer m.touchedMu.Unlock()
	if _, seen := m.touchedSinceStart[key]; seen {
		return
	}
	if m.touchedSinceStart == nil {
		m.touchedSinceStart = make(map[string]struct{})
	}
	m.touchedSinceStart[key] = struct{}{}
	if err := appendTouchedUser(m.dataDir, tag, username); err != nil {
		log.Printf("warning: record user change for reboot restore: %v", err)
	}
}

func (m *Manager) resetTouchedUsers() {
	m.touchedMu.Lock()
	defer m.touchedMu.Unlock()
	m.touchedSinceStart = nil
	if err := clearTouchedUsers(m.dataDir); err != nil {
		log.Printf("warning: clear user change log: %v", err)
	}
}

func (m *Manager) flushPersistedStart() {
	m.mu.RLock()
	req := m.lastStartRequest
	m.mu.RUnlock()
	if req == nil {
		return
	}
	if err := savePersistedStart(m.dataDir, *req); err != nil {
		log.Printf("warning: flush persisted xray config on shutdown: %v", err)
	}
}

// Stop stops rw-core. When clearPersist is true (Panel /node/xray/stop), persisted
// boot config is removed so the node stays disabled after reboot. Process shutdown
// must pass clearPersist=false so RestoreOnBoot can recover rw-core on next start.
func (m *Manager) Stop(clearPersist bool) (response StopResponse) {
	// Wake a pending start before waiting for the helper and lifecycle locks.
	m.mu.Lock()
	m.stopGeneration++
	if m.cancelReadiness != nil {
		m.cancelReadiness()
		m.cancelReadiness = nil
	}
	m.mu.Unlock()
	m.anytls.Stop(func() { response = m.stopCore(clearPersist) })
	return response
}

func (m *Manager) stopCore(clearPersist bool) StopResponse {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	if !clearPersist {
		m.flushPersistedStart()
	}
	m.mu.Lock()
	m.bootRetired = true
	err := m.stopProcessLocked(true)
	if clearPersist {
		m.lastStartRequest = nil
	}
	m.mu.Unlock()
	if clearPersist {
		if clearErr := clearPersistedStart(m.dataDir); clearErr != nil {
			log.Printf("warning: clear persisted xray config: %v", clearErr)
		}
		m.resetTouchedUsers()
	}
	return StopResponse{IsStopped: err == nil}
}

func (m *Manager) RestoreOnBoot(ctx context.Context) {
	delay := 2 * time.Second
	if m.lowMemory {
		delay = 5 * time.Second
	}
	timer := time.NewTimer(delay)
	select {
	case <-ctx.Done():
		timer.Stop()
		return
	case <-timer.C:
	}

	const maxAttempts = 10
	retryInterval := 2 * time.Second
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if m.bootRecoveryDone() || ctx.Err() != nil || m.restoreSaved(ctx, attempt) {
			return
		}
		if attempt == maxAttempts {
			return
		}
		timer := time.NewTimer(retryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (m *Manager) bootRecoveryDone() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.bootRetired
}

// Reload both files after a busy response so touched users are filtered again.
func (m *Manager) restoreSaved(ctx context.Context, attempt int) bool {
	req, err := loadPersistedStart(m.dataDir)
	if err != nil {
		log.Printf("warning: load persisted xray config: %v", err)
		return true
	}
	if req == nil {
		log.Printf("no persisted xray config at %s (Panel must xray/start once before reboot auto-restore)", filepath.Join(m.dataDir, persistedStartFile))
		return true
	}
	touched, err := loadTouchedUsers(m.dataDir)
	if err != nil {
		// Without the change log the saved clients cannot be trusted; wait for the Panel.
		log.Printf("warning: load user change log, not restoring rw-core: %v", err)
		return true
	}
	if dropped := stripTouchedClients(req.XrayConfig, touched); dropped > 0 {
		log.Printf("restore: dropped %d client entries changed after the last Panel start; the Panel re-adds current users", dropped)
	}

	log.Printf("restoring rw-core from persisted config (attempt %d/10)", attempt)
	return m.restoreAttempt(ctx, *req)
}

// Only retry an eligible failure. Never race the binary selection and rollback.
func (m *Manager) restoreAttempt(ctx context.Context, req StartRequest) bool {
	if !m.coreSwitchMu.TryLock() {
		return false
	}
	defer m.coreSwitchMu.Unlock()
	origin := m.startOrigin()
	origin.boot = true
	resp := m.start(ctx, req, origin)
	if resp.IsStarted {
		log.Printf("restore rw-core succeeded")
		return true
	}
	if m.bootRecoveryDone() || ctx.Err() != nil {
		return true
	}
	if resp.Error != nil {
		log.Printf("restore rw-core failed: %s", *resp.Error)
	}
	return false
}

func (m *Manager) Health() HealthResponse {
	return m.health(m.PingXrayGRPC)
}

func (m *Manager) health(ping func(context.Context) bool) HealthResponse {
	m.mu.RLock()
	versionKnown := m.xrayVersion != nil
	m.mu.RUnlock()
	if !versionKnown {
		// rw-core binary may appear after boot (install order); probe until known.
		// Once cached, healthcheck no longer forks `xray version` every poll.
		m.refreshVersion()
	}

	m.mu.RLock()
	process := m.process
	published := process != nil && m.runningConfigJSON != ""
	m.mu.RUnlock()

	// Only the startup probe can publish a new process. A health RPC may
	// complete after a replacement has taken over the same socket.
	if published {
		pingCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		online := ping(pingCtx)
		cancel()
		m.mu.Lock()
		if m.process == process && m.runningConfigJSON != "" {
			m.xrayOnline = online && m.processAliveLocked(process)
		}
		m.mu.Unlock()
	}

	m.mu.RLock()
	online := m.xrayOnline
	version := m.xrayVersion
	m.mu.RUnlock()

	return HealthResponse{
		IsAlive:                  true,
		AccountingSnapshot:       true,
		XrayInternalStatusCached: online,
		XrayVersion:              version,
		NodeVersion:              nodeversion.ReportedNodeVersion(),
	}
}

func (m *Manager) CurrentConfig() map[string]any {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if m.currentConfig == nil {
		return map[string]any{}
	}
	return cloneMap(m.currentConfig)
}

// Probe inputs follow the latest applied config, even when the running
// snapshot differs after a skipped restart or a failed start.
type WarpProbeOutbound struct {
	Tag, Protocol, Endpoint string
}

func (m *Manager) WarpProbeOutbound() WarpProbeOutbound {
	m.mu.RLock()
	defer m.mu.RUnlock()

	for _, raw := range arrayFrom(m.currentConfig["outbounds"]) {
		outbound, _ := raw.(map[string]any)
		tag, _ := outbound["tag"].(string)
		if tag != "WARP" {
			continue
		}
		protocol, _ := outbound["protocol"].(string)
		result := WarpProbeOutbound{Tag: tag, Protocol: protocol}
		settings, _ := outbound["settings"].(map[string]any)
		if peers := arrayFrom(settings["peers"]); len(peers) > 0 {
			peer, _ := peers[0].(map[string]any)
			result.Endpoint, _ = peer["endpoint"].(string)
		}
		return result
	}
	return WarpProbeOutbound{}
}

type RealityProbeInbound struct {
	Tag, Dest   string
	ServerNames []string
}

// ActiveRealityInbounds reads tags and config atomically. Copy only probe
// inputs so normalization and network calls never hold the manager lock.
func (m *Manager) ActiveRealityInbounds() []RealityProbeInbound {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var result []RealityProbeInbound
	for _, raw := range arrayFrom(m.currentConfig["inbounds"]) {
		inbound, _ := raw.(map[string]any)
		tag, _ := inbound["tag"].(string)
		if _, active := m.inboundTags[tag]; !active {
			continue
		}
		stream, _ := inbound["streamSettings"].(map[string]any)
		reality, _ := stream["realitySettings"].(map[string]any)
		dest, ok := reality["dest"].(string)
		if !ok {
			continue
		}
		var names []string
		switch values := reality["serverNames"].(type) {
		case []any:
			for _, value := range values {
				if name, ok := value.(string); ok {
					names = append(names, name)
				}
			}
		case []string:
			names = append(names, values...)
		}
		if len(names) != 0 {
			result = append(result, RealityProbeInbound{Tag: tag, Dest: dest, ServerNames: names})
		}
	}
	return result
}

// CurrentConfigJSON returns the config exactly as served to rw-core,
// serialized once per xray/start instead of on every get-config poll.
// Callers must treat the returned slice as read-only.
func (m *Manager) CurrentConfigJSON() []byte {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if len(m.currentConfigJSON) == 0 {
		return []byte("{}")
	}
	return m.currentConfigJSON
}

func marshalConfigJSON(config map[string]any) []byte {
	raw, err := json.Marshal(config)
	if err != nil {
		log.Printf("warning: marshal xray config: %v", err)
		return nil
	}
	return raw
}

func (m *Manager) XrayBin() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.xrayBin
}

func (m *Manager) CommandArgs() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return BuildCommandArgs(m.socketPath)
}

func BuildCommandArgs(socketPath string) []string {
	return []string{
		"-config",
		BuildConfigURL(socketPath),
		"-format",
		"json",
	}
}

func BuildConfigURL(socketPath string) string {
	return fmt.Sprintf("http+unix://%s/internal/get-config", socketPath)
}

func (m *Manager) startProcessLocked(managedPumps []*managedLogPump) (*processState, error) {
	startedPumps := make([]*managedLogPump, 0, len(managedPumps))
	// The monitor takes ownership only after the child has started.
	closeStartedPumps := func() {
		for _, p := range startedPumps {
			p.close()
		}
	}
	for _, pump := range managedPumps {
		name := filepath.Base(pump.pipePath)
		active := filepath.Join(m.logDir, strings.TrimPrefix(name, "."))
		active = strings.TrimSuffix(active, ".pipe")
		if err := pump.start(active); err != nil {
			closeStartedPumps()
			return nil, err
		}
		startedPumps = append(startedPumps, pump)
	}
	stdout, err := openSegmentedLogWriter(filepath.Join(m.logDir, "xray.out.log"), maxLogSize)
	if err != nil {
		closeStartedPumps()
		return nil, fmt.Errorf("open xray stdout log: %w", err)
	}
	stderr, err := openSegmentedLogWriter(filepath.Join(m.logDir, "xray.err.log"), maxLogSize)
	if err != nil {
		_ = stdout.Close()
		closeStartedPumps()
		return nil, fmt.Errorf("open xray stderr log: %w", err)
	}

	cmd := exec.Command(m.xrayBin, BuildCommandArgs(m.socketPath)...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = append(os.Environ(),
		"TZ=UTC",
		"XRAY_LOCATION_ASSET="+m.geoDir,
		unixconfig.InternalTokenEnvVar+"="+m.token,
		spliceEnv(m.spliceEnabled),
	)

	if err := cmd.Start(); err != nil {
		_ = stdout.Close()
		_ = stderr.Close()
		closeStartedPumps()
		return nil, fmt.Errorf("start rw-core: %w", err)
	}

	process := &processState{
		cmd:     cmd,
		done:    make(chan struct{}),
		stdout:  stdout,
		stderr:  stderr,
		managed: managedPumps,
	}
	go m.monitorProcess(process)

	return process, nil
}

func (m *Manager) monitorProcess(process *processState) {
	err := process.cmd.Wait()
	process.markExited(err)
	_ = process.stdout.Close()
	_ = process.stderr.Close()
	for _, pump := range process.managed {
		pump.close()
	}
	if err != nil {
		log.Printf("rw-core exited: %v", err)
	}
	close(process.done)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.process == process {
		m.process = nil
		m.xrayOnline = false
	}
}

func (p *processState) markExited(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.exited = true
	p.exitErr = err
}

func (p *processState) exitStatus() (exited bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exited, p.exitErr
}

func (m *Manager) processAliveLocked(p *processState) bool {
	if p == nil || m.process != p {
		return false
	}
	exited, _ := p.exitStatus()
	return !exited
}

func (p *processState) exitHint() string {
	exited, err := p.exitStatus()
	if !exited {
		return ""
	}
	if err != nil {
		return "rw-core exited: " + err.Error()
	}
	return "rw-core exited"
}

func tailLogFile(path string, maxLines int) string {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) == 0 {
		return ""
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, " | ")
}

func (m *Manager) stopProcessLocked(clearConfig bool) error {
	m.runningConfigJSON = ""
	m.runningConfigCapturedAt = ""
	process := m.process
	if process == nil {
		m.xrayOnline = false
		if clearConfig {
			m.currentConfig = nil
			m.currentConfigJSON = nil
		}
		return nil
	}

	if process.cmd.Process != nil {
		if err := process.cmd.Process.Signal(os.Interrupt); err != nil {
			_ = process.cmd.Process.Kill()
		}
	}

	select {
	case <-process.done:
	case <-time.After(5 * time.Second):
		if process.cmd.Process != nil {
			_ = process.cmd.Process.Kill()
		}
		select {
		case <-process.done:
		case <-time.After(5 * time.Second):
			m.xrayOnline = false
			return errors.New("timed out stopping rw-core process")
		}
	}

	m.process = nil
	m.xrayOnline = false
	if clearConfig {
		m.currentConfig = nil
		m.currentConfigJSON = nil
		m.clearHashStateLocked()
		m.clearInboundTagsLocked()
	}
	return nil
}

func (m *Manager) refreshVersion() string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	output, err := exec.CommandContext(ctx, m.xrayBin, "version").Output()
	if err != nil {
		return ""
	}
	version := parseVersionLine(string(output))
	if version == "" {
		return ""
	}

	m.mu.Lock()
	m.xrayVersion = &version
	m.mu.Unlock()
	return version
}

var xraySemverRe = regexp.MustCompile(`\d+\.\d+\.\d+`)

// parseVersionLine returns semver like "26.3.27", matching official node (XRAY_CORE_VERSION / semver.coerce).
func parseVersionLine(output string) string {
	if env := strings.TrimSpace(os.Getenv("XRAY_CORE_VERSION")); env != "" {
		if v := coerceSemver(env); v != "" {
			return v
		}
	}
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if v := extractSemver(line); v != "" {
			return v
		}
	}
	return ""
}

func coerceSemver(raw string) string {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "v")
	return extractSemver(raw)
}

func extractSemver(raw string) string {
	if raw == "" {
		return ""
	}
	return xraySemverRe.FindString(raw)
}

func (m *Manager) startResponse(isStarted bool, message *string) StartResponse {
	m.mu.RLock()
	version := m.xrayVersion
	splice := m.spliceEnabled
	m.mu.RUnlock()

	return StartResponse{
		IsStarted: isStarted,
		Version:   version,
		Error:     message,
		NodeInformation: NodeInformation{
			AccountingSnapshot:    true,
			Version:               stringPtr(nodeversion.ReportedNodeVersion()),
			AvailableXrayVersions: m.coreLoader.availableCoreVersions(),
			Release:               nodeversion.ReleaseTag(),
			SpliceEnabled:         splice,
			Anytls:                anytlsInformation(m.anytls.Version()),
		},
		System: system.GetSnapshot(),
	}
}

func cloneMap(input map[string]any) map[string]any {
	if input == nil {
		return map[string]any{}
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return map[string]any{}
	}
	var output map[string]any
	if err := json.Unmarshal(raw, &output); err != nil {
		return map[string]any{}
	}
	return output
}

func stringPtr(value string) *string {
	return &value
}
