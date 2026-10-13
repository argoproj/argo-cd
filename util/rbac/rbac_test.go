package rbac

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/argoproj/argo-cd/v3/util/test"

	"github.com/golang-jwt/jwt/v5"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/argoproj/argo-cd/v3/util/assets"
)

const (
	fakeConfigMapName = "fake-cm"
	fakeNamespace     = "fake-ns"
)

var noOpUpdate = func(_ *corev1.ConfigMap) error {
	return nil
}

func fakeConfigMap() *corev1.ConfigMap {
	cm := corev1.ConfigMap{
		Kind:       "ConfigMap",
		APIVersion: "v1",
		Name:       fakeConfigMapName,
		Namespace:  fakeNamespace,
		Data:       make(map[string]string),
	}
	return &cm
}

func TestPolicyCSV(t *testing.T) {
	t.Run("will return empty string if data has no csv entries", func(t *testing.T) {
		// given
		data := make(map[string]string)

		// when
		policy := PolicyCSV(data)

		// then
		assert.Empty(t, policy)
	})
	t.Run("will return just policy defined with default key", func(t *testing.T) {
		// given
		data := make(map[string]string)
		expectedPolicy := "policy1\npolicy2"
		data[ConfigMapPolicyCSVKey] = expectedPolicy
		data["UnrelatedKey"] = "unrelated value"

		// when
		policy := PolicyCSV(data)

		// then
		assert.Equal(t, expectedPolicy, policy)
	})
	t.Run("will return composed policy provided by multiple policy keys", func(t *testing.T) {
		// given
		data := make(map[string]string)
		data[ConfigMapPolicyCSVKey] = "policy1"
		data["UnrelatedKey"] = "unrelated value"
		data["policy.overlay1.csv"] = "policy2"
		data["policy.overlay2.csv"] = "policy3"

		// when
		policy := PolicyCSV(data)

		// then
		assert.Regexp(t, "^policy1", policy)
		assert.Contains(t, policy, "policy2")
		assert.Contains(t, policy, "policy3")
	})
	t.Run("will return composed policy in a deterministic order", func(t *testing.T) {
		// given
		data := make(map[string]string)
		data["UnrelatedKey"] = "unrelated value"
		data["policy.B.csv"] = "policyb"
		data["policy.A.csv"] = "policya"
		data["policy.C.csv"] = "policyc"
		data[ConfigMapPolicyCSVKey] = "policy1"

		// when
		policy := PolicyCSV(data)

		// then
		result := strings.Split(policy, "\n")
		assert.Len(t, result, 4)
		assert.Equal(t, "policy1", result[0])
		assert.Equal(t, "policya", result[1])
		assert.Equal(t, "policyb", result[2])
		assert.Equal(t, "policyc", result[3])
	})
}

// TestBuiltinPolicyEnforcer tests the builtin policy rules
func TestBuiltinPolicyEnforcer(t *testing.T) {
	kubeclientset := fake.NewClientset()
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
	require.NoError(t, enf.syncUpdate(fakeConfigMap(), noOpUpdate))

	// Without setting builtin policy, this should fail
	assert.False(t, enf.Enforce("admin", "applications", "get", "foo/bar"))

	// now set builtin policy
	_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)

	allowed := [][]any{
		{"admin", "applications", "get", "foo/bar"},
		{"admin", "applications", "delete", "foo/bar"},
		{"role:readonly", "applications", "get", "foo/bar"},
		{"role:admin", "applications", "get", "foo/bar"},
		{"role:admin", "applications", "delete", "foo/bar"},
		{"role:admin", "applications", "rollback", "foo/bar"},
	}
	for _, a := range allowed {
		if !assert.True(t, enf.Enforce(a...)) {
			log.Errorf("%s: expected true, got false", a)
		}
	}

	disallowed := [][]any{
		{"role:readonly", "applications", "create", "foo/bar"},
		{"role:readonly", "applications", "delete", "foo/bar"},
		{"role:readonly", "applications", "rollback", "foo/bar"},
	}
	for _, a := range disallowed {
		if !assert.False(t, enf.Enforce(a...)) {
			log.Errorf("%s: expected false, got true", a)
		}
	}
}

// TestProjectIsolationEnforcement verifies the ability to create Project specific policies
func TestProjectIsolationEnforcement(t *testing.T) {
	kubeclientset := fake.NewClientset(fakeConfigMap())
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
	policy := `
p, role:foo-admin, *, *, foo/*, allow
p, role:bar-admin, *, *, bar/*, allow
g, alice, role:foo-admin
g, bob, role:bar-admin
`
	_ = enf.SetBuiltinPolicy(policy)

	// verify alice can only affect objects in foo and not bar,
	// and that bob can only affect objects in bar and not foo
	assert.True(t, enf.Enforce("bob", "applications", "delete", "bar/obj"))
	assert.False(t, enf.Enforce("bob", "applications", "delete", "foo/obj"))
	assert.True(t, enf.Enforce("alice", "applications", "delete", "foo/obj"))
	assert.False(t, enf.Enforce("alice", "applications", "delete", "bar/obj"))
}

