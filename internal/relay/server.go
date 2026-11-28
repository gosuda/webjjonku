package relay

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
	"github.com/rs/zerolog"

	"gosuda.org/webjjonku/internal/config"
)

const (
	defaultKeepAliveInterval = 15 * time.Second
	defaultReadHeaderTimeout = 10 * time.Second
	defaultWriteTimeout      = 120 * time.Second
	defaultIdleTimeout       = 120 * time.Second
)

// ServerConfig configures the lightweight multi-profile WebSocket+Yamux relay server.
type ServerConfig struct {
	BasePath          string
	Token             string
	Logger            *zerolog.Logger
	KeepAliveInterval time.Duration
}

type profileSession struct {
	id      uint64
	profile string
	session *yamux.Session
	proxy   *httputil.ReverseProxy
}

// Server terminates inbound Hub WebSocket+Yamux tunnels and reverse-proxies
// external HTTPS MCP traffic to the matching profile Hub.
type Server struct {
	basePath  string
	tokenHash [32]byte
	logger    zerolog.Logger
	keepAlive time.Duration
	upgrader  websocket.Upgrader

	mu       sync.RWMutex
	nextID   uint64
	sessions map[string]*profileSession
	handler  http.Handler
}

// NewServer constructs a relay Server. Token is mandatory to authenticate Hub connectors.
func NewServer(cfg ServerConfig) (*Server, error) {
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return nil, errors.New("relay token is required")
	}
	basePath, err := config.NormalizeBasePath(cfg.BasePath)
	if err != nil {
		return nil, fmt.Errorf("invalid relay basePath: %w", err)
	}
	var logger zerolog.Logger
	if cfg.Logger != nil {
		logger = *cfg.Logger
	} else {
		logger = zerolog.New(os.Stderr).With().Timestamp().Logger()
	}
	keepAlive := cfg.KeepAliveInterval
	if keepAlive <= 0 {
		keepAlive = defaultKeepAliveInterval
	}

	s := &Server{
		basePath:  basePath,
		tokenHash: sha256.Sum256([]byte(token)),
		logger:    logger,
		keepAlive: keepAlive,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  32 * 1024,
			WriteBufferSize: 32 * 1024,
			CheckOrigin: func(*http.Request) bool {
				return true
			},
		},
		sessions: make(map[string]*profileSession),
	}
	s.handler = http.HandlerFunc(s.serveHTTP)
	return s, nil
}

// Handler returns the HTTP handler for the relay server.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// BasePath returns the normalized sub-path prefix served by this relay.
func (s *Server) BasePath() string {
	return s.basePath
}

