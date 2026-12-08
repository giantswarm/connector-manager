package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/giantswarm/credential-api/client"
	"github.com/giantswarm/gitops-commit/sopsenc"
	"github.com/giantswarm/mcp-oauth/handler"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/connector"
	"github.com/giantswarm/connector-manager/internal/gitops"
	"github.com/giantswarm/connector-manager/internal/kube"
)

// CredentialAPI opens credential-api operations and reads their status:
// credential-api's client.
type CredentialAPI interface {
	Open(ctx context.Context, request client.Request) (client.Status, error)
	Status(ctx context.Context, id string) (client.Status, error)
}

// DefaultOAuthCallbackPath is muster's oauth.mcpClient.callbackPath unless
// its chart sets another: the redirect URI of the connectors of muster's
// namespace.
const DefaultOAuthCallbackPath = "/oauth/proxy/callback"

// CredentialConfig is where people enter a connector's key, and what an OAuth
// client registers.
type CredentialConfig struct {
	// API is credential-api's manager API. nil: no value can be entered,
	// and a connector names an existing Secret only.
	API CredentialAPI
	// MusterURL is muster's public URL (oauth.mcpClient.publicUrl), which
	// starts the redirect URI an OAuth client registers. Empty: the answer
	// names no redirect URI.
	MusterURL string
	// CallbackPath is muster's oauth.mcpClient.callbackPath, the redirect
	// URI of the connectors of muster's namespace; empty is
	// DefaultOAuthCallbackPath. A connector of another namespace signs in
	// through /oauth/ns/<namespace>/callback.
	CallbackPath string
}

// WithCredentials turns on new keys entered on credential-api's page.
func (s *Service) WithCredentials(cfg CredentialConfig) *Service {
	s.credentials = cfg
	return s
}

// CredentialResult is the new key of a write's answer: the Secret, what an
// OAuth client registers, and while the value is pending the page to enter
// it. No answer carries a value.
type CredentialResult struct {
	// SecretName is the new Secret's name, known once the value is saved.
	SecretName string `json:"secretName,omitempty"`
	// RedirectURI is the redirection endpoint (RFC 6749 section 3.1.2) an
	// OAuth client registers at its authorization server: muster's OAuth
	// callback for the connector's namespace.
	RedirectURI string `json:"redirectURI,omitempty"`
	// Elicitation is the URL mode elicitation of the open operation, while
	// the value is pending.
	Elicitation *Elicitation `json:"elicitation,omitempty"`
	Next        string       `json:"next,omitempty"`
}

// ElicitationModeURL is the mode of a URL mode elicitation.
const ElicitationModeURL = "url"

// Elicitation is an MCP URL mode elicitation of credential-api's page, with
// the fields of ElicitRequestURLParams. The URL grants nothing: the page signs
// the person in and accepts only the person the operation was opened for.
type Elicitation struct {
	Mode          string `json:"mode"`
	ElicitationID string `json:"elicitationId"`
	URL           string `json:"url"`
	Message       string `json:"message"`
}

type requestKey struct{}

type requestBinding struct{ tool, arguments, clientID string }

// ContextWithRequest binds the credential operation a call opens to its
// tool, its arguments and the authenticated OAuth client: the repeated call
// of the same person and client with the same arguments finds the same
// operation, whatever its MCP session.
func ContextWithRequest(ctx context.Context, tool, arguments, clientID string) context.Context {
	return context.WithValue(ctx, requestKey{}, requestBinding{tool: tool, arguments: arguments, clientID: clientID})
}

// placeholderSuffix stands for the five characters credential-api appends to
// a new Secret's generateName, in the dry run before the operation opens.
const placeholderSuffix = "00000"

