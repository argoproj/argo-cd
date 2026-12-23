package admin

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"
	restclient "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/argoproj/argo-cd/v3/util/rbac"

	"github.com/argoproj/argo-cd/v3/util/assets"
)

type FakeClientConfig struct {
	clientConfig clientcmd.ClientConfig
}

func NewFakeClientConfig(clientConfig clientcmd.ClientConfig) *FakeClientConfig {
	return &FakeClientConfig{clientConfig: clientConfig}
}

func (f *FakeClientConfig) RawConfig() (clientcmdapi.Config, error) {
	config, err := f.clientConfig.RawConfig()
	return config, err
}

func (f *FakeClientConfig) ClientConfig() (*restclient.Config, error) {
	return f.clientConfig.ClientConfig()
}

func (f *FakeClientConfig) Namespace() (string, bool, error) {
	return f.clientConfig.Namespace()
}

func (f *FakeClientConfig) ConfigAccess() clientcmd.ConfigAccess {
	return nil
}

func Test_validateRBACResourceAction(t *testing.T) {
	type args struct {
		resource string
		action   string
	}
	tests := []struct {
		name  string
		args  args
		valid bool
	}{
		{
			name: "Test valid resource and action",
			args: args{
				resource: rbac.ResourceApplications,
				action:   rbac.ActionCreate,
			},
			valid: true,
		},
		{
			name: "Test invalid resource",
			args: args{
				resource: "invalid",
			},
			valid: false,
		},
		{
			name: "Test invalid action",
			args: args{
				resource: rbac.ResourceApplications,
				action:   "invalid",
			},
			valid: false,
		},
		{
			name: "Test invalid action for resource",
			args: args{
				resource: rbac.ResourceLogs,
				action:   rbac.ActionCreate,
			},
			valid: false,
		},
		{
			name: "Test valid action with path",
			args: args{
				resource: rbac.ResourceApplications,
				action:   rbac.ActionAction + "/apps/Deployment/restart",
			},
			valid: true,
		},
		{
			name: "Test invalid action with path",
			args: args{
				resource: rbac.ResourceApplications,
				action:   rbac.ActionGet + "/apps/Deployment/restart",
			},
			valid: false,
		},
		{
			name: "Test valid action for write-repositories",
			args: args{
				resource: rbac.ResourceWriteRepositories,
				action:   rbac.ActionGet,
			},
			valid: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := validateRBACResourceAction(tt.args.resource, tt.args.action)
			if tt.valid {
				assert.NoError(t, result)
			} else {
				assert.Error(t, result)
			}
		})
	}
}

func Test_validRBACResourcesActionsCoversAllResources(t *testing.T) {
	for _, resource := range rbac.Resources {
		assert.Contains(t, validRBACResourcesActions, resource, "RBAC resource %q is missing from validRBACResourcesActions", resource)
	}
}

func Test_checkPolicyWriteRepositoriesWildcard(t *testing.T) {
	policy := "p, role:writer, write-repositories, get, */*, allow"
	tests := []struct {
		name        string
		subResource string
	}{
		{name: "empty", subResource: ""},
		{name: "star", subResource: "*"},
		{name: "star/star", subResource: "*/*"},
		{name: "project/repo", subResource: "my-proj/https://github.com/org/repo"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.True(t, checkPolicy("role:writer", "get", "write-repositories", tt.subResource, "", policy, "", "", false, true))
		})
	}
}

func Test_PolicyFromCSV(t *testing.T) {
	ctx := t.Context()

	uPol, dRole, matchMode, _ := getPolicy(ctx, "testdata/rbac/policy.csv", nil, "")
	require.NotEmpty(t, uPol)
	require.Empty(t, dRole)
	require.Empty(t, matchMode)
}

