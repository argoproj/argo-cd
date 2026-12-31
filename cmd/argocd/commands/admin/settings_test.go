package admin

import (
	"context"
	"io"
	"os"
	"sync"
	"testing"

	cmdutil "github.com/argoproj/argo-cd/v3/cmd/util"
	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/util/errors"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
	"github.com/argoproj/argo-cd/v3/util/settings"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"
)

var captureStdoutMutex sync.Mutex

func captureStdout(callback func()) (string, error) {
	captureStdoutMutex.Lock()
	defer captureStdoutMutex.Unlock()

	oldStdout := os.Stdout
	oldStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		return "", err
	}
	os.Stdout = w
	defer func() {
		os.Stdout = oldStdout
		os.Stderr = oldStderr
	}()

	callback()
	utilio.Close(w)

	data, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}
	return string(data), err
}

func newSettingsManager(ctx context.Context, data map[string]string) *settings.SettingsManager {
	clientset := fake.NewClientset(&corev1.ConfigMap{
		Namespace: "default",
		Name:      common.ArgoCDConfigMapName,
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
		Data: data,
	}, &corev1.Secret{
		Namespace: "default",
		Name:      common.ArgoCDSecretName,
		Data: map[string][]byte{
			"admin.password":   []byte("test"),
			"server.secretkey": []byte("test"),
		},
	})
	return settings.NewSettingsManager(ctx, clientset, "default")
}

type fakeCmdContext struct {
	mgr         *settings.SettingsManager
	createErr   error
	createCalls int
}

func newCmdContext(ctx context.Context, data map[string]string) *fakeCmdContext {
	return &fakeCmdContext{mgr: newSettingsManager(ctx, data)}
}

func (ctx *fakeCmdContext) createSettingsManager(context.Context) (*settings.SettingsManager, error) {
	ctx.createCalls++
	if ctx.createErr != nil {
		return nil, ctx.createErr
	}
	return ctx.mgr, nil
}

type validatorTestCase struct {
	validator       string
	data            map[string]string
	containsSummary string
	containsError   string
}

func TestCreateSettingsManager(t *testing.T) {
	ctx := t.Context()

	f, closer, err := tempFile(`apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-cm
data:
  url: https://myargocd.com`)
	require.NoError(t, err)
	defer utilio.Close(closer)

	opts := settingsOpts{argocdCMPath: f}
	settingsManager, err := opts.createSettingsManager(ctx)

	require.NoError(t, err)

	argoCDSettings, err := settingsManager.GetSettings()
	require.NoError(t, err)

	assert.Equal(t, "https://myargocd.com", argoCDSettings.URL)
}

func TestValidator(t *testing.T) {
	testCases := map[string]validatorTestCase{
		"General_SSOIsNotConfigured": {
			validator: "general", containsSummary: "SSO is not configured",
		},
		"General_DexInvalidConfig": {
			validator:     "general",
			data:          map[string]string{"dex.config": "abcdefg"},
			containsError: "invalid dex.config",
		},
		"General_OIDCConfigured": {
			validator: "general",
			data: map[string]string{
				"url": "https://myargocd.com",
				"oidc.config": `
name: Okta
issuer: https://dev-123456.oktapreview.com
clientID: aaaabbbbccccddddeee
clientSecret: aaaabbbbccccddddeee`,
			},
			containsSummary: "OIDC is configured",
		},
		"General_DexConfiguredMissingURL": {
			validator: "general",
			data: map[string]string{
				"dex.config": `connectors:
- type: github
  name: GitHub
  config:
    clientID: aabbccddeeff00112233
    clientSecret: aabbccddeeff00112233`,
			},
			containsSummary: "Dex is configured ('url' field is missing)",
		},
		"Kustomize_ModifiedOptions": {
			validator:       "kustomize",
			containsSummary: "default options",
		},
		"Kustomize_DefaultOptions": {
			validator: "kustomize",
			data: map[string]string{
				"kustomize.buildOptions":  "updated-options (2 versions)",
				"kustomize.versions.v123": "binary-123",
				"kustomize.versions.v321": "binary-321",
			},
			containsSummary: "updated-options",
		},
		"Accounts": {
			validator: "accounts",
			data: map[string]string{
				"accounts.user1": "apiKey, login",
				"accounts.user2": "login",
				"accounts.user3": "apiKey",
			},
			containsSummary: "4 accounts",
		},
		"ResourceOverrides": {
			validator: "resource-overrides",
			data: map[string]string{
				"resource.customizations": `
admissionregistration.k8s.io/MutatingWebhookConfiguration:
  ignoreDifferences: |
  jsonPointers:
  - /webhooks/0/clientConfig/caBundle`,
			},
			containsSummary: "2 resource overrides",
		},
	}
	for name := range testCases {
		tc := testCases[name]
		t.Run(name, func(t *testing.T) {
			validator, ok := validatorsByGroup[tc.validator]
			if !assert.True(t, ok) {
				return
			}
			summary, err := validator(newSettingsManager(t.Context(), tc.data))
			if tc.containsSummary != "" {
				require.NoError(t, err)
				assert.Contains(t, summary, tc.containsSummary)
			} else if tc.containsError != "" {
				assert.ErrorContains(t, err, tc.containsError)
			}
		})
	}
}

