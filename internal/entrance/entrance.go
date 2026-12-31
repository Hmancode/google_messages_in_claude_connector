// Package entrance is the shared server's front door: two HTTP listeners that
// check who is calling before any other code runs.
//
// The private entrance is for the user's own devices over a private network.
// The public one is only for Claude's apps: it accepts connections only from
// Anthropic's published addresses, and only with its own token.
package entrance

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/zerolog"

	"github.com/Hmancode/google_messages_in_claude_connector/internal/access"
)

// AnthropicRanges are the addresses Claude's apps connect from:
// https://platform.claude.com/docs/en/api/ip-addresses. All of Anthropic's
// customers share them, so the token is what really protects the entrance.
var AnthropicRanges = []netip.Prefix{
	netip.MustParsePrefix("160.79.104.0/21"),
	netip.MustParsePrefix("153.61.208.0/20"),
}

const (
	maxBody    = 256 << 10
	maxHeaders = 16 << 10
	maxConns   = 64
	// Path is where MCP is served.
	Path = "/mcp"
)

// Config describes one entrance.
type Config struct {
	Public  bool
	Hosts   []string       // accepted Host headers
	Origins []string       // accepted Origin headers; requests without one are fine
	From    []netip.Prefix // public only: accepted source addresses
	Access  *access.DB
	Server  func(access.Token) *mcp.Server
	Log     zerolog.Logger
	// WrongKeys counts requests with a missing or wrong token.
	WrongKeys *atomic.Int64
}

type tokenKey struct{}

// Handler checks each request and passes good ones to the token's MCP server.
func Handler(c Config) http.Handler {
	inner := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		t, ok := r.Context().Value(tokenKey{}).(access.Token)
		if !ok {
			return nil
		}
		return c.Server(t)
	}, &mcp.StreamableHTTPOptions{
		Stateless:                  true,
		JSONResponse:               true,
		MaxRequestBodyBytes:        maxBody,
		DisableLocalhostProtection: true, // our own Host check below is stricter
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if c.Public && !fromAllowed(r.RemoteAddr, c.From) {
			refuse(w, http.StatusForbidden)
			return
		}
		if !slices.Contains(c.Hosts, strings.ToLower(r.Host)) {
			refuse(w, http.StatusMisdirectedRequest)
			return
		}
		if o := r.Header.Values("Origin"); len(o) > 1 || (len(o) == 1 && !slices.Contains(c.Origins, strings.ToLower(o[0]))) {
			refuse(w, http.StatusForbidden)
			return
		}
		if !c.Public && r.URL.Path == "/healthz" && r.Method == http.MethodGet {
			_, _ = w.Write([]byte("ok\n"))
			return
		}
		tok, err := c.Access.Check(r.Context(), bearer(r), c.Public)
		if errors.Is(err, access.ErrDenied) {
			c.WrongKeys.Add(1)
			w.Header().Set("WWW-Authenticate", "Bearer")
			refuse(w, http.StatusUnauthorized)
			return
		} else if err != nil {
			c.Log.Error().Err(err).Msg("Could not check a token")
			refuse(w, http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path != Path {
			refuse(w, http.StatusNotFound)
			return
		}
		inner.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), tokenKey{}, tok)))
	})
}

func refuse(w http.ResponseWriter, code int) { http.Error(w, http.StatusText(code), code) }

func bearer(r *http.Request) string {
	h := r.Header.Values("Authorization")
	if len(h) != 1 {
		return ""
	}
	scheme, rest, ok := strings.Cut(h[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(rest)
}

func fromAllowed(remote string, from []netip.Prefix) bool {
	ap, err := netip.ParseAddrPort(remote)
	if err != nil {
		return false
	}
	return allowed(ap.Addr(), from)
}

func allowed(a netip.Addr, from []netip.Prefix) bool {
	a = a.Unmap()
	return slices.ContainsFunc(from, func(p netip.Prefix) bool { return p.Contains(a) })
}

// Serve runs an entrance until ctx ends, then lets running requests finish.
func Serve(ctx context.Context, l net.Listener, c Config) error {
	if c.Public {
		l = &proxyListener{Listener: l, from: c.From}
	}
	l = &limitListener{Listener: l, slots: make(chan struct{}, maxConns)}
	srv := &http.Server{
		Handler:           Handler(c),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    maxHeaders,
		ErrorLog:          nil,
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(l) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 65*time.Second)
	defer cancel()
	return srv.Shutdown(sctx)
}
