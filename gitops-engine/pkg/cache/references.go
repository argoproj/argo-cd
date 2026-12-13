package cache

import (
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
)

// mightHaveInferredOwner returns true of given resource might have inferred owners
func mightHaveInferredOwner(r *Resource) bool {
	// Kind first: it's a plain comparison, while the group has to be parsed out of the API version.
	return r.Ref.Kind == kube.PersistentVolumeClaimKind && r.Ref.GroupVersionKind().Group == ""
}

func (c *store) resolveResourceReferences(un *unstructured.Unstructured) ([]metav1.OwnerReference, func(kube.ResourceKey) bool) {
	var isInferredParentOf func(_ kube.ResourceKey) bool
	ownerRefs := un.GetOwnerReferences()
	gvk := un.GroupVersionKind()

	switch {
	// Special case for endpoint. Remove after https://github.com/kubernetes/kubernetes/issues/28483 is fixed
	case gvk.Group == "" && gvk.Kind == kube.EndpointsKind && len(ownerRefs) == 0:
		ownerRefs = append(ownerRefs, metav1.OwnerReference{
			Name:       un.GetName(),
			Kind:       kube.ServiceKind,
			APIVersion: "v1",
		})

	// Special case for Operator Lifecycle Manager ClusterServiceVersion:
	case gvk.Group == "operators.coreos.com" && gvk.Kind == "ClusterServiceVersion":
		if operatorGroup := un.GetAnnotations()["olm.operatorGroup"]; operatorGroup != "" {
			ownerRefs = append(ownerRefs, metav1.OwnerReference{
				Name:       operatorGroup,
				Kind:       "OperatorGroup",
				APIVersion: "operators.coreos.com/v1",
			})
		}

	// Edge case: consider auto-created service account tokens as a child of service account objects
	case gvk.Kind == kube.SecretKind && gvk.Group == "":
		if yes, ref := isServiceAccountTokenSecret(un); yes {
			ownerRefs = append(ownerRefs, ref)
		}

	case (gvk.Group == "apps" || gvk.Group == "extensions") && gvk.Kind == kube.StatefulSetKind:
		if refs, err := isStatefulSetChild(un); err != nil {
			c.log.Error(err, fmt.Sprintf("Failed to extract StatefulSet %s/%s PVC references", un.GetNamespace(), un.GetName()))
		} else {
			isInferredParentOf = refs
		}
	}

	return ownerRefs, isInferredParentOf
}

func isStatefulSetChild(un *unstructured.Unstructured) (func(kube.ResourceKey) bool, error) {
	templates, _, err := unstructured.NestedFieldNoCopy(un.Object, "spec", "volumeClaimTemplates")
	if err != nil {
		return nil, fmt.Errorf("failed to read statefulset volume claim templates: %w", err)
	}
	templateList, _ := templates.([]any)
	if len(templateList) == 0 {
		// Nothing to infer. A nil matcher also spares updateIndexes from checking every resource
		// of the namespace against this StatefulSet on each of its events.
		return nil, nil
	}

	// A StatefulSet's PVCs are named <template>-<statefulset>-<ordinal>. Build the part before the
	// ordinal once per template here, so matching a key is a suffix comparison.
	// Capture only these strings rather than un itself: this closure is retained for the lifetime
	// of the cached Resource, and capturing un would keep the whole StatefulSet manifest alive with it.
	name := un.GetName()
	suffixes := make([]string, 0, len(templateList))
	for _, template := range templateList {
		templateMap, _ := template.(map[string]any)
		templateName, _, _ := unstructured.NestedString(templateMap, "metadata", "name")
		suffixes = append(suffixes, templateName+"-"+name+"-")
	}
	return func(key kube.ResourceKey) bool {
		if key.Kind != kube.PersistentVolumeClaimKind || key.Group != "" {
			return false
		}
		withoutOrdinal := strings.TrimRight(key.Name, "0123456789")
		if len(withoutOrdinal) == len(key.Name) {
			return false // no ordinal
		}
		for _, suffix := range suffixes {
			if strings.HasSuffix(withoutOrdinal, suffix) {
				return true
			}
		}
		return false
	}, nil
}

func isServiceAccountTokenSecret(un *unstructured.Unstructured) (bool, metav1.OwnerReference) {
	ref := metav1.OwnerReference{
		APIVersion: "v1",
		Kind:       kube.ServiceAccountKind,
	}

	if typeVal, ok, err := unstructured.NestedString(un.Object, "type"); !ok || err != nil || typeVal != "kubernetes.io/service-account-token" {
		return false, ref
	}

	annotations := un.GetAnnotations()
	if annotations == nil {
		return false, ref
	}

	id, okId := annotations["kubernetes.io/service-account.uid"]
	name, okName := annotations["kubernetes.io/service-account.name"]
	if okId && okName {
		ref.Name = name
		ref.UID = types.UID(id)
	}
	return ref.Name != "" && ref.UID != "", ref
}
