package diff

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

func TestUnifiedDiff(t *testing.T) {
	item := &v1alpha1.ResourceDiff{
		Group: "apps", Kind: "Deployment", Namespace: "prod", Name: "api",
		NormalizedLiveState: `{"spec":{"replicas":2},"kind":"Deployment","apiVersion":"apps/v1"}`,
		PredictedLiveState:  `{"apiVersion":"apps/v1","kind":"Deployment","spec":{"replicas":3}}`,
	}
	text, change, err := UnifiedDiff(item, false, nil)
	require.NoError(t, err)
	assert.Equal(t, "modified", change)
	assert.Equal(t, "--- a/apps/Deployment/prod/api\n+++ b/apps/Deployment/prod/api\n@@ -2,3 +2,3 @@\n kind: Deployment\n spec:\n-  replicas: 2\n+  replicas: 3\n", text)
	full, _, err := UnifiedDiff(item, true, nil)
	require.NoError(t, err)
	assert.Contains(t, full, "@@ -1,4 +1,4 @@\n apiVersion: apps/v1\n")
	item.PredictedLiveState = `{"kind":"Deployment","apiVersion":"apps/v1","spec":{"replicas":2}}`
	text, _, err = UnifiedDiff(item, false, nil)
	require.NoError(t, err)
	assert.Empty(t, text)
}

func TestUnifiedDiffOneSided(t *testing.T) {
	for _, tc := range []struct{ live, predicted, change, hunk string }{
		{"null", `{"kind":"Service"}`, "missing-live", "@@ -0,0 +1 @@\n+kind: Service\n"},
		{`{"kind":"Service"}`, "", "live-only", "@@ -1 +0,0 @@\n-kind: Service\n"},
		{"", "null", "", ""},
	} {
		item := &v1alpha1.ResourceDiff{Kind: "Service", Name: "api", NormalizedLiveState: tc.live, PredictedLiveState: tc.predicted}
		text, change, err := UnifiedDiff(item, false, nil)
		require.NoError(t, err)
		assert.Equal(t, tc.change, change)
		if tc.hunk == "" {
			assert.Empty(t, text)
		} else {
			assert.True(t, strings.HasSuffix(text, tc.hunk), text)
		}
	}
}

func TestUnifiedDiffMasksSecretPair(t *testing.T) {
	for _, annotation := range []string{`{"apiVersion":"v1","kind":"Secret","stringData":{"password":"old-private"}}`, `{"invalid":"old-private"`} {
		state := func(value string) string {
			data, err := json.Marshal(map[string]any{
				"kind": "Secret", "apiVersion": "v1",
				"data":       map[string]string{"token": value},
				"stringData": map[string]string{"password": "private"},
				"metadata": map[string]any{"annotations": map[string]string{
					"example.com/key": "private", "kubectl.kubernetes.io/last-applied-configuration": annotation,
				}},
			})
			require.NoError(t, err)
			return string(data)
		}
		for _, full := range []bool{false, true} {
			for _, pair := range [][2]string{{state("b2xk"), state("bmV3")}, {state("b2xk"), "null"}, {"null", state("bmV3")}} {
				item := &v1alpha1.ResourceDiff{Kind: "Secret", Name: "auth", NormalizedLiveState: pair[0], PredictedLiveState: pair[1]}
				text, _, err := UnifiedDiff(item, full, map[string]bool{"example.com/key": true})
				require.NoError(t, err)
				assert.Contains(t, text, "token: ++++++++")
				for _, secret := range []string{"private", "b2xk", "bmV3", "cHJpdmF0ZQ==", "b2xkLXByaXZhdGU="} {
					assert.NotContains(t, text, secret)
				}
			}
		}
	}
}

