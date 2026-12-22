package service

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/giantswarm/credential-api/client"
	"github.com/giantswarm/mcp-oauth/handler"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apiserver/pkg/authorization/authorizer"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/connector"
	"github.com/giantswarm/connector-manager/internal/gitops"
)

const ReplaceCredentialTool = "replace_connector_credential"

func (s *Service) ReplaceCredential(ctx context.Context, write Write) (_ *Result, err error) {
	defer func() { s.audit(ctx, ReplaceCredentialTool, write, err) }()
	write, err = s.prepare(write)
	if err != nil {
		return nil, err
	}
	if write.Organization == "" || !strings.HasPrefix(write.Name, connector.CredentialPrefix) || len(validation.IsDNS1123Subdomain(write.Name)) != 0 {
		return nil, fmt.Errorf("%w: choose a managed connector credential in an organization", apperr.ErrInvalid)
	}
	if s.credentials.API == nil {
		return nil, fmt.Errorf("%w: credential-api is not configured", apperr.ErrUnsupported)
	}
	caller, err := s.clients.Caller(ctx)
	if err != nil {
		return nil, err
	}
	write.Namespace, err = s.ownerNamespace(ctx, caller, write.Owner)
	if err != nil {
		return nil, err
	}
	allowed, err := s.allowed(ctx, caller, authorizer.AttributesRecord{Namespace: write.Namespace, Resource: "secrets", Verb: "update", Name: write.Name, ResourceRequest: true})
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, fmt.Errorf("%w: you may not update Secret %s in %s", apperr.ErrForbidden, write.Name, write.Namespace)
	}
	if err := s.authorize(ctx, caller, write.Namespace, "", "list"); err != nil {
		return nil, err
	}
	objects, err := caller.Dynamic.Resource(connector.GVR).Namespace(write.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, kubeError(ctx, err, "list connector credential consumers")
	}
	fields, consumers, err := rotationFields(objects.Items, write.Name)
	if err != nil {
		return nil, err
	}
	if err := refuseOtherCredentialConsumers(ctx, caller, write.Namespace, write.Name); err != nil {
		return nil, err
	}
	for i := range objects.Items {
		obj := &objects.Items[i]
		if !slices.ContainsFunc(consumers, func(consumer client.Consumer) bool { return consumer.Name == obj.GetName() }) {
			continue
		}
		if err := s.authorize(ctx, caller, write.Namespace, obj.GetName(), "update"); err != nil {
			return nil, err
		}
		if write.Mode == ModeApply {
			applied, err := gitops.Applying(ctx, s.clients.Own().Dynamic, obj)
			if err != nil {
				return nil, err
			}
			if applied.Owner != nil {
				return nil, gitops.LiveRefusal(ctx, s.clients.Own().Dynamic, applied, write.Namespace, obj.GetName())
			}
		}
	}
	_, err = caller.Clientset.CoreV1().Secrets(write.Namespace).Update(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: write.Name, Namespace: write.Namespace}, Type: corev1.SecretTypeOpaque,
	}, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: Secret %s is missing from %s", apperr.ErrNotFound, write.Name, write.Namespace)
		}
		return nil, kubeError(ctx, err, "dry-run the credential update")
	}

	var target *gitops.CredentialTarget
	if write.Mode == ModeCommit {
		target, err = s.committer.CredentialTarget(ctx, write.Namespace, write.Name, fields.Required)
		if err != nil {
			return nil, err
		}
	}
	result := &Result{Mode: write.Mode, DryRun: write.DryRun, Credential: &CredentialResult{SecretName: write.Name}}
	if write.DryRun {
		result.Next = "Run without dryRun to enter the replacement through credential-api"
		return result, nil
	}
	user, ok := handler.UserInfoFromContext(ctx)
	if !ok || user == nil || user.Issuer == "" || user.ID == "" || user.IsOBO() {
		return nil, fmt.Errorf("%w: entering a credential needs your own sign-in", apperr.ErrForbidden)
	}
	id, err := credentialRequestID(ctx, user.Issuer, user.ID, write.Name)
	if err != nil {
		return nil, err
	}
	request := client.Request{
		RequestID: id, Person: client.Person{Issuer: user.Issuer, Subject: user.ID},
		Namespace: write.Namespace, Name: write.Name, Mode: write.Mode, Verb: client.VerbUpdate,
		Fields: fields, Consumers: consumers, Description: "Replace the shared connector credential.",
	}
	if target != nil {
		request.Recipients = target.Recipients
		request.Description += " Git revision: " + target.Revision
	}
	status, err := s.credentials.API.Open(ctx, request)
	if err != nil {
		return nil, credentialAPIError(err)
	}
	switch {
	case isTrue(status, client.ConditionDenied):
		return nil, fmt.Errorf("%w: credential replacement was cancelled", apperr.ErrConflict)
	case hasStatus(status, client.ConditionComplete, client.ConditionUnknown):
		return nil, fmt.Errorf("%w: credential-api cannot confirm the replacement", apperr.ErrConflict)
	case !isTrue(status, client.ConditionComplete):
		result.Pending = true
		result.Credential.Elicitation = &Elicitation{Mode: ElicitationModeURL, ElicitationID: status.ID, URL: status.URL, Message: "Enter the replacement on credential-api's page."}
		return result, nil
	}
	if status.Name != write.Name {
		return nil, fmt.Errorf("%w: credential-api returned another Secret", apperr.ErrConflict)
	}
	if target == nil {
		result.Next = "The shared connector credential was saved. Restart any open connections to use the replacement."
		return result, nil
	}
	status, err = s.credentials.API.Status(ctx, status.ID)
	if err != nil {
		return nil, credentialAPIError(err)
	}
	if status.Name != write.Name {
		return nil, fmt.Errorf("%w: credential-api returned another Secret", apperr.ErrConflict)
	}
	encrypted, err := committedFile(request, status)
	if err != nil {
		return nil, err
	}
	result.Commit, err = s.committer.ReplaceCredential(ctx, target, write.Name, id, encrypted)
	if err != nil {
		return nil, err
	}
	result.Next = "Review and merge the pull request. After Flux applies it, restart any open connections to use the replacement."
	return result, nil
}