func Test_PolicyFromYAML(t *testing.T) {
	ctx := t.Context()

	uPol, dRole, matchMode, _ := getPolicy(ctx, "testdata/rbac/argocd-rbac-cm.yaml", nil, "")
	require.NotEmpty(t, uPol)
	require.Equal(t, "role:unknown", dRole)
	require.Empty(t, matchMode)
	require.True(t, checkPolicy("my-org:team-qa", "update", "project", "foo",
		"", uPol, dRole, matchMode, false, true))
}

func Test_PolicyFromYAML_CaseInsensitiveSubjects(t *testing.T) {
	ctx := t.Context()
	policyFile := t.TempDir() + "/argocd-rbac-cm.yaml"
	require.NoError(t, os.WriteFile(policyFile, []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-rbac-cm
  namespace: argocd
data:
  policy.csv: |
    p, role:user, applications, get, */*, allow
    g, user.name@example.org, role:user
  policy.caseInsensitiveSubjects: "true"
`), 0o600))

	uPol, dRole, matchMode, caseInsensitiveSubjects := getPolicy(ctx, policyFile, nil, "")
	require.NotEmpty(t, uPol)
	require.Empty(t, dRole)
	require.Empty(t, matchMode)
	require.True(t, caseInsensitiveSubjects)

	assert.True(t, checkPolicy("user.name@example.org", "get", "applications", "*/*", "", uPol, dRole, matchMode, caseInsensitiveSubjects, true))
	assert.True(t, checkPolicy("User.Name@example.org", "get", "applications", "*/*", "", uPol, dRole, matchMode, caseInsensitiveSubjects, true))
	assert.False(t, checkPolicy("User.Name@example.org", "get", "applications", "*/*", "", uPol, dRole, matchMode, false, true))
}

func Test_PolicyFromK8s(t *testing.T) {
	data, err := os.ReadFile("testdata/rbac/policy.csv")
	ctx := t.Context()

	require.NoError(t, err)
	kubeclientset := fake.NewClientset(&corev1.ConfigMap{
		Name:      "argocd-rbac-cm",
		Namespace: "argocd",
		Data: map[string]string{
			"policy.csv":     string(data),
			"policy.default": "role:unknown",
		},
	})
	uPol, dRole, matchMode, _ := getPolicy(ctx, "", kubeclientset, "argocd")
	require.NotEmpty(t, uPol)
	require.Equal(t, "role:unknown", dRole)
	require.Empty(t, matchMode)

	t.Run("get applications", func(t *testing.T) {
		ok := checkPolicy("role:user", "get", "applications", "*/*", assets.BuiltinPolicyCSV, uPol, dRole, "", false, true)
		require.True(t, ok)
	})
	t.Run("get clusters", func(t *testing.T) {
		ok := checkPolicy("role:user", "get", "clusters", "*", assets.BuiltinPolicyCSV, uPol, dRole, "", false, true)
		require.True(t, ok)
	})
	t.Run("get certificates", func(t *testing.T) {
		ok := checkPolicy("role:user", "get", "certificates", "*", assets.BuiltinPolicyCSV, uPol, dRole, "", false, true)
		require.False(t, ok)
	})
	t.Run("get certificates by default role", func(t *testing.T) {
		ok := checkPolicy("role:user", "get", "certificates", "*", assets.BuiltinPolicyCSV, uPol, "role:readonly", "glob", false, true)
		require.True(t, ok)
	})
	t.Run("get certificates by default role without builtin policy", func(t *testing.T) {
		ok := checkPolicy("role:user", "get", "certificates", "*", "", uPol, "role:readonly", "glob", false, true)
		require.False(t, ok)
	})
	t.Run("get certificates by default role in regex match mode", func(t *testing.T) {
		ok := checkPolicy("role:user", "get", "certificates", ".*", assets.BuiltinPolicyCSV, uPol, "role:readonly", "regex", false, true)
		require.True(t, ok)
	})
	t.Run("get logs", func(t *testing.T) {
		ok := checkPolicy("role:test", "get", "logs", "*/*", assets.BuiltinPolicyCSV, uPol, dRole, "", false, true)
		require.True(t, ok)
	})
	t.Run("no-such-user get logs", func(t *testing.T) {
		ok := checkPolicy("no-such-user", "get", "logs", "*/*", assets.BuiltinPolicyCSV, uPol, dRole, "", false, true)
		require.False(t, ok)
	})
	t.Run("log-deny-user get logs", func(t *testing.T) {
		ok := checkPolicy("log-deny-user", "get", "logs", "*/*", assets.BuiltinPolicyCSV, uPol, dRole, "", false, true)
		require.False(t, ok)
	})
	t.Run("log-allow-user get logs", func(t *testing.T) {
		ok := checkPolicy("log-allow-user", "get", "logs", "*/*", assets.BuiltinPolicyCSV, uPol, dRole, "", false, true)
		require.True(t, ok)
	})
	t.Run("get logs", func(t *testing.T) {
		ok := checkPolicy("role:test", "get", "logs", "*", assets.BuiltinPolicyCSV, uPol, dRole, "", false, true)
		require.True(t, ok)
	})
	t.Run("get logs", func(t *testing.T) {
		ok := checkPolicy("role:test", "get", "logs", "", assets.BuiltinPolicyCSV, uPol, dRole, "", false, true)
		require.True(t, ok)
	})
	t.Run("create exec", func(t *testing.T) {
		ok := checkPolicy("role:test", "create", "exec", "*/*", assets.BuiltinPolicyCSV, uPol, dRole, "", false, true)
		require.True(t, ok)
	})
	t.Run("create applicationsets", func(t *testing.T) {
		ok := checkPolicy("role:user", "create", "applicationsets", "*/*", assets.BuiltinPolicyCSV, uPol, dRole, "", false, true)
		require.True(t, ok)
	})
	t.Run("delete applicationsets", func(t *testing.T) {
		ok := checkPolicy("role:user", "delete", "applicationsets", "*/*", assets.BuiltinPolicyCSV, uPol, dRole, "", false, true)
		require.True(t, ok)
	})
}

func Test_PolicyFromK8sUsingRegex(t *testing.T) {
	ctx := t.Context()

	policy := `
p, role:user, clusters, get, .+, allow
p, role:user, clusters, get, https://kubernetes.*, deny
p, role:user, applications, get, .*, allow
p, role:user, applications, create, .*/.*, allow
p, role:user, applicationsets, create, .*/.*, allow
p, role:user, applicationsets, delete, .*/.*, allow
p, role:user, logs, get, .*/.*, allow
p, role:user, exec, create, .*/.*, allow
`

	kubeclientset := fake.NewClientset(&corev1.ConfigMap{
		Name:      "argocd-rbac-cm",
		Namespace: "argocd",
		Data: map[string]string{
			"policy.csv":       policy,
			"policy.default":   "role:unknown",
			"policy.matchMode": "regex",
		},
	})
	uPol, dRole, matchMode, _ := getPolicy(ctx, "", kubeclientset, "argocd")
	require.NotEmpty(t, uPol)
	require.Equal(t, "role:unknown", dRole)
	require.Equal(t, "regex", matchMode)

	builtInPolicy := `
p, role:readonly, certificates, get, .*, allow
p, role:, certificates, get, .*, allow`

	t.Run("get applications", func(t *testing.T) {
		ok := checkPolicy("role:user", "get", "applications", ".*/.*", builtInPolicy, uPol, dRole, "regex", false, true)
		require.True(t, ok)
	})
	t.Run("get clusters", func(t *testing.T) {
		ok := checkPolicy("role:user", "get", "clusters", ".*", builtInPolicy, uPol, dRole, "regex", false, true)
		require.True(t, ok)
	})
	t.Run("get certificates", func(t *testing.T) {
		ok := checkPolicy("role:user", "get", "certificates", ".*", builtInPolicy, uPol, dRole, "regex", false, true)
		require.False(t, ok)
	})
	t.Run("get certificates by default role", func(t *testing.T) {
		ok := checkPolicy("role:user", "get", "certificates", ".*", builtInPolicy, uPol, "role:readonly", "regex", false, true)
		require.True(t, ok)
	})
	t.Run("get certificates by default role without builtin policy", func(t *testing.T) {
		ok := checkPolicy("role:user", "get", "certificates", ".*", "", uPol, "role:readonly", "regex", false, true)
		require.False(t, ok)
	})
	t.Run("use glob match mode instead of regex", func(t *testing.T) {
		ok := checkPolicy("role:user", "get", "certificates", ".+", builtInPolicy, uPol, dRole, "glob", false, true)
		require.False(t, ok)
	})
	t.Run("get logs via glob match mode", func(t *testing.T) {
		ok := checkPolicy("role:user", "get", "logs", ".*/.*", builtInPolicy, uPol, dRole, "glob", false, true)
		require.True(t, ok)
	})
	t.Run("create exec", func(t *testing.T) {
		ok := checkPolicy("role:user", "create", "exec", ".*/.*", builtInPolicy, uPol, dRole, "regex", false, true)
		require.True(t, ok)
	})
	t.Run("create applicationsets", func(t *testing.T) {
		ok := checkPolicy("role:user", "create", "applicationsets", ".*/.*", builtInPolicy, uPol, dRole, "regex", false, true)
		require.True(t, ok)
	})
	t.Run("delete applicationsets", func(t *testing.T) {
		ok := checkPolicy("role:user", "delete", "applicationsets", ".*/.*", builtInPolicy, uPol, dRole, "regex", false, true)
		require.True(t, ok)
	})
}

func TestNewRBACCanCommand(t *testing.T) {
	command := NewRBACCanCommand()

	require.NotNil(t, command)
	assert.Equal(t, "can", command.Name())
	assert.Equal(t, "Check RBAC permissions for a role or subject", command.Short)
}

func TestNewRBACValidateCommand(t *testing.T) {
	command := NewRBACValidateCommand()

	require.NotNil(t, command)
	assert.Equal(t, "validate", command.Name())
	assert.Equal(t, "Validate RBAC policy", command.Short)
}

func Test_isGroupSubject(t *testing.T) {
	assert.True(t, isGroupSubject("my-org:team"))
	assert.True(t, isGroupSubject("my-org:my:team"))
	assert.False(t, isGroupSubject("role:admin"))
	assert.False(t, isGroupSubject("proj:my-proj:my-role"))
	assert.False(t, isGroupSubject("local-user"))
	assert.False(t, isGroupSubject("user@example.com"))
}

func Test_warnIfUnenforcedGroupGrant(t *testing.T) {
	hook := logtest.NewGlobal()
	t.Cleanup(func() { logrus.StandardLogger().ReplaceHooks(logrus.LevelHooks{}) })

	lastWarning := func() string {
		for _, entry := range slices.Backward(hook.Entries) {
			if entry.Level == logrus.WarnLevel {
				return entry.Message
			}
		}
		return ""
	}

	// checkPolicy calls warnIfUnenforcedGroupGrant when it returns Yes.
	check := func(subject, defaultRole, userPolicy string) {
		hook.Reset()
		require.True(t, checkPolicy(subject, "get", "logs", "some-proj/some-app", "", userPolicy, defaultRole, "", false, true))
	}

	t.Run("warns for group with direct p, and no g, binding", func(t *testing.T) {
		check("my-org:team", "", "p, my-org:team, logs, get, some-proj/some-app, allow")
		assert.Contains(t, lastWarning(), "my-org:team")
	})
	t.Run("does not warn when group is allowed via the default role only", func(t *testing.T) {
		check("my-org:team", "role:readonly", "p, role:readonly, logs, get, some-proj/some-app, allow")
		assert.Empty(t, lastWarning())
	})
	t.Run("does not warn when group is bound to a role", func(t *testing.T) {
		// Direct grant plus a g, binding: the binding makes it enforced at runtime.
		check("my-org:team", "", "p, my-org:team, logs, get, some-proj/some-app, allow\n"+
			"p, role:foo, logs, get, some-proj/some-app, allow\ng, my-org:team, role:foo")
		assert.Empty(t, lastWarning())
	})
	t.Run("does not warn for roles", func(t *testing.T) {
		check("role:foo", "", "p, role:foo, logs, get, some-proj/some-app, allow")
		assert.Empty(t, lastWarning())
	})
	t.Run("does not warn for project roles", func(t *testing.T) {
		check("proj:my-proj:my-role", "", "p, proj:my-proj:my-role, logs, get, some-proj/some-app, allow")
		assert.Empty(t, lastWarning())
	})
	t.Run("does not warn for local users", func(t *testing.T) {
		check("local-user", "", "p, local-user, logs, get, some-proj/some-app, allow")
		assert.Empty(t, lastWarning())
	})

	checkCaseInsensitive := func(subject, userPolicy string) {
		hook.Reset()
		require.True(t, checkPolicy(subject, "get", "logs", "some-proj/some-app", "", userPolicy, "", "", true, true))
	}
	t.Run("warns for mixed-case group with direct p, and no g, binding when subjects are case-insensitive", func(t *testing.T) {
		checkCaseInsensitive("My-Org:Team", "p, my-org:team, logs, get, some-proj/some-app, allow")
		assert.Contains(t, lastWarning(), "My-Org:Team")
	})
	t.Run("does not warn for mixed-case group bound to a role when subjects are case-insensitive", func(t *testing.T) {
		checkCaseInsensitive("My-Org:Team", "p, my-org:team, logs, get, some-proj/some-app, allow\n"+
			"p, role:foo, logs, get, some-proj/some-app, allow\ng, MY-ORG:TEAM, role:foo")
		assert.Empty(t, lastWarning())
	})
	t.Run("honors binding from the builtin policy", func(t *testing.T) {
		// Direct grant in the user policy would warn, but the g, binding in the
		// builtin policy suppresses it.
		hook.Reset()
		require.True(t, checkPolicy("my-org:team", "get", "logs", "some-proj/some-app",
			"p, role:foo, logs, get, some-proj/some-app, allow\ng, my-org:team, role:foo",
			"p, my-org:team, logs, get, some-proj/some-app, allow", "", "", false, true))
		assert.Empty(t, lastWarning())
	})
}

func TestGetPolicyFromFile_EmptyOrCommentFile(t *testing.T) {
	t.Run("empty file does not panic", func(t *testing.T) {
		emptyFile := t.TempDir() + "/empty.csv"
		err := os.WriteFile(emptyFile, []byte(""), 0o600)
		require.NoError(t, err)

		policy, defaultRole, matchMode, caseInsensitiveSubjects := getPolicyFromFile(emptyFile)
		assert.Empty(t, policy)
		assert.Empty(t, defaultRole)
		assert.Empty(t, matchMode)
		assert.False(t, caseInsensitiveSubjects)
	})

	t.Run("comment only file does not panic", func(t *testing.T) {
		commentFile := t.TempDir() + "/comment.csv"
		err := os.WriteFile(commentFile, []byte("# this is a comment\n# another comment\n"), 0o600)
		require.NoError(t, err)

		policy, defaultRole, matchMode, caseInsensitiveSubjects := getPolicyFromFile(commentFile)
		assert.Equal(t, "# this is a comment\n# another comment\n", policy)
		assert.Empty(t, defaultRole)
		assert.Empty(t, matchMode)
		assert.False(t, caseInsensitiveSubjects)
	})
}

func runUntilFatal(t *testing.T, command func()) string {
	t.Helper()
	hook := logtest.NewGlobal()
	origExitFunc := logrus.StandardLogger().ExitFunc
	logrus.StandardLogger().ExitFunc = func(code int) {
		panic(code)
	}
	t.Cleanup(func() {
		logrus.StandardLogger().ExitFunc = origExitFunc
		logrus.StandardLogger().ReplaceHooks(logrus.LevelHooks{})
	})

	require.Panics(t, command)

	entry := hook.LastEntry()
	require.NotNil(t, entry)
	require.Equal(t, logrus.FatalLevel, entry.Level)
	return entry.Message
}

func withoutKubeConfig(t *testing.T) {
	t.Helper()
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "does-not-exist"))
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
}

