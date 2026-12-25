package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/zerolog"

	"gosuda.org/webjjonku/internal/auth"
	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/secretshield"
)

const (
	// DefaultMaxMCPBodyBytes caps /mcp POST JSON-RPC request payloads at 2 MiB.
	DefaultMaxMCPBodyBytes int64 = 2 << 20

	defaultReadHeaderTimeout = 10 * time.Second
	defaultReadTimeout       = 60 * time.Second
	defaultWriteTimeout      = 120 * time.Second
	defaultIdleTimeout       = 120 * time.Second
)

const statelessMethodNotAllowedBody = `{"jsonrpc":"2.0","error":{"code":-32000,"message":"Method not allowed in stateless Streamable HTTP mode"},"id":null}`

// HTTPLogEvent summarizes one completed HTTP request with Magic Link segments redacted.
type HTTPLogEvent struct {
	Time       time.Time
	Method     string
	Path       string
	Status     int
	Bytes      int64
	DurationMs int64
	RemoteAddr string
	RPCMethod  string
	ChatID     string
	Error      string
	IsOAuth    bool
	IsHealth   bool
}

// Config configures the Web MCP Streamable HTTP + Auth server.
type Config struct {
	Addr              string
	BoundPort         int
	BasePath          string // optional sub-path prefix (e.g. "/jjonku/work")
	PublicBaseURL     string // external URL including BasePath (e.g. "https://my.domain/jjonku/work")
	TrustProxy        bool
	Auth              *auth.Engine
	GetMCPServer      func(*http.Request) *mcp.Server
	InitialMCPServer  *mcp.Server
	MaxMCPBodyBytes   int64
	ReadyCheck        func() bool
	OnHTTPRequest     func(HTTPLogEvent)
	RateLimits        *RateLimits
	Logger            *zerolog.Logger
	Now               func() time.Time
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
}

// Server implements the Web MCP Streamable HTTP endpoint supporting Magic Link,
// Bearer token, and lightweight OAuth 2.1 over TCP or any custom net.Listener.
type Server struct {
	auth              *auth.Engine
	basePath          string
	trustProxy        bool
	mcpServer         atomic.Pointer[mcp.Server]
	getMCPServer      func(*http.Request) *mcp.Server
	streamableHandler *mcp.StreamableHTTPHandler
	publicBaseURL     atomic.Value // stores string
	boundPort         atomic.Int32
	readyCheck        func() bool
	onHTTPRequest     func(HTTPLogEvent)
	now               func() time.Time

	registerLimiter  *keyedLimiter
	tokenLimiter     *keyedLimiter
	authorizeLimiter *keyedLimiter
	mcpLimiter       *keyedLimiter

	handler http.Handler

	mu           sync.Mutex // guards httpServer, extraServers, ln, boundAddr, started, closing
	addr         string
	httpServer   *http.Server
	extraServers map[*http.Server]struct{}
	ln           net.Listener
	boundAddr    string
	started      bool
	closing      bool
	serveDone    chan struct{}
	serveErr     error
}