// TestProjectReadOnly verifies the ability to have a read only role in a Project
func TestProjectReadOnly(t *testing.T) {
	kubeclientset := fake.NewClientset(fakeConfigMap())
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
	policy := `
p, role:foo-readonly, *, get, foo/*, allow
g, alice, role:foo-readonly
`
	_ = enf.SetBuiltinPolicy(policy)

	assert.True(t, enf.Enforce("alice", "applications", "get", "foo/obj"))
	assert.False(t, enf.Enforce("alice", "applications", "delete", "bar/obj"))
	assert.False(t, enf.Enforce("alice", "applications", "get", "bar/obj"))
	assert.False(t, enf.Enforce("bob", "applications", "get", "foo/obj"))
}

// TestDefaultRole tests the ability to set a default role
func TestDefaultRole(t *testing.T) {
	kubeclientset := fake.NewClientset()
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
	require.NoError(t, enf.syncUpdate(fakeConfigMap(), noOpUpdate))
	_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)

	assert.False(t, enf.Enforce("bob", "applications", "get", "foo/bar"))
	// after setting the default role to be the read-only role, this should now pass
	enf.SetDefaultRole("role:readonly")
	assert.True(t, enf.Enforce("bob", "applications", "get", "foo/bar"))
}

// TestConcurrentEnforceAndSyncUpdate exercises the same access pattern that produced
// a -race failure on the 3.2 branch: gRPC handler goroutines calling Enforce while the
// RBAC configmap informer goroutine drives SetDefaultRole via syncUpdate, alongside
// SetClaimsEnforcerFunc as a second concurrent writer. Without locking around
// defaultRole and claimsEnforcerFunc this trips the race detector.
func TestConcurrentEnforceAndSyncUpdate(t *testing.T) {
	kubeclientset := fake.NewClientset()
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
	require.NoError(t, enf.syncUpdate(fakeConfigMap(), noOpUpdate))
	require.NoError(t, enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV))

	cm := fakeConfigMap()
	cm.Data[ConfigMapPolicyDefaultKey] = "role:readonly"

	done := make(chan struct{})
	var wg sync.WaitGroup
	// Ensure worker goroutines are stopped and reaped even if a require.* below
	// short-circuits the test via t.FailNow.
	t.Cleanup(func() {
		select {
		case <-done:
		default:
			close(done)
		}
		wg.Wait()
	})

	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
					_ = enf.Enforce("bob", "applications", "get", "foo/bar")
				}
			}
		})
	}

	for range 200 {
		require.NoError(t, enf.syncUpdate(cm, noOpUpdate))
		enf.SetClaimsEnforcerFunc(func(_ jwt.Claims, _ ...any) bool { return false })
	}
	close(done)
}

// TestURLAsObjectName tests the ability to have a URL as an object name
func TestURLAsObjectName(t *testing.T) {
	kubeclientset := fake.NewClientset()
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
	require.NoError(t, enf.syncUpdate(fakeConfigMap(), noOpUpdate))
	policy := `
p, alice, repositories, *, foo/*, allow
p, bob, repositories, *, foo/https://github.com/argoproj/argo-cd.git, allow
p, cathy, repositories, *, foo/*, allow
`
	_ = enf.SetUserPolicy(policy)

	assert.True(t, enf.Enforce("alice", "repositories", "delete", "foo/https://github.com/argoproj/argo-cd.git"))
	assert.True(t, enf.Enforce("alice", "repositories", "delete", "foo/https://github.com/golang/go.git"))

	assert.True(t, enf.Enforce("bob", "repositories", "delete", "foo/https://github.com/argoproj/argo-cd.git"))
	assert.False(t, enf.Enforce("bob", "repositories", "delete", "foo/https://github.com/golang/go.git"))
}

func TestEnableDisableEnforce(t *testing.T) {
	kubeclientset := fake.NewClientset(fakeConfigMap())
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
	policy := `
p, alice, *, get, foo/obj, allow
p, mike, *, get, foo/obj, deny
`
	_ = enf.SetUserPolicy(policy)
	enf.SetClaimsEnforcerFunc(func(_ jwt.Claims, _ ...any) bool {
		return false
	})

	assert.True(t, enf.Enforce("alice", "applications", "get", "foo/obj"))
	assert.False(t, enf.Enforce("alice", "applications/resources", "delete", "foo/obj"))
	assert.False(t, enf.Enforce("mike", "applications", "get", "foo/obj"))
	assert.False(t, enf.Enforce("mike", "applications/resources", "delete", "foo/obj"))
	assert.False(t, enf.Enforce(nil, "applications/resources", "delete", "foo/obj"))
	assert.False(t, enf.Enforce(&jwt.RegisteredClaims{}, "applications/resources", "delete", "foo/obj"))

	enf.EnableEnforce(false)
	assert.True(t, enf.Enforce("alice", "applications", "get", "foo/obj"))
	assert.True(t, enf.Enforce("alice", "applications/resources", "delete", "foo/obj"))
	assert.True(t, enf.Enforce("mike", "applications", "get", "foo/obj"))
	assert.True(t, enf.Enforce("mike", "applications/resources", "delete", "foo/obj"))
	assert.True(t, enf.Enforce(nil, "applications/resources", "delete", "foo/obj"))
	assert.True(t, enf.Enforce(&jwt.RegisteredClaims{}, "applications/resources", "delete", "foo/obj"))
}

