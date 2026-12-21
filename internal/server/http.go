// Package server assembles connector-manager's two listeners: the REST API
// with the health endpoints, and the MCP endpoint. They are separate so the
// network policy can admit the MCP port from muster alone while the gateway
// reaches the REST API: agents reach the write tools only through muster,
// which asks the person first.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/giantswarm/mcp-toolkit/health"
	"github.com/giantswarm/mcp-toolkit/httpx"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"golang.org/x/sync/errgroup"

	"github.com/giantswarm/connector-manager/internal/api"
	"github.com/giantswarm/connector-manager/internal/service"
)

// Config configures the listeners.
type Config struct {
	// Addr is the REST API's and the health endpoints' address.
	Addr string
	// MCPAddr is the MCP endpoint's address; empty serves no MCP.
	MCPAddr string
	MCPPath string
	// Origins names the hosts a proxy forwards to either listener and the
	// browser origins they trust (httpx.OriginPolicyFromEnv); the hosts also
	// go to mcp-go's own DNS rebinding check.
	Origins httpx.OriginPolicy
	// ShutdownContext returns the application's shared dependency deadline.
	ShutdownContext func() context.Context
	// OAuth, when set, makes both listeners an OAuth 2.1 resource server
	// that acts as the person. Off: anonymous, acting with the manager's own
	// Kubernetes identity, for local development only.
	OAuth *OAuthConfig
}

// maxMCPBodyBytes bounds an MCP request body, as the REST API bounds its own.
const maxMCPBodyBytes = 1 << 20

// Server is the assembled pair of HTTP servers.
type Server struct {
	rest, mcp       *http.Server
	oauth           *oauthRuntime
	log             *slog.Logger
	health          *health.Health
	shutdownContext func() context.Context
}

// New builds the server.
func New(cfg Config, svc *service.Service, mcpSrv *mcpserver.MCPServer, log *slog.Logger) (*Server, error) {
	if log == nil {
		log = slog.Default()
	}
	if cfg.MCPPath == "" {
		cfg.MCPPath = "/mcp"
	}
	s := &Server{log: log, health: health.New(), shutdownContext: cfg.ShutdownContext}
	if cfg.OAuth != nil {
		o, err := newOAuth(*cfg.OAuth, cfg.MCPPath, log)
		if err != nil {
			return nil, err
		}
		s.oauth = o
	}

	// The REST API and the MCP endpoint answer the same callers, so both get
	// the same Host and Origin checks; the health endpoints and the OAuth
	// metadata stay open.
	protect := func(next http.Handler) (http.Handler, error) {
		protected, err := httpx.ProtectOriginWith(next, cfg.Origins)
		if err != nil {
			return nil, fmt.Errorf("%s / %s: %w", httpx.EnvAllowedHosts, httpx.EnvAllowedOrigins, err)
		}
		return protected, nil
	}

	restMux := http.NewServeMux()
	s.health.Mount(restMux)
	routes := http.NewServeMux()
	api.NewREST(svc, log).Register(routes)
	protectedREST, err := protect(s.guard(routes))
	if err != nil {
		return nil, err
	}
	restMux.Handle(api.Prefix+"/", protectedREST)
	if s.oauth != nil {
		s.oauth.register(restMux)
	}
	s.rest = newHTTPServer(cfg.Addr, restMux)

	if cfg.MCPAddr != "" && mcpSrv != nil {
		mcpMux := http.NewServeMux()
		// mcp-go reads a POST body whole before validating it: the bound keeps
		// that read to what the REST API accepts.
		handler := mcpserver.NewStreamableHTTPServer(mcpSrv,
			mcpserver.WithEndpointPath(cfg.MCPPath),
			mcpserver.WithStateLess(true),
			mcpserver.WithAllowedHosts(cfg.Origins.AllowedHosts...))
		protectedMCP, err := protect(http.MaxBytesHandler(s.guard(handler), maxMCPBodyBytes))
		if err != nil {
			return nil, err
		}
		mcpMux.Handle(cfg.MCPPath, protectedMCP)
		if s.oauth != nil {
			s.oauth.register(mcpMux)
		}
		s.mcp = newHTTPServer(cfg.MCPAddr, mcpMux)
	}
	s.health.SetReady(true)
	return s, nil
}

func newHTTPServer(addr string, mux http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           otelhttp.NewHandler(mux, "connector-manager", otelhttp.WithFilter(traced)),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       120 * time.Second,
	}
}

// traced leaves the kubelet probes out of the traces.
func traced(r *http.Request) bool {
	return r.URL.Path != "/healthz" && r.URL.Path != "/readyz"
}

// guard requires an authenticated person when OAuth is on.
func (s *Server) guard(next http.Handler) http.Handler {
	if s.oauth == nil {
		return next
	}
	return s.oauth.protect(next)
}

// RESTHandler is the REST listener's handler.
func (s *Server) RESTHandler() http.Handler { return s.rest.Handler }

// MCPHandler is the MCP listener's handler, nil without one.
func (s *Server) MCPHandler() http.Handler {
	if s.mcp == nil {
		return nil
	}
	return s.mcp.Handler
}

// Run serves until ctx is done, then shuts down gracefully.
func (s *Server) Run(ctx context.Context) error {
	servingContext, cancelServing := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelServing()
	stop := context.AfterFunc(ctx, func() {
		s.health.SetReady(false)
		cancelServing()
	})
	defer stop()
	shutdownContext := s.shutdownContext
	if shutdownContext == nil {
		shutdownContext = func() context.Context { return context.WithoutCancel(ctx) }
	}
	var group errgroup.Group
	for _, srv := range []*http.Server{s.rest, s.mcp} {
		if srv == nil {
			continue
		}
		s.log.Info("listening", "addr", srv.Addr)
		group.Go(func() error {
			err := httpx.RunWithShutdownContext(servingContext, srv, 15*time.Second, shutdownContext)
			if err != nil {
				cancelServing()
				return errors.Join(err, srv.Close())
			}
			return nil
		})
	}
	err := group.Wait()
	s.health.SetReady(false)
	shutdownCtx, cancel := context.WithTimeout(shutdownContext(), 5*time.Second)
	defer cancel()
	if s.oauth != nil {
		s.oauth.shutdown(shutdownCtx)
	}
	if err != nil {
		return fmt.Errorf("http server: %w", err)
	}
	s.log.Info("server stopped")
	return nil
}
