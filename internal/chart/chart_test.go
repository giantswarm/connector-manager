// Package chart_test renders the connector-manager Helm chart with
// `helm template` and checks the objects it renders.
package chart_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/giantswarm/mcp-oauth/oauthconfig"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"
)

const (
	chartDir  = "../../helm/connector-manager"
	ciValues  = chartDir + "/ci/ci-values.yaml"
	namespace = "agent-platform"
	issuer    = "https://dex.example.test"
	// trustedIssuer is the agent-platform values' trusted issuer, apart from
	// global.identity.issuerUrl.
	trustedIssuer = "https://oidc.example.test"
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
	return renderChart(t, chartDir, release, files, values...)
}

// renderChart is render for the chart in dir.
func renderChart(t *testing.T, dir, release string, files []string, values ...map[string]any) (rendered, string) {
	t.Helper()
	args := []string{"template", release, dir, "--namespace", namespace}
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

// mustRenderChart is mustRender for the chart in dir.
func mustRenderChart(t *testing.T, dir, release string, files []string, values ...map[string]any) rendered {
	t.Helper()
	objects, failure := renderChart(t, dir, release, files, values...)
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
		// The trusted issuer differs from global.identity.issuerUrl, so only
		// the listed one can reach the pod.
		"oauth": map[string]any{
			"resourceServer": map[string]any{
				"authorizationServers": []any{trustedIssuer},
				"trustedIssuers": []any{map[string]any{
					"issuer":             trustedIssuer,
					"jwksURI":            trustedIssuer + "/keys",
					"openIDProvider":     true,
					"acceptedTypHeaders": []any{"", "JWT"},
					"audiences":          []any{"agent-platform", "kubernetes"},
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
			// Distinct from global.identity.kubernetes.audiences.
			"mcpServer": map[string]any{
				"auth": map[string]any{"requiredAudiences": []any{"kubernetes"}},
			},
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
	// (giantswarm/helm-mcp-lib#60); the chart is on a later one.
	if !atLeast(version, [3]int{0, 12, 2}) {
		t.Errorf("helm-mcp-lib dependency is %q, want 0.12.2 or later", version)
	}

	// Each object must come out of its library template: a copy of the chart
	// whose library marks what those templates render.
	marked := markedChart(t, "helm-mcp-lib.service", "helm-mcp-lib.deployment", "helm-mcp-lib.musterMCPServer", "helm-mcp-lib.networkPolicy")
	objects := mustRenderChart(t, marked, "connector-manager", []string{ciValues})
	for kind, library := range map[string]string{
		"Service":       "helm-mcp-lib.service",
		"Deployment":    "helm-mcp-lib.deployment",
		"MCPServer":     "helm-mcp-lib.musterMCPServer",
		"NetworkPolicy": "helm-mcp-lib.networkPolicy",
	} {
		var o struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		objects.one(t, kind, &o)
		if got := o.Metadata.Annotations[markerAnnotation]; got != library {
			t.Errorf("%s rendered by %q, want %s", kind, got, library)
		}
	}
}

const markerAnnotation = "test.giantswarm.io/rendered-by"

// markedChart copies the chart, with the helm-mcp-lib of Chart.lock unpacked
// below charts/, and wraps each named library template so that what it
// renders carries the markerAnnotation with the template's name.
func markedChart(t *testing.T, templates ...string) string {
	t.Helper()
	ensureDependencies(t)
	dir := filepath.Join(t.TempDir(), "connector-manager")
	err := filepath.WalkDir(chartDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(chartDir, path)
		if err != nil {
			return err
		}
		if rel == "charts" {
			return filepath.SkipDir
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dir, rel), 0o750)
		}
		data, err := os.ReadFile(path) // #nosec G304 G122 -- the chart's own files in the repository
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, rel), data, 0o600) // #nosec G703 -- a path below the test's temporary directory
	})
	if err != nil {
		t.Fatal(err)
	}

	archives, err := filepath.Glob(filepath.Join(chartDir, "charts", "helm-mcp-lib-*.tgz"))
	if err != nil || len(archives) != 1 {
		t.Fatalf("helm-mcp-lib archives in charts/: %v %v", archives, err)
	}
	unpack(t, archives[0], filepath.Join(dir, "charts"))

	library := filepath.Join(dir, "charts", "helm-mcp-lib", "templates")
	files, err := filepath.Glob(filepath.Join(library, "*.tpl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range templates {
		define := `{{- define "` + name + `" -}}`
		var found bool
		for _, f := range files {
			data, err := os.ReadFile(f) // #nosec G304 -- the unpacked library
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), define) {
				continue
			}
			found = true
			wrapped := strings.Replace(string(data), define, `{{- define "`+name+`.unmarked" -}}`, 1) + `
{{- define "` + name + `" -}}
{{- $out := include "` + name + `.unmarked" . | fromYaml -}}
{{- if $out -}}
{{- $_ := set $out.metadata "annotations" (merge (dict "` + markerAnnotation + `" "` + name + `") ($out.metadata.annotations | default dict)) -}}
{{- toYaml $out -}}
{{- end -}}
{{- end -}}
`
			if err := os.WriteFile(f, []byte(wrapped), 0o600); err != nil { // #nosec G703 -- a library file below the test's temporary directory
				t.Fatal(err)
			}
		}
		if !found {
			t.Fatalf("the library defines no %s", name)
		}
	}
	return dir
}