// NewServer constructs the Web MCP HTTP server with sub-path mounting, CORS,
// rate limiting, Magic Link / Bearer / OAuth auth, and stateless Streamable HTTP.
func NewServer(cfg Config) (*Server, error) {
	if cfg.Auth == nil {
		return nil, errors.New("auth engine is required")
	}

	basePath, err := config.NormalizeBasePath(cfg.BasePath)
	if err != nil {
		return nil, fmt.Errorf("invalid basePath: %w", err)
	}

	maxBody := cfg.MaxMCPBodyBytes
	if maxBody <= 0 {
		maxBody = DefaultMaxMCPBodyBytes
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	limits := DefaultRateLimits()
	if cfg.RateLimits != nil {
		limits = *cfg.RateLimits
	}

	s := &Server{
		auth:             cfg.Auth,
		basePath:         basePath,
		trustProxy:       cfg.TrustProxy,
		getMCPServer:     cfg.GetMCPServer,
		readyCheck:       cfg.ReadyCheck,
		onHTTPRequest:    cfg.OnHTTPRequest,
		now:              nowFn,
		addr:             cfg.Addr,
		registerLimiter:  newKeyedLimiter(limits.Register, limits.MaxKeys),
		tokenLimiter:     newKeyedLimiter(limits.Token, limits.MaxKeys),
		authorizeLimiter: newKeyedLimiter(limits.Authorize, limits.MaxKeys),
		mcpLimiter:       newKeyedLimiter(limits.MCP, limits.MaxKeys),
	}

	if cfg.InitialMCPServer != nil {
		s.mcpServer.Store(cfg.InitialMCPServer)
	}

	s.boundPort.Store(int32(configBoundPort(cfg)))

	applyPublicBaseURL(s, cfg)

	s.streamableHandler = mcp.NewStreamableHTTPHandler(s.currentMCPServer, &mcp.StreamableHTTPOptions{
		Stateless:                  true,
		JSONResponse:               true,
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        maxBody,
		Logger:                     newSlogBridge(cfg.Logger),
	})

	s.handler = http.HandlerFunc(s.serveHTTP)

	s.httpServer = newHTTPServer(cfg, s.handler)

	return s, nil
}

func configBoundPort(cfg Config) int {
	if cfg.BoundPort != 0 {
		return cfg.BoundPort
	}
	if cfg.Addr != "" {
		if _, pStr, err := net.SplitHostPort(cfg.Addr); err == nil {
			if p, convErr := strconv.Atoi(pStr); convErr == nil && p > 0 {
				return p
			}
		}
	}
	return 0
}

func applyPublicBaseURL(s *Server, cfg Config) {
	baseURL := normalizePublicBase(cfg.PublicBaseURL)
	if baseURL == "" {
		baseURL = normalizePublicBase(cfg.Auth.PublicBaseURL())
	} else {
		cfg.Auth.SetPublicBaseURL(baseURL)
	}
	s.publicBaseURL.Store(baseURL)
}

func (s *Server) currentMCPServer(r *http.Request) *mcp.Server {
	if s.getMCPServer != nil {
		return s.getMCPServer(r)
	}
	return s.mcpServer.Load()
}

func newHTTPServer(cfg Config, handler http.Handler) *http.Server {
	pick := func(v, def time.Duration) time.Duration {
		if v > 0 {
			return v
		}
		return def
	}
	return &http.Server{
		Addr:              cfg.Addr,
		Handler:           handler,
		ReadHeaderTimeout: pick(cfg.ReadHeaderTimeout, defaultReadHeaderTimeout),
		ReadTimeout:       pick(cfg.ReadTimeout, defaultReadTimeout),
		WriteTimeout:      pick(cfg.WriteTimeout, defaultWriteTimeout),
		IdleTimeout:       pick(cfg.IdleTimeout, defaultIdleTimeout),
	}
}

// Handler returns the root HTTP handler for testing, reverse proxies, or relay serving.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// BasePath returns the normalized sub-path prefix served by this server.
func (s *Server) BasePath() string {
	return s.basePath
}

// SetMCPServer atomically swaps the active cached *mcp.Server instance.
func (s *Server) SetMCPServer(srv *mcp.Server) {
	s.mcpServer.Store(srv)
}

// SetPublicBaseURL atomically updates both the transport server and the auth engine base URL.
func (s *Server) SetPublicBaseURL(baseURL string) {
	norm := normalizePublicBase(baseURL)
	s.publicBaseURL.Store(norm)
	s.auth.SetPublicBaseURL(norm)
}

// PublicBaseURL returns the current normalized public base URL.
func (s *Server) PublicBaseURL() string {
	if v, ok := s.publicBaseURL.Load().(string); ok {
		return v
	}
	return ""
}

// Addr returns the bound listener address once started, or the configured address.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.boundAddr != "" {
		return s.boundAddr
	}
	return s.addr
}

// Start binds the configured TCP address and begins serving HTTP requests in the background.
func (s *Server) Start(ctx context.Context) error {
	addr := s.addr
	if addr == "" {
		addr = "127.0.0.1:3847"
	}
	ln, err := listen(ctx, addr)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", addr, err)
	}
	if err := s.StartWithListener(ln); err != nil {
		_ = ln.Close()
		return err
	}
	return nil
}

// listen tries more than once, because the control panel opens a port for a moment to learn
// if it is free.
func listen(ctx context.Context, addr string) (ln net.Listener, err error) {
	var lc net.ListenConfig
	for try := range 4 {
		if try > 0 {
			time.Sleep(50 * time.Millisecond)
		}
		if ln, err = lc.Listen(ctx, "tcp", addr); err == nil || ctx.Err() != nil {
			break
		}
	}
	return ln, err
}

