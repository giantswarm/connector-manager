// Package chart_test renders the connector-manager Helm chart with
// `helm template` and checks the objects it renders.
package chart_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"
)

const (
	chartDir  = "../../helm/connector-manager"
	ciValues  = chartDir + "/ci/ci-values.yaml"
	namespace = "agent-platform"
	issuer    = "https://dex.example.test"
)

// object is one rendered manifest: its kind and name, and its raw YAML.
type object struct {
	Kind     string
	Name     string
	Manifest []byte
}

type rendered []object

// one returns the single object of the kind, failing the test otherwise.
func (r rendered) one(t *testing.T, kind string, into any) {
	t.Helper()
	var found []object
	for _, o := range r {
		if o.Kind == kind {
			found = append(found, o)
		}
	}
	if len(found) != 1 {
		t.Fatalf("rendered %d objects of kind %s, want 1", len(found), kind)
	}
	if err := yaml.Unmarshal(found[0].Manifest, into); err != nil {
		t.Fatalf("decode %s: %v", kind, err)
	}
}

func (r rendered) count(kind string) int {
	n := 0
	for _, o := range r {
		if o.Kind == kind {
			n++
		}
	}
	return n
}

var (
	dependencies        sync.Once
	dependenciesFailure string
)

// ensureDependencies fetches the chart's dependencies at the versions of
// Chart.lock unless charts/ already holds them.
func ensureDependencies(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is not on PATH")
	}
	dependencies.Do(func() { dependenciesFailure = buildDependencies() })
	if dependenciesFailure != "" {
		t.Fatal(dependenciesFailure)
	}
}