// landNewSecret settles the new key of desired, a connector write that the
// caller has authorized, whose spec names it without a Secret name: a person
// enters the value on credential-api's page first. Before a page opens, the
// Secret's create and the connector's write are dry runs as the person, so a
// person who may not write either is refused without one. While the value is
// pending, or on a dry run, stop is the answer and nothing is written. Once
// it is saved, desired names the Secret, and in mode commit req carries its
// encrypted file.
func (s *Service) landNewSecret(ctx context.Context, caller *kube.Clients, w Write, ref *connector.NewSecret, desired *unstructured.Unstructured, create bool, req *gitops.Request) (stop *Result, view *CredentialResult, err error) {
	view = &CredentialResult{RedirectURI: s.redirectURI(w.Namespace, *ref)}
	if s.credentials.API == nil {
		return nil, nil, fmt.Errorf("%w: no credential-api is configured here, so no value can be entered: name an existing Secret in the reference; nothing was written", apperr.ErrUnsupported)
	}
	generateName := connector.GenerateName(w.Name)
	if err := s.dryRunSecret(ctx, caller, w.Namespace, generateName, *ref); err != nil {
		return nil, nil, err
	}
	probe := desired.DeepCopy()
	spec, _, _ := unstructured.NestedMap(probe.Object, "spec")
	connector.SetNewSecretName(spec, *ref, generatedBase(generateName)+placeholderSuffix)
	probe.Object["spec"] = spec
	admitted, err := s.dryRunConnector(ctx, caller, w, probe, create)
	if err != nil {
		return nil, nil, err
	}
	if w.DryRun {
		view.Next = "the API server admitted the Secret's create and the connector's write as you; call again without dryRun to open credential-api's page, where you enter " + valueWords(*ref) + redirectWords(view)
		return &Result{Mode: w.Mode, DryRun: true, Connector: connector.FromObject(admitted), Credential: view, Next: view.Next}, view, nil
	}
	request, err := s.credentialRequest(ctx, w, *ref, generateName, view, *req, desired)
	if err != nil {
		return nil, nil, err
	}
	status, err := s.credentials.API.Open(ctx, request)
	if err != nil {
		return nil, nil, credentialAPIError(err)
	}
	switch {
	case isTrue(status, client.ConditionComplete):
	case isTrue(status, client.ConditionDenied):
		return nil, nil, fmt.Errorf("%w: entering %s was cancelled; nothing was written. Call again with a new idempotency key to start over", apperr.ErrConflict, valueWords(*ref))
	case hasStatus(status, client.ConditionComplete, client.ConditionUnknown):
		return nil, nil, fmt.Errorf("%w: credential-api cannot tell whether %s was saved; nothing was written. Call again with a new idempotency key to start over", apperr.ErrConflict, valueWords(*ref))
	default:
		message := fmt.Sprintf("Enter %s on credential-api's page.", valueWords(*ref))
		view.Elicitation = &Elicitation{Mode: ElicitationModeURL, ElicitationID: status.ID, URL: status.URL, Message: message}
		view.Next = "Open " + status.URL + " signed in as yourself and enter " + valueWords(*ref) + redirectWords(view) + ", then call again with the same arguments. Never send a value to a tool or a chat."
		return &Result{Mode: w.Mode, Pending: true, Credential: view, Next: view.Next}, view, nil
	}
	if err := generatedName(generateName, status.Name); err != nil {
		return nil, nil, err
	}
	view.SecretName = status.Name
	spec, _, _ = unstructured.NestedMap(desired.Object, "spec")
	connector.SetNewSecretName(spec, *ref, status.Name)
	desired.Object["spec"] = spec
	if w.Mode != ModeCommit {
		view.Next = fmt.Sprintf("credential-api saved Secret %s as you; muster reads it when it connects", status.Name)
		return nil, view, nil
	}
	// Only the status read carries a complete commit operation's file.
	if status, err = s.credentials.API.Status(ctx, status.ID); err != nil {
		return nil, nil, credentialAPIError(err)
	}
	file, err := committedFile(request, status)
	if err != nil {
		return nil, nil, err
	}
	req.Secrets = map[string][]byte{status.Name: file}
	view.Next = fmt.Sprintf("the pull request carries Secret %s encrypted; Flux applies it after the merge", status.Name)
	return nil, view, nil
}

