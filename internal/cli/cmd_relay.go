package cli

import (
	"errors"
	"os"
	"strings"

	"github.com/rs/zerolog"
	"github.com/spf13/cobra"

	"gosuda.org/webjjonku/internal/relay"
)

func newRelayCmd(flags *cliFlags) *cobra.Command {
	var listenAddr string
	var basePath string
	var token string

	cmd := &cobra.Command{
		Use:   "relay",
		Short: "Run the lightweight multi-profile WebSocket+Yamux relay server",
		RunE: func(c *cobra.Command, args []string) error {
			addr := strings.TrimSpace(listenAddr)
			if !c.Flags().Changed("listen") {
				if portEnv := strings.TrimSpace(os.Getenv("PORT")); portEnv != "" {
					addr = ":" + strings.TrimPrefix(portEnv, ":")
				}
			}
			if addr == "" {
				addr = ":8080"
			}

			bp := strings.TrimSpace(basePath)
			if !c.Flags().Changed("base-path") {
				if envBP := strings.TrimSpace(os.Getenv("WEBJJONKU_RELAY_BASE_PATH")); envBP != "" {
					bp = envBP
				}
			}

			tok := strings.TrimSpace(token)
			if tok == "" {
				tok = strings.TrimSpace(os.Getenv("WEBJJONKU_RELAY_TOKEN"))
			}
			if tok == "" {
				return errors.New("relay token is required: pass --token or set WEBJJONKU_RELAY_TOKEN")
			}

			logger := zerolog.New(c.ErrOrStderr()).With().Timestamp().Logger().Level(zerolog.InfoLevel)
			srv, err := relay.NewServer(relay.ServerConfig{
				BasePath: bp,
				Token:    tok,
				Logger:   &logger,
			})
			if err != nil {
				return err
			}

			logger.Info().
				Str("addr", addr).
				Str("basePath", srv.BasePath()).
				Str("version", Version).
				Msg("webjjonku relay server listening")
			return srv.ListenAndServe(c.Context(), addr)
		},
	}

	cmd.Flags().StringVar(&listenAddr, "listen", ":8080", "Address to listen on (defaults to :$PORT or :8080)")
	cmd.Flags().StringVar(&basePath, "base-path", "", "Optional reverse-proxy sub-path prefix (or WEBJJONKU_RELAY_BASE_PATH)")
	cmd.Flags().StringVar(&token, "token", "", "Shared authentication token for Hub connectors (or WEBJJONKU_RELAY_TOKEN)")
	return cmd
}
