package admin

import (
	"testing"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/argoproj/argo-cd/v3/common"
)

func createArgoCDCmdParamsCM(data map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      "argocd-cmd-params-cm",
				"namespace": "argocd",
			},
			"data": data,
		},
	}
}

func TestGetAdditionalNamespaces(t *testing.T) {
	testCases := []struct {
		CmdParamsKeys map[string]any
		expected      argocdAdditionalNamespaces
		description   string
	}{
		{
			description:   "empty configmap should return no additional namespaces",
			CmdParamsKeys: map[string]any{},
			expected:      argocdAdditionalNamespaces{applicationNamespaces: []string{}, applicationsetNamespaces: []string{}},
		},
		{
			description:   "empty strings in respective keys in cm shoud return empty namespace list",
			CmdParamsKeys: map[string]any{applicationsetNamespacesCmdParamsKey: "", applicationNamespacesCmdParamsKey: ""},
			expected:      argocdAdditionalNamespaces{applicationNamespaces: []string{}, applicationsetNamespaces: []string{}},
		},
		{
			description:   "when only one of the keys in the cm is set only correct respective list of namespaces should be returned",
			CmdParamsKeys: map[string]any{applicationNamespacesCmdParamsKey: "foo, bar*"},
			expected:      argocdAdditionalNamespaces{applicationsetNamespaces: []string{}, applicationNamespaces: []string{"foo", "bar*"}},
		},
		{
			description:   "when only one of the keys in the cm is set only correct respective list of namespaces should be returned",
			CmdParamsKeys: map[string]any{applicationsetNamespacesCmdParamsKey: "foo, bar*"},
			expected:      argocdAdditionalNamespaces{applicationNamespaces: []string{}, applicationsetNamespaces: []string{"foo", "bar*"}},
		},
		{
			description:   "whitespaces are removed for both multiple and single namespace",
			CmdParamsKeys: map[string]any{applicationNamespacesCmdParamsKey: "  bar    ", applicationsetNamespacesCmdParamsKey: " foo , bar*  "},
			expected:      argocdAdditionalNamespaces{applicationNamespaces: []string{"bar"}, applicationsetNamespaces: []string{"foo", "bar*"}},
		},
	}

	for _, c := range testCases {
		fakeDynClient := dynfake.NewSimpleDynamicClient(runtime.NewScheme(), createArgoCDCmdParamsCM(c.CmdParamsKeys))

		argoCDClientsets := &argoCDClientsets{
			configMaps: fakeDynClient.Resource(configMapResource).Namespace("argocd"),
		}

		result, err := getAdditionalNamespaces(t.Context(), argoCDClientsets.configMaps)
		require.NoError(t, err)
		assert.Equal(t, c.expected, *result)
	}

	t.Run("missing argocd-cmd-params-cm should return a not found error", func(t *testing.T) {
		fakeDynClient := dynfake.NewSimpleDynamicClient(runtime.NewScheme())
		configMaps := fakeDynClient.Resource(configMapResource).Namespace("argocd")

		_, err := getAdditionalNamespaces(t.Context(), configMaps)

		require.True(t, apierrors.IsNotFound(err), "expected not found error, got %v", err)
	})

	t.Run("failure to read argocd-cmd-params-cm should return an error", func(t *testing.T) {
		fakeDynClient := dynfake.NewSimpleDynamicClient(runtime.NewScheme())
		fakeDynClient.PrependReactor("get", "configmaps", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, common.ArgoCDCmdParamsConfigMapName, nil)
		})
		configMaps := fakeDynClient.Resource(configMapResource).Namespace("argocd")

		_, err := getAdditionalNamespaces(t.Context(), configMaps)

		require.True(t, apierrors.IsForbidden(err), "expected forbidden error, got %v", err)
	})
}

func captureWarnings(t *testing.T) *logtest.Hook {
	t.Helper()
	hook := logtest.NewGlobal()
	origLevel := logrus.GetLevel()
	logrus.SetLevel(logrus.WarnLevel)
	t.Cleanup(func() {
		logrus.SetLevel(origLevel)
		logrus.StandardLogger().ReplaceHooks(logrus.LevelHooks{})
	})
	return hook
}

func configMapsWithoutCmdParams() dynamic.ResourceInterface {
	return dynfake.NewSimpleDynamicClient(runtime.NewScheme()).Resource(configMapResource).Namespace("argocd")
}