func TestUpdatePolicy(t *testing.T) {
	kubeclientset := fake.NewClientset(fakeConfigMap())
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)

	_ = enf.SetUserPolicy("p, alice, *, get, foo/obj, allow")
	assert.True(t, enf.Enforce("alice", "applications", "get", "foo/obj"))
	assert.False(t, enf.Enforce("bob", "applications", "get", "foo/obj"))

	_ = enf.SetUserPolicy("p, bob, *, get, foo/obj, allow")
	assert.False(t, enf.Enforce("alice", "applications", "get", "foo/obj"))
	assert.True(t, enf.Enforce("bob", "applications", "get", "foo/obj"))

	_ = enf.SetUserPolicy("")
	assert.False(t, enf.Enforce("alice", "applications", "get", "foo/obj"))
	assert.False(t, enf.Enforce("bob", "applications", "get", "foo/obj"))

	_ = enf.SetBuiltinPolicy("p, alice, *, get, foo/obj, allow")
	assert.True(t, enf.Enforce("alice", "applications", "get", "foo/obj"))
	assert.False(t, enf.Enforce("bob", "applications", "get", "foo/obj"))

	_ = enf.SetBuiltinPolicy("p, bob, *, get, foo/obj, allow")
	assert.False(t, enf.Enforce("alice", "applications", "get", "foo/obj"))
	assert.True(t, enf.Enforce("bob", "applications", "get", "foo/obj"))

	_ = enf.SetBuiltinPolicy("")
	assert.False(t, enf.Enforce("alice", "applications", "get", "foo/obj"))
	assert.False(t, enf.Enforce("bob", "applications", "get", "foo/obj"))
}

func TestNoPolicy(t *testing.T) {
	cm := fakeConfigMap()
	kubeclientset := fake.NewClientset(cm)
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
	assert.False(t, enf.Enforce("admin", "applications", "delete", "foo/bar"))
}

// TestValidatePolicyCheckUserDefinedPolicyReferentialIntegrity adds a hook into logrus.StandardLogger and validates
// policies with and without referential integrity issues.  Log entries are searched to verify expected outcomes.
func TestValidatePolicyCheckUserDefinedPolicyReferentialIntegrity(t *testing.T) {
	// Policy with referential integrity
	policy := `
p, role:depA, *, get, foo/obj, allow
p, role:depB, *, get, foo/obj, deny
g, depA, role:depA
g, depB, role:depB
`
	hook := test.LogHook{}
	log.AddHook(&hook)
	t.Cleanup(hook.CleanupHook)

	require.NoError(t, ValidatePolicy(policy))
	assert.Empty(t, hook.GetRegexMatchesInEntries("user defined roles not found in policies"))

	// Policy with a role reference which transitively associates to policies
	policy = `
p, role:depA, *, get, foo/obj, allow
p, role:depB, *, get, foo/obj, deny
g, depC, role:depC
g, role:depC, role:depA
`
	require.NoError(t, ValidatePolicy(policy))
	assert.Empty(t, hook.GetRegexMatchesInEntries("user defined roles not found in policies"))

	// Policy with a role reference which has no associated policies
	policy = `
p, role:depA, *, get, foo/obj, allow
p, role:depB, *, get, foo/obj, deny
g, depC, role:depC
`
	require.NoError(t, ValidatePolicy(policy))
	assert.Len(t, hook.GetRegexMatchesInEntries("user defined roles not found in policies: role:depC"), 1)
}

// TestClaimsEnforcerFunc tests
func TestClaimsEnforcerFunc(t *testing.T) {
	kubeclientset := fake.NewClientset()
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
	claims := jwt.RegisteredClaims{
		Subject: "foo",
	}
	assert.False(t, enf.Enforce(&claims, "applications", "get", "foo/bar"))
	enf.SetClaimsEnforcerFunc(func(_ jwt.Claims, _ ...any) bool {
		return true
	})
	assert.True(t, enf.Enforce(&claims, "applications", "get", "foo/bar"))
}

// TestDefaultRoleWithRuntimePolicy tests the ability for a default role to still take affect when
// enforcing a runtime policy
func TestDefaultRoleWithRuntimePolicy(t *testing.T) {
	kubeclientset := fake.NewClientset()
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
	require.NoError(t, enf.syncUpdate(fakeConfigMap(), noOpUpdate))
	runtimePolicy := assets.BuiltinPolicyCSV
	assert.False(t, enf.EnforceRuntimePolicy("", runtimePolicy, "bob", "applications", "get", "foo/bar"))
	enf.SetDefaultRole("role:readonly")
	assert.True(t, enf.EnforceRuntimePolicy("", runtimePolicy, "bob", "applications", "get", "foo/bar"))
}

// TestClaimsEnforcerFuncWithRuntimePolicy tests the ability for claims enforcer function to still
// take effect when enforcing a runtime policy
func TestClaimsEnforcerFuncWithRuntimePolicy(t *testing.T) {
	kubeclientset := fake.NewClientset()
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
	require.NoError(t, enf.syncUpdate(fakeConfigMap(), noOpUpdate))
	runtimePolicy := assets.BuiltinPolicyCSV
	claims := jwt.RegisteredClaims{
		Subject: "foo",
	}
	assert.False(t, enf.EnforceRuntimePolicy("", runtimePolicy, claims, "applications", "get", "foo/bar"))
	enf.SetClaimsEnforcerFunc(func(_ jwt.Claims, _ ...any) bool {
		return true
	})
	assert.True(t, enf.EnforceRuntimePolicy("", runtimePolicy, claims, "applications", "get", "foo/bar"))
}