func TestRBACValidateCommandWithPolicyFileDoesNotNeedKubeConfig(t *testing.T) {
	withoutKubeConfig(t)
	policyFile := filepath.Join(t.TempDir(), "policy.csv")
	require.NoError(t, os.WriteFile(policyFile, []byte(""), 0o600))

	message := runUntilFatal(t, func() {
		command := NewRBACValidateCommand()
		command.SetContext(t.Context())
		require.NoError(t, command.Flags().Set("policy-file", policyFile))
		command.Run(command, []string{})
	})

	assert.Equal(t, "Policy is empty or could not be loaded.", message)
}

func TestRBACCanCommandWithPolicyFileDoesNotNeedKubeConfig(t *testing.T) {
	withoutKubeConfig(t)
	policyFile := filepath.Join(t.TempDir(), "missing-policy.csv")

	message := runUntilFatal(t, func() {
		command := NewRBACCanCommand()
		command.SetContext(t.Context())
		require.NoError(t, command.Flags().Set("policy-file", policyFile))
		command.Run(command, []string{"role:admin", "get", "applications", "*/*"})
	})

	assert.Contains(t, message, "error opening policy file")
}

func TestRBACValidateCommandWithNamespaceNeedsKubeConfig(t *testing.T) {
	withoutKubeConfig(t)

	message := runUntilFatal(t, func() {
		command := NewRBACValidateCommand()
		command.SetContext(t.Context())
		require.NoError(t, command.Flags().Set("namespace", "argocd"))
		command.Run(command, []string{})
	})

	assert.Contains(t, message, "could not get config to create k8s client")
}

