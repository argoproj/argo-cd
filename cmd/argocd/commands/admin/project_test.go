package admin

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/pkg/client/clientset/versioned/fake"
)

const (
	namespace = "default"
)

func newProj(name string, roleNames ...string) *v1alpha1.AppProject {
	var roles []v1alpha1.ProjectRole
	for i := range roleNames {
		roles = append(roles, v1alpha1.ProjectRole{Name: roleNames[i]})
	}
	return &v1alpha1.AppProject{
		Name:      name,
		Namespace: namespace, Spec: v1alpha1.AppProjectSpec{
			Roles: roles,
		},
	}
}

func TestUpdateProjects_FindMatchingProject(t *testing.T) {
	ctx := t.Context()

	clientset := fake.NewSimpleClientset(newProj("foo", "test"), newProj("bar", "test"))

	modification, err := getModification("set", "applications", "*", "allow")
	require.NoError(t, err)
	err = updateProjects(ctx, clientset.ArgoprojV1alpha1().AppProjects(namespace), "ba*", "*", "set", modification, false)
	require.NoError(t, err)

	fooProj, err := clientset.ArgoprojV1alpha1().AppProjects(namespace).Get(ctx, "foo", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, fooProj.Spec.Roles[0].Policies)

	barProj, err := clientset.ArgoprojV1alpha1().AppProjects(namespace).Get(ctx, "bar", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"p, proj:bar:test, applications, set, bar/*, allow"}, barProj.Spec.Roles[0].Policies)
}

func TestUpdateProjects_FindMatchingRole(t *testing.T) {
	ctx := t.Context()

	clientset := fake.NewSimpleClientset(newProj("proj", "foo", "bar"))

	modification, err := getModification("set", "applications", "*", "allow")
	require.NoError(t, err)
	err = updateProjects(ctx, clientset.ArgoprojV1alpha1().AppProjects(namespace), "*", "fo*", "set", modification, false)
	require.NoError(t, err)

	proj, err := clientset.ArgoprojV1alpha1().AppProjects(namespace).Get(ctx, "proj", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"p, proj:proj:foo, applications, set, proj/*, allow"}, proj.Spec.Roles[0].Policies)
	assert.Empty(t, proj.Spec.Roles[1].Policies)
}

func TestUpdateRolePolicyResourceHelp(t *testing.T) {
	flag := NewUpdatePolicyRuleCommand().Flags().Lookup("resource")
	require.NotNil(t, flag)
	assert.Contains(t, flag.Usage, "applications, applicationsets, clusters, exec, logs, repositories")
	assert.Contains(t, flag.Usage, "Required for set")
	assert.Contains(t, flag.Usage, "'*'")
}

func TestUpdateProjects_MatchResourceAndAction(t *testing.T) {
	const (
		scopedWildcard = "p, proj:proj:reader, *, get, proj/private, allow"
		appDeny        = "p, proj:proj:reader, applications, get, proj/private, deny"
		wildcardGet    = "p, proj:proj:reader, *, get, proj/*, allow"
		appGet         = "p, proj:proj:reader, applications, get, proj/*, allow"
		logGet         = "p, proj:proj:reader, logs, get, proj/*, allow"
		logDeny        = "p, proj:proj:reader, logs, get, proj/*, deny"
	)
	for _, tt := range []struct {
		name      string
		operation string
		resource  string
		before    []string
		want      []string
	}{
		{"add logs without replacing applications", "set", "logs", []string{appGet}, []string{appGet, logGet}},
		{"update only logs", "set", "logs", []string{appGet, logDeny}, []string{appGet, logGet}},
		{"remove only logs", "remove", "logs", []string{appGet, logGet}, []string{appGet}},
		{"remove absent resource", "remove", "logs", []string{appGet}, []string{appGet}},
		{"set preserves a legacy wildcard", "set", "logs", []string{wildcardGet}, []string{wildcardGet, logGet}},
		{"remove only the literal wildcard", "remove", "*", []string{appGet, wildcardGet}, []string{appGet}},
		{"remove only the first wildcard", "remove", "*", []string{wildcardGet, scopedWildcard}, []string{scopedWildcard}},
		{"wildcard cleanup preserves a scoped deny", "remove", "*", []string{wildcardGet, appDeny, appGet}, []string{appDeny, appGet}},
		{"remove without resource removes only the first match", "remove", "", []string{appGet, logGet}, []string{logGet}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proj := newProj("proj", "reader")
			proj.Spec.Roles[0].Policies = tt.before
			projects := fake.NewSimpleClientset(proj).ArgoprojV1alpha1().AppProjects(namespace)
			modification, err := getModification(tt.operation, tt.resource, "*", "allow")
			require.NoError(t, err)
			require.NoError(t, updateProjects(t.Context(), projects, "proj", "reader", "get", modification, false))

			got, err := projects.Get(t.Context(), "proj", metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.Spec.Roles[0].Policies)
		})
	}
}

func TestGetModification_RejectInvalidResource(t *testing.T) {
	for _, tt := range []struct {
		operation string
		resource  string
	}{
		{"set", ""},
		{"set", "*"},
		{"set", "logz"},
		{"remove", "logz"},
	} {
		t.Run(tt.operation+"/"+tt.resource, func(t *testing.T) {
			_, err := getModification(tt.operation, tt.resource, "*", "allow")
			require.ErrorContains(t, err, "--resource")
		})
	}
}

func TestGetModification_SetPolicy(t *testing.T) {
	modification, err := getModification("set", "applications", "*", "allow")
	require.NoError(t, err)
	resource, policy := modification("proj", "myaction")
	assert.Equal(t, "applications", resource)
	assert.Equal(t, "applications, myaction, proj/*, allow", policy)
}

func TestGetModification_RemovePolicy(t *testing.T) {
	modification, err := getModification("remove", "logs", "", "")
	require.NoError(t, err)
	resource, policy := modification("proj", "myaction")
	assert.Equal(t, "logs", resource)
	assert.Empty(t, policy)
}

func TestGetModification_NotSupported(t *testing.T) {
	_, err := getModification("bar", "*", "*", "allow")
	assert.Errorf(t, err, "modification bar is not supported")
}