// buildDependencies runs `helm dependency build` when charts/ lacks a
// dependency of Chart.lock, and returns the failure. The dependencies are OCI
// charts, which need no repository index: the build runs with an empty
// repository configuration, so the machine's repositories play no part.
func buildDependencies() string {
	var lock struct {
		Dependencies []struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"dependencies"`
	}
	data, err := os.ReadFile(filepath.Join(chartDir, "Chart.lock"))
	if err != nil {
		return err.Error()
	}
	if err := yaml.Unmarshal(data, &lock); err != nil {
		return err.Error()
	}
	for _, d := range lock.Dependencies {
		if _, err := os.Stat(filepath.Join(chartDir, "charts", d.Name+"-"+d.Version+".tgz")); err == nil {
			continue
		}
		dir, err := os.MkdirTemp("", "helm-repositories-")
		if err != nil {
			return err.Error()
		}
		defer func() { _ = os.RemoveAll(dir) }()
		cmd := exec.Command("helm", "dependency", "build", "--skip-refresh", chartDir) // #nosec G204 -- fixed binary and the chart's own directory
		cmd.Env = append(os.Environ(),
			"HELM_REPOSITORY_CONFIG="+filepath.Join(dir, "repositories.yaml"),
			"HELM_REPOSITORY_CACHE="+filepath.Join(dir, "cache"),
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "helm dependency build: " + err.Error() + ": " + string(out)
		}
		return ""
	}
	return ""
}

// render runs `helm template` for the release in namespace with the values
// files and the values given, in that order. It returns the objects, or the
// error message of a failed render.
func render(t *testing.T, release string, files []string, values ...map[string]any) (rendered, string) {
	t.Helper()
	ensureDependencies(t)
	args := []string{"template", release, chartDir, "--namespace", namespace}
	for _, f := range files {
		args = append(args, "-f", f)
	}
	for i, v := range values {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(t.TempDir(), "values-"+string(rune('a'+i))+".yaml")
		if err := os.WriteFile(f, data, 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-f", f)
	}
	cmd := exec.Command("helm", args...) // #nosec G204 -- fixed binary, arguments are the test's own values files
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, stderr.String()
	}
	var objects rendered
	for _, doc := range strings.Split(stdout.String(), "\n---") {
		var meta struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(doc), &meta); err != nil {
			t.Fatalf("decode rendered document: %v\n%s", err, doc)
		}
		if meta.Kind == "" {
			continue
		}
		objects = append(objects, object{Kind: meta.Kind, Name: meta.Metadata.Name, Manifest: []byte(doc)})
	}
	return objects, ""
}

// mustRender renders and fails the test on a failed render.
func mustRender(t *testing.T, release string, files []string, values ...map[string]any) rendered {
	t.Helper()
	objects, failure := render(t, release, files, values...)
	if failure != "" {
		t.Fatalf("helm template failed: %s", failure)
	}
	return objects
}

// agentPlatformValues are values in the shape agent-platform passes: muster
// in a namespace of its own, organizations on, commit mode, the gateway in
// front of the REST API and credential-api.
func agentPlatformValues() map[string]any {
	return map[string]any{
		"global": map[string]any{
			"domain": "example.test",
			"identity": map[string]any{
				"issuerUrl": issuer,
				"clientId":  "agent-platform",
				"kubernetes": map[string]any{
					"audiences": []any{"dex-k8s-authenticator"},
				},
			},
		},
		"oauth": map[string]any{
			"resourceServer": map[string]any{
				"authorizationServers": []any{issuer},
				"trustedIssuers": []any{map[string]any{
					"issuer":         issuer,
					"jwksURI":        issuer + "/keys",
					"openIDProvider": true,
					"audiences":      []any{"agent-platform", "dex-k8s-authenticator"},
				}},
			},
		},
		"namespaces": map[string]any{
			"default": "muster",
			"public":  "public-agents",
			"flux":    "agent-platform-organizations",
			"selector": map[string]any{
				"matchLabels": map[string]any{"agent-platform.giantswarm.io/organization": "true"},
			},
		},
		"muster": map[string]any{
			"url": "https://muster.example.test",
		},
		"github": map[string]any{
			"tokenExchange": map[string]any{ // #nosec G101 -- Secret names and a test URL, no credentials
				"tokenEndpoint":  "https://muster.example.test/oauth/token-exchange",
				"audience":       "github-app",
				"existingSecret": "connector-manager-github",
				"caSecretName":   "muster-ca",
			},
		},
		"credentials": map[string]any{
			"apiURL": "http://credential-api.agent-platform-credential-api.svc:8080",
		},
		"networkPolicy": map[string]any{
			"gatewayPeers": []any{map[string]any{
				"namespaceSelector": map[string]any{
					"matchLabels": map[string]any{"kubernetes.io/metadata.name": "envoy-gateway-system"},
				},
			}},
		},
	}
}

func TestChartDependsOnLibraryWithMCPListener(t *testing.T) {
	var chart struct {
		Dependencies []struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"dependencies"`
	}
	data, err := os.ReadFile(filepath.Join(chartDir, "Chart.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &chart); err != nil {
		t.Fatal(err)
	}
	var version string
	for _, d := range chart.Dependencies {
		if d.Name == "helm-mcp-lib" {
			version = d.Version
		}
	}
	// 0.12.2 is the first release with the MCP listener and the dict form
	// (giantswarm/helm-mcp-lib#60).
	if !atLeast(version, [3]int{0, 12, 2}) {
		t.Errorf("helm-mcp-lib dependency is %q, want 0.12.2 or later", version)
	}

	for template, library := range map[string]string{
		"service.yaml":       "helm-mcp-lib.service",
		"deployment.yaml":    "helm-mcp-lib.deployment",
		"mcpserver.yaml":     "helm-mcp-lib.musterMCPServer",
		"networkpolicy.yaml": "helm-mcp-lib.networkPolicy",
	} {
		data, err := os.ReadFile(filepath.Join(chartDir, "templates", template)) // #nosec G304 -- the chart's own templates
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), `include "`+library+`"`) {
			t.Errorf("templates/%s does not include %s", template, library)
		}
	}
}

func atLeast(version string, want [3]int) bool {
	parts := strings.SplitN(strings.TrimPrefix(version, "v"), ".", 3)
	if len(parts) != 3 {
		return false
	}
	for i, p := range parts {
		var n int
		for _, c := range p {
			if c < '0' || c > '9' {
				return false
			}
			n = n*10 + int(c-'0')
		}
		if n != want[i] {
			return n > want[i]
		}
	}
	return true
}

func TestDeploymentSelectorIsNameAndInstance(t *testing.T) {
	for _, release := range []string{"connector-manager", "platform"} {
		t.Run(release, func(t *testing.T) {
			var d appsv1.Deployment
			mustRender(t, release, []string{ciValues}).one(t, "Deployment", &d)
			want := map[string]string{
				"app.kubernetes.io/name":     "connector-manager",
				"app.kubernetes.io/instance": release,
			}
			if d.Spec.Selector == nil || !reflect.DeepEqual(d.Spec.Selector.MatchLabels, want) || len(d.Spec.Selector.MatchExpressions) != 0 {
				t.Errorf("selector = %+v, want matchLabels %v", d.Spec.Selector, want)
			}
		})
	}
}