func TestRBACCanCommandWithNamespaceNeedsKubeConfig(t *testing.T) {
	withoutKubeConfig(t)

	message := runUntilFatal(t, func() {
		command := NewRBACCanCommand()
		command.SetContext(t.Context())
		require.NoError(t, command.PersistentFlags().Set("namespace", "argocd"))
		command.Run(command, []string{"role:admin", "get", "applications", "*/*"})
	})

	assert.Contains(t, message, "could not create k8s client")
}

const rbacSubprocessArgsEnv = "TEST_RBAC_SUBPROCESS_ARGS"

// TestRBACCommandSubprocess runs an rbac command with the arguments from rbacSubprocessArgsEnv. It is only
// meant to be started by runRBACCommandInSubprocess, because the commands end with os.Exit.
func TestRBACCommandSubprocess(t *testing.T) {
	args := os.Getenv(rbacSubprocessArgsEnv)
	if args == "" {
		t.Skip("only runs as a subprocess of runRBACCommandInSubprocess")
	}
	command := NewRBACCommand()
	command.SetArgs(strings.Split(args, "\n"))
	_ = command.Execute()
}

func runRBACCommandInSubprocess(t *testing.T, args ...string) (stdout string, exitCode int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRBACCommandSubprocess$")
	cmd.Env = append(os.Environ(),
		rbacSubprocessArgsEnv+"="+strings.Join(args, "\n"),
		"KUBECONFIG="+filepath.Join(t.TempDir(), "does-not-exist"),
		"KUBERNETES_SERVICE_HOST=",
		"KUBERNETES_SERVICE_PORT=",
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return out.String(), exitErr.ExitCode()
	}
	require.NoError(t, err)
	return out.String(), 0
}