const (
	testDeploymentYAML = `apiVersion: v1
apiVersion: apps/v1
kind: Deployment
metadata:
  name: nginx-deployment
  labels:
    app: nginx
spec:
  replicas: 0`
)

const (
	testCustomResourceYAML = `apiVersion: v1
apiVersion: example.com/v1alpha1
kind: ExampleResource
metadata:
  name: example-resource
  labels:
    app: example
spec:
  replicas: 0`
)

const (
	testCronJobYAML = `apiVersion: batch/v1
kind: CronJob
metadata:
  name: hello
  namespace: test-ns
  uid: "123"
spec:
  schedule: "* * * * *"`
)

func tempFile(content string) (string, io.Closer, error) {
	f, err := os.CreateTemp("", "*.yaml")
	if err != nil {
		return "", nil, err
	}
	_, err = f.WriteString(content)
	if err != nil {
		_ = os.Remove(f.Name())
		return "", nil, err
	}
	defer func() {
		if err = f.Close(); err != nil {
			panic(err)
		}
	}()
	return f.Name(), utilio.NewCloser(func() error {
		return os.Remove(f.Name())
	}), nil
}

func TestValidateSettingsCommand_NoErrors(t *testing.T) {
	cmd := NewValidateSettingsCommand(newCmdContext(t.Context(), map[string]string{}))
	out, err := captureStdout(func() {
		err := cmd.Execute()
		require.NoError(t, err)
	})

	require.NoError(t, err)
	for k := range validatorsByGroup {
		assert.Contains(t, out, "✅ "+k)
	}
}

func TestValidateSettingsCommand_UnsupportedGroup(t *testing.T) {
	testCases := []struct {
		name          string
		args          []string
		wantInMessage []string
		notInOutput   string
	}{
		{
			name:          "plugins",
			args:          []string{"--group", "plugins"},
			wantInMessage: []string{`"plugins"`, "accounts, general, kustomize, resource-overrides"},
		},
		{
			name:          "arbitrary group",
			args:          []string{"--group", "definitely-not-a-group"},
			wantInMessage: []string{`"definitely-not-a-group"`, "accounts, general, kustomize, resource-overrides"},
		},
		{
			name:          "empty group",
			args:          []string{"--group", ""},
			wantInMessage: []string{`""`, "accounts, general, kustomize, resource-overrides"},
		},
		{
			name:          "mixed valid and invalid",
			args:          []string{"--group", "accounts", "--group", "plugins"},
			wantInMessage: []string{`"plugins"`, "accounts, general, kustomize, resource-overrides"},
			notInOutput:   "✅ accounts",
		},
		{
			name:          "multiple invalid groups",
			args:          []string{"--group", "plugins", "--group", "unknown"},
			wantInMessage: []string{`"plugins"`, `"unknown"`, "accounts, general, kustomize, resource-overrides"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cmdCtx := newCmdContext(t.Context(), map[string]string{})
			cmd := NewValidateSettingsCommand(cmdCtx)
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true
			cmd.SetArgs(tc.args)

			var execErr error
			out, err := captureStdout(func() {
				execErr = cmd.Execute()
			})
			require.NoError(t, err)
			require.Error(t, execErr)

			var exitErr *cmdutil.ExitError
			require.ErrorAs(t, execErr, &exitErr)
			assert.Equal(t, errors.ErrorGeneric, exitErr.ExitCode())
			for _, want := range tc.wantInMessage {
				assert.Contains(t, exitErr.Message(), want)
			}
			assert.Equal(t, 0, cmdCtx.createCalls)
			if tc.notInOutput != "" {
				assert.NotContains(t, out, tc.notInOutput)
			}
		})
	}
}

