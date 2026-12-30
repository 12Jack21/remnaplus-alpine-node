package httpserver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"time"

	"github.com/12Jack21/remnaplus-alpine-node/internal/auditlog"
	"github.com/12Jack21/remnaplus-alpine-node/internal/auth"
	"github.com/12Jack21/remnaplus-alpine-node/internal/backtrace"
	"github.com/12Jack21/remnaplus-alpine-node/internal/bodylimit"
	"github.com/12Jack21/remnaplus-alpine-node/internal/config"
	"github.com/12Jack21/remnaplus-alpine-node/internal/connections"
	"github.com/12Jack21/remnaplus-alpine-node/internal/forwarding"
	"github.com/12Jack21/remnaplus-alpine-node/internal/nodehandler"
	"github.com/12Jack21/remnaplus-alpine-node/internal/plugin"
	"github.com/12Jack21/remnaplus-alpine-node/internal/secret"
	"github.com/12Jack21/remnaplus-alpine-node/internal/snihealth"
	"github.com/12Jack21/remnaplus-alpine-node/internal/stats"
	"github.com/12Jack21/remnaplus-alpine-node/internal/vision"
	"github.com/12Jack21/remnaplus-alpine-node/internal/warp"
	"github.com/12Jack21/remnaplus-alpine-node/internal/xray"
)

type Server struct {
	httpServer        *http.Server
	manager           *xray.Manager
	statsService      *stats.Service
	auditLogService   *auditlog.Service
	sniHealthService  *snihealth.Service
	handlerService    *nodehandler.Service
	pluginService     *plugin.Service
	forwardingService *forwarding.HTTPService
	visionService     *vision.Service
	warpService       *warp.Service
	backtraceService  *backtrace.Service
}

func New(cfg config.Config, payload secret.Payload, validator *auth.JWTValidator, manager *xray.Manager, pluginService *plugin.Service, dropper *connections.Dropper) (*Server, error) {
	tlsConfig, err := buildTLSConfig(payload)
	if err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	xrayPinger := snihealth.NewXrayPinger(cfg.XrayBin, nil)
	probeEngine := snihealth.NewProbeEngine(snihealth.NativeProbeAdapters(xrayPinger), snihealth.DefaultProbeLimits(), time.Now)
	server := &Server{
		manager:           manager,
		statsService:      stats.NewService(manager, pluginService, stats.NewAccountingSnapshotService(manager, filepath.Join(cfg.DataDir, "accounting-snapshot.json"))),
		auditLogService:   auditlog.NewServiceForLogDir(cfg.LogDir),
		sniHealthService:  snihealth.NewService(manager, probeEngine.Probe, time.Now),
		handlerService:    nodehandler.NewService(manager, dropper, manager.Anytls()),
		pluginService:     pluginService,
		forwardingService: forwarding.NewHTTPService(cfg.ForwardingConfigPath, cfg.ForwardingSocketPath),
		visionService:     vision.NewService(manager),
		warpService:       warp.NewService(manager, cfg.WarpProbePort),
		backtraceService:  backtrace.NewService(cfg.NexttraceBin),
	}

	protected := validator.Middleware(bodylimit.DecompressMiddleware(bodylimit.LimitMiddleware(http.HandlerFunc(server.handleNodeRoutes))))
	mux.Handle("/node/", protected)
	warpProtected := validator.Middleware(bodylimit.DecompressMiddleware(bodylimit.LimitMiddleware(http.HandlerFunc(server.handleWarpRoutes))))
	mux.Handle("/node/warp/", warpProtected)

	server.httpServer = &http.Server{
		Addr:              cfg.HTTPAddr(),
		Handler:           mux,
		TLSConfig:         tlsConfig,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       60 * time.Second,
	}

	return server, nil
}

func (s *Server) handleWarpRoutes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Path != "/node/warp/healthcheck" || s.warpService == nil {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, envelope[warp.Response]{Response: s.warpService.Check(r.Context())})
}

func (s *Server) ListenAndServeTLS() error {
	err := s.httpServer.ListenAndServeTLS("", "")
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *Server) Shutdown(ctx context.Context) error {
	return s.httpServer.Shutdown(ctx)
}

