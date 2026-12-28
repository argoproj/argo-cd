package conversion

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	v1alpha1Version = "argoproj.io/v1alpha1"
	v1beta1Version  = "argoproj.io/v1beta1"
)

func v1alpha1AppWithSpec(spec string) []byte {
	return []byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"Application","metadata":{"name":"app","namespace":"argocd"},"spec":` + spec + `}`)
}

func specOf(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var obj map[string]any
	require.NoError(t, json.Unmarshal(raw, &obj))
	spec, ok := obj["spec"].(map[string]any)
	require.True(t, ok)
	return spec
}

// The API server converts the stored v1alpha1 object to v1beta1 and back on every v1beta1 status write, so the round
// trip must leave the stored spec exactly as the user wrote it.
func TestConvertObject_RoundTripKeepsEmptySpecFields(t *testing.T) {
	const destination = `"project":"default","destination":{"server":"https://kubernetes.default.svc","namespace":""}`

	for name, spec := range map[string]string{
		"source hydrator": `{` + destination + `,"sourceHydrator":{"drySource":{"repoURL":"https://example.com/repo","path":"app","targetRevision":"HEAD","helm":{"valueFiles":[]}},"syncSource":{"targetBranch":"env/test","path":"out"}}}`,
		"single source":   `{` + destination + `,"source":{"repoURL":"https://example.com/repo","path":"","helm":{"valueFiles":[],"skipCrds":false,"parameters":[{"name":"a","value":""}]}}}`,
		"multiple sources": `{` + destination + `,"sources":[
			{"repoURL":"https://example.com/one","path":"one","kustomize":{"images":[]}},
			{"repoURL":"https://example.com/two","path":"two","directory":{"recurse":false}}]}`,
		"source and sources": `{` + destination + `,
			"source":{"repoURL":"https://example.com/one","path":"one","helm":{"valueFiles":[]}},
			"sources":[{"repoURL":"https://example.com/one","path":"one","helm":{"valueFiles":[]}}]}`,
		"empty lists":         `{` + destination + `,"source":{"repoURL":"https://example.com/repo","path":"app"},"info":[],"ignoreDifferences":[{"kind":"Deployment","group":"","jsonPointers":[]}]}`,
		"sync policy":         `{` + destination + `,"source":{"repoURL":"https://example.com/repo","path":"app"},"syncPolicy":{"automated":{},"syncOptions":["Validate=false"],"managedNamespaceMetadata":{"labels":{}},"retry":{"limit":0}}}`,
		"empty sync options":  `{` + destination + `,"source":{"repoURL":"https://example.com/repo","path":"app"},"syncPolicy":{"syncOptions":[]}}`,
		"nothing is empty":    `{"project":"default","destination":{"name":"in-cluster"},"source":{"repoURL":"https://example.com/repo","path":"app"}}`,
		"number above 2^53":   `{` + destination + `,"source":{"repoURL":"https://example.com/repo","path":"app"},"info":[],"revisionHistoryLimit":9007199254740993}`,
		"no sync options set": `{` + destination + `,"source":{"repoURL":"https://example.com/repo","path":"app"},"syncPolicy":{"automated":{"prune":false}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			original := v1alpha1AppWithSpec(spec)

			beta, err := NewHandler().convertObject(original, v1beta1Version)
			require.NoError(t, err)
			restored, err := NewHandler().convertObject(beta, v1alpha1Version)
			require.NoError(t, err)

			var want, got struct {
				Metadata map[string]any  `json:"metadata"`
				Spec     json.RawMessage `json:"spec"`
			}
			require.NoError(t, json.Unmarshal(original, &want))
			require.NoError(t, json.Unmarshal(restored, &got))
			assert.JSONEq(t, string(want.Spec), string(got.Spec))
			assert.Equal(t, want.Metadata, got.Metadata, "conversion annotations must not reach the stored object")
			if name == "number above 2^53" {
				assert.Contains(t, string(got.Spec), "9007199254740993")
			}
		})
	}
}

// Fields that a v1beta1 client removes or sets must not be undone.
func TestConvertObject_KeepsV1beta1Edits(t *testing.T) {
	original := v1alpha1AppWithSpec(`{"project":"default","destination":{"server":"https://kubernetes.default.svc"},"info":[],
		"source":{"repoURL":"https://example.com/repo","path":"app","helm":{"valueFiles":[]}},"syncPolicy":{"syncOptions":[]}}`)
	raw, err := NewHandler().convertObject(original, v1beta1Version)
	require.NoError(t, err)

	var beta map[string]any
	require.NoError(t, json.Unmarshal(raw, &beta))
	spec := beta["spec"].(map[string]any)
	require.Contains(t, spec, "info")
	delete(spec, "info")
	source := spec["sources"].([]any)[0].(map[string]any)
	require.Contains(t, source, "helm")
	delete(source, "helm")
	spec["syncPolicy"].(map[string]any)["syncOptions"] = map[string]any{"createNamespace": true}
	edited, err := json.Marshal(beta)
	require.NoError(t, err)

	restored, err := NewHandler().convertObject(edited, v1alpha1Version)
	require.NoError(t, err)

	assert.Equal(t, map[string]any{
		"project":     "default",
		"destination": map[string]any{"server": "https://kubernetes.default.svc"},
		"source":      map[string]any{"repoURL": "https://example.com/repo", "path": "app"},
		"syncPolicy":  map[string]any{"syncOptions": []any{"CreateNamespace=true"}},
	}, specOf(t, restored))
}
