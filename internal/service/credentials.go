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

// WithCredentials turns on stored keys entered on credential-api's page.
func (s *Service) WithCredentials(cfg CredentialConfig) *Service {
	s.credentials = cfg
	return s
}

// The states of a connector's key in an answer. No answer carries a value.
const (
	// CredentialNeeded: a dry run; the real call opens credential-api's page.
	CredentialNeeded = "needed"
	// CredentialPending: a person enters the value on credential-api's page.
	CredentialPending = "pending"
	// CredentialSaved: credential-api wrote the Secret as the person.
	CredentialSaved = "saved"
	// CredentialCommitted: the encrypted Secret is in the pull request.
	CredentialCommitted = "committed"
	// CredentialExisting: the connector names an existing Secret.
	CredentialExisting = "existing"
)

// CredentialResult is a connector's key in a write's answer: which Secret,
// in what state, and what the person does next.
type CredentialResult struct {
	Type string `json:"type"`
	// Secret is the Secret's name; a new one's name is known once the value
	// is saved, and until then it is the name credential-api starts it with.
	Secret string `json:"secret"`
	State  string `json:"state"`
	// CallbackURL is the redirect URI an OAuth client registers at its
	// authorization server: muster's OAuth callback for the connector's
	// namespace.
	CallbackURL string `json:"callbackURL,omitempty"`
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

// credentialPlan is what a write does about its connector's key.
type credentialPlan struct {
	cred connector.Credential
	// verb is credential-api's verb, empty when the connector names an
	// existing Secret and nobody enters a value.
	verb string
	// secret is the existing Secret, or the name a new one starts with.
	secret string
	// others are the other connectors of the namespace that name secret.
	others []*unstructured.Unstructured
}

// planCredential decides what a write of connector w does about cred;
// stored is the connector as stored, nil for a new one.
func (s *Service) planCredential(ctx context.Context, caller *kube.Clients, w Write, cred connector.Credential, stored *unstructured.Unstructured) (*credentialPlan, error) {
	if err := cred.Validate(); err != nil {
		return nil, err
	}
	plan := &credentialPlan{cred: cred, secret: cred.Secret}
	switch {
	case !cred.NeedsValue():
		return plan, nil
	case !cred.Rotate:
		plan.verb, plan.secret = client.VerbCreate, connector.SecretStem(w.Name)
		return plan, nil
	}
	plan.verb = client.VerbUpdate
	if plan.secret == "" && stored != nil {
		spec, _, _ := unstructured.NestedMap(stored.Object, "spec")
		plan.secret = connector.NamedSecret(spec, cred)
	}
	if plan.secret == "" {
		return nil, fmt.Errorf("%w: connector %s/%s names no Secret for credential type %s to rotate: name it in credential.secret, or leave out rotate to enter a new one", apperr.ErrInvalid, w.Namespace, w.Name, cred.Type)
	}
	list, err := caller.Dynamic.Resource(connector.GVR).Namespace(w.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, kubeError(err, "list the connectors of "+w.Namespace+" that name Secret "+plan.secret)
	}
	for i := range list.Items {
		other := &list.Items[i]
		spec, _, _ := unstructured.NestedMap(other.Object, "spec")
		if other.GetName() != w.Name && connector.NamesSecret(spec, plan.secret) {
			plan.others = append(plan.others, other)
		}
	}
	return plan, nil
}

// placeholderSuffix stands for the five characters credential-api appends to
// a new Secret's name, in the dry run before the operation opens.
const placeholderSuffix = "-00000"

// landCredential settles the key of desired, a connector write that the
// caller has authorized: it names an existing Secret, or a person enters the
// value on credential-api's page first. Before a page opens, the Secret's
// write and the connector's are dry runs as the person, so a person who may
// not write either is refused without one. While the value is pending, or on
// a dry run, stop is the answer and nothing is written. Once it is saved,
// desired names the Secret, and in mode commit req carries its encrypted
// file.
func (s *Service) landCredential(ctx context.Context, caller *kube.Clients, w Write, plan *credentialPlan, desired *unstructured.Unstructured, create bool, req *gitops.Request) (stop *Result, view *CredentialResult, err error) {
	spec, _, _ := unstructured.NestedMap(desired.Object, "spec")
	if spec == nil {
		spec = map[string]any{}
	}
	defer func() {
		if err == nil {
			desired.Object["spec"] = spec
		}
	}()
	view = &CredentialResult{Type: plan.cred.Type, Secret: plan.secret, CallbackURL: s.callbackURL(w.Namespace, plan.cred)}
	if plan.verb == "" {
		if err := connector.SetSecret(spec, plan.cred, plan.secret); err != nil {
			return nil, nil, err
		}
		if err := s.refuseMissingSecret(ctx, caller, w.Namespace, plan.secret); err != nil {
			return nil, nil, err
		}
		view.State = CredentialExisting
		view.Next = fmt.Sprintf("the connector names Secret %s, which must hold %s; nobody enters a value", plan.secret, strings.Join(plan.cred.Keys(), " and "))
		return nil, view, nil
	}
	if s.credentials.API == nil {
		return nil, nil, fmt.Errorf("%w: no credential-api is configured here, so no value can be entered: name an existing Secret in credential.secret; nothing was written", apperr.ErrUnsupported)
	}
	if err := s.dryRunSecret(ctx, caller, w.Namespace, plan); err != nil {
		return nil, nil, err
	}
	named := plan.secret
	if plan.verb == client.VerbCreate {
		named += placeholderSuffix
	}
	if connector.NamedSecret(spec, plan.cred) != named {
		if err := connector.SetSecret(spec, plan.cred, named); err != nil {
			return nil, nil, err
		}
	}
	desired.Object["spec"] = spec
	admitted, err := s.dryRunConnector(ctx, caller, w, desired, create)
	if err != nil {
		return nil, nil, err
	}
	if w.DryRun {
		view.State = CredentialNeeded
		view.Next = "the API server admitted the Secret's write and the connector's as you; call again without dryRun to open credential-api's page, where you enter " + valueWords(plan) + callbackWords(view)
		return &Result{Mode: w.Mode, DryRun: true, Connector: connector.FromObject(admitted), Credential: view, Next: view.Next}, view, nil
	}
	request, err := s.credentialRequest(ctx, w, plan, view, *req, desired)
	if err != nil {
		return nil, nil, err
	}
	status, err := s.credentials.API.Open(ctx, request)
	if err != nil {
		return nil, nil, credentialAPIError(err)
	}
	switch status.State {
	case client.StateComplete:
	case client.StatePending, client.StateSaving:
		view.State = CredentialPending
		message := fmt.Sprintf("Enter %s on credential-api's page.", valueWords(plan))
		view.Elicitation = &Elicitation{Mode: ElicitationModeURL, ElicitationID: status.ID, URL: status.URL, Message: message}
		view.Next = "Open " + status.URL + " signed in as yourself and enter " + valueWords(plan) + callbackWords(view) + ", then call again with the same arguments. Never send a value to a tool or a chat."
		return &Result{Mode: w.Mode, Pending: true, Credential: view, Next: view.Next}, view, nil
	case client.StateCancelled:
		return nil, nil, fmt.Errorf("%w: the person cancelled entering %s; nothing was written. Call again with another requestId to start over", apperr.ErrConflict, valueWords(plan))
	default:
		return nil, nil, fmt.Errorf("%w: credential-api cannot tell whether %s was saved; nothing was written. Call again with another requestId to start over", apperr.ErrConflict, valueWords(plan))
	}
	if err := savedName(request, status); err != nil {
		return nil, nil, err
	}
	view.Secret = status.Secret
	if status.Secret != named {
		if err := connector.SetSecret(spec, plan.cred, status.Secret); err != nil {
			return nil, nil, err
		}
	}
	if w.Mode != ModeCommit {
		view.State = CredentialSaved
		view.Next = fmt.Sprintf("credential-api saved Secret %s as you; muster reads it when it connects", status.Secret) + reconnectWords(plan)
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
	req.Secrets = map[string][]byte{status.Secret: file}
	view.State = CredentialCommitted
	view.Next = fmt.Sprintf("the pull request carries Secret %s encrypted; Flux applies it after the merge", status.Secret) + reconnectWords(plan)
	return nil, view, nil
}

// credentialRequest is the operation that asks the caller for plan's value.
func (s *Service) credentialRequest(ctx context.Context, w Write, plan *credentialPlan, view *CredentialResult, req gitops.Request, desired *unstructured.Unstructured) (client.Request, error) {
	user, ok := handler.UserInfoFromContext(ctx)
	if !ok || user == nil || user.Issuer == "" || user.ID == "" || user.IsOBO() {
		return client.Request{}, fmt.Errorf("%w: entering a credential needs your own sign-in; nothing was written", apperr.ErrAuthRequired)
	}
	requestID, err := credentialRequestID(ctx, user.Issuer, user.ID, plan.secret)
	if err != nil {
		return client.Request{}, err
	}
	spec, _, _ := unstructured.NestedMap(desired.Object, "spec")
	keys := slices.Clone(plan.cred.Keys())
	if plan.verb == client.VerbUpdate {
		keys = connector.SecretKeys(spec, plan.secret)
	}
	consumers := []client.Consumer{{Kind: connector.Kind, Name: w.Name}}
	for _, other := range plan.others {
		otherSpec, _, _ := unstructured.NestedMap(other.Object, "spec")
		keys = append(keys, connector.SecretKeys(otherSpec, plan.secret)...)
		consumers = append(consumers, client.Consumer{Kind: connector.Kind, Name: other.GetName()})
	}
	slices.Sort(keys)
	request := client.Request{
		RequestID:   requestID,
		Person:      client.Person{Issuer: user.Issuer, Subject: user.ID},
		Namespace:   w.Namespace,
		Secret:      plan.secret,
		Mode:        w.Mode,
		Verb:        plan.verb,
		Fields:      credentialFields(plan.cred, slices.Compact(keys)),
		Consumers:   consumers,
		Description: credentialDescription(w, plan, view),
	}
	if w.Mode == ModeCommit {
		req.Write = desired
		if request.Recipients, err = s.committer.Recipients(ctx, req, plan.secret); err != nil {
			return client.Request{}, err
		}
	}
	return request, nil
}

// credentialRequestID is the request ID of the operation for secret that the
// call in ctx opens: the same for a repeated call of the same person and
// client with the same arguments.
func credentialRequestID(ctx context.Context, issuer, subject, secret string) (string, error) {
	binding, ok := ctx.Value(requestKey{}).(requestBinding)
	if !ok || binding.clientID == "" {
		return "", fmt.Errorf("%w: entering a credential needs an authenticated OAuth client; nothing was written", apperr.ErrAuthRequired)
	}
	raw, err := json.Marshal([]string{issuer, subject, binding.clientID, binding.tool, binding.arguments, secret})
	if err != nil {
		return "", fmt.Errorf("%w: the call's arguments cannot be bound to a credential operation", apperr.ErrInvalid)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:24]), nil
}

// credentialFields asks for keys, one write-only string each.
func credentialFields(cred connector.Credential, keys []string) client.Fields {
	fields := client.Fields{Type: "object", Properties: map[string]client.Field{}, Required: keys}
	for _, key := range keys {
		field := client.Field{Type: "string", Title: key, WriteOnly: true, MinLength: 1}
		switch key {
		case connector.KeyAPIKey:
			field.Title = "API key"
			field.Description = fmt.Sprintf("The whole value muster sends as header %s, a scheme such as Bearer included when the server expects one.", cred.Header)
		case connector.KeyClientID:
			field.Title = "Client ID"
			field.Description = "The ID of the client registered at the authorization server."
		case connector.KeyClientSecret:
			field.Title = "Client secret"
			field.Description = "The secret of the client registered at the authorization server."
		}
		fields.Properties[key] = field
	}
	return fields
}

// credentialDescription is the text credential-api's page shows above the
// fields: what the value is for, and for an OAuth client its redirect URI.
func credentialDescription(w Write, plan *credentialPlan, view *CredentialResult) string {
	what := fmt.Sprintf("Connector %s/%s", w.Namespace, w.Name)
	if plan.cred.Type == connector.CredentialAPIKey {
		what += " sends this value as header " + plan.cred.Header + "."
	} else {
		what += " signs people in with this OAuth client."
		if view.CallbackURL != "" {
			what += " Register this callback URL (redirect URI) with the client at the authorization server: " + view.CallbackURL
		}
	}
	if len(plan.others) > 0 {
		what += fmt.Sprintf(" %d other connectors of the namespace send it too.", len(plan.others))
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
		return fmt.Errorf("%w: credential-api's encrypted file of Secret %s %s; nothing was written. Call again with another requestId to enter it again", apperr.ErrConflict, status.Secret, reason)
	}
	if status.State != client.StateComplete || status.File == "" {
		return nil, refuse("is missing")
	}
	found, err := sopsenc.InspectSecret([]byte(status.File))
	if err != nil {
		return nil, refuse(fmt.Sprintf("is not an encrypted Secret: %v", err))
	}
	if found.Name != status.Secret || found.Namespace != request.Namespace {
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

// savedName refuses a complete operation that names another Secret than
// request: a new one starts with the request's name, an update keeps it.
func savedName(request client.Request, status client.Status) error {
	named := status.Secret == request.Secret
	if request.Verb == client.VerbCreate {
		suffix, cut := strings.CutPrefix(status.Secret, request.Secret+"-")
		named = cut && len(suffix) == len(placeholderSuffix)-1
	}
	if !named {
		return fmt.Errorf("%w: credential-api saved Secret %q, not the one asked for (%s); nothing was written", apperr.ErrConflict, status.Secret, request.Secret)
	}
	return nil
}

// dryRunSecret is the Secret's write as the person, a dry run: a new Secret
// with the name credential-api starts it with, or a new value of an existing
// one. It writes no value and reads none.
func (s *Service) dryRunSecret(ctx context.Context, caller *kube.Clients, namespace string, plan *credentialPlan) error {
	secrets := caller.Clientset.CoreV1().Secrets(namespace)
	dryRun := []string{metav1.DryRunAll}
	var err error
	if plan.verb == client.VerbCreate {
		_, err = secrets.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{GenerateName: plan.secret + "-"}, Type: corev1.SecretTypeOpaque}, metav1.CreateOptions{DryRun: dryRun})
	} else {
		_, err = secrets.Update(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: plan.secret, Namespace: namespace}, Type: corev1.SecretTypeOpaque}, metav1.UpdateOptions{DryRun: dryRun})
	}
	switch {
	case err == nil:
		return nil
	case apierrors.IsForbidden(err):
		return fmt.Errorf("%w: entering %s needs an organization admin: you may not %s Secrets in namespace %s, so no page was opened and nothing was written", apperr.ErrForbidden, valueWords(plan), plan.verb, namespace)
	case apierrors.IsNotFound(err):
		return fmt.Errorf("%w: Secret %s does not exist in namespace %s: leave out rotate to enter a new key", apperr.ErrNotFound, plan.secret, namespace)
	}
	return kubeError(err, plan.verb+" Secret "+namespace+"/"+plan.secret)
}