func (s *Server) handleNodeRoutes(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	write := writeJSON

	switch {
	// xray
	case r.Method == http.MethodGet && path == "/node/xray/running-config":
		w.Header().Set("Cache-Control", "no-store")
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		writeJSON(w, http.StatusOK, envelope[xray.RunningConfigResponse]{Response: s.manager.RunningConfig(ctx)})
	case r.Method == http.MethodGet && path == "/node/xray/healthcheck":
		writeJSON(w, http.StatusOK, envelope[xray.HealthResponse]{Response: s.manager.Health()})
	case (r.Method == http.MethodPost || r.Method == http.MethodGet) && path == "/node/xray/stop":
		if r.Method == http.MethodGet {
			slog.Warn("deprecated HTTP method for /node/xray/stop; use POST")
		}
		s.pluginService.ResetPlugins()
		writeJSON(w, http.StatusOK, envelope[xray.StopResponse]{Response: s.manager.Stop(true)})
	case r.Method == http.MethodPost && path == "/node/xray/start":
		s.handleStart(w, r)
	case r.Method == http.MethodGet && path == "/node/xray/core-versions":
		writeJSON(w, http.StatusOK, envelope[xray.CoreVersionsResponse]{Response: s.manager.CoreVersions()})
	case r.Method == http.MethodPost && path == "/node/xray/core-version":
		s.handleCoreVersionSwitch(w, r)

	// stats
	case r.Method == http.MethodPost && path == "/node/stats/get-user-online-status":
		s.statsService.HandleGetUserOnlineStatus(w, r, write)
	case r.Method == http.MethodGet && path == "/node/stats/get-system-stats":
		s.statsService.HandleGetSystemStats(w, write)
	case r.Method == http.MethodGet && path == "/node/stats/get-tcp-connections":
		s.statsService.HandleGetTCPConnections(w, write)
	case r.Method == http.MethodGet && path == "/node/stats/get-forwarded-tcp-connections":
		if s.forwardingService == nil {
			writeError(w, http.StatusInternalServerError, "forwarding telemetry service unavailable")
			return
		}
		s.forwardingService.HandleGet(w, r, write)
	case r.Method == http.MethodGet && path == "/node/stats/get-audit-log-chunk":
		s.handleGetAuditLogChunk(w, r)
	case r.Method == http.MethodGet && path == "/node/stats/get-audit-log-source-metadata":
		s.handleGetAuditLogSourceMetadata(w, r)
	case r.Method == http.MethodGet && path == "/node/stats/get-audit-log-segments-v2":
		s.handleGetAuditLogCatalog(w, r)
	case r.Method == http.MethodPost && path == "/node/stats/clean-audit-logs":
		s.handleCleanAuditLogs(w, r)
	case r.Method == http.MethodPost && path == "/node/stats/get-users-stats":
		s.statsService.HandleGetUsersStats(w, r, write)
	case r.Method == http.MethodPost && path == "/node/stats/get-accounting-snapshot":
		s.statsService.HandleGetAccountingSnapshot(w, r, write)
	case r.Method == http.MethodPost && path == "/node/stats/get-inbound-stats":
		s.statsService.HandleGetInboundStats(w, r, write)
	case r.Method == http.MethodPost && path == "/node/stats/get-outbound-stats":
		s.statsService.HandleGetOutboundStats(w, r, write)
	case r.Method == http.MethodPost && path == "/node/stats/get-all-inbounds-stats":
		s.statsService.HandleGetAllInboundsStats(w, r, write)
	case r.Method == http.MethodPost && path == "/node/stats/get-all-outbounds-stats":
		s.statsService.HandleGetAllOutboundsStats(w, r, write)
	case r.Method == http.MethodPost && path == "/node/stats/get-combined-stats":
		s.statsService.HandleGetCombinedStats(w, r, write)
	case r.Method == http.MethodPost && path == "/node/stats/get-user-ip-list":
		s.statsService.HandleGetUserIPList(w, r, write)
	case r.Method == http.MethodGet && path == "/node/stats/get-users-ip-list":
		s.statsService.HandleGetUsersIPList(w, r, write)

	// Reality SNI health
	case r.Method == http.MethodGet && path == "/node/sni-health/status":
		s.handleGetSNIHealthStatus(w, r)
	case r.Method == http.MethodPost && path == "/node/sni-health/probe":
		s.handleProbeSNIHealth(w, r)

	// triple-network backtrace (RemnaPlus extension)
	case r.Method == http.MethodPost && path == "/node/backtrace/run":
		s.handleBacktraceRun(w, r)

	// handler
	case r.Method == http.MethodPost && path == "/node/handler/add-user":
		s.handlerService.HandleAddUser(w, r, write)
	case r.Method == http.MethodPost && path == "/node/handler/remove-user":
		s.handlerService.HandleRemoveUser(w, r, write)
	case r.Method == http.MethodPost && path == "/node/handler/get-inbound-users-count":
		s.handlerService.HandleGetInboundUsersCount(w, r, write)
	case r.Method == http.MethodPost && path == "/node/handler/get-inbound-users":
		s.handlerService.HandleGetInboundUsers(w, r, write)
	case r.Method == http.MethodPost && path == "/node/handler/add-users":
		s.handlerService.HandleAddUsers(w, r, write)
	case r.Method == http.MethodPost && path == "/node/handler/remove-users":
		s.handlerService.HandleRemoveUsers(w, r, write)
	case r.Method == http.MethodPost && path == "/node/handler/drop-users-connections":
		s.handlerService.HandleDropUsersConnections(w, r, write)
	case r.Method == http.MethodPost && path == "/node/handler/drop-ips":
		s.handlerService.HandleDropIPs(w, r, write)

	// plugin
	case r.Method == http.MethodPost && path == "/node/plugin/sync":
		s.pluginService.HandleSync(w, r, write)
	case r.Method == http.MethodPost && path == "/node/plugin/torrent-blocker/collect":
		s.pluginService.HandleCollectReports(w, write)
	case r.Method == http.MethodPost && path == "/node/plugin/nftables/block-ips":
		s.pluginService.HandleBlockIPs(w, r, write)
	case r.Method == http.MethodPost && path == "/node/plugin/nftables/unblock-ips":
		s.pluginService.HandleUnblockIPs(w, r, write)
	case r.Method == http.MethodPost && path == "/node/plugin/nftables/recreate-tables":
		s.pluginService.HandleRecreateTables(w, r, write)

	// vision
	case r.Method == http.MethodPost && path == "/node/vision/block-ip":
		if s.visionService == nil {
			writeError(w, http.StatusInternalServerError, "vision service unavailable")
			return
		}
		s.visionService.HandleBlockIP(w, r, write)
	case r.Method == http.MethodPost && path == "/node/vision/unblock-ip":
		if s.visionService == nil {
			writeError(w, http.StatusInternalServerError, "vision service unavailable")
			return
		}
		s.visionService.HandleUnblockIP(w, r, write)

	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	var request xray.StartRequest
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if request.XrayConfig == nil {
		writeError(w, http.StatusBadRequest, "xrayConfig is required")
		return
	}

	writeJSON(w, http.StatusOK, envelope[xray.StartResponse]{Response: s.manager.Start(r.Context(), request)})
}

// handleCoreVersionSwitch matches the Docker node's POST /node/xray/core-version:
// body {version, request}, response {current, previous, available}; failures
// return HTTP 400 with the reason.
func (s *Server) handleCoreVersionSwitch(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()
	var body xray.CoreSwitchRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if body.Version == "" {
		writeError(w, http.StatusBadRequest, "Xray version is required")
		return
	}
	if body.Request == nil || body.Request.XrayConfig == nil {
		writeError(w, http.StatusBadRequest, "request.xrayConfig is required")
		return
	}
	// Finish (or roll back) even if the dashboard disconnects; it waits 180 s.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 170*time.Second)
	defer cancel()
	response, err := s.manager.SwitchCoreVersion(ctx, body.Version, *body.Request)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, envelope[xray.CoreSwitchResponse]{Response: response})
}

func buildTLSConfig(payload secret.Payload) (*tls.Config, error) {
	certificate, err := tls.X509KeyPair([]byte(payload.NodeCertPEM), []byte(payload.NodeKeyPEM))
	if err != nil {
		return nil, fmt.Errorf("load node TLS certificate: %w", err)
	}

	clientCAs := x509.NewCertPool()
	if ok := clientCAs.AppendCertsFromPEM([]byte(payload.CACertPEM)); !ok {
		return nil, errors.New("append client CA certificate: no certificates found")
	}

	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{certificate},
		ClientCAs:    clientCAs,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}, nil
}

type envelope[T any] struct {
	Response T `json:"response"`
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.Warn("failed to write JSON response", "error", err)
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{
		"timestamp": time.Now().Format(time.RFC3339Nano),
		"message":   message,
	})
}
