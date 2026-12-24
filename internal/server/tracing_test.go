package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/giantswarm/connector-manager/internal/api"
	"github.com/giantswarm/connector-manager/internal/buildinfo"
	"github.com/giantswarm/connector-manager/internal/service"
)

func TestSignInCallbackSpanHidesTheCodeAndState(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	svc := service.New(nil, service.Config{MusterNamespace: "agent-platform"}, nil)
	srv, err := New(Config{Addr: "127.0.0.1:0", MCPAddr: "127.0.0.1:0", MCPPath: "/mcp"}, svc, api.NewMCPServer(svc, buildinfo.Info{Version: "test"}), slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)

	for name, listener := range map[string]http.Handler{"REST": srv.RESTHandler(), "MCP": srv.MCPHandler()} {
		t.Run(name, func(t *testing.T) {
			exporter.Reset()
			req := httptest.NewRequest(http.MethodGet, "/oauth/callback?code=one-time-code&state=sealed-state&iss=dex", nil)
			listener.ServeHTTP(httptest.NewRecorder(), req)

			spans := exporter.GetSpans()
			require.Len(t, spans, 1)
			require.Contains(t, spans[0].Attributes, attribute.String("url.query", "code=REDACTED&state=REDACTED&iss=dex"))
		})
	}
}