func writePolicyFile(t *testing.T, policy string) string {
	t.Helper()
	policyFile := filepath.Join(t.TempDir(), "policy.csv")
	require.NoError(t, os.WriteFile(policyFile, []byte(policy), 0o600))
	return policyFile
}

const validTestPolicy = "p, role:user, applications, get, */*, allow\n"

func TestRBACCommandsWithPolicyFileWithoutKubeConfig(t *testing.T) {
	policyFile := writePolicyFile(t, validTestPolicy)

	for _, tc := range []struct {
		name         string
		args         []string
		expectedOut  string
		expectedCode int
	}{
		{"validate accepts a valid policy", []string{"validate", "--policy-file", policyFile}, "Policy is valid.", 0},
		{"validate treats an empty --namespace as not given", []string{"validate", "--policy-file", policyFile, "--namespace", ""}, "Policy is valid.", 0},
		{"can allows a granted action", []string{"can", "role:user", "get", "applications", "*/*", "--policy-file", policyFile}, "Yes", 0},
		{"can denies an action that is not granted", []string{"can", "role:user", "delete", "applications", "*/*", "--policy-file", policyFile}, "No", 1},
		{"can treats an empty --namespace as not given", []string{"can", "role:user", "get", "applications", "*/*", "--policy-file", policyFile, "--namespace", ""}, "Yes", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, exitCode := runRBACCommandInSubprocess(t, tc.args...)

			assert.Equal(t, tc.expectedCode, exitCode)
			assert.Equal(t, tc.expectedOut, strings.TrimSpace(stdout))
		})
	}
}