func TestValidateSettingsCommand_SupportedGroupsAndExample(t *testing.T) {
	t.Run("help example uses supported groups", func(t *testing.T) {
		cmd := NewValidateSettingsCommand(newCmdContext(t.Context(), map[string]string{}))
		assert.Contains(t, cmd.Example, "--group accounts --group general")
		assert.NotContains(t, cmd.Example, "plugins")
	})

	t.Run("example groups succeed", func(t *testing.T) {
		cmd := NewValidateSettingsCommand(newCmdContext(t.Context(), map[string]string{}))
		cmd.SetArgs([]string{"--group", "accounts", "--group", "general"})
		out, err := captureStdout(func() {
			require.NoError(t, cmd.Execute())
		})
		require.NoError(t, err)
		assert.Contains(t, out, "✅ accounts")
		assert.Contains(t, out, "✅ general")
		assert.NotContains(t, out, "✅ kustomize")
		assert.NotContains(t, out, "✅ resource-overrides")
	})

	for _, group := range []string{"accounts", "general", "kustomize", "resource-overrides"} {
		t.Run("single group "+group, func(t *testing.T) {
			cmd := NewValidateSettingsCommand(newCmdContext(t.Context(), map[string]string{}))
			cmd.SetArgs([]string{"--group", group})
			out, err := captureStdout(func() {
				require.NoError(t, cmd.Execute())
			})
			require.NoError(t, err)
			assert.Contains(t, out, "✅ "+group)
		})
	}

	t.Run("createSettingsManager error returns ExitError", func(t *testing.T) {
		cmdCtx := &fakeCmdContext{createErr: os.ErrNotExist}
		cmd := NewValidateSettingsCommand(cmdCtx)
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		cmd.SetArgs([]string{"--group", "accounts"})

		err := cmd.Execute()
		var exitErr *cmdutil.ExitError
		require.ErrorAs(t, err, &exitErr)
		assert.Equal(t, errors.ErrorGeneric, exitErr.ExitCode())
		assert.Contains(t, exitErr.Message(), os.ErrNotExist.Error())
		assert.Equal(t, 1, cmdCtx.createCalls)
	})
}

func TestResourceOverrideIgnoreDifferences(t *testing.T) {
	f, closer, err := tempFile(testDeploymentYAML)
	require.NoError(t, err)
	defer utilio.Close(closer)

	t.Run("NoOverridesConfigured", func(t *testing.T) {
		cmd := NewResourceOverridesCommand(newCmdContext(t.Context(), map[string]string{}))
		out, err := captureStdout(func() {
			cmd.SetArgs([]string{"ignore-differences", f})
			err := cmd.Execute()
			require.NoError(t, err)
		})
		require.NoError(t, err)
		assert.Contains(t, out, "Ignore differences are not configured for 'apps/Deployment'\n")
	})

	t.Run("DataIgnored", func(t *testing.T) {
		cmd := NewResourceOverridesCommand(newCmdContext(t.Context(), map[string]string{
			"resource.customizations": `apps/Deployment:
  ignoreDifferences: |
    jsonPointers:
    - /spec`,
		}))
		out, err := captureStdout(func() {
			cmd.SetArgs([]string{"ignore-differences", f})
			err := cmd.Execute()
			require.NoError(t, err)
		})
		require.NoError(t, err)
		assert.Contains(t, out, "< spec:")
	})
}

func TestResourceOverrideHealth(t *testing.T) {
	f, closer, err := tempFile(testCustomResourceYAML)
	require.NoError(t, err)
	defer utilio.Close(closer)

	t.Run("NoHealthAssessment", func(t *testing.T) {
		cmd := NewResourceOverridesCommand(newCmdContext(t.Context(), map[string]string{
			"resource.customizations": `example.com/ExampleResource: {}`,
		}))
		out, err := captureStdout(func() {
			cmd.SetArgs([]string{"health", f})
			err := cmd.Execute()
			require.NoError(t, err)
		})
		require.NoError(t, err)
		assert.Contains(t, out, "Health script is not configured for 'example.com/ExampleResource'\n")
	})

	t.Run("HealthAssessmentConfigured", func(t *testing.T) {
		cmd := NewResourceOverridesCommand(newCmdContext(t.Context(), map[string]string{
			"resource.customizations": `example.com/ExampleResource:
  health.lua: |
    return { status = "Progressing" }
`,
		}))
		out, err := captureStdout(func() {
			cmd.SetArgs([]string{"health", f})
			err := cmd.Execute()
			require.NoError(t, err)
		})
		require.NoError(t, err)
		assert.Contains(t, out, "Progressing")
	})

	t.Run("HealthAssessmentConfiguredWildcard", func(t *testing.T) {
		cmd := NewResourceOverridesCommand(newCmdContext(t.Context(), map[string]string{
			"resource.customizations": `example.com/*:
  health.lua: |
    return { status = "Progressing" }
`,
		}))
		out, err := captureStdout(func() {
			cmd.SetArgs([]string{"health", f})
			err := cmd.Execute()
			require.NoError(t, err)
		})
		require.NoError(t, err)
		assert.Contains(t, out, "Progressing")
	})
}