// TestInvalidRuntimePolicy tests when an invalid policy is supplied, it falls back to normal enforcement
func TestInvalidRuntimePolicy(t *testing.T) {
	cm := fakeConfigMap()
	kubeclientset := fake.NewClientset(cm)
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
	require.NoError(t, enf.syncUpdate(fakeConfigMap(), noOpUpdate))
	_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
	assert.True(t, enf.EnforceRuntimePolicy("", "", "admin", "applications", "update", "foo/bar"))
	assert.False(t, enf.EnforceRuntimePolicy("", "", "role:readonly", "applications", "update", "foo/bar"))
	badPolicy := "this, is, not, a, good, policy"
	assert.True(t, enf.EnforceRuntimePolicy("", badPolicy, "admin", "applications", "update", "foo/bar"))
	assert.False(t, enf.EnforceRuntimePolicy("", badPolicy, "role:readonly", "applications", "update", "foo/bar"))
}

// TestInvalidPolicy tests that an invalid built-in or user-defined policy is rejected
func TestInvalidPolicy(t *testing.T) {
	kubeclientset := fake.NewClientset()
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
	badPolicy := "this, is, not, a, good, policy"
	require.ErrorContains(t, enf.SetBuiltinPolicy(badPolicy), "error creating casbin enforcer")
	require.NoError(t, enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV))
	require.ErrorContains(t, enf.SetUserPolicy(badPolicy), "error creating casbin enforcer")
}

func TestValidatePolicy(t *testing.T) {
	goodPolicies := []string{
		"p, role:admin, projects, delete, *, allow",
		"",
		"#",
		`p, "role,admin", projects, delete, *, allow`,
		` p, role:admin, projects, delete, *, allow `,
	}
	for _, good := range goodPolicies {
		require.NoError(t, ValidatePolicy(good))
	}
	badPolicies := []string{
		"this, is, not, a, good, policy",
		"this\ttoo",
	}
	for _, bad := range badPolicies {
		require.Error(t, ValidatePolicy(bad))
	}
}

// TestEnforceErrorMessage ensures we give descriptive error message
func TestEnforceErrorMessage(t *testing.T) {
	kubeclientset := fake.NewClientset()
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
	err := enf.syncUpdate(fakeConfigMap(), noOpUpdate)
	require.NoError(t, err)

	require.EqualError(t, enf.EnforceErr("admin", "applications", "get", "foo/bar"), "rpc error: code = PermissionDenied desc = permission denied: applications, get, foo/bar")

	require.EqualError(t, enf.EnforceErr(), "rpc error: code = PermissionDenied desc = permission denied")

	//nolint:staticcheck
	ctx := context.WithValue(t.Context(), "claims", &jwt.RegisteredClaims{Subject: "proj:default:admin"})
	require.EqualError(t, enf.EnforceErr(ctx.Value("claims"), "project"), "rpc error: code = PermissionDenied desc = permission denied: project, sub: proj:default:admin")

	iat := time.Unix(int64(1593035962), 0).Format(time.RFC3339)
	exp := "rpc error: code = PermissionDenied desc = permission denied: project, sub: proj:default:admin, iat: " + iat
	//nolint:staticcheck
	ctx = context.WithValue(t.Context(), "claims", &jwt.RegisteredClaims{Subject: "proj:default:admin", IssuedAt: jwt.NewNumericDate(time.Unix(int64(1593035962), 0))})
	require.EqualError(t, enf.EnforceErr(ctx.Value("claims"), "project"), exp)

	//nolint:staticcheck
	ctx = context.WithValue(t.Context(), "claims", &jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now())})
	require.EqualError(t, enf.EnforceErr(ctx.Value("claims"), "project"), "rpc error: code = PermissionDenied desc = permission denied: project")

	//nolint:staticcheck
	ctx = context.WithValue(t.Context(), "claims", &jwt.RegisteredClaims{Subject: "proj:default:admin", IssuedAt: nil})
	assert.EqualError(t, enf.EnforceErr(ctx.Value("claims"), "project"), "rpc error: code = PermissionDenied desc = permission denied: project, sub: proj:default:admin")
}

func TestDefaultGlobMatchMode(t *testing.T) {
	kubeclientset := fake.NewClientset()
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
	require.NoError(t, enf.syncUpdate(fakeConfigMap(), noOpUpdate))
	policy := `
p, alice, clusters, get, "https://github.com/*/*.git", allow
`
	_ = enf.SetUserPolicy(policy)

	assert.True(t, enf.Enforce("alice", "clusters", "get", "https://github.com/argoproj/argo-cd.git"))
	assert.False(t, enf.Enforce("alice", "repositories", "get", "https://github.com/argoproj/argo-cd.git"))
}

func TestGlobMatchMode(t *testing.T) {
	cm := fakeConfigMap()
	cm.Data[ConfigMapMatchModeKey] = GlobMatchMode
	kubeclientset := fake.NewClientset()
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
	require.NoError(t, enf.syncUpdate(cm, noOpUpdate))
	policy := `
p, alice, clusters, get, "https://github.com/*/*.git", allow
`
	_ = enf.SetUserPolicy(policy)

	assert.True(t, enf.Enforce("alice", "clusters", "get", "https://github.com/argoproj/argo-cd.git"))
	assert.False(t, enf.Enforce("alice", "clusters", "get", "https://github.com/argo-cd.git"))
}

