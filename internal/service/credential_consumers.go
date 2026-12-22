package service

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/connector"
	"github.com/giantswarm/connector-manager/internal/kube"
)

func refuseOtherCredentialConsumers(ctx context.Context, caller *kube.Clients, namespace, secret string) error {
	groups, err := caller.Discovery.ServerGroups()
	if err != nil {
		return kubeError(ctx, err, "discover credential consumer APIs")
	}
	for _, group := range groups.Groups {
		if group.Name != "api.kagent.dev" {
			continue
		}
		for _, resource := range []string{"modelconfigs", "egresspolicies", "remotemcpservers"} {
			for _, version := range group.Versions {
				gvr := schema.GroupVersionResource{Group: group.Name, Version: version.Version, Resource: resource}
				items, err := caller.Dynamic.Resource(gvr).Namespace(namespace).List(ctx, metav1.ListOptions{})
				if apierrors.IsNotFound(err) {
					continue
				}
				if err != nil {
					return kubeError(ctx, err, "list "+resource+" before replacing the connector credential")
				}
				for i := range items.Items {
					if referencesCredential(&items.Items[i], secret) {
						return fmt.Errorf("%w: %s %s also uses Secret %s", apperr.ErrConflict, items.Items[i].GetKind(), items.Items[i].GetName(), secret)
					}
				}
				break
			}
		}
	}
	return nil
}

func referencesCredential(object *unstructured.Unstructured, secret string) bool {
	switch object.GetKind() {
	case "ModelConfig":
		name, _, _ := unstructured.NestedString(object.Object, "spec", "apiKeySecret")
		return name == secret
	case "EgressPolicy":
		rules, _, _ := unstructured.NestedSlice(object.Object, "spec", "destinations")
		for _, rule := range rules {
			fields, _ := rule.(map[string]any)
			name, _, _ := unstructured.NestedString(fields, "authentication", "secretKeyRef", "name")
			if name == secret {
				return true
			}
		}
	case "RemoteMCPServer":
		for _, reference := range connector.CredentialReferences(object) {
			if reference.Secret == secret {
				return true
			}
		}
	}
	return false
}