// unpack extracts a chart archive into dir.
func unpack(t *testing.T, archive, dir string) {
	t.Helper()
	f, err := os.Open(archive) // #nosec G304 -- the chart's dependency archive
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	r := tar.NewReader(gz)
	for {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		name := filepath.Clean(h.Name)
		if !filepath.IsLocal(name) {
			t.Fatalf("archive entry %q leaves the directory", h.Name)
		}
		target := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(io.LimitReader(r, 10<<20))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, data, 0o600); err != nil {
			t.Fatal(err)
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

	var d appsv1.Deployment
	objects.one(t, "Deployment", &d)
	c := d.Spec.Template.Spec.Containers[0]

	// Each Service port reaches the container port of its own listener, over
	// TCP: http the REST API (--listen), mcp the MCP endpoint (--mcp-listen).
	for name, want := range map[string]int32{"http": 8080, "mcp": 8081} {
		p, ok := ports[name]
		if !ok {
			t.Errorf("service has no port %s: %+v", name, svc.Spec.Ports)
			continue
		}
		if p.Port != want || protocol(p.Protocol) != corev1.ProtocolTCP {
			t.Errorf("service port %s = %d/%s, want %d/TCP", name, p.Port, p.Protocol, want)
		}
		var target *corev1.ContainerPort
		for i, cp := range c.Ports {
			if (p.TargetPort.Type == intstr.String && cp.Name == p.TargetPort.StrVal) ||
				(p.TargetPort.Type == intstr.Int && cp.ContainerPort == p.TargetPort.IntVal) {
				target = &c.Ports[i]
			}
		}
		if target == nil || target.ContainerPort != want || protocol(target.Protocol) != corev1.ProtocolTCP {
			t.Errorf("service port %s targets %s, container port %+v, want the container's %d/TCP", name, p.TargetPort.String(), target, want)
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
	// The image's entrypoint (/connector-manager) runs the arguments.
	if len(c.Command) != 0 {
		t.Errorf("container command = %q, want the image's entrypoint", c.Command)
	}
	if !slices.Equal(c.Args, wantArgs) {
		t.Errorf("container arguments = %q, want %q", c.Args, wantArgs)
	}

	// The Service sends to these pods.
	pod := d.Spec.Template.Labels
	if len(svc.Spec.Selector) == 0 {
		t.Error("service has no selector")
	}
	for k, v := range svc.Spec.Selector {
		if pod[k] != v {
			t.Errorf("service selector %s=%s does not select the pods (labels %v)", k, v, pod)
		}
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
	if len(c.Command) != 0 {
		t.Errorf("container command = %q, want the image's entrypoint", c.Command)
	}
	if !slices.Equal(c.Args, wantArgs) {
		t.Errorf("container arguments = %q, want %q", c.Args, wantArgs)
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

// protocol is the protocol of a port, TCP when unset.
func protocol(p corev1.Protocol) corev1.Protocol {
	if p == "" {
		return corev1.ProtocolTCP
	}
	return p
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
			// muster.mcpServer.auth.requiredAudiences over the global
			// fallback.
			wantAuth: map[string]any{
				"type":              "oauth",
				"forwardToken":      true,
				"providerApps":      []any{"github-app"},
				"requiredAudiences": []any{"kubernetes"},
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
			n, end := portNumber(p), portNumber(p)
			if p.EndPort != nil {
				end = *p.EndPort
			}
			if n == 0 || (n <= port && port <= end) {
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
	muster := map[string]string{"app.kubernetes.io/name": "muster", "app.kubernetes.io/instance": "platform-muster"}
	gatewayNamespace := map[string]string{"kubernetes.io/metadata.name": "envoy-gateway-system"}
	tcp := func(ports []networkingv1.NetworkPolicyPort) bool {
		for _, p := range ports {
			if p.Protocol == nil || *p.Protocol != corev1.ProtocolTCP {
				return false
			}
		}
		return true
	}
	credentialAPI := func(r networkingv1.NetworkPolicyEgressRule) bool {
		if len(r.Ports) != 1 || r.Ports[0].Port == nil || r.Ports[0].Port.IntVal != 8080 || !tcp(r.Ports) || len(r.To) != 1 {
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
		return len(r.To) == 1 && r.To[0].IPBlock != nil && r.To[0].IPBlock.CIDR == "0.0.0.0/0" && slices.Equal(ports, []int32{443, 6443}) && tcp(r.Ports)
	}

	// A muster peer of the deployer's own, distinct from the chart's default.
	withMusterPeer := func(v map[string]any) map[string]any {
		v["networkPolicy"].(map[string]any)["musterPeers"] = []any{map[string]any{
			"podSelector": map[string]any{"matchLabels": muster},
		}}
		return v
	}
	for _, tc := range []struct {
		name              string
		values            map[string]any
		wantMuster        bool
		wantMusterNS      map[string]string
		wantGateway       bool
		wantCredentialAPI bool
		wantHTTPS         bool
	}{
		{
			name:              "agent-platform values: muster in its own namespace",
			values:            withMusterPeer(agentPlatformValues()),
			wantMuster:        true,
			wantMusterNS:      map[string]string{"kubernetes.io/metadata.name": "muster"},
			wantGateway:       true,
			wantCredentialAPI: true,
			wantHTTPS:         true,
		},
		{
			name: "muster in the release namespace, no credential-api, no HTTPS",
			values: func() map[string]any {
				v := withMusterPeer(agentPlatformValues())
				delete(v["namespaces"].(map[string]any), "default")
				delete(v, "credentials")
				v["networkPolicy"].(map[string]any)["allowEgressHTTPS"] = false
				return v
			}(),
			wantMuster:  true,
			wantGateway: true,
		},
		{
			name: "credential-api without HTTPS",
			values: func() map[string]any {
				v := withMusterPeer(agentPlatformValues())
				v["networkPolicy"].(map[string]any)["allowEgressHTTPS"] = false
				return v
			}(),
			wantMuster:        true,
			wantMusterNS:      map[string]string{"kubernetes.io/metadata.name": "muster"},
			wantGateway:       true,
			wantCredentialAPI: true,
		},
		{
			name: "HTTPS without credential-api",
			values: func() map[string]any {
				v := withMusterPeer(agentPlatformValues())
				delete(v, "credentials")
				return v
			}(),
			wantMuster:   true,
			wantMusterNS: map[string]string{"kubernetes.io/metadata.name": "muster"},
			wantGateway:  true,
			wantHTTPS:    true,
		},
		{
			name: "networkPolicy.ingress null, muster in its own namespace",
			values: func() map[string]any {
				v := withMusterPeer(agentPlatformValues())
				v["networkPolicy"].(map[string]any)["ingress"] = nil
				return v
			}(),
			wantMuster:        true,
			wantMusterNS:      map[string]string{"kubernetes.io/metadata.name": "muster"},
			wantGateway:       true,
			wantCredentialAPI: true,
			wantHTTPS:         true,
		},
		{
			name: "no peers and networkPolicy.ingress empty",
			values: func() map[string]any {
				v := agentPlatformValues()
				np := v["networkPolicy"].(map[string]any)
				np["musterPeers"] = []any{}
				np["gatewayPeers"] = []any{}
				np["ingress"] = []any{}
				return v
			}(),
			wantCredentialAPI: true,
			wantHTTPS:         true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := mustRender(t, "connector-manager", nil, tc.values)
			var np networkingv1.NetworkPolicy
			objects.one(t, "NetworkPolicy", &np)
			var d appsv1.Deployment
			objects.one(t, "Deployment", &d)

			// The policy applies to connector-manager's pods.
			pod := d.Spec.Template.Labels
			if len(np.Spec.PodSelector.MatchLabels) == 0 || len(np.Spec.PodSelector.MatchExpressions) != 0 {
				t.Errorf("podSelector = %+v, want the Deployment's selector labels", np.Spec.PodSelector)
			}
			for k, v := range np.Spec.PodSelector.MatchLabels {
				if pod[k] != v {
					t.Errorf("podSelector %s=%s does not select the pods (labels %v)", k, v, pod)
				}
			}
			for _, r := range np.Spec.Ingress {
				for _, p := range r.Ports {
					if p.Protocol == nil || *p.Protocol != corev1.ProtocolTCP {
						t.Errorf("ingress rule %+v admits a port that is not TCP", r)
					}
				}
			}

			// Each rule admits its peer on exactly its own TCP port.
			exactly := func(r networkingv1.NetworkPolicyIngressRule, port int32) bool {
				return len(r.Ports) == 1 && r.Ports[0].EndPort == nil && portNumber(r.Ports[0]) == port &&
					r.Ports[0].Protocol != nil && *r.Ports[0].Protocol == corev1.ProtocolTCP
			}
			selector := func(l map[string]string) *metav1.LabelSelector {
				if l == nil {
					return nil
				}
				return &metav1.LabelSelector{MatchLabels: l}
			}

			mcp := ingressOn(np, 8081)
			if !tc.wantMuster {
				if len(mcp) != 0 {
					t.Errorf("ingress rules on the MCP port = %+v, want none", mcp)
				}
			} else {
				want := []networkingv1.NetworkPolicyPeer{{PodSelector: selector(muster), NamespaceSelector: selector(tc.wantMusterNS)}}
				if len(mcp) != 1 || !reflect.DeepEqual(mcp[0].From, want) || !exactly(mcp[0], 8081) {
					t.Errorf("ingress rules on the MCP port = %+v, want one admitting %+v on 8081/TCP alone", mcp, want)
				}
			}

			rest := ingressOn(np, 8080)
			if !tc.wantGateway {
				if len(rest) != 0 {
					t.Errorf("ingress rules on the REST port = %+v, want none", rest)
				}
			} else {
				want := []networkingv1.NetworkPolicyPeer{{NamespaceSelector: selector(gatewayNamespace)}}
				if len(rest) != 1 || !reflect.DeepEqual(rest[0].From, want) || !exactly(rest[0], 8080) {
					t.Errorf("ingress rules on the REST port = %+v, want one admitting %+v on 8080/TCP alone", rest, want)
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

// The peers' rules follow the listeners' configured ports: muster on
// service.mcpPort alone, the gateway on service.port alone.
func TestNetworkPolicyFollowsListenerPorts(t *testing.T) {
	v := agentPlatformValues()
	v["service"] = map[string]any{"port": 9090, "mcpPort": 9091}
	objects := mustRender(t, "connector-manager", nil, v)
	var np networkingv1.NetworkPolicy
	objects.one(t, "NetworkPolicy", &np)
	var d appsv1.Deployment
	objects.one(t, "Deployment", &d)

	// Resolve named ports against the rendered container.
	named := map[string]int32{}
	for _, p := range d.Spec.Template.Spec.Containers[0].Ports {
		named[p.Name] = p.ContainerPort
	}
	if named["http"] != 9090 || named["mcp"] != 9091 {
		t.Fatalf("container ports = %v, want http 9090 and mcp 9091", named)
	}
	number := func(p networkingv1.NetworkPolicyPort) int32 {
		if p.Port != nil && p.Port.Type == intstr.String {
			return named[p.Port.StrVal]
		}
		return portNumber(p)
	}
	admits := func(peer func(networkingv1.NetworkPolicyPeer) bool) []int32 {
		var ports []int32
		for _, r := range np.Spec.Ingress {
			if !slices.ContainsFunc(r.From, peer) {
				continue
			}
			for _, p := range r.Ports {
				if p.EndPort != nil {
					t.Errorf("rule %+v admits a port range", r)
				}
				ports = append(ports, number(p))
			}
		}
		return ports
	}
	muster := admits(func(p networkingv1.NetworkPolicyPeer) bool {
		return p.PodSelector != nil && p.PodSelector.MatchLabels["app.kubernetes.io/name"] == "muster"
	})
	gateway := admits(func(p networkingv1.NetworkPolicyPeer) bool {
		return p.NamespaceSelector != nil && p.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] == "envoy-gateway-system"
	})
	if !slices.Equal(muster, []int32{9091}) {
		t.Errorf("muster admitted on %v, want [9091]", muster)
	}
	if !slices.Equal(gateway, []int32{9090}) {
		t.Errorf("gateway admitted on %v, want [9090]", gateway)
	}
}

// A muster peer of every pod (podSelector {}) is held to muster's namespace
// too, not the release namespace.
func TestNetworkPolicyHoldsEmptyPodSelectorToMusterNamespace(t *testing.T) {
	v := agentPlatformValues()
	v["networkPolicy"].(map[string]any)["musterPeers"] = []any{map[string]any{"podSelector": map[string]any{}}}
	var np networkingv1.NetworkPolicy
	mustRender(t, "connector-manager", nil, v).one(t, "NetworkPolicy", &np)
	mcp := ingressOn(np, 8081)
	want := []networkingv1.NetworkPolicyPeer{{
		PodSelector:       &metav1.LabelSelector{},
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "muster"}},
	}}
	if len(mcp) != 1 || !reflect.DeepEqual(mcp[0].From, want) {
		t.Errorf("ingress rules on the MCP port = %+v, want one admitting %+v", mcp, want)
	}
}

// With the NetworkPolicy off, its values play no part in the render.
func TestNetworkPolicyDisabled(t *testing.T) {
	v := agentPlatformValues()
	v["networkPolicy"] = map[string]any{"enabled": false, "credentialAPI": nil}
	objects := mustRender(t, "connector-manager", nil, v)
	if n := objects.count("NetworkPolicy"); n != 0 {
		t.Errorf("rendered %d NetworkPolicy with networkPolicy.enabled false, want none", n)
	}
	if n := objects.count("Deployment"); n != 1 {
		t.Errorf("rendered %d Deployment, want 1", n)
	}
}

// A memory limit removed with null stays removed, with no GOMEMLIMIT.
func TestMemoryLimitRemoved(t *testing.T) {
	var d appsv1.Deployment
	mustRender(t, "connector-manager", []string{ciValues}, map[string]any{
		"resources": map[string]any{"limits": map[string]any{"memory": nil}},
	}).one(t, "Deployment", &d)
	c := d.Spec.Template.Spec.Containers[0]
	if _, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
		t.Errorf("limits = %v, want no memory limit", c.Resources.Limits)
	}
	if got := c.Resources.Limits.Cpu().String(); got != "500m" {
		t.Errorf("cpu limit = %s, want 500m", got)
	}
	for _, e := range c.Env {
		if e.Name == "GOMEMLIMIT" {
			t.Errorf("GOMEMLIMIT = %s, want none without a memory limit", e.Value)
		}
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
		// Exactly the listed entry: nothing from global.identity.issuerUrl.
		want := []map[string]any{{
			"issuer":             trustedIssuer,
			"jwksURI":            trustedIssuer + "/keys",
			"openIDProvider":     true,
			"acceptedTypHeaders": []any{"", "JWT"},
			"audiences":          []any{"agent-platform", "kubernetes"},
		}}
		if !reflect.DeepEqual(issuers, want) {
			t.Errorf("OAUTH_TRUSTED_ISSUERS = %s, want only the listed OpenID Provider %s", trusted, trustedIssuer)
		}
		if strings.Contains(trusted, issuer) {
			t.Errorf("OAUTH_TRUSTED_ISSUERS = %s names global.identity.issuerUrl %s", trusted, issuer)
		}
	})

	for name, oauth := range map[string]map[string]any{
		"missing": {},
		// The library itself checks the issuers only while it runs no
		// authorization server or relaxes the resource of access tokens.
		"missing with an authorization server and resource access tokens": {
			"authorizationServer": map[string]any{
				"enabled": true,
				"openIDProvider": map[string]any{
					"client": map[string]any{"secretKeyRef": map[string]any{"name": "dex-client"}},
				},
			},
			"resourceServer": map[string]any{"requireResourceAccessTokens": true},
		},
	} {
		t.Run(name, func(t *testing.T) {
			values := agentPlatformValues()
			delete(values["oauth"].(map[string]any)["resourceServer"].(map[string]any), "trustedIssuers")
			_, failure := render(t, "connector-manager", nil, values, map[string]any{"oauth": oauth})
			if failure == "" {
				t.Fatal("rendered without oauth.resourceServer.trustedIssuers, want a failed render")
			}
			if !strings.Contains(failure, "oauth.resourceServer.trustedIssuers") {
				t.Errorf("render failed with %q, want it to name oauth.resourceServer.trustedIssuers", failure)
			}
		})
	}
}

// The OAuth configuration the pod receives is one mcp-oauth starts with, as
// the server does (oauthconfig.Setup), and one with an OpenID Provider entry
// that lacks the types of its ID tokens is not.
func TestOAuthConfigurationStartsMCPOAuth(t *testing.T) {
	withoutTypes := agentPlatformValues()
	entry := withoutTypes["oauth"].(map[string]any)["resourceServer"].(map[string]any)["trustedIssuers"].([]any)[0].(map[string]any)
	delete(entry, "acceptedTypHeaders")

	for _, tc := range []struct {
		name    string
		files   []string
		values  []map[string]any
		wantErr bool
	}{
		{name: "ci values", files: []string{ciValues}},
		{name: "agent-platform values", values: []map[string]any{agentPlatformValues()}},
		{name: "OpenID Provider without acceptedTypHeaders", values: []map[string]any{withoutTypes}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var d appsv1.Deployment
			mustRender(t, "connector-manager", tc.files, tc.values...).one(t, "Deployment", &d)
			env := map[string]string{}
			for _, e := range d.Spec.Template.Spec.Containers[0].Env {
				if strings.HasPrefix(e.Name, "OAUTH_") {
					env[e.Name] = e.Value
				}
			}
			// The mounted key, in place of the Secret's file.
			key := filepath.Join(t.TempDir(), "encryption-key")
			if err := os.WriteFile(key, []byte(hex.EncodeToString(randomBytes(t, 32))), 0o600); err != nil {
				t.Fatal(err)
			}
			env["OAUTH_ENCRYPTION_KEY_FILE"] = key

			settings, err := oauthconfig.SettingsFromLookup("OAUTH_", func(name string) (string, bool) {
				v, ok := env[name]
				return v, ok
			})
			if err == nil {
				var cleanup func(context.Context) error
				_, cleanup, err = oauthconfig.Setup(settings)
				if cleanup != nil {
					t.Cleanup(func() { _ = cleanup(context.Background()) })
				}
			}
			if tc.wantErr && (err == nil || !strings.Contains(strings.ToLower(err.Error()), "typ")) {
				t.Fatalf("mcp-oauth answered %v, want it to refuse the entry's token types", err)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("mcp-oauth refused the rendered configuration: %v", err)
			}
		})
	}
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// The pod mounts the ServiceAccount's token, which the server's own
// Kubernetes client reads, also from an existing ServiceAccount that turns
// automounting off.
func TestDeploymentMountsServiceAccountToken(t *testing.T) {
	for name, values := range map[string]map[string]any{
		"chart's ServiceAccount": {},
		"existing ServiceAccount": {
			"serviceAccount": map[string]any{"create": false, "name": "connector-manager-existing"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var d appsv1.Deployment
			mustRender(t, "connector-manager", []string{ciValues}, values).one(t, "Deployment", &d)
			spec := d.Spec.Template.Spec
			if spec.AutomountServiceAccountToken == nil || !*spec.AutomountServiceAccountToken {
				t.Errorf("automountServiceAccountToken = %v, want true", spec.AutomountServiceAccountToken)
			}
			if sa, ok := values["serviceAccount"].(map[string]any); ok && spec.ServiceAccountName != sa["name"] {
				t.Errorf("serviceAccountName = %q, want %q", spec.ServiceAccountName, sa["name"])
			}
		})
	}
}

// A REST or MCP port on the metrics listener's port turns the metrics
// listener off, in the Service, the container and its environment alike.
func TestListenerOnMetricsPortTurnsMetricsOff(t *testing.T) {
	for name, service := range map[string]map[string]any{
		"REST on 9464": {"port": 9464, "mcpPort": 8081},
		"MCP on 9464":  {"port": 8080, "mcpPort": 9464},
	} {
		t.Run(name, func(t *testing.T) {
			objects := mustRender(t, "connector-manager", []string{ciValues}, map[string]any{"service": service})
			var svc corev1.Service
			objects.one(t, "Service", &svc)
			var d appsv1.Deployment
			objects.one(t, "Deployment", &d)
			c := d.Spec.Template.Spec.Containers[0]

			seen := map[int32]string{}
			for _, p := range svc.Spec.Ports {
				if other, ok := seen[p.Port]; ok {
					t.Errorf("service ports %s and %s share %d", other, p.Name, p.Port)
				}
				seen[p.Port] = p.Name
				if p.Name == "metrics" {
					t.Errorf("service has a metrics port: %+v", svc.Spec.Ports)
				}
			}
			for _, p := range c.Ports {
				if p.Name == "metrics" {
					t.Errorf("container has a metrics port: %+v", c.Ports)
				}
			}
			for _, e := range c.Env {
				if e.Name == "OTEL_METRICS_EXPORTER" && e.Value != "none" {
					t.Errorf("OTEL_METRICS_EXPORTER = %q, want none", e.Value)
				}
				if e.Name == "OTEL_EXPORTER_PROMETHEUS_PORT" {
					t.Errorf("container env has %s=%s with the metrics listener off", e.Name, e.Value)
				}
			}
		})
	}
}

// A memory limit Kubernetes accepts renders as written, also in a form the
// library's GOMEMLIMIT cannot derive a limit from.
func TestMemoryLimitInExponentForm(t *testing.T) {
	var d appsv1.Deployment
	mustRender(t, "connector-manager", []string{ciValues}, map[string]any{
		"resources": map[string]any{"limits": map[string]any{"memory": "256e6"}},
	}).one(t, "Deployment", &d)
	c := d.Spec.Template.Spec.Containers[0]
	if got := c.Resources.Limits.Memory().String(); got != "256e6" {
		t.Errorf("memory limit = %s, want 256e6", got)
	}
	for _, e := range c.Env {
		if e.Name == "GOMEMLIMIT" {
			t.Errorf("GOMEMLIMIT = %s, want none for a limit the library cannot read", e.Value)
		}
	}
}
