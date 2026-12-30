package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"esim-smsd/internal/appconfig"
	"esim-smsd/internal/notify"
	"github.com/damonto/ims-go"
)

const (
	sessionCookieName    = "esim_session"
	sessionCookiePayload = "esim-web-v1"
	sessionMaxAgeSec     = 30 * 86400
	defaultLogPoll       = 500 * time.Millisecond
	defaultSSEPing       = 20 * time.Second
)

type Server struct {
	cfg                appconfig.Config
	dispatcher         *notify.Dispatcher
	clientFn           func() *ims.Client
	extraStatusFn      func() map[string]any
	voiceRoutingMu     sync.RWMutex
	getVoiceRouting    func() appconfig.VoiceRoutingPatch
	updateVoiceRouting func(appconfig.VoiceRoutingPatch) error
	logger             *slog.Logger
	httpServer         *http.Server
	webAssets          fs.FS
	expectedToken      string
	expectedSession    string
	loginLimiter       *loginRateLimiter
	logPollInterval    time.Duration
	ssePingInterval    time.Duration
	shutdownCh         chan struct{}
	shutdownOnce       sync.Once
}

func New(
	cfg appconfig.Config,
	dispatcher *notify.Dispatcher,
	clientFn func() *ims.Client,
	extraStatusFn func() map[string]any,
	logger *slog.Logger,
) (*Server, error) {
	if logger == nil {
		logger = slog.Default()
	}
	listenAddr := strings.TrimSpace(cfg.HTTPAPI.Listen)
	if listenAddr == "" {
		listenAddr = "127.0.0.1:18080"
	}
	host, _, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return nil, fmt.Errorf("invalid http_api.listen %q: %w", listenAddr, err)
	}
	ip := net.ParseIP(host)
	isLoopback := strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback())
	token := strings.TrimSpace(cfg.HTTPAPI.Token)
	if !isLoopback && token == "" {
		return nil, fmt.Errorf("refusing to bind http_api.listen %q on non-loopback address without http_api.token configured", listenAddr)
	}

	assets, err := webSubFS()
	if err != nil {
		return nil, fmt.Errorf("initializing embedded web assets: %w", err)
	}

	s := &Server{
		cfg:             cfg,
		dispatcher:      dispatcher,
		clientFn:        clientFn,
		extraStatusFn:   extraStatusFn,
		logger:          logger,
		webAssets:       assets,
		expectedToken:   token,
		expectedSession: deriveSessionToken(token),
		loginLimiter:    newLoginRateLimiter(10, time.Minute),
		logPollInterval: defaultLogPoll,
		ssePingInterval: defaultSSEPing,
		shutdownCh:      make(chan struct{}),
	}

	mux := http.NewServeMux()

	// Embedded Web Console static assets (no auth; shell contains zero sensitive data).
	mux.HandleFunc("GET /{$}", s.handleStaticFile("index.html", "text/html; charset=utf-8"))
	mux.HandleFunc("GET /style.css", s.handleStaticFile("style.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /app.js", s.handleStaticFile("app.js", "application/javascript; charset=utf-8"))

	// Auth endpoints (public so the Web Console can check session and log in/out).
	mux.HandleFunc("GET /api/auth/check", s.handleAuthCheck)
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /api/logout", s.handleLogout)

	// Existing control endpoints (100% backward compatible, behind authMiddleware).
	mux.HandleFunc("GET /status", s.authMiddleware(s.handleStatus))
	mux.HandleFunc("POST /sms/send", s.authMiddleware(s.handleSendSMS))

	// Web Console REST & SSE data endpoints (ALL behind authMiddleware).
	mux.HandleFunc("GET /api/messages", s.authMiddleware(s.handleMessages))
	mux.HandleFunc("GET /api/calls", s.authMiddleware(s.handleCalls))
	mux.HandleFunc("GET /api/calls/{base}/audio", s.authMiddleware(s.handleCallAudio))
	mux.HandleFunc("GET /api/calls/{base}/md", s.authMiddleware(s.handleCallMarkdown))
	mux.HandleFunc("GET /api/voice/routing", s.authMiddleware(s.handleGetVoiceRouting))
	mux.HandleFunc("PUT /api/voice/routing", s.authMiddleware(s.handlePutVoiceRouting))
	mux.HandleFunc("GET /api/logs", s.authMiddleware(s.handleLogs))
	mux.HandleFunc("GET /api/logs/stream", s.authMiddleware(s.handleLogsStream))

	s.httpServer = &http.Server{
		Addr:              listenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      0, // Keep 0 so long-lived SSE streams (/api/logs/stream) are not terminated.
	}
	return s, nil
}

// SetVoiceRouting configures callbacks used by GET/PUT /api/voice/routing.
func (s *Server) SetVoiceRouting(
	getFn func() appconfig.VoiceRoutingPatch,
	updateFn func(appconfig.VoiceRoutingPatch) error,
) {
	s.voiceRoutingMu.Lock()
	s.getVoiceRouting = getFn
	s.updateVoiceRouting = updateFn
	s.voiceRoutingMu.Unlock()
}