func TestServiceAndContainerServeRESTAndMCP(t *testing.T) {
	objects := mustRender(t, "connector-manager", []string{ciValues})

	var svc corev1.Service
	objects.one(t, "Service", &svc)
	ports := map[string]corev1.ServicePort{}
	for _, p := range svc.Spec.Ports {
		ports[p.Name] = p
	}
	if ports["http"].Port != 8080 || ports["mcp"].Port != 8081 {
		t.Errorf("service ports = %+v, want http 8080 and mcp 8081", svc.Spec.Ports)
	}

	var d appsv1.Deployment
	objects.one(t, "Deployment", &d)
	c := d.Spec.Template.Spec.Containers[0]
	containerPorts := map[string]int32{}
	for _, p := range c.Ports {
		containerPorts[p.Name] = p.ContainerPort
	}
	for _, p := range svc.Spec.Ports {
		target := p.TargetPort
		served := (target.Type == intstr.String && containerPorts[target.StrVal] == p.Port) ||
			(target.Type == intstr.Int && slices.Contains(mapValues(containerPorts), target.IntVal))
		if !served {
			t.Errorf("service port %s targets %s, which the container does not serve (ports %v)", p.Name, target.String(), containerPorts)
		}
	}

	wantArgs := []string{
		"serve",
		"--listen=:8080",
		"--mcp-listen=:8081",
		"--mcp-path=/mcp",
		"--namespace=agent-platform",
		"--enable-oauth",
		"--credential-api-url=http://credential-api.agent-platform.svc:8080",
		"--credential-api-token-file=/var/run/secrets/connector-manager/credential-api/token",
		"--muster-url=https://muster.example.test",
		"--muster-oauth-callback-path=/oauth/proxy/callback",
	}
	if args := append(slices.Clone(c.Command), c.Args...); !slices.Equal(args, wantArgs) {
		t.Errorf("container arguments = %q, want %q", args, wantArgs)
	}
}

func TestDeploymentArgumentsForAgentPlatform(t *testing.T) {
	var d appsv1.Deployment
	mustRender(t, "connector-manager", nil, agentPlatformValues()).one(t, "Deployment", &d)
	c := d.Spec.Template.Spec.Containers[0]
	wantArgs := []string{
		"serve",
		"--listen=:8080",
		"--mcp-listen=:8081",
		"--mcp-path=/mcp",
		"--namespace=muster",
		"--public-namespace=public-agents",
		"--flux-namespace=agent-platform-organizations",
		`--namespace-selector={"matchLabels":{"agent-platform.giantswarm.io/organization":"true"}}`,
		"--enable-oauth",
		"--github-token-exchange-endpoint=https://muster.example.test/oauth/token-exchange",
		"--github-token-exchange-audience=github-app",
		"--github-token-exchange-client-id-file=/etc/connector-manager/github-token-exchange/client-id",
		"--github-token-exchange-client-secret-file=/etc/connector-manager/github-token-exchange/client-secret",
		"--github-token-exchange-ca-file=/etc/connector-manager/github-token-exchange-ca/ca.crt",
		"--github-api-url=https://api.github.com",
		"--credential-api-url=http://credential-api.agent-platform-credential-api.svc:8080",
		"--credential-api-token-file=/var/run/secrets/connector-manager/credential-api/token",
		"--muster-url=https://muster.example.test",
		"--muster-oauth-callback-path=/oauth/proxy/callback",
	}
	if args := append(slices.Clone(c.Command), c.Args...); !slices.Equal(args, wantArgs) {
		t.Errorf("container arguments = %q, want %q", args, wantArgs)
	}

	mounts := map[string]string{}
	for _, m := range c.VolumeMounts {
		mounts[m.Name] = m.MountPath
	}
	for name, path := range map[string]string{ // #nosec G101 -- mount paths, no credentials
		"github-token-exchange":    "/etc/connector-manager/github-token-exchange",
		"github-token-exchange-ca": "/etc/connector-manager/github-token-exchange-ca",
		"credential-api-token":     "/var/run/secrets/connector-manager/credential-api",
	} {
		if mounts[name] != path {
			t.Errorf("volume mount %s at %q, want %q", name, mounts[name], path)
		}
	}
	volumes := map[string]corev1.Volume{}
	for _, v := range d.Spec.Template.Spec.Volumes {
		volumes[v.Name] = v
	}
	if s := volumes["github-token-exchange"].Secret; s == nil || s.SecretName != "connector-manager-github" {
		t.Errorf("volume github-token-exchange = %+v, want Secret connector-manager-github", volumes["github-token-exchange"])
	}
	if s := volumes["github-token-exchange-ca"].Secret; s == nil || s.SecretName != "muster-ca" {
		t.Errorf("volume github-token-exchange-ca = %+v, want Secret muster-ca", volumes["github-token-exchange-ca"])
	}
	p := volumes["credential-api-token"].Projected
	if p == nil || len(p.Sources) != 1 || p.Sources[0].ServiceAccountToken == nil ||
		p.Sources[0].ServiceAccountToken.Audience != "credential-api" ||
		p.Sources[0].ServiceAccountToken.Path != "token" ||
		p.Sources[0].ServiceAccountToken.ExpirationSeconds == nil || *p.Sources[0].ServiceAccountToken.ExpirationSeconds != 3600 {
		t.Errorf("volume credential-api-token = %+v, want the projected credential-api token", volumes["credential-api-token"])
	}
	var podNamespace bool
	for _, e := range c.Env {
		if e.Name == "POD_NAMESPACE" && e.ValueFrom != nil && e.ValueFrom.FieldRef != nil && e.ValueFrom.FieldRef.FieldPath == "metadata.namespace" {
			podNamespace = true
		}
	}
	if !podNamespace {
		t.Errorf("container env has no POD_NAMESPACE from metadata.namespace: %+v", c.Env)
	}
}