func rotationFields(objects []unstructured.Unstructured, secret string) (client.Fields, []client.Consumer, error) {
	fields := client.Fields{Type: "object", Properties: map[string]client.Field{}}
	consumers := []client.Consumer{}
	roles := map[string]string{}
	for i := range objects {
		obj := &objects[i]
		usesSecret := false
		for _, reference := range connector.CredentialReferences(obj) {
			if reference.Secret != secret {
				continue
			}
			if connector.IsPlatformServer(obj) || reference.Role == connector.CredentialExchange {
				return fields, nil, fmt.Errorf("%w: %s belongs to a platform or token-exchange connector", apperr.ErrConflict, secret)
			}
			if existing := roles[reference.Key]; existing != "" && existing != reference.Role {
				return fields, nil, fmt.Errorf("%w: the connectors use key %s for different purposes", apperr.ErrConflict, reference.Key)
			}
			usesSecret = true
			roles[reference.Key] = reference.Role
		}
		if usesSecret {
			consumers = append(consumers, client.Consumer{Kind: connector.Kind, Name: obj.GetName()})
		}
	}
	if len(consumers) == 0 {
		return fields, nil, fmt.Errorf("%w: no connector uses Secret %s", apperr.ErrNotFound, secret)
	}
	titles := map[string]string{
		connector.CredentialHeader: "API key", connector.CredentialClientID: "Client ID", connector.CredentialClientSecret: "Client secret",
	}
	fields.Required = slices.Sorted(maps.Keys(roles))
	for _, key := range fields.Required {
		fields.Properties[key] = client.Field{Type: "string", Title: titles[roles[key]], WriteOnly: true, MinLength: 1}
	}
	slices.SortFunc(consumers, func(a, b client.Consumer) int { return strings.Compare(a.Name, b.Name) })
	return fields, consumers, nil
}
