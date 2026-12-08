package connector

import (
	"fmt"
	"strings"

	"github.com/giantswarm/connector-manager/internal/apperr"
)

// The Secret keys of a new Secret where the spec names none: api_key for a
// header, and the RFC 6749 client_id and client_secret for an OAuth client.
const (
	KeyAPIKey       = "api_key"
	KeyClientID     = "client_id"
	KeyClientSecret = "client_secret"
)

// CredentialPrefix starts the name of every Secret credential-api writes
// for a connector.
const CredentialPrefix = "tenant-credential-connector-" // #nosec G101 -- a Secret name prefix, not a credential

// Fields of a spec that name a Secret.
const (
	fieldName                 = "name"
	fieldValueFrom            = "valueFrom"
	fieldHeadersFrom          = "headersFrom"
	fieldAuth                 = "auth"
	fieldAuthorizationServer  = "authorizationServer"
	fieldTokenExchange        = "tokenExchange"
	fieldClientCredentialsRef = "clientCredentialsSecretRef"
	fieldClientIDKey          = "clientIdKey"
	fieldClientSecretKey      = "clientSecretKey"
	fieldKey                  = "key"
	valueFromSecret           = "Secret"
	authTypeOAuth             = "oauth"
)

// GenerateName is the Kubernetes generateName of a new Secret of connector
// name: credential-api appends five random characters.
func GenerateName(name string) string {
	return CredentialPrefix + name + "-"
}

// NewSecret is the reference of a spec to a Secret that does not exist yet,
// one without a name: a headersFrom entry with valueFrom.type Secret, or the
// authorization server's clientCredentialsSecretRef.
type NewSecret struct {
	// Header is the headersFrom entry's header; empty for the authorization
	// server's client.
	Header string
	// Keys are the Secret keys muster reads from it.
	Keys []string
}

// OAuthClient reports whether the reference is the authorization server's
// client.
func (n NewSecret) OAuthClient() bool { return n.Header == "" }

// FindNewSecret is the one reference of spec without a Secret name, nil when
// every reference names one. A headersFrom entry without valueFrom.key reads
// KeyAPIKey, and a client reference without clientIdKey or clientSecretKey
// reads KeyClientID and KeyClientSecret: spec is completed with them. More
// than one reference without a name, and a token exchange's client without
// one, are refused.
func FindNewSecret(spec Spec) (*NewSecret, error) {
	var found []NewSecret
	entries, _ := spec[fieldHeadersFrom].([]any)
	for _, entry := range entries {
		fields, _ := entry.(map[string]any)
		from, _ := fields[fieldValueFrom].(map[string]any)
		if from["type"] != valueFromSecret || stringOf(from, fieldName) != "" {
			continue
		}
		header := stringOf(fields, fieldName)
		if strings.TrimSpace(header) == "" {
			return nil, fmt.Errorf("%w: a headersFrom entry without a Secret name asks for a new key, and needs the header's name", apperr.ErrInvalid)
		}
		if stringOf(from, fieldKey) == "" {
			from[fieldKey] = KeyAPIKey
		}
		found = append(found, NewSecret{Header: header, Keys: []string{stringOf(from, fieldKey)}})
	}
	auth, _ := spec[fieldAuth].(map[string]any)
	if exchange, _ := auth[fieldTokenExchange].(map[string]any); exchange != nil {
		if ref, ok := exchange[fieldClientCredentialsRef].(map[string]any); ok && stringOf(ref, fieldName) == "" {
			return nil, fmt.Errorf("%w: auth.tokenExchange.clientCredentialsSecretRef names no Secret: a token exchange's client is an existing Secret", apperr.ErrInvalid)
		}
	}
	if server, _ := auth[fieldAuthorizationServer].(map[string]any); server != nil {
		if ref, ok := server[fieldClientCredentialsRef].(map[string]any); ok && stringOf(ref, fieldName) == "" {
			if auth["type"] != authTypeOAuth {
				return nil, fmt.Errorf("%w: an OAuth client connector needs spec.auth.type oauth", apperr.ErrInvalid)
			}
			if stringOf(ref, "namespace") != "" {
				return nil, fmt.Errorf("%w: a new OAuth client's Secret is in the connector's namespace: leave out clientCredentialsSecretRef.namespace", apperr.ErrInvalid)
			}
			if stringOf(ref, fieldClientIDKey) == "" {
				ref[fieldClientIDKey] = KeyClientID
			}
			if stringOf(ref, fieldClientSecretKey) == "" {
				ref[fieldClientSecretKey] = KeyClientSecret
			}
			found = append(found, NewSecret{Keys: []string{stringOf(ref, fieldClientIDKey), stringOf(ref, fieldClientSecretKey)}})
		}
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		if found[0].OAuthClient() && found[0].Keys[0] == found[0].Keys[1] {
			return nil, fmt.Errorf("%w: clientIdKey and clientSecretKey must differ", apperr.ErrInvalid)
		}
		return &found[0], nil
	}
	return nil, fmt.Errorf("%w: a call enters one new key: name an existing Secret in every other reference, or add the next key with a later update", apperr.ErrInvalid)
}

// SetNewSecretName names secret in the reference of spec that n is.
func SetNewSecretName(spec Spec, n NewSecret, secret string) {
	if n.OAuthClient() {
		auth, _ := spec[fieldAuth].(map[string]any)
		server, _ := auth[fieldAuthorizationServer].(map[string]any)
		ref, _ := server[fieldClientCredentialsRef].(map[string]any)
		if ref != nil {
			ref[fieldName] = secret
		}
		return
	}
	entries, _ := spec[fieldHeadersFrom].([]any)
	for _, entry := range entries {
		fields, _ := entry.(map[string]any)
		from, _ := fields[fieldValueFrom].(map[string]any)
		if from["type"] == valueFromSecret && stringOf(fields, fieldName) == n.Header && stringOf(from, fieldName) == "" {
			from[fieldName] = secret
		}
	}
}

func stringOf(fields map[string]any, key string) string {
	value, _ := fields[key].(string)
	return value
}