// StartWithListener starts serving HTTP requests in the background on an arbitrary
// net.Listener (local TCP, yamux relay session, or external tunnel listener).
func (s *Server) StartWithListener(ln net.Listener) error {
	if ln == nil {
		return errors.New("listener is nil")
	}
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("transport server already started")
	}
	s.ln = ln
	s.boundAddr = ln.Addr().String()
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
		s.boundPort.Store(int32(tcpAddr.Port))
	}
	s.started = true
	done := make(chan struct{})
	s.serveDone = done
	srv := s.httpServer
	s.mu.Unlock()

	go func() {
		err := srv.Serve(ln)
		s.mu.Lock()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.serveErr = err
		}
		s.mu.Unlock()
		close(done)
	}()
	return nil
}

// ServeListener serves HTTP requests synchronously on ln until ln closes or server shuts down.
// Active requests accepted on ln are drained gracefully before ServeListener returns.
func (s *Server) ServeListener(ln net.Listener) error {
	if ln == nil {
		return errors.New("listener is nil")
	}
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: s.httpServer.ReadHeaderTimeout,
		ReadTimeout:       s.httpServer.ReadTimeout,
		WriteTimeout:      s.httpServer.WriteTimeout,
		IdleTimeout:       s.httpServer.IdleTimeout,
	}

	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		_ = ln.Close()
		return nil
	}
	if s.extraServers == nil {
		s.extraServers = make(map[*http.Server]struct{})
	}
	s.extraServers[srv] = struct{}{}
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.extraServers, srv)
		s.mu.Unlock()
	}()

	err := srv.Serve(ln)

	drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(drainCtx)

	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// ListenAndServe binds the configured address and serves until Shutdown or error.
func (s *Server) ListenAndServe() error {
	if err := s.Start(context.Background()); err != nil {
		return err
	}
	s.mu.Lock()
	done := s.serveDone
	s.mu.Unlock()
	<-done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.serveErr
}

// Shutdown gracefully stops the HTTP server and any active extra tunnel servers,
// waiting for in-flight handlers to finish.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closing = true
	srv := s.httpServer
	done := s.serveDone
	started := s.started
	extras := make([]*http.Server, 0, len(s.extraServers))
	for extra := range s.extraServers {
		extras = append(extras, extra)
	}
	s.mu.Unlock()

	var errs []error
	errs = append(errs, shutdownExtraServers(ctx, extras)...)

	if started {
		if err := srv.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
		if done != nil {
			select {
			case <-done:
			case <-ctx.Done():
				errs = append(errs, ctx.Err())
			}
		}
	}
	return errors.Join(errs...)
}

func shutdownExtraServers(ctx context.Context, extras []*http.Server) []error {
	if len(extras) == 0 {
		return nil
	}
	errCh := make(chan error, len(extras))
	var wg sync.WaitGroup
	for _, extra := range extras {
		wg.Add(1)
		go func(es *http.Server) {
			defer wg.Done()
			errCh <- es.Shutdown(ctx)
		}(extra)
	}
	wg.Wait()
	close(errCh)
	var errs []error
	for e := range errCh {
		if e != nil {
			errs = append(errs, e)
		}
	}
	return errs
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if s.onHTTPRequest == nil {
		s.dispatchHTTP(w, r)
		return
	}

	start := s.now()
	rpcMethod, chatID := "", ""
	if r.Method == http.MethodPost && isMCPEndpointPath(r.URL.Path, s.basePath) {
		rpcMethod, chatID = peekJSONRPCMeta(r)
	}

	cw := &statusCaptureWriter{ResponseWriter: w, status: http.StatusOK}
	s.dispatchHTTP(cw, r)

	relPath := stripBasePath(r.URL.Path, s.basePath)
	isHealth := relPath == "/healthz" || relPath == "/readyz"
	isOAuth := strings.HasPrefix(relPath, "/oauth/") || strings.HasPrefix(relPath, "/.well-known/") || strings.HasPrefix(r.URL.Path, "/.well-known/")
	errMsg := ""
	if cw.status >= 400 {
		errMsg = extractHTTPErrorSummary(cw.errBuf.Bytes())
		if errMsg != "" {
			errMsg, _ = secretshield.MaskString(errMsg)
		}
	}

	s.onHTTPRequest(HTTPLogEvent{
		Time:       s.now().UTC(),
		Method:     r.Method,
		Path:       sanitizeHTTPPath(r.URL.Path),
		Status:     cw.status,
		Bytes:      cw.written,
		DurationMs: s.now().Sub(start).Milliseconds(),
		RemoteAddr: rateLimitKey(r, s.trustProxy),
		RPCMethod:  rpcMethod,
		ChatID:     chatID,
		Error:      errMsg,
		IsOAuth:    isOAuth,
		IsHealth:   isHealth,
	})
}

