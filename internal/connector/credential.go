package connector

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/giantswarm/connector-manager/internal/apperr"
)

// The kinds of a stored key. OAuth through muster (auth.type oauth with a
// Client ID Metadata Document or a dynamic registration) needs none.
const (
	// CredentialAPIKey is a value muster sends as a header
	// (spec.headersFrom, valueFrom type Secret).
	CredentialAPIKey = "apiKey"
	// CredentialOAuthClient is a client registered with the authorization
	// server out of band, for a backend without Client ID Metadata Documents
	// or dynamic registration
	// (spec.auth.authorizationServer.clientCredentialsSecretRef).
	CredentialOAuthClient = "oauthClient"
)

// The Secret keys of a new key's value.
const (
	KeyAPIKey       = "api_key"
	KeyClientID     = "client_id"
	KeyClientSecret = "client_secret"
)

// CredentialPrefix starts the name of every Secret credential-api writes
// for a connector: credential-api appends a dash and five random
// characters. A connector's delete deletes only Secrets of this prefix.
const CredentialPrefix = "tenant-credential-connector-" // #nosec G101 -- a Secret name prefix, not a credential

// Fields of a spec that name a Secret.
const (
	fieldName          = "name"
	fieldTokenExchange = "tokenExchange"
)

// maxStem is the longest name credential-api takes for a new Secret, before
// its suffix.
const maxStem = 247

// Credential is the stored key a connector's write asks for. Its value is
// entered on credential-api's page, never in a call.
type Credential struct {
	// Type is CredentialAPIKey or CredentialOAuthClient.
	Type string `json:"type"`
	// Header is the header muster sends an API key in (CredentialAPIKey).
	Header string `json:"header,omitempty"`
	// Secret names an existing Secret of the connector's namespace. Without
	// Rotate the connector names it and nobody enters a value; with Rotate a
	// person enters a new value of it.
	Secret string `json:"secret,omitempty"`
	// Rotate asks for a new value of the Secret: Secret, or the one the
	// stored connector names for Type. Every connector naming the Secret
	// sends the new value.
	Rotate bool `json:"rotate,omitempty"`
}

// DecodeCredential reads a credential from JSON; null and absent are none.
func DecodeCredential(raw []byte) (*Credential, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	var c Credential
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%w: credential must be an object with type, header, secret and rotate: %v", apperr.ErrInvalid, err)
	}
	return &c, nil
}

// Validate refuses a credential that names no kind, an API key without its
// header, or a Secret name that is not one.
func (c Credential) Validate() error {
	switch c.Type {
	case CredentialAPIKey:
		if strings.TrimSpace(c.Header) == "" {
			return fmt.Errorf("%w: credential.header names the header muster sends the API key in, for example X-API-Key", apperr.ErrInvalid)
		}
	case CredentialOAuthClient:
		if c.Header != "" {
			return fmt.Errorf("%w: credential.header is for type %s only", apperr.ErrInvalid, CredentialAPIKey)
		}
	default:
		return fmt.Errorf("%w: credential.type %q: %s (a value muster sends as a header) or %s (a client registered with the authorization server)", apperr.ErrInvalid, c.Type, CredentialAPIKey, CredentialOAuthClient)
	}
	if c.Secret != "" {
		if problems := validation.IsDNS1123Subdomain(c.Secret); len(problems) > 0 {
			return fmt.Errorf("%w: credential.secret %q is no Secret name: %s", apperr.ErrInvalid, c.Secret, strings.Join(problems, "; "))
		}
	}
	return nil
}

// NeedsValue reports whether a person enters a value: a new key, or a new
// value of an existing one.
func (c Credential) NeedsValue() bool { return c.Secret == "" || c.Rotate }

// Keys are the Secret keys a new key of c holds.
func (c Credential) Keys() []string {
	if c.Type == CredentialOAuthClient {
		return []string{KeyClientID, KeyClientSecret}
	}
	return []string{KeyAPIKey}
}

// SecretStem is the name credential-api starts a new Secret of connector
// name with.
func SecretStem(name string) string {
	stem := CredentialPrefix + name
	if len(stem) > maxStem {
		stem = strings.TrimRight(stem[:maxStem], "-.")
	}
	return stem
}

