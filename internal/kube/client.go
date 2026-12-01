// Package kube builds connector-manager's two kinds of Kubernetes client: its
// own (the ServiceAccount in a pod, the kubeconfig's identity otherwise),
// which reads namespaces and Flux objects only, and the caller's, which
// presents the ID token the request carries. Every connector read and write
// goes through the caller's clients, so the caller's RBAC and admission decide.
package kube

import (
	"context"
	"fmt"
	"os"

	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/idtoken"
)

// Clients are a client set of one identity.
type Clients = toolkitk8s.Clients

// Factory hands out connector-manager's own clients and the caller's.
type Factory struct {
	own   *Clients
	users *toolkitk8s.UserClients
}

// Config selects how to reach the API server.
type Config struct {
	// Kubeconfig is an explicit kubeconfig path; empty uses the default
	// loading rules ($KUBECONFIG, ~/.kube/config).
	Kubeconfig string
	// Context overrides the kubeconfig's current context.
	Context string
	// InCluster forces in-cluster auth.
	InCluster bool
	// AsCaller presents the caller's ID token for every caller client and
	// refuses a call without one. Off, the caller's clients are the
	// manager's own: only for local development, where the kubeconfig's
	// identity is the developer.
	AsCaller bool
}

// New builds the clients.
func New(cfg Config) (*Factory, error) {
	restCfg, err := restConfig(cfg)
	if err != nil {
		return nil, err
	}
	restCfg.UserAgent = "connector-manager"
	if restCfg.QPS == 0 {
		restCfg.QPS = 50
	}
	if restCfg.Burst == 0 {
		restCfg.Burst = 100
	}
	own, err := clientsFor(restCfg)
	if err != nil {
		return nil, err
	}
	f := &Factory{own: own}
	if cfg.AsCaller {
		if f.users, err = toolkitk8s.NewUserClients(restCfg, nil); err != nil {
			return nil, err
		}
	}
	return f, nil
}

// Own are connector-manager's own clients.
func (f *Factory) Own() *Clients { return f.own }

// Caller are the clients of the request's caller: the caller's ID token,
// refused when the request carries none.
func (f *Factory) Caller(ctx context.Context) (*Clients, error) {
	if f.users == nil {
		return f.own, nil
	}
	token, ok := idtoken.FromContext(ctx)
	if !ok {
		return nil, fmt.Errorf("%w: the call carries no ID token to act as you at the Kubernetes API", apperr.ErrAuthRequired)
	}
	return f.users.ForToken(token)
}

func clientsFor(cfg *rest.Config) (*Clients, error) {
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("dynamic client: %w", err)
	}
	disc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("discovery client: %w", err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("clientset: %w", err)
	}
	return &Clients{Dynamic: dyn, Discovery: disc, Clientset: cs}, nil
}

func restConfig(cfg Config) (*rest.Config, error) {
	if cfg.InCluster {
		c, err := rest.InClusterConfig()
		if err != nil {
			return nil, fmt.Errorf("in-cluster config: %w", err)
		}
		return c, nil
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if cfg.Kubeconfig != "" {
		rules.ExplicitPath = cfg.Kubeconfig
	}
	overrides := &clientcmd.ConfigOverrides{}
	if cfg.Context != "" {
		overrides.CurrentContext = cfg.Context
	}
	c, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides).ClientConfig()
	if err == nil {
		return c, nil
	}
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		if ic, icErr := rest.InClusterConfig(); icErr == nil {
			return ic, nil
		}
	}
	return nil, fmt.Errorf("kubeconfig: %w", err)
}