func mapValues(m map[string]int32) []int32 {
	var v []int32
	for _, p := range m {
		v = append(v, p)
	}
	return v
}

type mcpServer struct {
	Metadata struct {
		Name        string            `json:"name"`
		Namespace   string            `json:"namespace"`
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		URL  string         `json:"url"`
		Auth map[string]any `json:"auth"`
	} `json:"spec"`
}

func TestMCPServerKeepsRegistration(t *testing.T) {
	labels := map[string]string{
		"app":                                     "connector-manager",
		"app.kubernetes.io/name":                  "connector-manager",
		"app.kubernetes.io/instance":              "connector-manager",
		"app.kubernetes.io/managed-by":            "Helm",
		"app.kubernetes.io/version":               "0.0.1",
		"application.giantswarm.io/team":          "bumblebee",
		"helm.sh/chart":                           "connector-manager-0.0.0-dev",
		"muster.giantswarm.io/type":               "connector-manager",
		"agent-platform.giantswarm.io/tool-group": "agent-platform",
	}
	for _, tc := range []struct {
		name          string
		files         []string
		values        []map[string]any
		wantNamespace string
		wantAuth      map[string]any
	}{
		{
			name:          "ci values",
			files:         []string{ciValues},
			wantNamespace: namespace,
			wantAuth: map[string]any{
				"type":              "oauth",
				"forwardToken":      true,
				"requiredAudiences": []any{"dex-k8s-authenticator"},
			},
		},
		{
			name:          "agent-platform values",
			values:        []map[string]any{agentPlatformValues()},
			wantNamespace: "muster",
			wantAuth: map[string]any{
				"type":              "oauth",
				"forwardToken":      true,
				"providerApps":      []any{"github-app"},
				"requiredAudiences": []any{"dex-k8s-authenticator"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m mcpServer
			mustRender(t, "connector-manager", tc.files, tc.values...).one(t, "MCPServer", &m)
			if m.Metadata.Name != "connector-manager" {
				t.Errorf("name = %q, want connector-manager", m.Metadata.Name)
			}
			if m.Metadata.Namespace != tc.wantNamespace {
				t.Errorf("namespace = %q, want %q", m.Metadata.Namespace, tc.wantNamespace)
			}
			if !reflect.DeepEqual(m.Metadata.Labels, labels) {
				t.Errorf("labels = %v, want %v", m.Metadata.Labels, labels)
			}
			if got := m.Metadata.Annotations["ui.giantswarm.io/display-name"]; got != "Connectors" {
				t.Errorf("display-name annotation = %q, want Connectors", got)
			}
			if want := "http://connector-manager.agent-platform.svc.cluster.local:8081/mcp"; m.Spec.URL != want {
				t.Errorf("url = %q, want %q", m.Spec.URL, want)
			}
			if !reflect.DeepEqual(m.Spec.Auth, tc.wantAuth) {
				t.Errorf("auth = %v, want %v", m.Spec.Auth, tc.wantAuth)
			}
		})
	}
}

// containerPorts maps the server container's port names to their numbers.
var containerPorts = map[string]int32{"http": 8080, "mcp": 8081, "metrics": 9464}

// portNumber resolves a NetworkPolicy port, by number or by the container
// port's name; 0 is every port.
func portNumber(p networkingv1.NetworkPolicyPort) int32 {
	switch {
	case p.Port == nil:
		return 0
	case p.Port.Type == intstr.String:
		return containerPorts[p.Port.StrVal]
	default:
		return p.Port.IntVal
	}
}

// ingressOn returns the ingress rules that admit the port.
func ingressOn(np networkingv1.NetworkPolicy, port int32) []networkingv1.NetworkPolicyIngressRule {
	var rules []networkingv1.NetworkPolicyIngressRule
	for _, r := range np.Spec.Ingress {
		if len(r.Ports) == 0 {
			rules = append(rules, r)
			continue
		}
		for _, p := range r.Ports {
			if n := portNumber(p); n == 0 || n == port {
				rules = append(rules, r)
				break
			}
		}
	}
	return rules
}

func egressTo(np networkingv1.NetworkPolicy, match func(networkingv1.NetworkPolicyEgressRule) bool) bool {
	return slices.ContainsFunc(np.Spec.Egress, match)
}

func selectorLabels(s *networkingv1.NetworkPolicyPeer) (pods, namespaces map[string]string) {
	if s.PodSelector != nil {
		pods = s.PodSelector.MatchLabels
	}
	if s.NamespaceSelector != nil {
		namespaces = s.NamespaceSelector.MatchLabels
	}
	return pods, namespaces
}

func TestNetworkPolicyAdmitsPeersOnTheirPortsAndKeepsEgress(t *testing.T) {
	muster := map[string]string{"app.kubernetes.io/name": "muster"}
	gatewayNamespace := map[string]string{"kubernetes.io/metadata.name": "envoy-gateway-system"}
	credentialAPI := func(r networkingv1.NetworkPolicyEgressRule) bool {
		if len(r.Ports) != 1 || r.Ports[0].Port == nil || r.Ports[0].Port.IntVal != 8080 || len(r.To) != 1 {
			return false
		}
		pods, namespaces := selectorLabels(&r.To[0])
		return reflect.DeepEqual(pods, map[string]string{"app.kubernetes.io/name": "credential-api"}) &&
			reflect.DeepEqual(namespaces, map[string]string{"kubernetes.io/metadata.name": "agent-platform-credential-api"})
	}
	https := func(r networkingv1.NetworkPolicyEgressRule) bool {
		var ports []int32
		for _, p := range r.Ports {
			if p.Port != nil {
				ports = append(ports, p.Port.IntVal)
			}
		}
		slices.Sort(ports)
		return len(r.To) == 1 && r.To[0].IPBlock != nil && r.To[0].IPBlock.CIDR == "0.0.0.0/0" && slices.Equal(ports, []int32{443, 6443})
	}

	for _, tc := range []struct {
		name               string
		values             map[string]any
		wantMusterNS       map[string]string
		wantGateway        bool
		wantCredentialAPI  bool
		wantHTTPS          bool
		credentialAPIValue string
	}{
		{
			name:              "agent-platform values: muster in its own namespace",
			values:            agentPlatformValues(),
			wantMusterNS:      map[string]string{"kubernetes.io/metadata.name": "muster"},
			wantGateway:       true,
			wantCredentialAPI: true,
			wantHTTPS:         true,
		},
		{
			name: "muster in the release namespace, no credential-api, no HTTPS",
			values: func() map[string]any {
				v := agentPlatformValues()
				delete(v["namespaces"].(map[string]any), "default")
				delete(v, "credentials")
				v["networkPolicy"].(map[string]any)["allowEgressHTTPS"] = false
				return v
			}(),
			wantGateway: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var np networkingv1.NetworkPolicy
			mustRender(t, "connector-manager", nil, tc.values).one(t, "NetworkPolicy", &np)

			mcp := ingressOn(np, 8081)
			if len(mcp) != 1 || len(mcp[0].From) != 1 {
				t.Fatalf("ingress rules on the MCP port = %+v, want one with muster's peer", mcp)
			}
			pods, namespaces := selectorLabels(&mcp[0].From[0])
			if !reflect.DeepEqual(pods, muster) || !reflect.DeepEqual(namespaces, tc.wantMusterNS) {
				t.Errorf("MCP port peer = pods %v in namespaces %v, want pods %v in namespaces %v", pods, namespaces, muster, tc.wantMusterNS)
			}
			for _, p := range mcp[0].Ports {
				if portNumber(p) != 8081 {
					t.Errorf("the muster rule also admits port %v", p.Port)
				}
			}

			rest := ingressOn(np, 8080)
			if len(rest) != 1 || len(rest[0].From) != 1 {
				t.Fatalf("ingress rules on the REST port = %+v, want one with the gateway's peer", rest)
			}
			if _, namespaces := selectorLabels(&rest[0].From[0]); !reflect.DeepEqual(namespaces, gatewayNamespace) {
				t.Errorf("REST port peer namespaces = %v, want %v", namespaces, gatewayNamespace)
			}
			for _, p := range rest[0].Ports {
				if portNumber(p) != 8080 {
					t.Errorf("the gateway rule also admits port %v", p.Port)
				}
			}

			if got := egressTo(np, credentialAPI); got != tc.wantCredentialAPI {
				t.Errorf("egress to credential-api = %v, want %v: %+v", got, tc.wantCredentialAPI, np.Spec.Egress)
			}
			if got := egressTo(np, https); got != tc.wantHTTPS {
				t.Errorf("egress to HTTPS = %v, want %v: %+v", got, tc.wantHTTPS, np.Spec.Egress)
			}
		})
	}
}