// isTrue reports whether status has condition conditionType True.
func isTrue(status client.Status, conditionType string) bool {
	return hasStatus(status, conditionType, client.ConditionTrue)
}

// hasStatus reports whether status has condition conditionType with value.
func hasStatus(status client.Status, conditionType, value string) bool {
	condition := status.Condition(conditionType)
	return condition != nil && condition.Status == value
}

// credentialRequest is the operation that asks the caller for ref's value.
func (s *Service) credentialRequest(ctx context.Context, w Write, ref connector.NewSecret, generateName string, view *CredentialResult, req gitops.Request, desired *unstructured.Unstructured) (client.Request, error) {
	user, ok := handler.UserInfoFromContext(ctx)
	if !ok || user == nil || user.Issuer == "" || user.ID == "" || user.IsOBO() {
		return client.Request{}, fmt.Errorf("%w: entering a credential needs your own sign-in; nothing was written", apperr.ErrAuthRequired)
	}
	requestID, err := credentialRequestID(ctx, user.Issuer, user.ID, generateName)
	if err != nil {
		return client.Request{}, err
	}
	request := client.Request{
		RequestID:    requestID,
		Person:       client.Person{Issuer: user.Issuer, Subject: user.ID},
		Namespace:    w.Namespace,
		GenerateName: generateName,
		Mode:         w.Mode,
		Verb:         client.VerbCreate,
		Fields:       credentialFields(ref),
		Consumers:    []client.Consumer{{Kind: connector.Kind, Name: w.Name}},
		Description:  credentialDescription(w, ref, view),
	}
	if w.Mode == ModeCommit {
		req.Write = desired
		// The file's recipients depend on its directory, not on the suffix.
		if request.Recipients, err = s.committer.Recipients(ctx, req, generatedBase(generateName)+placeholderSuffix); err != nil {
			return client.Request{}, err
		}
	}
	return request, nil
}

// credentialRequestID is the request ID of the operation for generateName
// that the call in ctx opens: the same for a repeated call of the same person
// and client with the same arguments.
func credentialRequestID(ctx context.Context, issuer, subject, generateName string) (string, error) {
	binding, ok := ctx.Value(requestKey{}).(requestBinding)
	if !ok || binding.clientID == "" {
		return "", fmt.Errorf("%w: entering a credential needs an authenticated OAuth client; nothing was written", apperr.ErrAuthRequired)
	}
	raw, err := json.Marshal([]string{issuer, subject, binding.clientID, binding.tool, binding.arguments, generateName})
	if err != nil {
		return "", fmt.Errorf("%w: the call's arguments cannot be bound to a credential operation", apperr.ErrInvalid)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:24]), nil
}

// credentialFields asks for ref's keys, one write-only string each.
func credentialFields(ref connector.NewSecret) client.Fields {
	keys := slices.Sorted(slices.Values(ref.Keys))
	fields := client.Fields{Type: "object", Properties: map[string]client.Field{}, Required: keys}
	for i, key := range ref.Keys {
		field := client.Field{Type: "string", Title: key, WriteOnly: true, MinLength: 1}
		switch {
		case !ref.OAuthClient():
			field.Title = "API key"
			field.Description = fmt.Sprintf("The whole value muster sends as header %s, a scheme such as Bearer included when the server expects one.", ref.Header)
		case i == 0:
			field.Title = "Client ID"
			field.Description = "The ID of the client registered at the authorization server."
		default:
			field.Title = "Client secret"
			field.Description = "The secret of the client registered at the authorization server."
		}
		fields.Properties[key] = field
	}
	return fields
}

