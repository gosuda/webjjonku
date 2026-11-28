// Package relay registers the built-in WebSocket+Yamux webjjonku relay
// as a tunnel.Provider.
package relay

import (
	"context"
	"errors"
	"strings"
	"time"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/relay"
	"gosuda.org/webjjonku/internal/tunnel"
)

func init() {
	tunnel.Register(config.TunnelProviderRelay, New)
}

type provider struct {
	client    *relay.Client
	relayURL  string
	publicURL string
}

// New constructs a tunnel.Provider backed by webjjonku's lightweight WebSocket+Yamux relay.
func New(opts tunnel.Options) (tunnel.Provider, error) {
	if opts.Config == nil {
		return nil, errors.New("relay tunnel: config is nil")
	}
	relayURL := strings.TrimSpace(opts.Config.Relay.URL)
	token := strings.TrimSpace(opts.Config.Relay.Token)
	if relayURL == "" || token == "" {
		return nil, errors.New("relay tunnel requires both relay URL and token")
	}
	publicURL := relay.DerivePublicBaseURL(relayURL, opts.Profile)
	rc, err := relay.NewClient(relay.ClientConfig{
		RelayURL:      relayURL,
		Token:         token,
		Profile:       opts.Profile,
		ServeListener: opts.ServeListener,
		Logger:        opts.Logger,
		OnStateChange: func(connected bool, stateErr error) {
			if opts.OnEvent == nil {
				return
			}
			if connected {
				opts.OnEvent(tunnel.Event{
					Time:      time.Now().UTC(),
					State:     tunnel.StateReady,
					Provider:  config.TunnelProviderRelay,
					PublicURL: publicURL,
					RelayURL:  relayURL,
					Summary:   "relay connected (" + publicURL + ")",
				})
				return
			}
			if stateErr != nil {
				opts.OnEvent(tunnel.Event{
					Time:     time.Now().UTC(),
					State:    tunnel.StateDisconnected,
					Provider: config.TunnelProviderRelay,
					RelayURL: relayURL,
					Summary:  "relay disconnected; reconnecting...",
					Err:      stateErr,
				})
			}
		},
	})
	if err != nil {
		return nil, err
	}
	return &provider{
		client:    rc,
		relayURL:  relayURL,
		publicURL: publicURL,
	}, nil
}

func (p *provider) Name() string          { return config.TunnelProviderRelay }
func (p *provider) DedicatedOrigin() bool { return false }

func (p *provider) Run(ctx context.Context) error {
	return p.client.Run(ctx)
}