func BenchmarkUnifiedDiff(b *testing.B) {
	for _, n := range []int{10, 1000, 10000} {
		b.Run(fmt.Sprintf("fields-%d", n), func(b *testing.B) {
			fields := make(map[string]any, n)
			for i := range n {
				fields[fmt.Sprintf("field%05d", i)] = map[string]string{"type": "string", "description": "Repeated field description"}
			}
			live, _ := json.Marshal(fields)
			fields[fmt.Sprintf("field%05d", n/2)] = map[string]string{"type": "integer", "description": "Repeated field description"}
			predicted, _ := json.Marshal(fields)
			item := &v1alpha1.ResourceDiff{Kind: "CustomResourceDefinition", Name: "example", NormalizedLiveState: string(live), PredictedLiveState: string(predicted)}
			b.ReportAllocs()
			for b.Loop() {
				text, _, err := UnifiedDiff(item, false, nil)
				if err != nil || text == "" {
					b.Fatal("missing diff", err)
				}
				b.ReportMetric(float64(len(text)), "bytes/diff")
			}
		})
	}
}

func TestUnifiedDiffRejectsNestedLastAppliedSecret(t *testing.T) {
	wrap := func(applied string) string {
		t.Helper()
		state, err := json.Marshal(map[string]any{
			"apiVersion": "v1", "kind": "Secret",
			"metadata": map[string]any{"annotations": map[string]string{corev1.LastAppliedConfigAnnotation: applied}},
		})
		require.NoError(t, err)
		return string(state)
	}
	nested := wrap(wrap(`{"apiVersion":"v1","kind":"Secret","stringData":{"password":"test-canary"}}`))
	for _, full := range []bool{false, true} {
		for _, pair := range [][2]string{{nested, "null"}, {"null", nested}} {
			item := &v1alpha1.ResourceDiff{Kind: "Secret", Name: "example", NormalizedLiveState: pair[0], PredictedLiveState: pair[1]}
			text, _, err := UnifiedDiff(item, full, nil)
			assert.NotContains(t, text, "test-canary")
			assert.Empty(t, text)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "test-canary")
		}
	}
}

func TestUnifiedDiffInvalidSecret(t *testing.T) {
	for _, state := range []string{
		`{"kind":"Secret","data":"private"}`,
		`{"kind":"Secret","stringData":["private"]}`,
		`{"kind":"Secret","metadata":{"annotations":{"a":["private"]}}}`,
		`{"stringData":{"key":"private"}}`,
		`{"kind":"Secret","metadata":{"annotations":{"kubectl.kubernetes.io/last-applied-configuration":"{\"kind\":\"ConfigMap\",\"stringData\":{\"key\":\"private\"}}"}}}`,
	} {
		text, _, err := UnifiedDiff(&v1alpha1.ResourceDiff{Kind: "Secret", PredictedLiveState: state}, true, nil)
		require.Error(t, err)
		assert.Empty(t, text)
		assert.NotContains(t, err.Error(), "private")
	}
}

func TestUnifiedDiffLargeInteger(t *testing.T) {
	item := &v1alpha1.ResourceDiff{Kind: "Example", Name: "example", NormalizedLiveState: `{"id":9007199254740992}`, PredictedLiveState: `{"id":9007199254740993}`}
	text, _, err := UnifiedDiff(item, false, nil)
	require.NoError(t, err)
	assert.Contains(t, text, "-id: 9007199254740992\n+id: 9007199254740993\n")
	item.NormalizedLiveState = item.PredictedLiveState
	text, _, err = UnifiedDiff(item, false, nil)
	require.NoError(t, err)
	assert.Empty(t, text)
}

func BenchmarkUnifiedDiffUnchanged(b *testing.B) {
	state := `{"data":"` + strings.Repeat("x", 700000) + `"}`
	item := &v1alpha1.ResourceDiff{NormalizedLiveState: state, PredictedLiveState: state}
	b.ReportAllocs()
	for b.Loop() {
		if text, _, err := UnifiedDiff(item, false, nil); err != nil || text != "" {
			b.Fatal("unexpected diff", err)
		}
	}
}