// ConnectedProfiles returns a sorted list of currently connected profile names.
func (s *Server) ConnectedProfiles() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.sessions))
	for p, ps := range s.sessions {
		if ps != nil && ps.session != nil && !ps.session.IsClosed() {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// Close terminates all active Hub yamux sessions.
func (s *Server) Close() error {
	s.mu.Lock()
	active := make([]*profileSession, 0, len(s.sessions))
	for k, ps := range s.sessions {
		active = append(active, ps)
		delete(s.sessions, k)
	}
	s.mu.Unlock()

	var errs []error
	for _, ps := range active {
		if ps.session != nil {
			if err := ps.session.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// ListenAndServe binds addr and serves the relay until ctx is canceled.
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	if strings.TrimSpace(addr) == "" {
		addr = ":8080"
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.handler,
		ReadHeaderTimeout: defaultReadHeaderTimeout,
		WriteTimeout:      defaultWriteTimeout,
		IdleTimeout:       defaultIdleTimeout,
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("relay listen %s: %w", addr, err)
	}

	errCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		_ = s.Close()
		return nil
	case err := <-errCh:
		_ = s.Close()
		return err
	}
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	rawPath := r.URL.Path

	// Root-level RFC 9728 OAuth Protected Resource discovery forwarding.
	const wellKnownPrefix = "/.well-known/oauth-protected-resource"
	if strings.HasPrefix(rawPath, wellKnownPrefix) {
		rest := rawPath[len(wellKnownPrefix):]
		if s.basePath != "" {
			if !strings.HasPrefix(rest, s.basePath) {
				writeRelayJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
				return
			}
			rest = rest[len(s.basePath):]
		}
		profile := s.resolveProfileFromRelPath(rest)
		if profile == "" {
			profile = "default"
		}
		s.proxyToProfile(w, r, profile)
		return
	}

	relPath := rawPath
	if s.basePath != "" {
		if relPath == s.basePath {
			writeRelayJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		if !strings.HasPrefix(relPath, s.basePath+"/") {
			writeRelayJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		relPath = relPath[len(s.basePath):]
	}

	switch relPath {
	case "/healthz":
		writeRelayJSON(w, http.StatusOK, map[string]any{
			"status":            "ok",
			"connectedProfiles": s.ConnectedProfiles(),
		})
		return
	case "/_relay/connect":
		s.handleHubConnect(w, r)
		return
	}

	profile := s.resolveProfileFromRelPath(relPath)
	if profile == "" {
		writeRelayJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	s.proxyToProfile(w, r, profile)
}

func (s *Server) handleHubConnect(w http.ResponseWriter, r *http.Request) {
	if !s.verifyBearerToken(r.Header.Get("Authorization")) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="webjjonku-relay"`)
		writeRelayJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}

	profile := strings.TrimSpace(r.URL.Query().Get("profile"))
	if profile == "" {
		profile = "default"
	}
	if err := config.ValidateProfile(profile); err != nil {
		writeRelayJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_profile"})
		return
	}

	wsConn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.logger.Warn().Str("profile", profile).Err(err).Msg("relay websocket upgrade failed")
		return
	}

	netConn := newWSNetConn(wsConn)
	yCfg := newYamuxConfig(s.keepAlive)
	session, err := yamux.Client(netConn, yCfg)
	if err != nil {
		_ = wsConn.Close()
		s.logger.Warn().Str("profile", profile).Err(err).Msg("relay yamux client init failed")
		return
	}

	ps := &profileSession{
		profile: profile,
		session: session,
		proxy:   s.newSessionProxy(session),
	}

	s.mu.Lock()
	s.nextID++
	ps.id = s.nextID
	old := s.sessions[profile]
	s.sessions[profile] = ps
	s.mu.Unlock()

	if old != nil && old.session != nil {
		_ = old.session.Close()
	}

	s.logger.Info().Str("profile", profile).Msg("relay hub connected")

	<-session.CloseChan()

	s.mu.Lock()
	if cur, ok := s.sessions[profile]; ok && cur.id == ps.id {
		delete(s.sessions, profile)
	}
	s.mu.Unlock()

	s.logger.Info().Str("profile", profile).Msg("relay hub disconnected")
}

func (s *Server) proxyToProfile(w http.ResponseWriter, r *http.Request, profile string) {
	s.mu.RLock()
	ps := s.sessions[profile]
	s.mu.RUnlock()

	if ps == nil || ps.session == nil || ps.session.IsClosed() {
		w.Header().Set("Retry-After", "5")
		writeRelayJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error":   "hub_offline",
			"profile": profile,
			"message": "local webjjonku hub is not connected",
		})
		return
	}

	ps.proxy.ServeHTTP(w, r)
}

func (s *Server) newSessionProxy(session *yamux.Session) *httputil.ReverseProxy {
	target := &url.URL{
		Scheme: "http",
		Host:   "webjjonku-hub.internal",
	}
	transport := &http.Transport{
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			return session.Open()
		},
		MaxIdleConns:          16,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 90 * time.Second,
	}
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			// Preserve original Host and path so Hub sees exact public path and headers.
			pr.Out.Host = pr.In.Host
			pr.Out.URL.Path = pr.In.URL.Path
			pr.Out.URL.RawPath = pr.In.URL.RawPath
			pr.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			s.logger.Warn().
				Str("method", r.Method).
				Str("path", SanitizePath(r.URL.Path)).
				Err(err).
				Msg("relay proxy error")
			w.Header().Set("Retry-After", "2")
			writeRelayJSON(w, http.StatusBadGateway, map[string]string{
				"error": "hub_proxy_error",
			})
		},
	}
	return proxy
}

func (s *Server) resolveProfileFromRelPath(relPath string) string {
	trimmed := strings.TrimPrefix(relPath, "/")
	if trimmed == "" {
		return "default"
	}
	seg := trimmed
	if slash := strings.IndexByte(trimmed, '/'); slash >= 0 {
		seg = trimmed[:slash]
	}
	switch seg {
	case "m", "mcp", "oauth", ".well-known", "authorize", "token", "register", "revoke", "healthz", "readyz":
		return "default"
	}
	if err := config.ValidateProfile(seg); err != nil {
		return ""
	}
	return seg
}

func (s *Server) verifyBearerToken(authHeader string) bool {
	parts := strings.SplitN(strings.TrimSpace(authHeader), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return false
	}
	candidate := strings.TrimSpace(parts[1])
	if candidate == "" {
		return false
	}
	candHash := sha256.Sum256([]byte(candidate))
	return subtle.ConstantTimeCompare(candHash[:], s.tokenHash[:]) == 1
}

// SanitizePath redacts Magic Link secret segments (/m/<secret>/...) so tokens never enter logs.
func SanitizePath(p string) string {
	const marker = "/m/"
	idx := strings.Index(p, marker)
	if idx < 0 {
		return p
	}
	rest := p[idx+len(marker):]
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		return p[:idx+len(marker)] + "[REDACTED]"
	}
	return p[:idx+len(marker)] + "[REDACTED]" + rest[slash:]
}

func newYamuxConfig(keepAlive time.Duration) *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = keepAlive
	cfg.ConnectionWriteTimeout = 30 * time.Second
	cfg.LogOutput = io.Discard
	return cfg
}

func writeRelayJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
