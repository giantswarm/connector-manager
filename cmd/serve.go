package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	credentialclient "github.com/giantswarm/credential-api/client"
	"github.com/giantswarm/mcp-oauth/oauthconfig"
	"github.com/giantswarm/mcp-oauth/requeststate"
	"github.com/giantswarm/mcp-toolkit/telemetry/metrics"
	"github.com/giantswarm/mcp-toolkit/telemetry/tracing"
	"github.com/giantswarm/mcp-toolkit/toolpolicy"
	"github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/giantswarm/connector-manager/internal/api"
	"github.com/giantswarm/connector-manager/internal/gitops"
	"github.com/giantswarm/connector-manager/internal/kube"
	"github.com/giantswarm/connector-manager/internal/server"
	"github.com/giantswarm/connector-manager/internal/service"
)

type serveOptions struct {
	listen    string
	mcpListen string
	mcpPath   string

	namespace         string
	publicNamespace   string
	fluxNamespace     string
	namespaceSelector string
	kubeconfig        string
	kubeContext       string
	inCluster         bool

	oauthEnabled bool

	toolTimeout      time.Duration
	maxResponseBytes int
	shutdownTimeout  time.Duration

	githubAPIURL             string
	githubExchangeEndpoint   string
	githubExchangeClient     string
	githubExchangeClientFile string
	githubExchangeSecretFile string
	githubExchangeAudience   string
	githubExchangeCAFile     string

	credentialAPIURL       string
	credentialAPITokenFile string
	musterURL              string
	musterCallbackPath     string
}