func (s *Server) dispatchHTTP(w http.ResponseWriter, r *http.Request) {
	boundPort := int(s.boundPort.Load())
	oauthEnabled := s.auth.Config().OAuthEnabled

	if s.dispatchRootProtected(w, r, boundPort, oauthEnabled) {
		return
	}

	path := r.URL.Path
	if s.basePath != "" {
		if !strings.HasPrefix(path, s.basePath+"/") {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		path = path[len(s.basePath):]
	}

	if s.dispatchMagicMCP(w, r, path, boundPort) {
		return
	}

	if s.dispatchHealth(w, r, path, boundPort) {
		return
	}
	if s.dispatchWellKnown(w, r, path, boundPort, oauthEnabled) {
		return
	}
	if s.dispatchOAuth(w, r, path, boundPort, oauthEnabled) {
		return
	}

	if path == "/mcp" {
		if handleCORSPreflight(w, r, boundPort) {
			return
		}
		if !s.checkRateLimit(w, r, s.mcpLimiter) {
			return
		}
		s.serveMCP(w, r)
		return
	}

	writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
}

func handleCORSPreflight(w http.ResponseWriter, r *http.Request, boundPort int) bool {
	maybeCors(w, r, boundPort)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	return false
}

func (s *Server) dispatchRootProtected(w http.ResponseWriter, r *http.Request, boundPort int, oauthEnabled bool) bool {
	if s.basePath == "" || !oauthEnabled {
		return false
	}

	// RFC 9728 root-level discovery compatibility when a reverse proxy forwards
	// /.well-known/oauth-protected-resource<basePath>/mcp to this server.
	if r.URL.Path != "/.well-known/oauth-protected-resource"+s.basePath &&
		r.URL.Path != "/.well-known/oauth-protected-resource"+s.basePath+"/mcp" {
		return false
	}
	if handleCORSPreflight(w, r, boundPort) {
		return true
	}
	s.auth.ServeProtectedResource(w, r)
	return true
}

func (s *Server) dispatchHealth(w http.ResponseWriter, r *http.Request, path string, boundPort int) bool {
	if path != "/healthz" && path != "/readyz" {
		return false
	}
	if handleCORSPreflight(w, r, boundPort) {
		return true
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD, OPTIONS")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
		return true
	}
	if path == "/healthz" {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return true
	}
	if s.readyCheck != nil && !s.readyCheck() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not_ready"})
		return true
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	return true
}

func (s *Server) dispatchWellKnown(w http.ResponseWriter, r *http.Request, path string, boundPort int, oauthEnabled bool) bool {
	switch path {
	case "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp":
		if !oauthEnabled {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return true
		}
		if handleCORSPreflight(w, r, boundPort) {
			return true
		}
		s.auth.ServeProtectedResource(w, r)
		return true
	case "/.well-known/oauth-authorization-server", "/.well-known/oauth-authorization-server/mcp", "/.well-known/openid-configuration":
		if !oauthEnabled {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return true
		}
		if handleCORSPreflight(w, r, boundPort) {
			return true
		}
		s.auth.ServeAuthServerMetadata(w, r)
		return true
	default:
		return false
	}
}

func (s *Server) dispatchOAuth(w http.ResponseWriter, r *http.Request, path string, boundPort int, oauthEnabled bool) bool {
	var limiter *keyedLimiter
	var handler func(http.ResponseWriter, *http.Request)
	switch path {
	case "/oauth/register":
		limiter = s.registerLimiter
		handler = s.auth.ServeRegister
	case "/oauth/authorize":
		limiter = s.authorizeLimiter
		handler = s.auth.ServeAuthorize
	case "/oauth/token":
		limiter = s.tokenLimiter
		handler = s.auth.ServeToken
	case "/oauth/revoke":
		limiter = s.tokenLimiter
		handler = s.auth.ServeRevoke
	default:
		return false
	}
	if !oauthEnabled {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return true
	}
	if handleCORSPreflight(w, r, boundPort) {
		return true
	}
	if !s.checkRateLimit(w, r, limiter) {
		return true
	}
	handler(w, r)
	return true
}

func (s *Server) dispatchMagicMCP(w http.ResponseWriter, r *http.Request, path string, boundPort int) bool {
	// Magic Link MCP route: /m/<secret>/mcp (POST-only JSON-RPC; GET returns 404).
	if !strings.HasPrefix(path, "/m/") || !strings.HasSuffix(path, "/mcp") {
		return false
	}
	keyPart := path[len("/m/") : len(path)-len("/mcp")]
	if keyPart == "" || strings.Contains(keyPart, "/") {
		return false
	}
	s.serveMagicMCP(w, r, boundPort, keyPart)
	return true
}

func (s *Server) serveMagicMCP(w http.ResponseWriter, r *http.Request, boundPort int, key string) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	maybeCors(w, r, boundPort)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// Reject GET / non-POST with 404 so accidental browser visits render nothing and leak no oracle.
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	if !s.checkRateLimit(w, r, s.mcpLimiter) {
		return
	}
	if !s.auth.VerifyMagicKey(key) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	s.callMCP(w, normalizeMCPAccept(r))
}