func TestRegexMatchMode(t *testing.T) {
	cm := fakeConfigMap()
	cm.Data[ConfigMapMatchModeKey] = RegexMatchMode
	kubeclientset := fake.NewClientset()
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
	require.NoError(t, enf.syncUpdate(cm, noOpUpdate))
	policy := `
p, alice, clusters, get, "https://github.com/argo[a-z]{4}/argo-[a-z]+.git", allow
`
	_ = enf.SetUserPolicy(policy)

	assert.True(t, enf.Enforce("alice", "clusters", "get", "https://github.com/argoproj/argo-cd.git"))
	assert.False(t, enf.Enforce("alice", "clusters", "get", "https://github.com/argoproj/1argo-cd.git"))
}

// TestRegexMatchModeBuiltinPolicy verifies the built-in roles keep working in regex match mode
// and that binding a subject to a built-in role does not shadow its other permissions.
// https://github.com/argoproj/argo-cd/issues/13127
func TestRegexMatchModeBuiltinPolicy(t *testing.T) {
	cm := fakeConfigMap()
	cm.Data[ConfigMapMatchModeKey] = RegexMatchMode
	cm.Data[ConfigMapPolicyCSVKey] = `
p, role:deployer, applications, sync, .+/.+-stable-.+, allow
g, team, role:readonly
g, team, role:deployer
`
	kubeclientset := fake.NewClientset()
	enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
	require.NoError(t, enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV))
	require.NoError(t, enf.syncUpdate(cm, noOpUpdate))

	assert.True(t, enf.Enforce("role:readonly", "applications", "get", "proj/app"))
	assert.True(t, enf.Enforce("role:readonly", "clusters", "get", "https://kubernetes.default.svc"))
	assert.False(t, enf.Enforce("role:readonly", "applications", "sync", "proj/app"))
	assert.True(t, enf.EnforceRuntimePolicy("project", "p, unrelated, applications, get, ^.*/.*$, allow", "role:readonly", "applications", "get", "project/app"))

	assert.True(t, enf.Enforce("admin", "applications", "delete", "proj/app"))
	assert.True(t, enf.Enforce("admin", "applications", "action/apps/Deployment/restart", "proj/app"))
	assert.True(t, enf.Enforce("admin", "applications", "get", "proj/app"))
	assert.False(t, enf.Enforce("admin", "exec", "create", "app-without-project"))

	assert.True(t, enf.Enforce("team", "applications", "get", "proj/app"))
	assert.True(t, enf.Enforce("team", "applications", "sync", "proj/app-stable-ko"))
	assert.False(t, enf.Enforce("team", "applications", "sync", "proj/app-dev-ko"))

	enf.SetDefaultRole("role:readonly")
	assert.True(t, enf.Enforce("bob", "applications", "get", "proj/app"))
	assert.False(t, enf.Enforce("bob", "applications", "delete", "proj/app"))
}

func TestGlobToRegex(t *testing.T) {
	tests := map[string]string{
		"applications":              "^applications$",
		"*":                         "^.*$",
		"*/*":                       "^.*/.*$",
		"action/*":                  "^action/.*$",
		"https://example.com/a.b?c": `^https://example\.com/a\.b\?c$`,
	}
	for glob, expected := range tests {
		assert.Equal(t, expected, globToRegex(glob), glob)
	}
}

func TestGlobMatchFunc(t *testing.T) {
	ok, _ := globMatchFunc("arg1")
	assert.False(t, ok.(bool))

	ok, _ = globMatchFunc(time.Now(), "arg2")
	assert.False(t, ok.(bool))

	ok, _ = globMatchFunc("arg1", time.Now())
	assert.False(t, ok.(bool))

	ok, _ = globMatchFunc("arg/123", "arg/*")
	assert.True(t, ok.(bool))
}