func newServeCmd() *cobra.Command {
	o := &serveOptions{}
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the REST and MCP servers",
		Long: `Run the connector-manager server. Every flag can also be set through the
environment variable named next to it; flags win over the environment.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runServe(cmd.Context(), o)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.listen, "listen", envOr("CONNECTOR_MANAGER_LISTEN", ":8080"), "Address of the REST API and the health endpoints (CONNECTOR_MANAGER_LISTEN)")
	f.StringVar(&o.mcpListen, "mcp-listen", envOr("CONNECTOR_MANAGER_MCP_LISTEN", ":8081"), "Address of the MCP endpoint, a listener of its own so the network policy admits muster alone to it; empty serves no MCP (CONNECTOR_MANAGER_MCP_LISTEN)")
	f.StringVar(&o.mcpPath, "mcp-path", envOr("CONNECTOR_MANAGER_MCP_PATH", "/mcp"), "MCP endpoint path (CONNECTOR_MANAGER_MCP_PATH)")
	f.StringVar(&o.namespace, "namespace", envOr("CONNECTOR_MANAGER_NAMESPACE", envOr("POD_NAMESPACE", "")), "muster's namespace, a place of the platform's Public connectors (CONNECTOR_MANAGER_NAMESPACE, POD_NAMESPACE)")
	f.StringVar(&o.publicNamespace, "public-namespace", envOr("CONNECTOR_MANAGER_PUBLIC_NAMESPACE", ""), "The Platform public namespace, where new Public connectors go once the installation's Change-over is on; one that forwards the person's identity still goes to muster's namespace. Empty: new Public connectors go to muster's namespace (CONNECTOR_MANAGER_PUBLIC_NAMESPACE)")
	f.StringVar(&o.fluxNamespace, "flux-namespace", envOr("CONNECTOR_MANAGER_FLUX_NAMESPACE", ""), "The namespace whose Flux Kustomizations commit mode follows into a namespace that Flux did not create, by spec.targetNamespace: agent-platform-operator's Kustomizations of the organization namespaces. Only Kustomizations there are read, with list on them there. Empty: such a namespace has no commit target (CONNECTOR_MANAGER_FLUX_NAMESPACE)")
	f.StringVar(&o.namespaceSelector, "namespace-selector", envOr("CONNECTOR_MANAGER_NAMESPACE_SELECTOR", ""), "muster's mcpServerNamespaceSelector as JSON (matchLabels, matchExpressions): the organizations' namespaces whose connectors muster serves. Empty or null: none; {}: every namespace (CONNECTOR_MANAGER_NAMESPACE_SELECTOR)")
	f.StringVar(&o.kubeconfig, "kubeconfig", envOr("KUBECONFIG", ""), "Kubeconfig path; empty uses the default loading rules or in-cluster auth (KUBECONFIG)")
	f.StringVar(&o.kubeContext, "kube-context", envOr("KUBE_CONTEXT", ""), "Kubeconfig context override (KUBE_CONTEXT)")
	f.BoolVar(&o.inCluster, "in-cluster", envBool("KUBERNETES_IN_CLUSTER", false), "Force in-cluster Kubernetes auth (KUBERNETES_IN_CLUSTER)")
	f.BoolVar(&o.oauthEnabled, "enable-oauth", envBool("CONNECTOR_MANAGER_OAUTH_ENABLED", false), "Require an OAuth 2.1 bearer token on both listeners (mcp-oauth, configured by the OAUTH_* variables) and act as the person at the Kubernetes API with their ID token. Off, every call acts with the kubeconfig's identity: for local development only (CONNECTOR_MANAGER_OAUTH_ENABLED)")
	f.DurationVar(&o.toolTimeout, "tool-timeout", envDuration("CONNECTOR_MANAGER_TOOL_TIMEOUT", 30*time.Second), "MCP tool deadline; nonpositive disables (CONNECTOR_MANAGER_TOOL_TIMEOUT)")
	f.IntVar(&o.maxResponseBytes, "max-response-bytes", envInt("CONNECTOR_MANAGER_MAX_RESPONSE_BYTES", 128*1024), "Maximum complete JSON MCP tool result; nonpositive disables (CONNECTOR_MANAGER_MAX_RESPONSE_BYTES)")
	f.DurationVar(&o.shutdownTimeout, "shutdown-timeout", envDuration("CONNECTOR_MANAGER_SHUTDOWN_TIMEOUT", defaultShutdownTimeout), "Total shutdown budget, including five seconds reserved for telemetry; must exceed 5s (CONNECTOR_MANAGER_SHUTDOWN_TIMEOUT)")
	f.StringVar(&o.githubExchangeEndpoint, "github-token-exchange-endpoint", envOr("CONNECTOR_MANAGER_GITHUB_TOKEN_EXCHANGE_ENDPOINT", ""), "RFC 8693 endpoint (muster's broker) that releases the person's GitHub App user access token for commit mode; empty: commit mode is off (CONNECTOR_MANAGER_GITHUB_TOKEN_EXCHANGE_ENDPOINT)")
	f.StringVar(&o.githubExchangeClient, "github-token-exchange-client-id", envOr("CONNECTOR_MANAGER_GITHUB_TOKEN_EXCHANGE_CLIENT_ID", ""), "Confidential token exchange client ID; wins over --github-token-exchange-client-id-file (CONNECTOR_MANAGER_GITHUB_TOKEN_EXCHANGE_CLIENT_ID)")
	f.StringVar(&o.githubExchangeClientFile, "github-token-exchange-client-id-file", envOr("CONNECTOR_MANAGER_GITHUB_TOKEN_EXCHANGE_CLIENT_ID_FILE", ""), "Mounted confidential client ID file (CONNECTOR_MANAGER_GITHUB_TOKEN_EXCHANGE_CLIENT_ID_FILE)")
	f.StringVar(&o.githubExchangeSecretFile, "github-token-exchange-client-secret-file", envOr("CONNECTOR_MANAGER_GITHUB_TOKEN_EXCHANGE_CLIENT_SECRET_FILE", ""), "Mounted confidential client secret file (CONNECTOR_MANAGER_GITHUB_TOKEN_EXCHANGE_CLIENT_SECRET_FILE)")
	f.StringVar(&o.githubExchangeAudience, "github-token-exchange-audience", envOr("CONNECTOR_MANAGER_GITHUB_TOKEN_EXCHANGE_AUDIENCE", ""), "RFC 8693 audience: the provider App (muster's aggregator.providerApps name) whose grant the broker releases (CONNECTOR_MANAGER_GITHUB_TOKEN_EXCHANGE_AUDIENCE)")
	f.StringVar(&o.githubExchangeCAFile, "github-token-exchange-ca-file", envOr("CONNECTOR_MANAGER_GITHUB_TOKEN_EXCHANGE_CA_FILE", ""), "Additional CA bundle for the token exchange (CONNECTOR_MANAGER_GITHUB_TOKEN_EXCHANGE_CA_FILE)")
	f.StringVar(&o.credentialAPIURL, "credential-api-url", envOr("CONNECTOR_MANAGER_CREDENTIAL_API_URL", ""), "Base URL of credential-api's manager API, normally its in-cluster Service, where a person enters a connector's key; empty: a connector names an existing Secret only. Needs --credential-api-token-file and --enable-oauth (CONNECTOR_MANAGER_CREDENTIAL_API_URL)")
	f.StringVar(&o.credentialAPITokenFile, "credential-api-token-file", envOr("CONNECTOR_MANAGER_CREDENTIAL_API_TOKEN_FILE", ""), "Projected ServiceAccount token for credential-api's audience, read on every call (CONNECTOR_MANAGER_CREDENTIAL_API_TOKEN_FILE)")
	f.StringVar(&o.musterURL, "muster-url", envOr("CONNECTOR_MANAGER_MUSTER_URL", ""), "muster's public URL (oauth.mcpClient.publicUrl), which starts the redirect URI an OAuth client registers; empty: answers name none (CONNECTOR_MANAGER_MUSTER_URL)")
	f.StringVar(&o.musterCallbackPath, "muster-oauth-callback-path", envOr("CONNECTOR_MANAGER_MUSTER_OAUTH_CALLBACK_PATH", service.DefaultOAuthCallbackPath), "muster's oauth.mcpClient.callbackPath: the callback of the connectors of muster's namespace; another namespace's is /oauth/ns/<namespace>/callback (CONNECTOR_MANAGER_MUSTER_OAUTH_CALLBACK_PATH)")
	f.StringVar(&o.githubAPIURL, "github-api-url", envOr("CONNECTOR_MANAGER_GITHUB_API_URL", server.DefaultGitHubAPIURL), "GitHub REST API base URL (CONNECTOR_MANAGER_GITHUB_API_URL)")
	return cmd
}

func runServe(ctx context.Context, o *serveOptions) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	budget, ok := ctx.Value(shutdownBudgetKey{}).(*shutdownBudget)
	if !ok {
		return errors.New("serve requires the root command's shutdown budget")
	}
	stopBudget := context.AfterFunc(ctx, budget.Start)
	defer stopBudget()
	log := slog.Default()
	shutdownTracing, err := tracing.Init(ctx, tracing.WithServiceName("connector-manager"), tracing.WithServiceVersion(build.Version))
	if err != nil {
		return fmt.Errorf("tracing: %w", err)
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(budget.Context(), 5*time.Second)
		defer cancel()
		if err := shutdownTracing(flushCtx); err != nil {
			log.Warn("flushing traces", "error", err)
		}
	}()
	shutdownMetrics, err := metrics.Init(ctx, metrics.WithServiceName("connector-manager"), metrics.WithServiceVersion(build.Version))
	if err != nil {
		return fmt.Errorf("metrics: %w", err)
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(budget.Context(), 5*time.Second)
		defer cancel()
		if err := shutdownMetrics(flushCtx); err != nil {
			log.Warn("flushing metrics", "error", err)
		}
	}()

	if strings.TrimSpace(o.namespace) == "" {
		return errors.New("--namespace (POD_NAMESPACE) is empty: it names muster's namespace, where a call that names none acts")
	}
	selector, err := parseNamespaceSelector(o.namespaceSelector)
	if err != nil {
		return err
	}
	var oauthSettings oauthconfig.Settings
	if o.oauthEnabled {
		if oauthSettings, err = loadOAuthSettings(); err != nil {
			return fmt.Errorf("oauth: %w", err)
		}
	} else {
		log.Warn("OAuth is off: every call acts with the kubeconfig's identity, which only a local development setup may do")
	}
	if err := validateGitHubExchange(o); err != nil {
		return err
	}
	if err := validateCredentialAPI(o); err != nil {
		return err
	}

	clients, err := kube.New(kube.Config{Kubeconfig: o.kubeconfig, Context: o.kubeContext, InCluster: o.inCluster, AsCaller: o.oauthEnabled})
	if err != nil {
		return fmt.Errorf("kubernetes: %w", err)
	}
	svc := service.New(clients, service.Config{MusterNamespace: o.namespace, PublicNamespace: o.publicNamespace, NamespaceSelector: selector}, log)
	if o.githubExchangeEndpoint != "" {
		apiURL := o.githubAPIURL
		user, err := server.NewGitHubExchange(o.gitHubExchangeConfig(), log)
		if err != nil {
			return err
		}
		svc.WithCommitter(gitops.NewCommitter(func(token string) (gitops.Remote, error) {
			return gitops.NewGitHub(token, apiURL)
		}, o.githubExchangeAudience, user, clients.Own().Dynamic, o.fluxNamespace))
	}

	if o.credentialAPIURL != "" {
		credentialAPI, err := credentialclient.New(o.credentialAPIURL, credentialclient.TokenFile(o.credentialAPITokenFile), nil)
		if err != nil {
			return fmt.Errorf("--credential-api-url: %w", err)
		}
		svc.WithCredentials(service.CredentialConfig{API: credentialAPI, MusterURL: o.musterURL, CallbackPath: o.musterCallbackPath})
	} else {
		svc.WithCredentials(service.CredentialConfig{MusterURL: o.musterURL, CallbackPath: o.musterCallbackPath})
	}

	toolTimeout := o.toolTimeout
	if toolTimeout == 0 {
		toolTimeout = -1
	}
	mcpOptions := []api.Option{api.WithToolPolicy(toolpolicy.Options{Timeout: toolTimeout, MaxResultBytes: o.maxResponseBytes, Logger: log, User: validatedUser})}
	if o.credentialAPIURL != "" {
		elicitor, err := newElicitor(log)
		if err != nil {
			return err
		}
		mcpOptions = append(mcpOptions, api.WithElicitor(elicitor))
	}
	mcpSrv := api.NewMCPServer(svc, build, mcpOptions...)
	cfg := server.Config{Addr: o.listen, MCPAddr: o.mcpListen, MCPPath: o.mcpPath, ShutdownContext: budget.WorkContext}
	if o.oauthEnabled {
		cfg.OAuth = &server.OAuthConfig{Settings: oauthSettings}
	}
	srv, err := server.New(cfg, svc, mcpSrv, log)
	if err != nil {
		return err
	}
	log.Info("connector-manager starting", "version", build.Version, "commit", build.Commit, "listen", o.listen, "mcpListen", o.mcpListen,
		"namespace", o.namespace, "publicNamespace", o.publicNamespace, "fluxNamespace", o.fluxNamespace, "namespaceSelector", o.namespaceSelector, "oauth", o.oauthEnabled, "commitMode", svc.CommitEnabled(), "credentialAPI", o.credentialAPIURL != "")
	return srv.Run(ctx)
}

// parseNamespaceSelector reads muster's mcpServerNamespaceSelector: empty or
// null selects no other namespace.
func parseNamespaceSelector(raw string) (labels.Selector, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil, nil
	}
	var ls metav1.LabelSelector
	if err := json.Unmarshal([]byte(raw), &ls); err != nil {
		return nil, fmt.Errorf("--namespace-selector: %w", err)
	}
	selector, err := metav1.LabelSelectorAsSelector(&ls)
	if err != nil {
		return nil, fmt.Errorf("--namespace-selector: %w", err)
	}
	return selector, nil
}

// loadOAuthSettings reads mcp-oauth's settings from the OAUTH_* variables.
func loadOAuthSettings() (oauthconfig.Settings, error) {
	settings, err := oauthconfig.SettingsFromEnv()
	if err != nil {
		return oauthconfig.Settings{}, err
	}
	// GitHub issues no ID token, and every call acts as the person with one.
	if settings.GitHub != nil {
		return oauthconfig.Settings{}, errors.New("OAUTH_PROVIDER=github is not supported: use dex or google, which issue OpenID Connect ID tokens")
	}
	return settings, nil
}

// deprecatedRequestStateKeys name mcp-oauth's deprecated requestState key:
// set, it seals in place of the key derived from OAUTH_ENCRYPTION_KEY.
var deprecatedRequestStateKeys = []string{"OAUTH_REQUEST_STATE_KEY", "OAUTH_REQUEST_STATE_KEY_FILE"}

// newElicitor asks callers to open credential-api's page, sealing the
// requestState of a 2026-07-28 retry only with the key mcp-oauth derives from
// this server's own OAUTH_ENCRYPTION_KEY (or OAUTH_ENCRYPTION_KEY_FILE), so a
// new key invalidates the state in flight.
func newElicitor(log *slog.Logger) (*api.Elicitor, error) {
	encryptor, err := oauthconfig.NewEncryptorFromEnv()
	if err != nil {
		return nil, fmt.Errorf("OAUTH_ENCRYPTION_KEY: %w", err)
	}
	if encryptor == nil {
		return nil, errors.New("--credential-api-url requires OAUTH_ENCRYPTION_KEY or OAUTH_ENCRYPTION_KEY_FILE: the key that seals the requestState of the credential page's URL elicitation")
	}
	for _, name := range deprecatedRequestStateKeys {
		if os.Getenv(name) != "" {
			return nil, fmt.Errorf("--credential-api-url refuses %s, mcp-oauth's deprecated requestState key: unset it, the credential page's requestState is sealed with the key derived from OAUTH_ENCRYPTION_KEY", name)
		}
	}
	sealer, err := oauthconfig.NewRequestStateSealerFromEnv()
	if err != nil {
		return nil, fmt.Errorf("requestState key: %w", err)
	}
	if sealer == nil {
		return nil, errors.New("OAUTH_ENCRYPTION_KEY gives no requestState key")
	}
	return mcpgo.New(sealer, mcpgo.WithExpired(func(err error) bool { return errors.Is(err, requeststate.ErrExpired) }), mcpgo.WithLogger(log))
}

func (o *serveOptions) gitHubExchangeConfig() server.GitHubExchangeConfig {
	return server.GitHubExchangeConfig{TokenEndpoint: o.githubExchangeEndpoint, ClientID: o.githubExchangeClient, ClientIDFile: o.githubExchangeClientFile, ClientSecretFile: o.githubExchangeSecretFile, Audience: o.githubExchangeAudience, CAFile: o.githubExchangeCAFile, APIURL: o.githubAPIURL}
}

// validateGitHubExchange checks the token exchange options: the subject
// token is the person's ID token, so they need OAuth.
func validateGitHubExchange(o *serveOptions) error {
	if o.githubExchangeEndpoint == "" {
		if o.githubExchangeClient != "" || o.githubExchangeClientFile != "" || o.githubExchangeSecretFile != "" || o.githubExchangeAudience != "" || o.githubExchangeCAFile != "" {
			return errors.New("GitHub token exchange options require --github-token-exchange-endpoint")
		}
		return nil
	}
	if !o.oauthEnabled {
		return errors.New("GitHub token exchange requires --enable-oauth: its subject token is the person's ID token")
	}
	return o.gitHubExchangeConfig().Validate()
}

// validateCredentialAPI checks the credential-api options: the person who
// enters a value is the caller, so they need OAuth.
func validateCredentialAPI(o *serveOptions) error {
	if o.credentialAPIURL == "" {
		if o.credentialAPITokenFile != "" {
			return errors.New("--credential-api-token-file requires --credential-api-url")
		}
		return nil
	}
	if o.credentialAPITokenFile == "" {
		return errors.New("--credential-api-url requires --credential-api-token-file, the projected ServiceAccount token for credential-api's audience")
	}
	if !o.oauthEnabled {
		return errors.New("--credential-api-url requires --enable-oauth: the person who enters a credential is the caller")
	}
	return nil
}

func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}

func envDuration(key string, def time.Duration) time.Duration {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def
	}
	return d
}

func envInt(key string, def int) int {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}