func TestResourceOverrideAction(t *testing.T) {
	f, closer, err := tempFile(testDeploymentYAML)
	require.NoError(t, err)
	defer utilio.Close(closer)

	cronJobFile, closer, err := tempFile(testCronJobYAML)
	require.NoError(t, err)
	defer utilio.Close(closer)

	t.Run("NoActions", func(t *testing.T) {
		cmd := NewResourceOverridesCommand(newCmdContext(t.Context(), map[string]string{
			"resource.customizations": `apps/Deployment: {}`,
		}))
		out, err := captureStdout(func() {
			cmd.SetArgs([]string{"run-action", f, "test"})
			err := cmd.Execute()
			require.NoError(t, err)
		})
		require.NoError(t, err)
		assert.Contains(t, out, "Actions are not configured")
	})

	t.Run("OldStyleActionConfigured", func(t *testing.T) {
		cmd := NewResourceOverridesCommand(newCmdContext(t.Context(), map[string]string{
			"resource.customizations": `apps/Deployment:
  actions: |
    discovery.lua: |
      actions = {}
      actions["resume"] = {["disabled"] = false}
      actions["restart"] = {["disabled"] = false}
      return actions
    definitions:
    - name: test
      action.lua: |
        obj.metadata.labels["test"] = 'updated'
        return obj
`,
		}))
		out, err := captureStdout(func() {
			cmd.SetArgs([]string{"run-action", f, "test"})
			err := cmd.Execute()
			require.NoError(t, err)
		})
		require.NoError(t, err)
		assert.Contains(t, out, "test: updated")

		out, err = captureStdout(func() {
			cmd.SetArgs([]string{"list-actions", f})
			err := cmd.Execute()
			require.NoError(t, err)
		})
		require.NoError(t, err)
		assert.Contains(t, out, `NAME     DISABLED
restart  false
resume   false
`)
	})

	t.Run("NewStyleActionConfigured", func(t *testing.T) {
		cmd := NewResourceOverridesCommand(newCmdContext(t.Context(), map[string]string{
			"resource.customizations": `batch/CronJob:
  actions: |
    discovery.lua: |
      actions = {}
      actions["create-a-job"] = {["disabled"] = false}
      return actions
    definitions:
    - name: test
      action.lua: |
        job1 = {}
        job1.apiVersion = "batch/v1"
        job1.kind = "Job"
        job1.metadata = {}
        job1.metadata.name = "hello-1"
        job1.metadata.namespace = "obj.metadata.namespace"
        impactedResource1 = {}
        impactedResource1.operation = "create"
        impactedResource1.resource = job1
        result = {}
        result[1] = impactedResource1
        return result
`,
		}))
		out, err := captureStdout(func() {
			cmd.SetArgs([]string{"run-action", cronJobFile, "test"})
			err := cmd.Execute()
			require.NoError(t, err)
		})
		require.NoError(t, err)
		assert.Contains(t, out, "resource was created:")
		assert.Contains(t, out, "hello-1")

		out, err = captureStdout(func() {
			cmd.SetArgs([]string{"list-actions", cronJobFile})
			err := cmd.Execute()
			require.NoError(t, err)
		})

		require.NoError(t, err)
		assert.Contains(t, out, "NAME")
		assert.Contains(t, out, "DISABLED")
		assert.Contains(t, out, "create-a-job")
		assert.Contains(t, out, "false")
	})
}

func TestCreateSettingsManager_EmptyFiles(t *testing.T) {
	emptyCM := t.TempDir() + "/empty-cm.yaml"
	err := os.WriteFile(emptyCM, []byte("# comment only\n"), 0o600)
	require.NoError(t, err)

	emptySecret := t.TempDir() + "/empty-secret.yaml"
	err = os.WriteFile(emptySecret, []byte(""), 0o600)
	require.NoError(t, err)

	opts := &settingsOpts{
		argocdCMPath:     emptyCM,
		argocdSecretPath: emptySecret,
	}

	mgr, err := opts.createSettingsManager(t.Context())
	require.NoError(t, err)
	require.NotNil(t, mgr)
}
