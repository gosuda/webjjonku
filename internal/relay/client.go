package relay

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
	"github.com/rs/zerolog"

	"gosuda.org/webjjonku/internal/config"
)

const (
	initialBackoff = 1 * time.Second
	maxBackoff     = 15 * time.Second
	dialTimeout    = 15 * time.Second
)

// ClientConfig configures a Hub's outbound WebSocket+Yamux connection to a relay Server.
type ClientConfig struct {
	RelayURL          string
	Token             string
	Profile           string
	ServeListener     func(net.Listener) error
	OnStateChange     func(connected bool, err error)
	Logger            *zerolog.Logger
	KeepAliveInterval time.Duration
}

// Client maintains a persistent reconnecting yamux-over-WebSocket tunnel to a relay Server.
type Client struct {
	connectURL    string
	token         string
	profile       string
	serveListener func(net.Listener) error
	onStateChange func(bool, error)
	logger        zerolog.Logger
	keepAlive     time.Duration
	dialer        *websocket.Dialer
}

// NewClient validates cfg and constructs a relay Client.
func NewClient(cfg ClientConfig) (*Client, error) {
	if strings.TrimSpace(cfg.RelayURL) == "" {
		return nil, errors.New("relay URL is required")
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.New("relay token is required")
	}
	if cfg.ServeListener == nil {
		return nil, errors.New("ServeListener callback is required")
	}
	profile := strings.TrimSpace(cfg.Profile)
	if profile == "" {
		profile = "default"
	}
	if err := config.ValidateProfile(profile); err != nil {
		return nil, err
	}

	connectURL, err := BuildConnectURL(cfg.RelayURL, profile)
	if err != nil {
		return nil, err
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

	return &Client{
		connectURL:    connectURL,
		token:         strings.TrimSpace(cfg.Token),
		profile:       profile,
		serveListener: cfg.ServeListener,
		onStateChange: cfg.OnStateChange,
		logger:        logger,
		keepAlive:     keepAlive,
		dialer: &websocket.Dialer{
			Proxy:            http.ProxyFromEnvironment,
			HandshakeTimeout: dialTimeout,
			ReadBufferSize:   32 * 1024,
			WriteBufferSize:  32 * 1024,
		},
	}, nil
}

// BuildConnectURL converts an http(s)/ws(s) relay base URL into the WebSocket connect endpoint.
func BuildConnectURL(relayURL, profile string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(relayURL))
	if err != nil {
		return "", fmt.Errorf("parse relay URL: %w", err)
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported relay URL scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("relay URL missing host")
	}
	basePath, err := config.NormalizeBasePath(u.Path)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(profile) == "" {
		profile = "default"
	}
	u.Path = basePath + "/_relay/connect"
	q := url.Values{}
	q.Set("profile", profile)
	u.RawQuery = q.Encode()
	u.Fragment = ""
	return u.String(), nil
}

// RelayBasePath extracts the normalized sub-path component from a relay URL.
func RelayBasePath(relayURL string) string {
	u, err := url.Parse(strings.TrimSpace(relayURL))
	if err != nil {
		return ""
	}
	base, err := config.NormalizeBasePath(u.Path)
	if err != nil {
		return ""
	}
	return base
}

// DerivePublicBaseURL computes the external HTTP(S) base URL exposed by the relay
// for the given profile (e.g. https://relay.example.com/jjonku/work).
func DerivePublicBaseURL(relayURL, profile string) string {
	u, err := url.Parse(strings.TrimSpace(relayURL))
	if err != nil || u.Host == "" {
		return ""
	}
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	case "http", "https":
	default:
		return ""
	}
	prefix := config.ProfilePathPrefix(u.Path, profile)
	u.Path = prefix
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/")
}

// Run connects to the relay server and serves incoming yamux streams until ctx is canceled,
// automatically reconnecting with exponential backoff on disconnects.
func (c *Client) Run(ctx context.Context) error {
	backoff := initialBackoff

	for {
		if ctx.Err() != nil {
			return nil
		}

		connectedAt, err := c.runOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}

		if c.onStateChange != nil {
			c.onStateChange(false, err)
		}
		if err != nil {
			c.logger.Warn().Str("profile", c.profile).Err(err).Msg("relay connection ended")
		}

		// Reset backoff if the tunnel remained healthy for at least 5 seconds.
		if !connectedAt.IsZero() && time.Since(connectedAt) >= 5*time.Second {
			backoff = initialBackoff
		}

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (c *Client) runOnce(ctx context.Context) (time.Time, error) {
	dialCtx, cancelDial := context.WithTimeout(ctx, dialTimeout)
	defer cancelDial()

	hdr := http.Header{
		"Authorization": {"Bearer " + c.token},
	}
	wsConn, resp, err := c.dialer.DialContext(dialCtx, c.connectURL, hdr)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("dial relay: %w", err)
	}

	netConn := newWSNetConn(wsConn)
	session, err := yamux.Server(netConn, newYamuxConfig(c.keepAlive))
	if err != nil {
		_ = wsConn.Close()
		return time.Time{}, fmt.Errorf("yamux server: %w", err)
	}

	connectedAt := time.Now()
	if c.onStateChange != nil {
		c.onStateChange(true, nil)
	}
	c.logger.Info().Str("profile", c.profile).Msg("connected to relay")

	stopClose := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = session.Close()
		case <-stopClose:
		}
	}()

	serveErr := c.serveListener(session)
	close(stopClose)
	_ = session.Close()
	return connectedAt, serveErr
}
