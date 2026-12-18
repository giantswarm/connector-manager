package connector

import (
	"cmp"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// CredentialReference identifies a Secret field without its value.
type CredentialReference struct {
	Secret    string `json:"secret"`
	Key       string `json:"key"`
	Role      string `json:"-"`
	Status    string `json:"status"`
	Rotatable bool   `json:"rotatable"`
}

const (
	CredentialStatusUnconfirmed = "unconfirmed"
	CredentialStatusConnected   = "connected"
	CredentialStatusApplied     = "applied"
)

const (
	CredentialHeader       = "header"
	CredentialClientID     = "clientId"
	CredentialClientSecret = "clientSecret"
	CredentialExchange     = "tokenExchange"
)

func CredentialReferences(obj *unstructured.Unstructured) []CredentialReference {
	var references []CredentialReference
	headers, _, _ := unstructured.NestedSlice(obj.Object, "spec", fieldHeadersFrom)
	for _, entry := range headers {
		header, _ := entry.(map[string]any)
		source, _ := header[fieldValueFrom].(map[string]any)
		if stringOf(source, "type") == valueFromSecret {
			references = appendCredentialReference(references, stringOf(source, fieldName), stringOf(source, fieldKey), CredentialHeader)
		}
	}
	for _, auth := range []string{fieldAuthorizationServer, fieldTokenExchange} {
		source, _, _ := unstructured.NestedMap(obj.Object, "spec", fieldAuth, auth, fieldClientCredentialsRef)
		if namespace := stringOf(source, "namespace"); namespace != "" && namespace != obj.GetNamespace() {
			continue
		}
		name := stringOf(source, fieldName)
		idRole, secretRole := CredentialClientID, CredentialClientSecret
		if auth == fieldTokenExchange {
			idRole, secretRole = CredentialExchange, CredentialExchange
		}
		references = appendCredentialReference(references, name, cmp.Or(stringOf(source, fieldClientIDKey), DefaultClientIDKey), idRole)
		references = appendCredentialReference(references, name, cmp.Or(stringOf(source, fieldClientSecretKey), DefaultClientSecretKey), secretRole)
	}
	status, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, entry := range status {
		condition, _ := entry.(map[string]any)
		if condition["type"] != "Ready" || condition["status"] != "True" ||
			condition["reason"] != "Connected" || condition["observedGeneration"] != obj.GetGeneration() {
			continue
		}
		for i := range references {
			if references[i].Role == CredentialHeader {
				references[i].Status = CredentialStatusConnected
			}
		}
	}
	return references
}

func appendCredentialReference(references []CredentialReference, secret, key, role string) []CredentialReference {
	if secret == "" || key == "" {
		return references
	}
	return append(references, CredentialReference{
		Secret: secret, Key: key, Role: role, Status: CredentialStatusUnconfirmed,
		Rotatable: role != CredentialExchange && strings.HasPrefix(secret, CredentialPrefix),
	})
}