func TestNoCiliumNetworkPolicyByDefault(t *testing.T) {
	for name, objects := range map[string]rendered{
		"ci values":             mustRender(t, "connector-manager", []string{ciValues}),
		"agent-platform values": mustRender(t, "connector-manager", nil, agentPlatformValues()),
	} {
		if n := objects.count("CiliumNetworkPolicy"); n != 0 {
			t.Errorf("%s: rendered %d CiliumNetworkPolicy, want none", name, n)
		}
		if n := objects.count("NetworkPolicy"); n != 1 {
			t.Errorf("%s: rendered %d NetworkPolicy, want 1", name, n)
		}
	}
}

// The chart tests install the chart on a kind cluster with OAuth and the
// registration off.
func TestRendersWithChartTestValues(t *testing.T) {
	objects := mustRender(t, "connector-manager", []string{"../../tests/test-values.yaml"})
	if n := objects.count("MCPServer"); n != 0 {
		t.Errorf("rendered %d MCPServer with muster.mcpServer.enabled false, want none", n)
	}
	var d appsv1.Deployment
	objects.one(t, "Deployment", &d)
	c := d.Spec.Template.Spec.Containers[0]
	if slices.Contains(c.Args, "--enable-oauth") {
		t.Errorf("container arguments %q enable OAuth with oauth.enabled false", c.Args)
	}
	for _, e := range c.Env {
		if strings.HasPrefix(e.Name, "OAUTH_") {
			t.Errorf("container env has %s with oauth.enabled false", e.Name)
		}
	}
}

