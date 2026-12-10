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
Removes a trailing slash from the OpenID Provider's issuer, in place, where
it is set (global.identity.issuerUrl, oauth.authorizationServer.openIDProvider.issuer),
as the chart always has: the trusted issuer helm-mcp-lib derives from it is
compared with a token's iss as written. Runs before the library's oauth
templates read them. Emits nothing.
*/}}
{{- define "connector-manager.trimIssuers" -}}
{{- $identity := dig "identity" nil (.Values.global | default dict) -}}
{{- if and (kindIs "map" $identity) $identity.issuerUrl -}}
{{- $_ := set $identity "issuerUrl" (trimSuffix "/" (toString $identity.issuerUrl)) -}}
{{- end -}}
{{- $openIDProvider := dig "authorizationServer" "openIDProvider" nil (.Values.oauth | default dict) -}}
{{- if and (kindIs "map" $openIDProvider) $openIDProvider.issuer -}}
{{- $_ := set $openIDProvider "issuer" (trimSuffix "/" (toString $openIDProvider.issuer)) -}}
{{- end -}}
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
Refuses an OAuth configuration helm-mcp-lib renders but connector-manager
cannot serve: credentials.apiURL without this server's own key, which seals
the requestState of the credential page's URL elicitation; and, while the
trusted issuer is derived (no oauth.resourceServer.trustedIssuers), a
required audience it does not accept, since muster's forwarded ID tokens
carry the required audiences. The derived issuer accepts the OpenID
Provider's client ID (oauth.authorizationServer.openIDProvider.client.id,
else global.identity.clientId) and global.identity.kubernetes.audiences.
*/}}
{{- define "connector-manager.oauthCheck" -}}
{{- if .Values.oauth.enabled -}}
{{- $oauth := include "helm-mcp-lib.oauth.values" . | fromJson -}}
{{- if and .Values.credentials.apiURL (not $oauth.encryptionKey.secretKeyRef.name) -}}
{{- fail "credentials.apiURL requires oauth.encryptionKey.secretKeyRef.name: the Secret with this server's own key, which seals the requestState of the credential page's URL elicitation" -}}
{{- end -}}
{{- if not $oauth.resourceServer.trustedIssuers -}}
{{- $g := include "connector-manager.globalIdentity" . | fromJson -}}
{{- $accepted := concat (list ($oauth.authorizationServer.openIDProvider.client.id | default (dig "clientId" "" $g))) (dig "kubernetes" "audiences" list $g) -}}
{{- range include "connector-manager.requiredAudiences" . | fromJsonArray -}}
{{- if not (has . $accepted) -}}
{{- fail (printf "muster.mcpServer.auth.requiredAudiences names %s, which the trusted issuer derived from oauth.authorizationServer.openIDProvider does not accept (it accepts %s): list the OpenID Provider in oauth.resourceServer.trustedIssuers with every audience" . (toJson $accepted)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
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