// credentialDescription is the text credential-api's page shows above the
// fields: what the value is for, and for an OAuth client its redirect URI.
func credentialDescription(w Write, ref connector.NewSecret, view *CredentialResult) string {
	what := fmt.Sprintf("Connector %s/%s", w.Namespace, w.Name)
	if !ref.OAuthClient() {
		return what + " sends this value as header " + ref.Header + "."
	}
	what += " signs people in with this OAuth client."
	if view.RedirectURI != "" {
		what += " Register this redirect URI (callback URL) with the client at the authorization server: " + view.RedirectURI
	}
	return what
}

// committedFile is the encrypted Secret of request's complete commit
// operation, from its status, once its plaintext metadata matches request:
// the Secret credential-api named, in the request's namespace, with the keys
// asked for, encrypted for the recipients sent. The file is committed as
// given, so any other file is refused.
func committedFile(request client.Request, status client.Status) ([]byte, error) {
	refuse := func(reason string) error {
		return fmt.Errorf("%w: credential-api's encrypted file of Secret %s %s; nothing was written. Call again with a new idempotency key to enter it again", apperr.ErrConflict, status.Name, reason)
	}
	if !isTrue(status, client.ConditionComplete) || status.File == "" {
		return nil, refuse("is missing")
	}
	found, err := sopsenc.InspectSecret([]byte(status.File))
	if err != nil {
		return nil, refuse(fmt.Sprintf("is not an encrypted Secret: %v", err))
	}
	if found.Name != status.Name || found.Namespace != request.Namespace {
		return nil, refuse(fmt.Sprintf("holds Secret %s/%s", found.Namespace, found.Name))
	}
	if !slices.Equal(found.Keys, slices.Sorted(maps.Keys(request.Fields.Properties))) {
		return nil, refuse("holds other keys than the ones asked for")
	}
	if !slices.Equal(slices.Sorted(slices.Values(found.Recipients)), slices.Sorted(slices.Values(request.Recipients))) {
		return nil, refuse("is encrypted for other recipients than the repository's")
	}
	return []byte(status.File), nil
}

// generatedBase is the part of generateName a generated name keeps: like the
// API server, credential-api cuts it to names.MaxGeneratedNameLength.
func generatedBase(generateName string) string {
	if len(generateName) > maxGeneratedNameLength {
		return generateName[:maxGeneratedNameLength]
	}
	return generateName
}

// maxGeneratedNameLength is k8s.io/apiserver/pkg/storage/names.MaxGeneratedNameLength.
const maxGeneratedNameLength = 58

// generatedName refuses a saved Secret that is not generated from
// generateName: its base and five more characters.
func generatedName(generateName, name string) error {
	suffix, cut := strings.CutPrefix(name, generatedBase(generateName))
	if !cut || len(suffix) != len(placeholderSuffix) {
		return fmt.Errorf("%w: credential-api saved Secret %q, not one generated from %s; nothing was written", apperr.ErrConflict, name, generateName)
	}
	return nil
}

// dryRunSecret is the new Secret's create as the person, a dry run with
// generateName. It writes no value and reads none.
func (s *Service) dryRunSecret(ctx context.Context, caller *kube.Clients, namespace, generateName string, ref connector.NewSecret) error {
	_, err := caller.Clientset.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{GenerateName: generateName}, Type: corev1.SecretTypeOpaque},
		metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	switch {
	case err == nil:
		return nil
	case apierrors.IsForbidden(err):
		return fmt.Errorf("%w: entering %s needs an organization admin: you may not create Secrets in namespace %s, so no page was opened and nothing was written", apperr.ErrForbidden, valueWords(ref), namespace)
	}
	return kubeError(err, "create a Secret in "+namespace)
}