func TestResolveAdditionalNamespaces(t *testing.T) {
	t.Run("export continues with the control plane namespace when argocd-cmd-params-cm is missing", func(t *testing.T) {
		hook := captureWarnings(t)

		result, err := resolveAdditionalNamespaces(t.Context(), configMapsWithoutCmdParams(), resolveNamespacesOptions{allowMissingConfigMap: true})

		require.NoError(t, err)
		assert.Equal(t, argocdAdditionalNamespaces{applicationNamespaces: []string{}, applicationsetNamespaces: []string{}}, *result)
		entry := hook.LastEntry()
		require.NotNil(t, entry)
		assert.Equal(t, logrus.WarnLevel, entry.Level)
		assert.Contains(t, entry.Message, common.ArgoCDCmdParamsConfigMapName)
		assert.Contains(t, entry.Message, "Applications and ApplicationSets")
		assert.Contains(t, entry.Message, "--application-namespaces")
		assert.Contains(t, entry.Message, "--applicationset-namespaces")
	})

	t.Run("export warns only about the kind that fell back to the control plane namespace", func(t *testing.T) {
		hook := captureWarnings(t)

		result, err := resolveAdditionalNamespaces(t.Context(), configMapsWithoutCmdParams(), resolveNamespacesOptions{
			applicationNamespaces: []string{"team-*"},
			allowMissingConfigMap: true,
		})

		require.NoError(t, err)
		assert.Equal(t, argocdAdditionalNamespaces{applicationNamespaces: []string{"team-*"}, applicationsetNamespaces: []string{}}, *result)
		entry := hook.LastEntry()
		require.NotNil(t, entry)
		assert.Contains(t, entry.Message, "ApplicationSets")
		assert.NotContains(t, entry.Message, "Applications and")
		assert.Contains(t, entry.Message, "--applicationset-namespaces")
		assert.NotContains(t, entry.Message, "--application-namespaces")
	})

	t.Run("import fails with a hint when argocd-cmd-params-cm is missing", func(t *testing.T) {
		_, err := resolveAdditionalNamespaces(t.Context(), configMapsWithoutCmdParams(), resolveNamespacesOptions{allowMissingConfigMap: false})

		require.True(t, apierrors.IsNotFound(err), "expected not found error, got %v", err)
		assert.Contains(t, err.Error(), "--application-namespaces")
		assert.Contains(t, err.Error(), "--applicationset-namespaces")
	})

	t.Run("both namespace flags skip the argocd-cmd-params-cm lookup", func(t *testing.T) {
		result, err := resolveAdditionalNamespaces(t.Context(), configMapsWithoutCmdParams(), resolveNamespacesOptions{
			applicationNamespaces:    []string{"apps-*"},
			applicationsetNamespaces: []string{"appsets-*"},
			allowMissingConfigMap:    false,
		})

		require.NoError(t, err)
		assert.Equal(t, argocdAdditionalNamespaces{applicationNamespaces: []string{"apps-*"}, applicationsetNamespaces: []string{"appsets-*"}}, *result)
	})

	t.Run("namespaces not given on the command line come from argocd-cmd-params-cm", func(t *testing.T) {
		configMaps := dynfake.NewSimpleDynamicClient(runtime.NewScheme(), createArgoCDCmdParamsCM(map[string]any{
			applicationNamespacesCmdParamsKey:    "from-cm",
			applicationsetNamespacesCmdParamsKey: "sets-from-cm",
		})).Resource(configMapResource).Namespace("argocd")

		result, err := resolveAdditionalNamespaces(t.Context(), configMaps, resolveNamespacesOptions{applicationNamespaces: []string{"from-flag"}})

		require.NoError(t, err)
		assert.Equal(t, argocdAdditionalNamespaces{applicationNamespaces: []string{"from-flag"}, applicationsetNamespaces: []string{"sets-from-cm"}}, *result)
	})

	t.Run("failure to read argocd-cmd-params-cm is returned for export too", func(t *testing.T) {
		fakeDynClient := dynfake.NewSimpleDynamicClient(runtime.NewScheme())
		fakeDynClient.PrependReactor("get", "configmaps", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, common.ArgoCDCmdParamsConfigMapName, nil)
		})
		configMaps := fakeDynClient.Resource(configMapResource).Namespace("argocd")

		_, err := resolveAdditionalNamespaces(t.Context(), configMaps, resolveNamespacesOptions{allowMissingConfigMap: true})

		require.True(t, apierrors.IsForbidden(err), "expected forbidden error, got %v", err)
	})
}

func Test_isArgoCDConfigMap(t *testing.T) {
	for name, expected := range map[string]bool{
		common.ArgoCDConfigMapName:           true,
		common.ArgoCDRBACConfigMapName:       true,
		common.ArgoCDKnownHostsConfigMapName: true,
		common.ArgoCDTLSCertsConfigMapName:   true,
		common.ArgoCDClusterCAConfigMapName:  true,
		"kube-root-ca.crt":                   false,
		"my-app-config":                      false,
		"":                                   false,
	} {
		assert.Equal(t, expected, isArgoCDConfigMap(name), name)
	}
}