func TestLoadPolicyLine(t *testing.T) {
	t.Run("Valid permission line", func(t *testing.T) {
		policy := `p, role:Myrole, applications, *, myproj/*, allow`
		model := newBuiltInModel()
		require.NoError(t, loadPolicyLine(policy, model, false))
	})
	t.Run("Valid grant line", func(t *testing.T) {
		policy := `g, your-github-org:your-team, role:org-admin`
		model := newBuiltInModel()
		require.NoError(t, loadPolicyLine(policy, model, false))
	})
	t.Run("Empty policy line", func(t *testing.T) {
		policy := ""
		model := newBuiltInModel()
		require.NoError(t, loadPolicyLine(policy, model, false))
	})
	t.Run("Comment policy line", func(t *testing.T) {
		policy := "# Some comment"
		model := newBuiltInModel()
		require.NoError(t, loadPolicyLine(policy, model, false))
	})
	t.Run("Invalid policy line: single token", func(t *testing.T) {
		policy := "p"
		model := newBuiltInModel()
		require.Error(t, loadPolicyLine(policy, model, false))
	})
	t.Run("Invalid policy line: plain text", func(t *testing.T) {
		policy := "Some comment"
		model := newBuiltInModel()
		require.Error(t, loadPolicyLine(policy, model, false))
	})
	t.Run("Invalid policy line", func(t *testing.T) {
		policy := "agh, foo, bar"
		model := newBuiltInModel()
		require.Error(t, loadPolicyLine(policy, model, false))
	})
	t.Run("Invalid policy line missing comma", func(t *testing.T) {
		policy := "p, role:Myrole, applications, *, myproj/* allow"
		model := newBuiltInModel()
		require.Error(t, loadPolicyLine(policy, model, false))
	})
	t.Run("Invalid policy line missing policy type", func(t *testing.T) {
		policy := ", role:Myrole, applications, *, myproj/*, allow"
		model := newBuiltInModel()
		require.Error(t, loadPolicyLine(policy, model, false))
	})
	t.Run("Subjects keep their case by default", func(t *testing.T) {
		model := newBuiltInModel()
		require.NoError(t, loadPolicyLine(`p, role:Myrole, applications, *, MyProj/*, allow`, model, false))
		require.NoError(t, loadPolicyLine(`g, User.Name@example.org, role:Myrole`, model, false))
		assert.Equal(t, []string{"role:Myrole", "applications", "*", "MyProj/*", "allow"}, model["p"]["p"].Policy[0])
		assert.Equal(t, []string{"User.Name@example.org", "role:Myrole"}, model["g"]["g"].Policy[0])
	})
	t.Run("Subjects are lowercased when case-insensitive subjects are enabled", func(t *testing.T) {
		model := newBuiltInModel()
		require.NoError(t, loadPolicyLine(`p, role:Myrole, applications, *, MyProj/*, allow`, model, true))
		require.NoError(t, loadPolicyLine(`g, User.Name@example.org, role:Myrole`, model, true))
		// only the subject is folded, resource, action and object keep their case
		assert.Equal(t, []string{"role:myrole", "applications", "*", "MyProj/*", "allow"}, model["p"]["p"].Policy[0])
		assert.Equal(t, []string{"user.name@example.org", "role:myrole"}, model["g"]["g"].Policy[0])
	})
}

func TestFoldSubject(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: "", want: ""},
		{in: "user.name@example.org", want: "user.name@example.org"},
		{in: "User.Name@Example.ORG", want: "user.name@example.org"},
		{in: "role:Admin", want: "role:admin"},
		{in: "My-Org:Team_1", want: "my-org:team_1"},
		// non-ASCII letters are left alone, even where Unicode case mapping would change them
		{in: "J\u00fcrgen.M\u00dcller@example.org", want: "j\u00fcrgen.m\u00dcller@example.org"},
		// the Kelvin sign (U+212A) must not become an ASCII 'k'
		{in: "\u212Aevin@example.org", want: "\u212Aevin@example.org"},
		// U+0130 (capital I with dot) must not become an ASCII 'i'
		{in: "\u0130smail@example.org", want: "\u0130smail@example.org"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			assert.Equal(t, tt.want, foldSubject(tt.in))
		})
	}
}

func TestParseCaseInsensitiveSubjects(t *testing.T) {
	tests := []struct {
		value string
		want  bool
	}{
		{value: "", want: false},
		{value: "true", want: true},
		{value: "True", want: true},
		{value: " true\n", want: true},
		{value: "1", want: true},
		{value: "false", want: false},
		{value: "0", want: false},
		{value: "yes", want: false},
		{value: "garbage", want: false},
	}
	for _, tt := range tests {
		t.Run("value "+tt.value, func(t *testing.T) {
			assert.Equal(t, tt.want, ParseCaseInsensitiveSubjects(tt.value))
		})
	}
}