func (s *Server) serveMCP(w http.ResponseWriter, r *http.Request) {
	effectiveBase := s.effectivePublicBaseURL(r)
	if _, err := s.auth.VerifyBearerToken(r.Header.Get("Authorization"), effectiveBase); err != nil {
		wwwAuth := `Bearer realm="webjjonku"`
		if s.auth.Config().OAuthEnabled && effectiveBase != "" {
			metaURL := effectiveBase + "/.well-known/oauth-protected-resource/mcp"
			wwwAuth = fmt.Sprintf(`Bearer realm="webjjonku", resource_metadata="%s"`, metaURL)
		}
		if !errors.Is(err, auth.ErrMissingToken) {
			wwwAuth += `, error="invalid_token"`
		}
		w.Header().Set("WWW-Authenticate", wwwAuth)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error":             "unauthorized",
			"error_description": err.Error(),
		})
		return
	}

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, OPTIONS")
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(statelessMethodNotAllowedBody))
		return
	}

	s.callMCP(w, normalizeMCPAccept(r))
}

func (s *Server) checkRateLimit(w http.ResponseWriter, r *http.Request, limiter *keyedLimiter) bool {
	if limiter == nil {
		return true
	}
	allowed, retryAfter := limiter.Allow(rateLimitKey(r, s.trustProxy), s.now().UTC())
	if allowed {
		return true
	}
	w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusTooManyRequests, map[string]string{
		"error":             "rate_limited",
		"error_description": "too many requests",
	})
	return false
}

func (s *Server) effectivePublicBaseURL(r *http.Request) string {
	if base := s.PublicBaseURL(); base != "" {
		return base
	}
	if r == nil || r.Host == "" {
		return ""
	}
	scheme := "http"
	if r.TLS != nil || (s.trustProxy && strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")) {
		scheme = "https"
	}
	return normalizePublicBase(scheme + "://" + r.Host + s.basePath)
}

// callMCP answers one call. The MCP library does not end a call together with its request, so
// the tools get to know when the client is gone.
func (s *Server) callMCP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	s.streamableHandler.ServeHTTP(w, r.WithContext(chatctx.WithClientGone(ctx, ctx.Done())))
}

func normalizeMCPAccept(r *http.Request) *http.Request {
	values := r.Header.Values("Accept")
	combined := strings.TrimSpace(strings.Join(values, ", "))
	if combined == "" {
		cloned := r.Clone(r.Context())
		cloned.Header.Set("Accept", "application/json, text/event-stream")
		return cloned
	}

	hasJSON := false
	hasEventStreamOrWildcard := false
	for part := range strings.SplitSeq(combined, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		mediaType, _, err := mime.ParseMediaType(part)
		if err != nil {
			continue
		}
		switch strings.ToLower(mediaType) {
		case "*/*", "text/*", "text/event-stream":
			hasEventStreamOrWildcard = true
		case "application/json", "application/*":
			hasJSON = true
		}
	}

	if hasJSON && !hasEventStreamOrWildcard {
		cloned := r.Clone(r.Context())
		cloned.Header.Set("Accept", combined+", text/event-stream")
		return cloned
	}
	return r
}