// dryRunConnector is the connector's write as the person, a dry run: the
// object as the API server admits it.
func (s *Service) dryRunConnector(ctx context.Context, caller *kube.Clients, w Write, desired *unstructured.Unstructured, create bool) (*unstructured.Unstructured, error) {
	resource := caller.Dynamic.Resource(connector.GVR).Namespace(w.Namespace)
	dryRun := []string{metav1.DryRunAll}
	var admitted *unstructured.Unstructured
	var err error
	if create {
		admitted, err = resource.Create(ctx, desired, metav1.CreateOptions{DryRun: dryRun, FieldManager: fieldManager, FieldValidation: metav1.FieldValidationStrict})
	} else {
		admitted, err = resource.Update(ctx, desired, metav1.UpdateOptions{DryRun: dryRun, FieldManager: fieldManager, FieldValidation: metav1.FieldValidationStrict})
	}
	if err != nil {
		return nil, kubeError(err, "write connector "+w.Namespace+"/"+w.Name)
	}
	return admitted, nil
}

// redirectURI is the redirect URI an OAuth client of a connector of
// namespace registers: muster's callback of its own namespace, or the
// namespace's own (muster's OAuthProxyNamespaceCallbackPath).
func (s *Service) redirectURI(namespace string, ref connector.NewSecret) string {
	if !ref.OAuthClient() || s.credentials.MusterURL == "" {
		return ""
	}
	base := strings.TrimSuffix(s.credentials.MusterURL, "/")
	if namespace != s.cfg.DefaultNamespace {
		return base + "/oauth/ns/" + url.PathEscape(namespace) + "/callback"
	}
	path := s.credentials.CallbackPath
	if path == "" {
		path = DefaultOAuthCallbackPath
	}
	return base + path
}

// valueWords names the value a person enters for ref.
func valueWords(ref connector.NewSecret) string {
	if ref.OAuthClient() {
		return "the OAuth client's ID and secret"
	}
	return "the API key of header " + ref.Header
}

// redirectWords asks for the redirect URI's registration, when there is one.
func redirectWords(view *CredentialResult) string {
	if view.RedirectURI == "" {
		return ""
	}
	return " (register " + view.RedirectURI + " as the client's redirect URI at the authorization server first)"
}

// credentialAPIError is credential-api's refusal as the tools answer it.
func credentialAPIError(err error) error {
	refusal, ok := errors.AsType[*client.Error](err)
	if !ok {
		return fmt.Errorf("%w: credential-api: %v", apperr.ErrUnavailable, err)
	}
	detail := "credential-api: " + refusal.Detail
	if refusal.Detail == "" {
		detail = refusal.Error()
	}
	switch refusal.Status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: %s", apperr.ErrInvalid, detail)
	case http.StatusConflict:
		return fmt.Errorf("%w: %s; call again with a new idempotency key to start over", apperr.ErrConflict, detail)
	case http.StatusNotFound:
		return fmt.Errorf("%w: %s", apperr.ErrNotFound, detail)
	case http.StatusForbidden:
		return fmt.Errorf("%w: %s (connector-manager may not open credential operations in this namespace: its ServiceAccount needs a RoleBinding to credential-api:manager there)", apperr.ErrUnsupported, detail)
	}
	return fmt.Errorf("%w: %v", apperr.ErrUnavailable, refusal)
}

// AwaitCredentialOperation reads the operation id until it ends: true once
// the person saved it; false when it was cancelled or ended uncertain, could
// not be read, or ctx ended.
func (s *Service) AwaitCredentialOperation(ctx context.Context, id string) bool {
	if s.credentials.API == nil {
		return false
	}
	ticker := time.NewTicker(credentialStatusInterval)
	defer ticker.Stop()
	for {
		status, err := s.credentials.API.Status(ctx, id)
		if err != nil {
			return false
		}
		switch {
		case isTrue(status, client.ConditionComplete):
			return true
		case isTrue(status, client.ConditionDenied), hasStatus(status, client.ConditionComplete, client.ConditionUnknown):
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

// credentialStatusInterval is how often AwaitCredentialOperation reads an
// operation's status.
const credentialStatusInterval = time.Second