func TestRBACCanCommandRejectsEmptyNamespaceWithoutPolicyFile(t *testing.T) {
	withoutKubeConfig(t)

	message := runUntilFatal(t, func() {
		command := NewRBACCanCommand()
		command.SetContext(t.Context())
		require.NoError(t, command.PersistentFlags().Set("namespace", ""))
		command.Run(command, []string{"role:admin", "get", "applications", "*/*"})
	})

	assert.Equal(t, "please provide exactly one of --policy-file or --namespace", message)
}

func TestRBACValidateCommandReportsWhyPolicyIsInvalid(t *testing.T) {
	policyFile := writePolicyFile(t, "p, role:user, applications, get\n")

	stdout, exitCode := runRBACCommandInSubprocess(t, "validate", "--policy-file", policyFile)

	assert.Equal(t, 1, exitCode)
	assert.Contains(t, stdout, "Policy is invalid: policy syntax error")
	assert.NotContains(t, stdout, "<nil>")
}

func TestRBACCanCommandReportsWhyPolicyIsInvalidWithoutKubeConfig(t *testing.T) {
	withoutKubeConfig(t)
	policyFile := writePolicyFile(t, "p, role:user, applications, get\n")

	message := runUntilFatal(t, func() {
		command := NewRBACCanCommand()
		command.SetContext(t.Context())
		require.NoError(t, command.Flags().Set("policy-file", policyFile))
		command.Run(command, []string{"role:admin", "get", "applications", "*/*"})
	})

	assert.Contains(t, message, "invalid user policy: policy syntax error")
}

func TestRBACCanCommandRejectsBothSourcesWhenKubeConfigIsBroken(t *testing.T) {
	kubeConfig := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(kubeConfig, []byte("this is: [not a kubeconfig"), 0o600))
	t.Setenv("KUBECONFIG", kubeConfig)
	policyFile := filepath.Join(t.TempDir(), "policy.csv")
	require.NoError(t, os.WriteFile(policyFile, []byte("p, role:user, applications, get, */*, allow\n"), 0o600))

	message := runUntilFatal(t, func() {
		command := NewRBACCanCommand()
		command.SetContext(t.Context())
		require.NoError(t, command.Flags().Set("policy-file", policyFile))
		require.NoError(t, command.PersistentFlags().Set("namespace", "argocd"))
		command.Run(command, []string{"role:user", "get", "applications", "*/*"})
	})

	assert.Equal(t, "please provide exactly one of --policy-file or --namespace", message)
}