func TestCaseInsensitiveSubjects(t *testing.T) {
	const userPolicy = `
p, role:Deployer, applications, sync, Default/*, allow
g, user.name@example.org, role:admin
g, Team.Lead@Example.org, role:Deployer
`
	newEnforcerWithPolicy := func(t *testing.T, cmData map[string]string) *Enforcer {
		t.Helper()
		kubeclientset := fake.NewClientset()
		enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
		cm := fakeConfigMap()
		maps.Copy(cm.Data, cmData)
		cm.Data[ConfigMapPolicyCSVKey] = userPolicy
		require.NoError(t, enf.syncUpdate(cm, noOpUpdate))
		require.NoError(t, enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV))
		return enf
	}

	t.Run("subjects are case-sensitive by default", func(t *testing.T) {
		enf := newEnforcerWithPolicy(t, nil)
		assert.True(t, enf.Enforce("user.name@example.org", "applications", "get", "foo/bar"))
		assert.False(t, enf.Enforce("User.Name@example.org", "applications", "get", "foo/bar"))
		assert.True(t, enf.Enforce("Team.Lead@Example.org", "applications", "sync", "Default/app"))
		assert.False(t, enf.Enforce("team.lead@example.org", "applications", "sync", "Default/app"))
	})

	t.Run("invalid config map value keeps subjects case-sensitive", func(t *testing.T) {
		enf := newEnforcerWithPolicy(t, map[string]string{ConfigMapCaseInsensitiveSubjectsKey: "yes"})
		assert.False(t, enf.Enforce("User.Name@example.org", "applications", "get", "foo/bar"))
	})

	t.Run("mixed-case request subject matches lowercase policy subject", func(t *testing.T) {
		enf := newEnforcerWithPolicy(t, map[string]string{ConfigMapCaseInsensitiveSubjectsKey: "true"})
		assert.True(t, enf.Enforce("user.name@example.org", "applications", "get", "foo/bar"))
		assert.True(t, enf.Enforce("User.Name@example.org", "applications", "get", "foo/bar"))
		assert.True(t, enf.Enforce("USER.NAME@EXAMPLE.ORG", "applications", "delete", "foo/bar"))
		assert.False(t, enf.Enforce("other.user@example.org", "applications", "get", "foo/bar"))
	})

	t.Run("lowercase request subject matches mixed-case policy subject and role", func(t *testing.T) {
		enf := newEnforcerWithPolicy(t, map[string]string{ConfigMapCaseInsensitiveSubjectsKey: "true"})
		assert.True(t, enf.Enforce("team.lead@example.org", "applications", "sync", "Default/app"))
		assert.True(t, enf.Enforce("Team.Lead@Example.org", "applications", "sync", "Default/app"))
		assert.True(t, enf.Enforce("role:deployer", "applications", "sync", "Default/app"))
	})

	t.Run("non-ASCII look-alike characters never match ASCII subjects", func(t *testing.T) {
		enf := newEnforcerWithPolicy(t, map[string]string{ConfigMapCaseInsensitiveSubjectsKey: "true"})
		require.NoError(t, enf.SetUserPolicy("g, kevin@example.org, role:admin\ng, M\u00fcller@example.org, role:admin"))
		assert.True(t, enf.Enforce("Kevin@example.org", "applications", "get", "foo/bar"))
		// Kelvin sign instead of 'k': strings.ToLower would map it to 'k' and grant admin
		assert.False(t, enf.Enforce("\u212Aevin@example.org", "applications", "get", "foo/bar"))
		// non-ASCII letters are compared exactly, only the ASCII letters are folded
		assert.True(t, enf.Enforce("m\u00fcller@example.org", "applications", "get", "foo/bar"))
		assert.False(t, enf.Enforce("M\u00dcLLER@example.org", "applications", "get", "foo/bar"))
	})

	t.Run("resources, actions and objects stay case-sensitive", func(t *testing.T) {
		enf := newEnforcerWithPolicy(t, map[string]string{ConfigMapCaseInsensitiveSubjectsKey: "true"})
		assert.False(t, enf.Enforce("team.lead@example.org", "applications", "sync", "default/app"))
		assert.False(t, enf.Enforce("team.lead@example.org", "Applications", "sync", "Default/app"))
		assert.False(t, enf.Enforce("team.lead@example.org", "applications", "Sync", "Default/app"))
	})

	t.Run("default role is folded", func(t *testing.T) {
		enf := newEnforcerWithPolicy(t, map[string]string{
			ConfigMapCaseInsensitiveSubjectsKey: "true",
			ConfigMapPolicyDefaultKey:           "role:ReadOnly",
		})
		assert.True(t, enf.Enforce("nobody", "applications", "get", "foo/bar"))
		assert.False(t, enf.Enforce("nobody", "applications", "delete", "foo/bar"))
	})

	t.Run("runtime project policy is folded", func(t *testing.T) {
		enf := newEnforcerWithPolicy(t, map[string]string{ConfigMapCaseInsensitiveSubjectsKey: "true"})
		projPolicy := "p, proj:my-proj:Maintainer, applications, get, my-proj/*, allow\ng, Proj.Member@Example.org, proj:my-proj:Maintainer"
		assert.True(t, enf.EnforceRuntimePolicy("my-proj", projPolicy, "proj.member@example.org", "applications", "get", "my-proj/app"))
		assert.True(t, enf.EnforceRuntimePolicy("my-proj", projPolicy, "PROJ.MEMBER@EXAMPLE.ORG", "applications", "get", "my-proj/app"))
		assert.True(t, enf.EnforceRuntimePolicy("my-proj", projPolicy, "proj:my-proj:maintainer", "applications", "get", "my-proj/app"))
		assert.False(t, enf.EnforceRuntimePolicy("my-proj", projPolicy, "proj.member@example.org", "applications", "get", "other-proj/app"))
	})

	t.Run("switching the option off via config map restores case-sensitive matching", func(t *testing.T) {
		enf := newEnforcerWithPolicy(t, map[string]string{ConfigMapCaseInsensitiveSubjectsKey: "true"})
		assert.True(t, enf.Enforce("User.Name@example.org", "applications", "get", "foo/bar"))

		cm := fakeConfigMap()
		cm.Data[ConfigMapPolicyCSVKey] = userPolicy
		cm.Data[ConfigMapCaseInsensitiveSubjectsKey] = "false"
		require.NoError(t, enf.syncUpdate(cm, noOpUpdate))
		assert.False(t, enf.Enforce("User.Name@example.org", "applications", "get", "foo/bar"))
		assert.True(t, enf.Enforce("user.name@example.org", "applications", "get", "foo/bar"))
	})

	t.Run("a rejected config map update does not change the setting", func(t *testing.T) {
		enf := newEnforcerWithPolicy(t, nil)
		assert.False(t, enf.Enforce("User.Name@example.org", "applications", "get", "foo/bar"))

		cm := fakeConfigMap()
		cm.Data[ConfigMapPolicyCSVKey] = userPolicy
		cm.Data[ConfigMapCaseInsensitiveSubjectsKey] = "true"
		failingUpdate := func(_ *corev1.ConfigMap) error { return errors.New("invalid scopes") }
		require.Error(t, enf.syncUpdate(cm, failingUpdate))

		// the old policy is still loaded, so it must still be matched case-sensitively
		assert.False(t, enf.Enforce("User.Name@example.org", "applications", "get", "foo/bar"))
		assert.True(t, enf.Enforce("user.name@example.org", "applications", "get", "foo/bar"))
		assert.Equal(t, "User.Name@example.org", enf.NormalizeSubject(enf.CreateEnforcerWithRuntimePolicy("", ""), "User.Name@example.org"))

		// the same update applied successfully switches the setting on
		require.NoError(t, enf.syncUpdate(cm, noOpUpdate))
		assert.True(t, enf.Enforce("User.Name@example.org", "applications", "get", "foo/bar"))
	})

	t.Run("NormalizeSubject follows the setting the enforcer was created with", func(t *testing.T) {
		enf := newEnforcerWithPolicy(t, nil)
		caseSensitiveEnf := enf.CreateEnforcerWithRuntimePolicy("", "")
		assert.Equal(t, "User.Name@example.org", enf.NormalizeSubject(caseSensitiveEnf, "User.Name@example.org"))

		enf.SetCaseInsensitiveSubjects(true)
		caseInsensitiveEnf := enf.CreateEnforcerWithRuntimePolicy("", "")
		assert.Equal(t, "user.name@example.org", enf.NormalizeSubject(caseInsensitiveEnf, "User.Name@example.org"))
		// an enforcer obtained before the change keeps its own setting
		assert.Equal(t, "User.Name@example.org", enf.NormalizeSubject(caseSensitiveEnf, "User.Name@example.org"))
	})

	t.Run("an enforcer not created by this package falls back to the current setting", func(t *testing.T) {
		enf := newEnforcerWithPolicy(t, map[string]string{ConfigMapCaseInsensitiveSubjectsKey: "true"})
		// a raw casbin enforcer with policies that were lowercased when they were loaded
		raw, err := newEnforcerSafe(globMatchFunc, newBuiltInModel(), newAdapter("", "", "p, User.Name@example.org, applications, get, foo/bar, allow", true))
		require.NoError(t, err)

		assert.Equal(t, "user.name@example.org", enf.NormalizeSubject(raw, "User.Name@example.org"))
		assert.True(t, enf.EnforceWithCustomEnforcer(raw, "USER.NAME@EXAMPLE.ORG", "applications", "get", "foo/bar"))

		enf.SetCaseInsensitiveSubjects(false)
		assert.Equal(t, "User.Name@example.org", enf.NormalizeSubject(raw, "User.Name@example.org"))
		assert.False(t, enf.EnforceWithCustomEnforcer(raw, "USER.NAME@EXAMPLE.ORG", "applications", "get", "foo/bar"))
	})

	t.Run("an enforcer keeps the setting its policies were loaded with", func(t *testing.T) {
		// A deny for the exact spelling must win no matter which setting is active. If the request
		// subject were lowercased against policies that were loaded case-sensitively, only the
		// allow would match and the deny would be bypassed.
		kubeclientset := fake.NewClientset()
		enf := NewEnforcer(kubeclientset, fakeNamespace, fakeConfigMapName, nil)
		cm := fakeConfigMap()
		cm.Data[ConfigMapPolicyCSVKey] = "p, alice, applications, delete, foo/bar, allow\np, Alice, applications, delete, foo/bar, deny"
		require.NoError(t, enf.syncUpdate(cm, noOpUpdate))

		caseSensitiveEnf := enf.CreateEnforcerWithRuntimePolicy("", "")
		assert.False(t, enf.EnforceWithCustomEnforcer(caseSensitiveEnf, "Alice", "applications", "delete", "foo/bar"))
		assert.True(t, enf.EnforceWithCustomEnforcer(caseSensitiveEnf, "alice", "applications", "delete", "foo/bar"))

		// the setting flips while the old enforcer is still in use
		enf.SetCaseInsensitiveSubjects(true)
		assert.False(t, enf.EnforceWithCustomEnforcer(caseSensitiveEnf, "Alice", "applications", "delete", "foo/bar"))
		assert.True(t, enf.EnforceWithCustomEnforcer(caseSensitiveEnf, "alice", "applications", "delete", "foo/bar"))

		// a fresh enforcer folds both policies onto the same subject, so the deny applies to every spelling
		caseInsensitiveEnf := enf.CreateEnforcerWithRuntimePolicy("", "")
		assert.False(t, enf.EnforceWithCustomEnforcer(caseInsensitiveEnf, "Alice", "applications", "delete", "foo/bar"))
		assert.False(t, enf.EnforceWithCustomEnforcer(caseInsensitiveEnf, "alice", "applications", "delete", "foo/bar"))
		assert.False(t, enf.Enforce("ALICE", "applications", "delete", "foo/bar"))

		// and the other way round: an enforcer created with the setting on keeps folding after it is switched off
		enf.SetCaseInsensitiveSubjects(false)
		assert.False(t, enf.EnforceWithCustomEnforcer(caseInsensitiveEnf, "alice", "applications", "delete", "foo/bar"))
		assert.True(t, enf.Enforce("alice", "applications", "delete", "foo/bar"))
	})
}
