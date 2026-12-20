{{/* vim: set filetype=mustache: */}}
{{/*
Expand the name of the chart.
*/}}
{{- define "name" -}}
{{- .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Create chart name and version as used by the chart label. A label value is at
most 63 characters and begins and ends alphanumeric: the cut of a long version
(a branch build's <version>-dev.<branch>.<date>.<time>.<sha>, or the
<version>+<digest> helm-controller installs) can land on any run of ".", "_"
(from "+") and "-", so the whole run is trimmed.
*/}}
{{- define "chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimAll "-._" -}}
{{- end -}}

{{/*
Common labels
*/}}
{{- define "labels.common" -}}
app: {{ include "name" . | quote }}
{{ include "labels.selector" . }}
app.kubernetes.io/managed-by: {{ .Release.Service | quote }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
application.giantswarm.io/team: {{ index .Chart.Annotations "io.giantswarm.application.team" | quote }}
helm.sh/chart: {{ include "chart" . | quote }}
{{- end -}}

{{/*
Selector labels
*/}}
{{- define "labels.selector" -}}
app.kubernetes.io/name: {{ include "name" . | quote }}
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end -}}

{{/*
Fully qualified name: the release name when it holds the chart name, else
<release>-<chart>.
*/}}
{{- define "connector-manager.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{/*
muster's namespace: a place of the platform's Public connectors, and where the
registration goes. namespaces.default, else the release namespace.
*/}}
{{- define "connector-manager.musterNamespace" -}}
{{- .Values.namespaces.default | default .Release.Namespace -}}
{{- end -}}

{{/*
The platform identity contract (global.identity), an empty dict when absent.
*/}}
{{- define "connector-manager.globalIdentity" -}}
{{- dig "identity" (dict) (.Values.global | default dict) | toJson -}}
{{- end -}}

{{/*
The audiences, as JSON, muster requests at login for the Kubernetes API
(muster.mcpServer.auth.requiredAudiences, else
global.identity.kubernetes.audiences): the ID token muster forwards carries
them.
*/}}
{{- define "connector-manager.requiredAudiences" -}}
{{- $g := include "connector-manager.globalIdentity" . | fromJson -}}
{{- .Values.muster.mcpServer.auth.requiredAudiences | default (dig "kubernetes" "audiences" list $g) | toJson -}}
{{- end -}}

{{/*
The values helm-mcp-lib renders from, as JSON: a copy of .Values in which
- networkPolicy.ingress is always a list the chart chose, so a null or empty
  value never brings back the library's default rules (muster's and the
  agentgateway's pods of the release namespace);
- the metrics listener is off while service.port or service.mcpPort takes its
  port;
- GOMEMLIMIT is not derived without a memory limit, or from one the library
  cannot read (an exponent such as 256e6), which Kubernetes still receives as
  written.
It carries the OAuth encryption key resolved on the root context, so the pods'
checksum and the generated Secret agree. Call with the root context:

  {{- $ctx := dict "Values" (include "connector-manager.libraryValues" . | fromJson) "Release" .Release "Chart" .Chart "Capabilities" .Capabilities "Template" .Template "Files" .Files }}
*/}}
{{- define "connector-manager.libraryValues" -}}
{{- $_ := include "helm-mcp-lib.oauth.encryptionKey" . -}}
{{- $values := deepCopy .Values -}}
{{- $networkPolicy := $values.networkPolicy | default dict -}}
{{- $_ = set $values "networkPolicy" $networkPolicy -}}
{{- $_ = set $networkPolicy "ingress" (.Values.networkPolicy.ingress | default list) -}}
{{- $metrics := include "helm-mcp-lib.metrics.values" . | fromJson -}}
{{- if and $metrics.enabled (has (int $metrics.port) (list (int .Values.service.port) (int .Values.service.mcpPort))) -}}
{{- $_ = set $values "observability" (mergeOverwrite (deepCopy (.Values.observability | default dict)) (dict "metrics" (dict "enabled" false))) -}}
{{- end -}}
{{- $memory := dig "limits" "memory" "" (.Values.resources | default dict) -}}
{{- /* No memory limit (removed with null): the library would derive GOMEMLIMIT from its own default. */ -}}
{{- if or (not $memory) (and (kindIs "string" $memory) (not (regexMatch "^[0-9]+(\\.[0-9]+)?(Ki|Mi|Gi|Ti|k|M|G|T)?$" $memory))) -}}
{{- $_ = set $values "goSettings" (mergeOverwrite (deepCopy (.Values.goSettings | default dict)) (dict "goMemLimitFactor" -1)) -}}
{{- end -}}
{{- toJson $values -}}
{{- end -}}

{{/*
The chart's NetworkPolicy ingress rules, as JSON: muster's peers on the MCP
port and the gateway's on the REST port. A peer with a
podSelector alone selects pods of the release namespace: when muster runs in
another one (namespaces.default), the peer is held to it.
*/}}
{{- define "connector-manager.networkPolicyIngress" -}}
{{- $ingress := list -}}
{{- with .Values.networkPolicy.musterPeers -}}
{{- $musterNamespace := include "connector-manager.musterNamespace" $ -}}
{{- $peers := list -}}
{{- range . -}}
{{- $peer := deepCopy . -}}
{{- /* An empty podSelector ({}: every pod) is present too. */ -}}
{{- if and (hasKey $peer "podSelector") (not (hasKey $peer "namespaceSelector")) (not (hasKey $peer "ipBlock")) (ne $musterNamespace $.Release.Namespace) -}}
{{- $_ := set $peer "namespaceSelector" (dict "matchLabels" (dict "kubernetes.io/metadata.name" $musterNamespace)) -}}
{{- end -}}
{{- $peers = append $peers $peer -}}
{{- end -}}
{{- $ingress = append $ingress (dict "from" $peers "ports" (list (dict "protocol" "TCP" "port" (int $.Values.service.mcpPort)))) -}}
{{- end -}}
{{- with .Values.networkPolicy.gatewayPeers -}}
{{- $ingress = append $ingress (dict "from" . "ports" (list (dict "protocol" "TCP" "port" (int $.Values.service.port)))) -}}
{{- end -}}
{{- toJson $ingress -}}
{{- end -}}

{{/*
"true" when commit mode is on (github.tokenExchange.tokenEndpoint), after
refusing an incomplete configuration.
*/}}
{{- define "connector-manager.githubTokenExchange" -}}
{{- $x := .Values.github.tokenExchange -}}
{{- if $x.tokenEndpoint -}}
{{- if not .Values.oauth.enabled -}}
{{- fail "github.tokenExchange exchanges the person's ID token: set oauth.enabled" -}}
{{- end -}}
{{- if not $x.audience -}}
{{- fail "github.tokenExchange.audience is required with github.tokenExchange.tokenEndpoint" -}}
{{- end -}}
{{- if not $x.existingSecret -}}
{{- fail "github.tokenExchange.existingSecret is required with github.tokenExchange.tokenEndpoint: the Secret with the exchange client's client-secret (and client-id)" -}}
{{- end -}}
true
{{- else if or $x.audience $x.clientID $x.existingSecret $x.caSecretName -}}
{{- fail "github.tokenExchange.tokenEndpoint is required when any other github.tokenExchange value is set" -}}
{{- end -}}
{{- end -}}

{{/*
ServiceAccount name.
*/}}
{{- define "connector-manager.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "connector-manager.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}