// refuseMissingSecret refuses an existing Secret that does not exist, when a
// dry-run create as the person tells: AlreadyExists says it does, and a
// person who may not create Secrets is left to the connector's admission.
func (s *Service) refuseMissingSecret(ctx context.Context, caller *kube.Clients, namespace, name string) error {
	_, err := caller.Clientset.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name}, Type: corev1.SecretTypeOpaque}, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	if err == nil {
		return fmt.Errorf("%w: Secret %s does not exist in namespace %s: leave out credential.secret to enter a new key", apperr.ErrInvalid, name, namespace)
	}
	return nil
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

// callbackURL is the redirect URI an OAuth client of a connector of
// namespace registers: muster's callback of its own namespace, or the
// namespace's own (muster's OAuthProxyNamespaceCallbackPath).
func (s *Service) callbackURL(namespace string, cred connector.Credential) string {
	if cred.Type != connector.CredentialOAuthClient || s.credentials.MusterURL == "" {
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

// valueWords names the value a person enters for plan.
func valueWords(plan *credentialPlan) string {
	what := "the API key of header " + plan.cred.Header
	if plan.cred.Type == connector.CredentialOAuthClient {
		what = "the OAuth client's ID and secret"
	}
	if plan.verb == client.VerbUpdate {
		return "a new value of Secret " + plan.secret + " (" + what + ")"
	}
	return what
}

// callbackWords asks for the redirect URI's registration, when there is one.
func callbackWords(view *CredentialResult) string {
	if view.CallbackURL == "" {
		return ""
	}
	return " (register " + view.CallbackURL + " as the client's callback URL at the authorization server first)"
}

// reconnectWords says who sends a rotated value.
func reconnectWords(plan *credentialPlan) string {
	if plan.verb != client.VerbUpdate {
		return ""
	}
	return fmt.Sprintf("; every connector naming it sends the new value from its next connection (%d other)", len(plan.others))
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
		return fmt.Errorf("%w: %s; call again with another requestId to start over", apperr.ErrConflict, detail)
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
		switch status.State {
		case client.StateComplete:
			return true
		case client.StatePending, client.StateSaving:
		default:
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

// deletedSecrets are the Secrets that a delete of stored deletes with it:
// those of its namespace it names that credential-api wrote for a connector
// (connector.CredentialPrefix) and that no other connector of the namespace
// names, listed as the caller. kept says why none goes when the caller may
// not list the connectors.
func (s *Service) deletedSecrets(ctx context.Context, caller *kube.Clients, stored *unstructured.Unstructured) (secrets []string, kept string, err error) {
	spec, _, _ := unstructured.NestedMap(stored.Object, "spec")
	for _, ref := range connector.References(spec) {
		if strings.HasPrefix(ref.Secret, connector.CredentialPrefix) && !slices.Contains(secrets, ref.Secret) {
			secrets = append(secrets, ref.Secret)
		}
	}
	if len(secrets) == 0 {
		return nil, "", nil
	}
	list, err := caller.Dynamic.Resource(connector.GVR).Namespace(stored.GetNamespace()).List(ctx, metav1.ListOptions{})
	if apierrors.IsForbidden(err) {
		return nil, fmt.Sprintf("Secrets %s stay: you may not list the connectors of %s, so it is unknown whether another one names them", strings.Join(secrets, ", "), stored.GetNamespace()), nil
	}
	if err != nil {
		return nil, "", kubeError(err, "list the connectors of "+stored.GetNamespace())
	}
	for i := range list.Items {
		other := &list.Items[i]
		if other.GetName() == stored.GetName() {
			continue
		}
		otherSpec, _, _ := unstructured.NestedMap(other.Object, "spec")
		secrets = slices.DeleteFunc(secrets, func(secret string) bool { return connector.NamesSecret(otherSpec, secret) })
	}
	slices.Sort(secrets)
	return secrets, "", nil
}

// deleteSecrets deletes secrets of namespace as the caller; a Secret that is
// gone already is skipped.
func deleteSecrets(ctx context.Context, caller *kube.Clients, namespace string, secrets []string, dryRun []string) ([]string, error) {
	var deleted []string
	for _, name := range secrets {
		err := caller.Clientset.CoreV1().Secrets(namespace).Delete(ctx, name, metav1.DeleteOptions{DryRun: dryRun})
		switch {
		case apierrors.IsNotFound(err):
			continue
		case apierrors.IsForbidden(err):
			return nil, fmt.Errorf("%w: deleting the connector deletes Secret %s, which no other connector names, and you may not delete Secrets in namespace %s: ask an organization admin; nothing was deleted", apperr.ErrForbidden, name, namespace)
		case err != nil:
			return nil, kubeError(err, "delete Secret "+namespace+"/"+name)
		}
		deleted = append(deleted, name)
	}
	return deleted, nil
}
