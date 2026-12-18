package diff

import (
	"encoding/json"
	"errors"
	"path"
	"strings"

	"github.com/pmezard/go-difflib/difflib"
	"gopkg.in/yaml.v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kubejson "k8s.io/apimachinery/pkg/util/json"

	enginediff "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/diff"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

// UnifiedDiff renders the controller's comparison, including one-sided resources
// for which Modified can be false. It never reads raw live or target manifests.
func UnifiedDiff(item *v1alpha1.ResourceDiff, full bool, sensitiveAnnotations map[string]bool) (string, string, error) {
	// Most resources are in sync. Avoid decoding and rendering identical objects.
	if item.NormalizedLiveState == item.PredictedLiveState {
		state := strings.TrimSpace(item.NormalizedLiveState)
		if state == "" || state == "null" || (strings.HasPrefix(state, "{") && json.Valid([]byte(state))) {
			return "", "", nil
		}
		return "", "", errors.New("invalid cached resource comparison")
	}
	live, err := comparisonObject(item.NormalizedLiveState)
	if err != nil {
		return "", "", err
	}
	predicted, err := comparisonObject(item.PredictedLiveState)
	if err != nil {
		return "", "", err
	}
	if live == nil && predicted == nil {
		return "", "", nil
	}

	// A rolling upgrade can leave comparisons produced by an older controller.
	// Mask the pair together to preserve changes in Secret values.
	if (item.Kind == kube.SecretKind && item.Group == "") || coreSecret(live) || coreSecret(predicted) {
		for _, obj := range []*unstructured.Unstructured{live, predicted} {
			if obj == nil {
				continue
			}
			if !validSecret(obj) {
				return "", "", errors.New("invalid Secret comparison")
			}
			// HideSecretData masks unparsable annotations. A parseable embedded
			// object must also be a Secret for stringData normalization to run.
			// The engine masks only one level of last-applied configuration.
			applied, _ := enginediff.GetLastAppliedConfigAnnotation(obj)
			if applied != nil && (!validSecret(applied) || applied.GetAnnotations()[corev1.LastAppliedConfigAnnotation] != "") {
				return "", "", errors.New("invalid last-applied Secret")
			}
		}
		predicted, live, err = enginediff.HideSecretData(predicted, live, sensitiveAnnotations)
		if err != nil {
			return "", "", errors.New("cannot mask Secret comparison")
		}
	}

	a, err := yamlLines(live)
	if err != nil {
		return "", "", err
	}
	b, err := yamlLines(predicted)
	if err != nil {
		return "", "", err
	}
	change := "modified"
	if live == nil {
		change = "missing-live"
	} else if predicted == nil {
		change = "live-only"
	}
	context := 2
	if full {
		context = max(len(a), len(b))
	}
	name := path.Join(item.Group, item.Kind, item.Namespace, item.Name)
	text, err := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A: a, B: b, FromFile: "a/" + name, ToFile: "b/" + name, Context: context,
	})
	return text, change, err
}

func comparisonObject(state string) (*unstructured.Unstructured, error) {
	if state == "" || state == "null" {
		return nil, nil
	}
	var obj unstructured.Unstructured
	if err := kubejson.Unmarshal([]byte(state), &obj.Object); err != nil {
		return nil, errors.New("invalid cached resource comparison")
	}
	if obj.Object == nil {
		return nil, nil
	}
	return &obj, nil
}

func coreSecret(obj *unstructured.Unstructured) bool {
	return obj != nil && obj.GetKind() == kube.SecretKind && obj.GroupVersionKind().Group == ""
}

func validSecret(obj *unstructured.Unstructured) bool {
	if !coreSecret(obj) {
		return false
	}
	for _, field := range []string{"data", "stringData"} {
		if value := obj.Object[field]; value != nil {
			if _, ok := value.(map[string]any); !ok {
				return false
			}
		}
	}
	_, _, err := unstructured.NestedStringMap(obj.Object, "metadata", "annotations")
	return err == nil
}

func yamlLines(obj *unstructured.Unstructured) ([]string, error) {
	if obj == nil {
		return nil, nil
	}
	data, err := yaml.Marshal(obj.Object)
	if err != nil {
		return nil, errors.New("cannot render resource comparison")
	}
	// difflib.SplitLines adds a phantom blank line to newline-terminated YAML.
	lines := strings.SplitAfter(string(data), "\n")
	return lines[:len(lines)-1], nil
}
