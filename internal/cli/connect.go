package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/swissmarley/tupac/pkg/client"
)

var errNoDaemon = errors.New("cannot reach the TUPAC daemon")

// endpoint resolves the API endpoint: --host, $TUPAC_HOST, then the configured Unix socket.
func (a *App) endpoint() (string, error) {
	if a.g.host != "" {
		return a.g.host, nil
	}
	if h := os.Getenv("TUPAC_HOST"); h != "" {
		return h, nil
	}
	cfg, err := a.config()
	if err != nil {
		return "", err
	}
	for _, l := range cfg.Server.Listen {
		if strings.HasPrefix(l, "unix://") {
			return l, nil
		}
	}
	for _, l := range cfg.Server.Listen {
		if !strings.HasPrefix(l, "tailscale:") {
			return "http://" + strings.TrimPrefix(l, "tcp://"), nil
		}
	}
	return "", errors.New("no API endpoint configured (use --host)")
}

func credentialsPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "tupac", "credentials")
}

// token resolves the API key: --token, $TUPAC_TOKEN, then ~/.config/tupac/credentials.
func (a *App) token() string {
	if a.g.token != "" {
		return a.g.token
	}
	if t := os.Getenv("TUPAC_TOKEN"); t != "" {
		return t
	}
	if b, err := os.ReadFile(credentialsPath()); err == nil {
		return strings.TrimSpace(string(b))
	}
	return ""
}

// client returns an API client, verifying the daemon is reachable.
func (a *App) client(ctx context.Context) (*client.Client, error) {
	if a.api != nil {
		return a.api, nil
	}
	ep, err := a.endpoint()
	if err != nil {
		return nil, err
	}
	// A key (if any) is always sent; without one, the daemon authenticates local socket
	// peers running as its own user (or root) by their uid.
	c, err := a.tryConnect(ctx, ep, a.token())
	if err != nil && strings.HasPrefix(ep, "unix://") && a.g.host == "" && os.Getenv("TUPAC_HOST") == "" {
		// The socket may belong to the _tupac service account (mode 0660): fall back to the
		// configured loopback listener with the API key.
		if cfg, cerr := a.config(); cerr == nil {
			for _, l := range cfg.Server.Listen {
				if !strings.HasPrefix(l, "unix://") && !strings.HasPrefix(l, "tailscale:") {
					if c2, err2 := a.tryConnect(ctx, "http://"+strings.TrimPrefix(l, "tcp://"), a.token()); err2 == nil {
						a.api = c2
						return c2, nil
					}
				}
			}
		}
	}
	if err != nil {
		return nil, err
	}
	a.api = c
	return c, nil
}

func (a *App) tryConnect(ctx context.Context, ep, tok string) (*client.Client, error) {
	c, err := client.New(ep, tok)
	if err != nil {
		return nil, err
	}
	hctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := c.Health(hctx); err != nil {
		var ne net.Error
		if errors.As(err, &ne) || errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "connect") {
			return nil, fmt.Errorf("%w at %s: %v", errNoDaemon, ep, err)
		}
		return nil, err
	}
	return c, nil
}
