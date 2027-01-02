package settings

import (
	"context"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/settings"
)

const (
	testNamespace     = "default"
	resourceOverrides = `{
    "jsonPointers": [
        ""
    ],
    "jqPathExpressions": [
        ""
    ],
    "managedFieldsManagers": [
        ""
    ]
}`
)

func fixtures(ctx context.Context, data map[string]string) (*fake.Clientset, *settings.SettingsManager) {
	kubeClient := fake.NewClientset(&corev1.ConfigMap{
		Name:      common.ArgoCDConfigMapName,
		Namespace: testNamespace,
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
		Data: data,
	}, &corev1.Secret{
		Name:      "argocd-secret",
		Namespace: testNamespace,
		Data: map[string][]byte{
			"admin.password":   []byte("test"),
			"server.secretkey": []byte("test"),
		},
	})
	settingsManager := settings.NewSettingsManager(ctx, kubeClient, testNamespace)
	return kubeClient, settingsManager
}

func TestSettingsServer(t *testing.T) {
	t.Parallel()
	newServer := func(data map[string]string) *Server {
		_, settingsMgr := fixtures(t.Context(), data)
		return NewServer(settingsMgr, nil, nil, false, false, false, false)
	}

	t.Run("TestGetInstallationID", func(t *testing.T) {
		t.Parallel()
		settingsServer := newServer(map[string]string{
			"installationID": "1234567890",
		})
		resp, err := settingsServer.Get(t.Context(), nil)
		require.NoError(t, err)
		assert.Equal(t, "1234567890", resp.InstallationID)
	})

	t.Run("TestGetInstallationIDNotSet", func(t *testing.T) {
		t.Parallel()
		settingsServer := newServer(map[string]string{})
		resp, err := settingsServer.Get(t.Context(), nil)
		require.NoError(t, err)
		assert.Empty(t, resp.InstallationID)
	})

	t.Run("TestGetTrackingMethod", func(t *testing.T) {
		t.Parallel()
		settingsServer := newServer(map[string]string{
			"application.resourceTrackingMethod": "annotation+label",
		})
		resp, err := settingsServer.Get(t.Context(), nil)
		require.NoError(t, err)
		assert.Equal(t, "annotation+label", resp.TrackingMethod)
	})

	t.Run("TestGetAppLabelKey", func(t *testing.T) {
		t.Parallel()
		settingsServer := newServer(map[string]string{
			"application.instanceLabelKey": "instance",
		})
		resp, err := settingsServer.Get(t.Context(), nil)
		require.NoError(t, err)
		assert.Equal(t, "instance", resp.AppLabelKey)
	})

	t.Run("TestGetRollbackAwareAutoSyncEnabled", func(t *testing.T) {
		t.Parallel()
		settingsServer := newServer(map[string]string{
			"application.rollbackAwareAutoSyncEnabled": "true",
		})
		resp, err := settingsServer.Get(t.Context(), nil)
		require.NoError(t, err)
		assert.True(t, resp.RollbackAwareAutoSyncEnabled)
	})

	t.Run("TestGetRollbackAwareAutoSyncNotSet", func(t *testing.T) {
		t.Parallel()
		settingsServer := newServer(map[string]string{})
		resp, err := settingsServer.Get(t.Context(), nil)
		require.NoError(t, err)
		assert.False(t, resp.RollbackAwareAutoSyncEnabled)
	})

	t.Run("TestGetRollbackAwareAutoSyncInvalidValue", func(t *testing.T) {
		t.Parallel()
		settingsServer := newServer(map[string]string{
			"application.rollbackAwareAutoSyncEnabled": "not-a-bool",
		})
		resp, err := settingsServer.Get(t.Context(), nil)
		require.NoError(t, err)
		assert.False(t, resp.RollbackAwareAutoSyncEnabled)
	})

	t.Run("TestGetLoginButtonTextNotLoggedIn", func(t *testing.T) {
		t.Parallel()
		settingsServer := newServer(map[string]string{
			"ui.loginButtonText": "Sign in with SSO",
		})
		resp, err := settingsServer.Get(t.Context(), nil)
		require.NoError(t, err)
		assert.Equal(t, "Sign in with SSO", resp.UiLoginButtonText)
	})

	t.Run("TestGetSSOAutoLoginNotLoggedIn", func(t *testing.T) {
		t.Parallel()
		settingsServer := newServer(map[string]string{
			"sso.autoLogin": "true",
		})
		resp, err := settingsServer.Get(t.Context(), nil)
		require.NoError(t, err)
		assert.True(t, resp.SsoAutoLogin)
	})

	t.Run("TestGetSSOAutoLoginDisabledByDefault", func(t *testing.T) {
		t.Parallel()
		settingsServer := newServer(map[string]string{})
		resp, err := settingsServer.Get(t.Context(), nil)
		require.NoError(t, err)
		assert.False(t, resp.SsoAutoLogin)
	})

	t.Run("TestGetResourceOverridesNotLoggedIn", func(t *testing.T) {
		t.Parallel()
		settingsServer := newServer(map[string]string{
			"resource.customizations.ignoreResourceUpdates.all": resourceOverrides,
		})
		resp, err := settingsServer.Get(t.Context(), nil)
		require.NoError(t, err)
		assert.Nil(t, resp.ResourceOverrides)
	})

	t.Run("TestGetResourceOverridesLoggedIn", func(t *testing.T) {
		t.Parallel()
		//nolint:staticcheck // it's ok to use built-in type string as key for value for testing purposes
		loggedInContext := context.WithValue(t.Context(), "claims", &jwt.MapClaims{"iss": "qux", "sub": "foo", "email": "bar", "groups": []string{"baz"}})
		settingsServer := newServer(map[string]string{
			"resource.customizations.ignoreResourceUpdates.all": resourceOverrides,
		})
		resp, err := settingsServer.Get(loggedInContext, nil)
		require.NoError(t, err)
		assert.NotNil(t, resp.ResourceOverrides)
		assert.NotEmpty(t, resp.ResourceOverrides["*/*"])
	})

	kustomizeData := map[string]string{
		"kustomize.buildOptions":        "--global",
		"kustomize.path.v1.2.3":         "/custom-tools/kustomize_1_2_3",
		"kustomize.buildOptions.v1.2.3": "--enable-helm",
	}
	expectedKustomizeVersions := []v1alpha1.KustomizeVersion{{
		Name:         "v1.2.3",
		Path:         "/custom-tools/kustomize_1_2_3",
		BuildOptions: "--enable-helm",
	}}

	t.Run("TestGetKustomizeOptionsNotLoggedIn", func(t *testing.T) {
		t.Parallel()
		resp, err := newServer(kustomizeData).Get(t.Context(), nil)
		require.NoError(t, err)
		require.NotNil(t, resp.KustomizeOptions)
		assert.Equal(t, "--global", resp.KustomizeOptions.BuildOptions)
		assert.Empty(t, resp.KustomizeOptions.Versions, "version-specific paths must not be exposed to anonymous callers")
		assert.Equal(t, []string{"v1.2.3"}, resp.KustomizeVersions)
	})

	t.Run("TestGetKustomizeOptionsLoggedIn", func(t *testing.T) {
		t.Parallel()
		//nolint:staticcheck // it's ok to use built-in type string as key for value for testing purposes
		loggedInContext := context.WithValue(t.Context(), "claims", &jwt.MapClaims{"iss": "qux", "sub": "foo", "email": "bar", "groups": []string{"baz"}})
		resp, err := newServer(kustomizeData).Get(loggedInContext, nil)
		require.NoError(t, err)
		require.NotNil(t, resp.KustomizeOptions)
		assert.Equal(t, "--global", resp.KustomizeOptions.BuildOptions)
		assert.Equal(t, expectedKustomizeVersions, resp.KustomizeOptions.Versions)
	})

	t.Run("TestGetKustomizeOptionsAuthDisabled", func(t *testing.T) {
		t.Parallel()
		_, settingsMgr := fixtures(t.Context(), kustomizeData)
		authDisabledServer := NewServer(settingsMgr, nil, nil, true, false, false, false)
		resp, err := authDisabledServer.Get(t.Context(), nil)
		require.NoError(t, err)
		require.NotNil(t, resp.KustomizeOptions)
		assert.Equal(t, "--global", resp.KustomizeOptions.BuildOptions)
		assert.Equal(t, expectedKustomizeVersions, resp.KustomizeOptions.Versions)
	})
}