func normalizePublicBase(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"internal_error"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

type statusCaptureWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	written     int64
	errBuf      bytes.Buffer
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusCaptureWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.wroteHeader = true
	}
	if w.status >= 400 && w.errBuf.Len() < 512 {
		rem := min(512-w.errBuf.Len(), len(p))
		_, _ = w.errBuf.Write(p[:rem])
	}
	n, err := w.ResponseWriter.Write(p)
	w.written += int64(n)
	return n, err
}

func (w *statusCaptureWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusCaptureWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

type multiReadCloser struct {
	io.Reader
	io.Closer
}

func peekJSONRPCMeta(r *http.Request) (method, chatID string) {
	if r == nil || r.Body == nil {
		return "", ""
	}
	const maxPeek = 4096
	buf := make([]byte, maxPeek)
	n, err := io.ReadFull(r.Body, buf)
	prefix := buf[:n]
	r.Body = multiReadCloser{Reader: io.MultiReader(bytes.NewReader(prefix), r.Body), Closer: r.Body}
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", ""
	}

	var env struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(prefix, &env) == nil {
		return env.Method, peekCallChatID(env.Method, env.Params)
	}
	method = scanPeekMethod(prefix)
	if method == "tools/call" {
		chatID = sanitizePeekChatID(peekJSONStringField(prefix, "chat_id"))
	}
	return method, chatID
}

func peekCallChatID(method string, params json.RawMessage) string {
	if method != "tools/call" || len(params) == 0 {
		return ""
	}
	var callParams struct {
		Arguments struct {
			ChatID string `json:"chat_id"`
		} `json:"arguments"`
	}
	if json.Unmarshal(params, &callParams) != nil {
		return ""
	}
	return sanitizePeekChatID(callParams.Arguments.ChatID)
}

// Fallback token scan when a valid JSON-RPC payload exceeds 4 KiB.
func scanPeekMethod(prefix []byte) string {
	dec := json.NewDecoder(bytes.NewReader(prefix))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return ""
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return ""
		}
		key, ok := keyTok.(string)
		if !ok {
			return ""
		}
		if key == "method" {
			valTok, err := dec.Token()
			if err != nil {
				return ""
			}
			method, _ := valTok.(string)
			return method
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return ""
		}
	}
	return ""
}

func sanitizePeekChatID(raw string) string {
	norm, err := chatctx.Normalize(raw)
	if err != nil || !chatctx.IsExplicitID(norm) {
		return ""
	}
	return norm
}

func peekJSONStringField(prefix []byte, field string) string {
	needle := []byte(`"` + field + `"`)
	rest := prefix
	for {
		idx := bytes.Index(rest, needle)
		if idx < 0 {
			return ""
		}
		rest = bytes.TrimLeft(rest[idx+len(needle):], " \t\r\n")
		if len(rest) == 0 || rest[0] != ':' {
			continue
		}
		rest = bytes.TrimLeft(rest[1:], " \t\r\n")
		var val string
		if err := json.NewDecoder(bytes.NewReader(rest)).Decode(&val); err == nil {
			return strings.TrimSpace(val)
		}
	}
}

func isMCPEndpointPath(rawPath, basePath string) bool {
	p := stripBasePath(rawPath, basePath)
	if p == "/mcp" {
		return true
	}
	return strings.HasPrefix(p, "/m/") && strings.HasSuffix(p, "/mcp")
}

func stripBasePath(rawPath, basePath string) string {
	if basePath != "" && strings.HasPrefix(rawPath, basePath+"/") {
		return rawPath[len(basePath):]
	}
	return rawPath
}

func sanitizeHTTPPath(p string) string {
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

func extractHTTPErrorSummary(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var payload struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
		Message          string `json:"message"`
	}
	if json.Unmarshal(trimmed, &payload) == nil {
		if payload.ErrorDescription != "" {
			return payload.ErrorDescription
		}
		if payload.Message != "" {
			return payload.Message
		}
		if payload.Error != "" {
			return payload.Error
		}
	}
	return ""
}