// SetSecret makes spec name secret for c, with the keys a new key holds: an
// API key as the header c names (an entry of that header, in any case, is
// replaced), an OAuth client as the authorization server's client. An OAuth
// client needs auth.type oauth and auth.authorizationServer in spec.
func SetSecret(spec Spec, c Credential, secret string) error {
	switch c.Type {
	case CredentialAPIKey:
		entries, _ := spec["headersFrom"].([]any)
		out := make([]any, 0, len(entries)+1)
		for _, entry := range entries {
			fields, _ := entry.(map[string]any)
			if name, _ := fields[fieldName].(string); strings.EqualFold(name, c.Header) {
				continue
			}
			out = append(out, entry)
		}
		out = append(out, map[string]any{fieldName: c.Header, "valueFrom": map[string]any{"type": "Secret", fieldName: secret, "key": KeyAPIKey}})
		spec["headersFrom"] = out
		return nil
	case CredentialOAuthClient:
		auth, _ := spec["auth"].(map[string]any)
		server, _ := auth["authorizationServer"].(map[string]any)
		if auth["type"] != "oauth" || server == nil {
			return fmt.Errorf("%w: an OAuth client connector needs spec.auth.type oauth and spec.auth.authorizationServer (issuer, or authorizationEndpoint and tokenEndpoint); the credential sets its clientCredentialsSecretRef", apperr.ErrInvalid)
		}
		server["clientCredentialsSecretRef"] = map[string]any{fieldName: secret, "clientIdKey": KeyClientID, "clientSecretKey": KeyClientSecret}
		return nil
	}
	return fmt.Errorf("%w: credential.type %q", apperr.ErrInvalid, c.Type)
}

// NamedSecret is the Secret of its own namespace that spec names for c: the
// Secret of c's header, or of the authorization server's client.
func NamedSecret(spec Spec, c Credential) string {
	for _, ref := range References(spec) {
		if ref.Type == c.Type && (c.Type != CredentialAPIKey || strings.EqualFold(ref.Header, c.Header)) {
			return ref.Secret
		}
	}
	return ""
}

// Reference is a Secret of the connector's own namespace that a spec names,
// and the keys muster reads from it.
type Reference struct {
	Type   string
	Header string
	Secret string
	Keys   []string
}

// References are the Secrets of its own namespace that spec names for muster
// to send to the server: headersFrom, the authorization server's client and
// the token exchange's client. A reference to another namespace is left out.
func References(spec Spec) []Reference {
	var refs []Reference
	entries, _ := spec["headersFrom"].([]any)
	for _, entry := range entries {
		fields, _ := entry.(map[string]any)
		from, _ := fields["valueFrom"].(map[string]any)
		name, _ := from[fieldName].(string)
		key, _ := from["key"].(string)
		header, _ := fields[fieldName].(string)
		if from["type"] == "Secret" && name != "" {
			refs = append(refs, Reference{Type: CredentialAPIKey, Header: header, Secret: name, Keys: []string{key}})
		}
	}
	auth, _ := spec["auth"].(map[string]any)
	for _, owner := range []string{"authorizationServer", fieldTokenExchange} {
		block, _ := auth[owner].(map[string]any)
		ref, _ := block["clientCredentialsSecretRef"].(map[string]any)
		name, _ := ref[fieldName].(string)
		if ns, _ := ref["namespace"].(string); name == "" || ns != "" {
			continue
		}
		idKey, _ := ref["clientIdKey"].(string)
		secretKey, _ := ref["clientSecretKey"].(string)
		typ := CredentialOAuthClient
		if owner == fieldTokenExchange {
			typ = fieldTokenExchange
		}
		refs = append(refs, Reference{Type: typ, Secret: name, Keys: []string{orDefault(idKey, "client-id"), orDefault(secretKey, "client-secret")}})
	}
	return refs
}

// SecretKeys are the keys muster reads from secret for spec, sorted.
func SecretKeys(spec Spec, secret string) []string {
	var keys []string
	for _, ref := range References(spec) {
		if ref.Secret != secret {
			continue
		}
		for _, key := range ref.Keys {
			if key != "" && !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
	}
	slices.Sort(keys)
	return keys
}

// NamesSecret reports whether spec names secret of its own namespace.
func NamesSecret(spec Spec, secret string) bool {
	return slices.ContainsFunc(References(spec), func(ref Reference) bool { return ref.Secret == secret })
}

func orDefault(value, def string) string {
	if value == "" {
		return def
	}
	return value
}