func (s *Server) Start() error {
	ln, err := net.Listen("tcp", s.httpServer.Addr)
	if err != nil {
		return err
	}
	s.logger.Info("HTTP control API & Web Console listening",
		"addr", ln.Addr().String(),
		"auth_required", s.expectedToken != "",
	)
	go func() {
		if err := s.httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error("HTTP control API stopped with error", "err", err)
		}
	}()
	return nil
}

func (s *Server) Close(ctx context.Context) error {
	s.shutdownOnce.Do(func() {
		close(s.shutdownCh)
	})
	if s.httpServer == nil {
		return nil
	}
	return s.httpServer.Shutdown(ctx)
}

func (s *Server) currentClient() *ims.Client {
	if s.clientFn == nil {
		return nil
	}
	return s.clientFn()
}

func deriveSessionToken(rawToken string) string {
	if rawToken == "" {
		return ""
	}
	key := sha256.Sum256([]byte(rawToken))
	mac := hmac.New(sha256.New, key[:])
	mac.Write([]byte(sessionCookiePayload))
	return hex.EncodeToString(mac.Sum(nil))
}

func parseBearerToken(header string) (string, bool) {
	header = strings.TrimSpace(header)
	const prefix = "Bearer "
	if len(header) < len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", false
	}
	tok := strings.TrimSpace(header[len(prefix):])
	if tok == "" {
		return "", false
	}
	return tok, true
}

func (s *Server) isAuthenticated(r *http.Request) bool {
	if s.expectedToken == "" {
		return true
	}
	if got, ok := parseBearerToken(r.Header.Get("Authorization")); ok {
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.expectedToken)) == 1 {
			return true
		}
	}
	if cookie, err := r.Cookie(sessionCookieName); err == nil && cookie.Value != "" {
		if subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(s.expectedSession)) == 1 {
			return true
		}
	}
	return false
}

func (s *Server) authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isAuthenticated(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	resp := map[string]any{
		"ok": true,
	}
	if s.extraStatusFn != nil {
		for k, v := range s.extraStatusFn() {
			if k == "ok" {
				continue
			}
			resp[k] = v
		}
	}

	client := s.currentClient()
	if client != nil {
		state := client.State()
		reg := client.Registration()
		tun := client.Tunnel()

		var innerIP, pcscfIP string
		if ip := tun.DefaultInnerIP(); len(ip) > 0 {
			innerIP = ip.String()
		}
		if ip := tun.DefaultPCSCFIP(); len(ip) > 0 {
			pcscfIP = ip.String()
		}

		resp["status"] = string(state.Status)
		resp["registered"] = reg.Registered
		resp["msisdn"] = reg.MSISDN
		resp["associated_uris"] = reg.AssociatedURIs
		resp["tunnel_inner_ip"] = innerIP
		resp["pcscf_ip"] = pcscfIP
	} else {
		resp["status"] = "offline"
		resp["registered"] = false
		resp["msisdn"] = ""
		resp["tunnel_inner_ip"] = ""
		resp["pcscf_ip"] = ""
	}

	writeJSON(w, http.StatusOK, resp)
}

type sendSMSRequest struct {
	To   string `json:"to"`
	Text string `json:"text"`
}

func (s *Server) handleSendSMS(w http.ResponseWriter, r *http.Request) {
	client := s.currentClient()
	if client == nil || !client.Registration().Registered {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok":    false,
			"error": "IMS gateway is currently offline or reconnecting",
		})
		return
	}

	var req sendSMSRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	to := strings.TrimSpace(req.To)
	text := req.Text
	if to == "" || text == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "both \"to\" and \"text\" are required"})
		return
	}

	sendCtx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()

	sub, err := client.SMS().Send(sendCtx, to, text)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	defer sub.Close()

	if s.dispatcher != nil {
		_ = s.dispatcher.SaveMessage(notify.StoredMessage{
			Direction: "out",
			From:      client.Registration().MSISDN,
			To:        to,
			Text:      text,
		})
	}

	// Wait briefly for SMSC RP-ACK confirmation.
	smscState := "submitted"
	waitAck := time.NewTimer(15 * time.Second)
	defer waitAck.Stop()
	accepted := 0
	for accepted < sub.SegmentCount {
		select {
		case upd, ok := <-sub.Updates:
			if !ok {
				accepted = sub.SegmentCount
				break
			}
			smscState = upd.State.String()
			if upd.State == ims.SMSAcceptedBySMSC {
				accepted++
			} else if upd.State == ims.SMSRejectedBySMSC {
				writeJSON(w, http.StatusBadGateway, map[string]any{
					"ok":            false,
					"submission_id": sub.ID,
					"state":         smscState,
					"rp_cause":      upd.RPCause,
				})
				return
			}
		case <-waitAck.C:
			accepted = sub.SegmentCount
		case <-sendCtx.Done():
			accepted = sub.SegmentCount
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"submission_id": sub.ID,
		"to":            sub.To,
		"segments":      sub.SegmentCount,
		"state":         smscState,
	})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