func TestGetDexConfig(t *testing.T) {
	t.Parallel()
	newServer := func(data map[string]string) *Server {
		_, settingsMgr := fixtures(t.Context(), data)
		return NewServer(settingsMgr, nil, nil, false, false, false, false)
	}

	const dexConfig = `connectors:
- type: oidc
  id: okta
  name: Okta
  config:
    issuer: https://example.okta.com
    clientID: aaaa
    clientSecret: bbbb
- type: oidc
  id: github-actions
  name: GitHub Actions
  config:
    issuer: https://token.actions.githubusercontent.com
`

	tests := []struct {
		name                       string
		dexAuthConnectorID         string
		expectedDexAuthConnectorID string
	}{
		{
			name:                       "no connector ID configured returns empty DexAuthConnectorID",
			dexAuthConnectorID:         "",
			expectedDexAuthConnectorID: "",
		},
		{
			name:                       "valid connector ID is returned",
			dexAuthConnectorID:         "okta",
			expectedDexAuthConnectorID: "okta",
		},
		{
			name:                       "unknown connector ID is dropped",
			dexAuthConnectorID:         "does-not-exist",
			expectedDexAuthConnectorID: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			data := map[string]string{
				"url":        "http://localhost", // required for IsDexConfigured
				"dex.config": dexConfig,
			}
			if tc.dexAuthConnectorID != "" {
				data["dex.auth.connectorId"] = tc.dexAuthConnectorID
			}
			resp, err := newServer(data).Get(t.Context(), nil)
			require.NoError(t, err)
			require.NotNil(t, resp.DexConfig)

			// All connectors are always returned; only the forced connector ID varies.
			var ids []string
			for _, c := range resp.DexConfig.Connectors {
				ids = append(ids, c.ID)
			}
			assert.ElementsMatch(t, []string{"okta", "github-actions"}, ids)
			assert.Equal(t, tc.expectedDexAuthConnectorID, resp.DexConfig.DexAuthConnectorID)
		})
	}
}