func TestTrustedIssuerIsRequired(t *testing.T) {
	t.Run("listed", func(t *testing.T) {
		var d appsv1.Deployment
		mustRender(t, "connector-manager", nil, agentPlatformValues()).one(t, "Deployment", &d)
		var trusted string
		for _, e := range d.Spec.Template.Spec.Containers[0].Env {
			if e.Name == "OAUTH_TRUSTED_ISSUERS" {
				trusted = e.Value
			}
		}
		var issuers []map[string]any
		if err := json.Unmarshal([]byte(trusted), &issuers); err != nil {
			t.Fatalf("OAUTH_TRUSTED_ISSUERS = %q: %v", trusted, err)
		}
		if len(issuers) != 1 || issuers[0]["issuer"] != issuer || issuers[0]["openIDProvider"] != true {
			t.Errorf("OAUTH_TRUSTED_ISSUERS = %s, want the OpenID Provider %s", trusted, issuer)
		}
	})

	t.Run("missing", func(t *testing.T) {
		values := agentPlatformValues()
		delete(values["oauth"].(map[string]any)["resourceServer"].(map[string]any), "trustedIssuers")
		_, failure := render(t, "connector-manager", nil, values)
		if failure == "" {
			t.Fatal("rendered without oauth.resourceServer.trustedIssuers, want a failed render")
		}
		if !strings.Contains(failure, "oauth.resourceServer.trustedIssuers") {
			t.Errorf("render failed with %q, want it to name oauth.resourceServer.trustedIssuers", failure)
		}
	})
}
