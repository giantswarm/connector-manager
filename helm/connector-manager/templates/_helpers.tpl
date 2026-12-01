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
muster's namespace: where a call that names no namespace acts, and where the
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
The OpenID Provider people sign in with: oauth.idp.issuer, else
global.identity.issuerUrl.
*/}}
{{- define "connector-manager.idpIssuer" -}}
{{- $g := include "connector-manager.globalIdentity" . | fromJson -}}
{{- .Values.oauth.idp.issuer | default (dig "issuerUrl" "" $g) | trimSuffix "/" -}}
{{- end -}}

{{/*
The audiences, as JSON, of the ID tokens accepted: those muster requests at
login for the Kubernetes API (muster.mcpServer.auth.requiredAudiences, else
global.identity.kubernetes.audiences) and oauth.idp.audiences, which the
portal's token carries.
*/}}
{{- define "connector-manager.requiredAudiences" -}}
{{- $g := include "connector-manager.globalIdentity" . | fromJson -}}
{{- .Values.muster.mcpServer.auth.requiredAudiences | default (dig "kubernetes" "audiences" list $g) | toJson -}}
{{- end -}}

{{- define "connector-manager.audiences" -}}
{{- $g := include "connector-manager.globalIdentity" . | fromJson -}}
{{- $out := list -}}
{{- range concat (.Values.oauth.idp.audiences | default (list (dig "clientId" "" $g))) (include "connector-manager.requiredAudiences" . | fromJsonArray) -}}
{{- if and . (not (has . $out)) }}{{ $out = append $out . }}{{ end -}}
{{- end -}}
{{- $out | toJson -}}
{{- end -}}

{{/*
mcp-oauth's trusted issuer (OAUTH_TRUSTED_ISSUERS), as JSON: the OpenID
Provider's ID tokens for the audiences above, whose bearer is the person's ID
token connector-manager presents at the Kubernetes API (openIDProvider).
*/}}
{{- define "connector-manager.trustedIssuers" -}}
{{- $issuer := required "oauth.idp.issuer (or global.identity.issuerUrl) is required with oauth.enabled" (include "connector-manager.idpIssuer" .) -}}
{{- $audiences := include "connector-manager.audiences" . | fromJsonArray -}}
{{- if not $audiences -}}
{{- fail "oauth.idp.audiences (or global.identity.clientId, or muster.mcpServer.auth.requiredAudiences) is required with oauth.enabled" -}}
{{- end -}}
{{- $entry := dict "issuer" $issuer "jwksURI" (printf "%s/keys" $issuer) "audiences" $audiences "acceptedTypHeaders" (list "" "JWT") "openIDProvider" true "allowPrivateIPJWKSHosts" (list (urlParse $issuer).hostname) -}}
{{- if .Values.oauth.idp.caSecret.name -}}
{{- $_ := set $entry "caFile" (printf "/etc/connector-manager/idp-ca/%s" .Values.oauth.idp.caSecret.key) -}}
{{- end -}}
{{- list $entry | toJson -}}
{{- end -}}

{{/*
The public base URL of this server (OAUTH_ISSUER): oauth.issuer, else
https://<fullname>.<global.domain>.
*/}}
{{- define "connector-manager.oauthIssuer" -}}
{{- $domain := dig "domain" "" (.Values.global | default dict) -}}
{{- $derived := "" -}}
{{- if $domain }}{{ $derived = printf "https://%s.%s" (include "connector-manager.fullname" .) $domain }}{{ end -}}
{{- required "oauth.issuer (or global.domain) is required with oauth.enabled" (.Values.oauth.issuer | default $derived) -}}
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
