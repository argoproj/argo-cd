package e2e

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/argoproj/argo-cd/v3/common"
	applicationpkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/application"
	"github.com/argoproj/argo-cd/v3/util/argo"
	"github.com/argoproj/argo-cd/v3/util/clusterauth"
	utilio "github.com/argoproj/argo-cd/v3/util/io"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	. "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"

	. "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	. "github.com/argoproj/argo-cd/v3/test/e2e/fixture"
	. "github.com/argoproj/argo-cd/v3/test/e2e/fixture/app"
)

// when we have a config map generator, AND the ignore annotation, it is ignored in the app's sync status
func TestDeployment(t *testing.T) {
	Given(t).
		Path("deployment").
		When().
		CreateApp().
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationSucceeded)).
		Expect(SyncStatusIs(SyncStatusCodeSynced)).
		Expect(HealthIs(health.HealthStatusHealthy)).
		When().
		PatchFile("deployment.yaml", `[
    {
        "op": "replace",
        "path": "/spec/template/spec/containers/0/image",
        "value": "nginx:1.17.4-alpine"
    }
]`).
		Sync()
}

func TestDeploymentWithAnnotationTrackingMode(t *testing.T) {
	ctx := Given(t)

	require.NoError(t, SetTrackingMethod(string(TrackingMethodAnnotation)))
	ctx.
		Path("deployment").
		When().
		CreateApp().
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationSucceeded)).
		Expect(SyncStatusIs(SyncStatusCodeSynced)).
		Expect(HealthIs(health.HealthStatusHealthy)).
		When().
		Then().
		And(func(_ *Application) {
			out, err := RunCli("app", "manifests", ctx.AppName())
			require.NoError(t, err)
			assert.Contains(t, out, fmt.Sprintf(`annotations:
    argocd.argoproj.io/tracking-id: %s:apps/Deployment:%s/nginx-deployment
`, ctx.AppName(), ctx.DeploymentNamespace()))
		})
}

func TestDeploymentWithLabelTrackingMode(t *testing.T) {
	ctx := Given(t)
	require.NoError(t, SetTrackingMethod(string(TrackingMethodLabel)))
	ctx.
		Path("deployment").
		When().
		CreateApp().
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationSucceeded)).
		Expect(SyncStatusIs(SyncStatusCodeSynced)).
		Expect(HealthIs(health.HealthStatusHealthy)).
		When().
		Then().
		And(func(_ *Application) {
			out, err := RunCli("app", "manifests", ctx.AppName())
			require.NoError(t, err)
			assert.Contains(t, out, fmt.Sprintf(`labels:
    app: nginx
    app.kubernetes.io/instance: %s
`, ctx.AppName()))
		})
}

func TestDeploymentWithoutTrackingMode(t *testing.T) {
	ctx := Given(t)
	ctx.
		Path("deployment").
		When().
		CreateApp().
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationSucceeded)).
		Expect(SyncStatusIs(SyncStatusCodeSynced)).
		Expect(HealthIs(health.HealthStatusHealthy)).
		When().
		Then().
		And(func(_ *Application) {
			out, err := RunCli("app", "manifests", ctx.AppName())
			require.NoError(t, err)
			assert.Contains(t, out, fmt.Sprintf(`annotations:
    argocd.argoproj.io/tracking-id: %s:apps/Deployment:%s/nginx-deployment
`, ctx.AppName(), ctx.DeploymentNamespace()))
		})
}

// This test verifies that Argo CD can:
// A) Deploy to a cluster where the URL of the cluster contains a query parameter: e.g. https://(kubernetes-url):443/?context=some-val
// and
// B) Multiple users can deploy to the same K8s cluster, using above mechanism (but with different Argo CD Cluster Secrets, and different ServiceAccounts)
func TestDeployToKubernetesAPIURLWithQueryParameter(t *testing.T) {
	// We test with both a cluster-scoped, and a non-cluster scoped, Argo CD Cluster Secret.
	clusterScopedParam := []bool{false, true}
	for _, clusterScoped := range clusterScopedParam {
		ctx := Given(t)

		// Simulate two users, each with their own Argo CD cluster secret that can only deploy to their Namespace
		users := []string{"user1", "user2"}

		for _, username := range users {
			ns, _, destName, _ := createNamespaceScopedUser(ctx, username, clusterScoped)

			GivenWithSameState(ctx).
				Name("e2e-test-app-"+username).
				DestName(destName).
				Path("deployment").
				When().
				CreateWithNoNameSpace("--dest-namespace", ns).
				Sync().
				Then().
				Expect(OperationPhaseIs(OperationSucceeded)).
				Expect(SyncStatusIs(SyncStatusCodeSynced)).
				Expect(HealthIs(health.HealthStatusHealthy))
		}
	}
}

// This test verifies that Argo CD can:
// When multiple Argo CD cluster secrets used to deploy to the same cluster (using query parameters), that the ServiceAccount RBAC
// fully enforces user boundary.
// Our simulated user's ServiceAccounts should not be able to deploy into a namespace that is outside that SA's RBAC.
func TestArgoCDSupportsMultipleServiceAccountsWithDifferingRBACOnSameCluster(t *testing.T) {
	// We test with both a cluster-scoped, and a non-cluster scoped, Argo CD Cluster Secret.
	clusterScopedParam := []bool{ /*false,*/ true}

	for _, clusterScoped := range clusterScopedParam {
		ctx := Given(t)

		// Simulate two users, each with their own Argo CD cluster secret that can only deploy to their Namespace
		users := []string{"user1", "user2"}
		nsInfo := make(map[string]struct {
			namespace      string
			serviceAccount string
			destName       string
		})

		for _, username := range users {
			ns, sa, destName, _ := createNamespaceScopedUser(ctx, username, clusterScoped)
			nsInfo[username] = struct {
				namespace      string
				serviceAccount string
				destName       string
			}{namespace: ns, serviceAccount: sa, destName: destName}
		}

		for idx, username := range users {
			// we should use user-a's serviceaccount to deploy to user-b's namespace, and vice versa
			// - If everything as working as expected, this should fail.
			otherUser := users[(idx+1)%len(users)]

			// e.g. Attempt to deploy to user1's namespace, with user2's cluster Secret. This should fail, as user2's cluster Secret does not have the requisite permissions.
			consequences := GivenWithSameState(ctx).
				Name("e2e-test-app-"+username).
				DestName(nsInfo[otherUser].destName).
				Path("deployment").
				When().
				CreateWithNoNameSpace("--dest-namespace", nsInfo[username].namespace).IgnoreErrors().
				Sync().Then()

			// The error message differs based on whether the Argo CD Cluster Secret is namespace-scoped or cluster-scoped, but the idea is the same:
			// - Even when deploying to the same cluster using 2 separate ServiceAccounts, the RBAC of those ServiceAccounts should continue to fully enforce RBAC boundaries.

			if !clusterScoped {
				consequences.Expect(Condition(ApplicationConditionComparisonError, "Namespace \""+nsInfo[username].namespace+"\" for Deployment \"nginx-deployment\" is not managed"))
			} else {
				consequences.Expect(OperationMessageContains("User \"system:serviceaccount:" + nsInfo[otherUser].namespace + ":" + nsInfo[otherUser].serviceAccount + "\" cannot create resource \"deployments\" in API group \"apps\" in the namespace \"" + nsInfo[username].namespace + "\""))
			}
		}
	}
}

// generateReadOnlyClusterRoleandBindingForServiceAccount creates a ClusterRole/Binding that allows a ServiceAccount in a given namespace to read all resources on a cluster.
// - This allows the ServiceAccount to be used within a cluster-scoped Argo CD Cluster Secret
func generateReadOnlyClusterRoleandBindingForServiceAccount(c *Context, username, serviceAccountName, namespace string) (rbacv1.ClusterRole, rbacv1.ClusterRoleBinding) {
	clusterRole := rbacv1.ClusterRole{
		Name: DnsFriendly("read-all-"+username, "-"+c.ShortID()),
		Labels: map[string]string{
			TestingLabel: "true",
		},
		Rules: []rbacv1.PolicyRule{{
			Verbs:     []string{"get", "list", "watch"},
			Resources: []string{"*"},
			APIGroups: []string{"*"},
		}},
	}

	clusterRoleBinding := rbacv1.ClusterRoleBinding{
		Name: DnsFriendly("read-all-"+username, "-"+c.ShortID()),
		Labels: map[string]string{
			TestingLabel: "true",
		},
		Subjects: []rbacv1.Subject{{
			Kind:      rbacv1.ServiceAccountKind,
			Namespace: namespace,
			Name:      serviceAccountName,
		}},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "ClusterRole",
			Name:     clusterRole.Name,
		},
	}

	return clusterRole, clusterRoleBinding
}

// buildArgoCDClusterSecret build (but does not create) an Argo CD Cluster Secret object with the given values
func buildArgoCDClusterSecret(secretName, secretNamespace, clusterName, clusterServer, clusterConfigJSON, clusterResources, clusterNamespaces string) corev1.Secret {
	res := corev1.Secret{
		Name:      secretName,
		Namespace: secretNamespace,
		Labels: map[string]string{
			common.LabelKeySecretType: common.LabelValueSecretTypeCluster,
		},
		Data: map[string][]byte{
			"name":   []byte(clusterName),
			"server": []byte(clusterServer),
			"config": []byte(clusterConfigJSON),
		},
	}

	if clusterResources != "" {
		res.Data["clusterResources"] = []byte(clusterResources)
	}

	if clusterNamespaces != "" {
		res.Data["namespaces"] = []byte(clusterNamespaces)
	}

	return res
}

// createNamespaceScopedUser
// - username = name of Namespace the simulated user is able to deploy to
// - clusterScopedSecrets = whether the Service Account is namespace-scoped or cluster-scoped.
func createNamespaceScopedUser(c *Context, username string, clusterScopedSecrets bool) (namespace, serviceAccount, clusterName, roleName string) {
	return createNamespaceScopedUserWithRules(c, username, []rbacv1.PolicyRule{{
		Verbs:     []string{"*"},
		Resources: []string{"*"},
		APIGroups: []string{"*"},
	}}, clusterScopedSecrets)
}

func createNamespaceScopedUserWithRules(c *Context, username string, rules []rbacv1.PolicyRule, clusterScopedSecrets bool) (namespace, serviceAccount, clusterName, roleName string) {
	c.T().Helper()
	// Create a new Namespace for our simulated user
	ns := corev1.Namespace{
		Name: DnsFriendly(username, "-"+c.ShortID()),
		Labels: map[string]string{
			TestingLabel: "true",
		},
	}
	_, err := KubeClientset.CoreV1().Namespaces().Create(c.T().Context(), &ns, metav1.CreateOptions{})
	require.NoError(c.T(), err)

	// Create a ServiceAccount in that Namespace, which will be used for the Argo CD Cluster SEcret
	serviceAccountName := DnsFriendly(username, "-sa-"+c.ShortID())
	err = clusterauth.CreateServiceAccount(KubeClientset, serviceAccountName, ns.Name)
	require.NoError(c.T(), err)

	// Create a Role that allows the ServiceAccount to read/write all within the Namespace
	role := rbacv1.Role{
		Name:      DnsFriendly("allow-all", "-"+c.ShortID()),
		Namespace: ns.Name,
		Rules:     rules,
	}
	_, err = KubeClientset.RbacV1().Roles(role.Namespace).Create(c.T().Context(), &role, metav1.CreateOptions{})
	require.NoError(c.T(), err)

	// Bind the Role with the ServiceAccount in the Namespace
	roleBinding := rbacv1.RoleBinding{
		Name:      DnsFriendly("allow-all-binding", "-"+c.ShortID()),
		Namespace: ns.Name,
		Subjects: []rbacv1.Subject{{
			Kind:      rbacv1.ServiceAccountKind,
			Name:      serviceAccountName,
			Namespace: ns.Name,
		}},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "Role",
			Name:     role.Name,
		},
	}
	_, err = KubeClientset.RbacV1().RoleBindings(roleBinding.Namespace).Create(c.T().Context(), &roleBinding, metav1.CreateOptions{})
	require.NoError(c.T(), err)

	var token string

	// Attempting to patch the ServiceAccount can intermittently fail with 'failed to patch serviceaccount "(...)" with bearer token secret: Operation cannot be fulfilled on serviceaccounts "(...)": the object has been modified; please apply your changes to the latest version and try again'
	// We thus keep trying for up to 20 seconds.
	waitErr := wait.PollUntilContextTimeout(c.T().Context(), 1*time.Second, 20*time.Second, true, func(context.Context) (done bool, err error) {
		// Retrieve the bearer token from the ServiceAccount
		token, err = clusterauth.GetServiceAccountBearerToken(KubeClientset, ns.Name, serviceAccountName, time.Second*60)

		// Success is no error and a real token, otherwise keep trying
		return (err == nil && token != ""), nil
	})
	require.NoError(c.T(), waitErr)
	require.NotEmpty(c.T(), token)

	// In order to test a cluster-scoped Argo CD Cluster Secret, we may optionally grant the ServiceAccount read-all permissions at cluster scope.
	if clusterScopedSecrets {
		clusterRole, clusterRoleBinding := generateReadOnlyClusterRoleandBindingForServiceAccount(c, username, serviceAccountName, ns.Name)

		_, err := KubeClientset.RbacV1().ClusterRoles().Create(c.T().Context(), &clusterRole, metav1.CreateOptions{})
		require.NoError(c.T(), err)

		_, err = KubeClientset.RbacV1().ClusterRoleBindings().Create(c.T().Context(), &clusterRoleBinding, metav1.CreateOptions{})
		require.NoError(c.T(), err)
	}

	// Build the Argo CD Cluster Secret by using the service account token, and extracting needed values from kube config
	clusterSecretConfigJSON := ClusterConfig{
		BearerToken: token,
		Insecure:    true,
	}

	jsonStringBytes, err := json.Marshal(clusterSecretConfigJSON)
	require.NoError(c.T(), err)

	_, apiURL, err := extractKubeConfigValues()
	require.NoError(c.T(), err)

	clusterResourcesField := ""
	namespacesField := ""

	if !clusterScopedSecrets {
		clusterResourcesField = "false"
		namespacesField = ns.Name
	}

	// We create an Argo CD cluster Secret declaratively, using the K8s client, rather than via CLI, as the CLI doesn't currently
	// support Kubernetes API server URLs with query parameters.
	// The query parameter makes the URL unique to this test: Argo CD caches cluster connections by
	// URL, and a URL that an earlier test used could match a connection with that test's token.
	clusterName = DnsFriendly("test-"+username, "-"+c.ShortID())
	secret := buildArgoCDClusterSecret(clusterName, ArgoCDNamespace, clusterName, apiURL+"?user="+clusterName,
		string(jsonStringBytes), clusterResourcesField, namespacesField)

	// Finally, create the Cluster secret in the Argo CD E2E namespace
	_, err = KubeClientset.CoreV1().Secrets(secret.Namespace).Create(c.T().Context(), &secret, metav1.CreateOptions{})
	require.NoError(c.T(), err)
	return ns.Name, serviceAccountName, clusterName, role.Name
}

var resourceActionWithoutEventsRules = []rbacv1.PolicyRule{
	{
		Verbs:     []string{"get", "patch", "update", "list", "watch"},
		Resources: []string{"deployments", "deployments/status"},
		APIGroups: []string{"apps"},
	},
}

func runGuestbookResourceAction(t *testing.T, app *Application, deploymentNamespace string) {
	t.Helper()
	closer, client, err := ArgoCDClientset.NewApplicationClient()
	require.NoError(t, err)
	defer utilio.Close(closer)

	_, err = client.RunResourceActionV2(t.Context(), &applicationpkg.ResourceActionRunRequestV2{
		Name:         &app.Name,
		Group:        new("apps"),
		Kind:         new("Deployment"),
		Version:      new("v1"),
		Namespace:    new(deploymentNamespace),
		ResourceName: new("guestbook-ui"),
		Action:       new("sample"),
	})
	require.NoError(t, err)
}

func updateNamespaceRoleRules(t *testing.T, namespace, roleName string, rules []rbacv1.PolicyRule) {
	t.Helper()
	role, err := KubeClientset.RbacV1().Roles(namespace).Get(t.Context(), roleName, metav1.GetOptions{})
	require.NoError(t, err)
	role.Rules = rules
	_, err = KubeClientset.RbacV1().Roles(namespace).Update(t.Context(), role, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// waitForEventCreateDenied waits until the API server denies the service account permission to
// create Events in namespace. The authorizer reads RBAC from a cache, so a Role change takes
// effect shortly after the update returns.
func waitForEventCreateDenied(t *testing.T, namespace, serviceAccount string) {
	t.Helper()
	review := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User: fmt.Sprintf("system:serviceaccount:%s:%s", namespace, serviceAccount),
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: namespace,
				Verb:      "create",
				Resource:  "events",
			},
		},
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		result, err := KubeClientset.AuthorizationV1().SubjectAccessReviews().Create(t.Context(), review, metav1.CreateOptions{})
		require.NoError(c, err)
		assert.False(c, result.Status.Allowed, "service account can still create events")
	}, 30*time.Second, 500*time.Millisecond)
}

func TestResourceActionAuditEventWithDestinationClusterCredentials(t *testing.T) {
	ctx := Given(t)
	ns, _, destName, _ := createNamespaceScopedUser(ctx, "audit-user", false)
	require.NoError(t, SetResourceOverrides(map[string]ResourceOverride{"apps/Deployment": {Actions: actionsConfig}}))

	GivenWithSameState(ctx).
		Name("e2e-resource-action-audit-"+ctx.ShortID()).
		DestName(destName).
		Path(guestbookPath).
		When().
		CreateWithNoNameSpace("--dest-namespace", ns).
		Sync().
		Then().
		And(func(app *Application) {
			runGuestbookResourceAction(t, app, ns)
		}).
		Expect(ResourceEvent(ns, "guestbook-ui", argo.EventReasonResourceActionRan, "ran action sample"))
}

func TestResourceActionAuditEventRBACDenied(t *testing.T) {
	ctx := Given(t)
	ns, serviceAccount, destName, roleName := createNamespaceScopedUser(ctx, "audit-deny-user", false)
	require.NoError(t, SetResourceOverrides(map[string]ResourceOverride{"apps/Deployment": {Actions: actionsConfig}}))

	GivenWithSameState(ctx).
		Name("e2e-resource-action-audit-deny-"+ctx.ShortID()).
		DestName(destName).
		Path(guestbookPath).
		When().
		CreateWithNoNameSpace("--dest-namespace", ns).
		Sync().
		Then().
		And(func(app *Application) {
			updateNamespaceRoleRules(t, ns, roleName, resourceActionWithoutEventsRules)
			waitForEventCreateDenied(t, ns, serviceAccount)
			runGuestbookResourceAction(t, app, ns)
			require.NoError(t, AssertResourceEventNotExists(ns, "guestbook-ui", argo.EventReasonResourceActionRan))
		})
}

// extractKubeConfigValues returns contents of the local environment's kubeconfig, using standard path resolution mechanism.
// Returns:
// - contents of kubeconfig
// - server name (within the kubeconfig)
// - error
func extractKubeConfigValues() (string, string, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()

	config, err := loadingRules.Load()
	if err != nil {
		return "", "", err
	}

	context, ok := config.Contexts[config.CurrentContext]
	if !ok || context == nil {
		return "", "", stderrors.New("no context")
	}

	cluster, ok := config.Clusters[context.Cluster]
	if !ok || cluster == nil {
		return "", "", stderrors.New("no cluster")
	}

	var kubeConfigDefault string

	paths := loadingRules.Precedence
	// For all the kubeconfig paths, look for one that exists
	for _, path := range paths {
		_, err = os.Stat(path)
		if err == nil {
			// Success
			kubeConfigDefault = path
			break
		} // Otherwise, continue.
	}

	if kubeConfigDefault == "" {
		return "", "", stderrors.New("unable to retrieve kube config path")
	}

	kubeConfigContents, err := os.ReadFile(kubeConfigDefault)
	if err != nil {
		return "", "", err
	}

	return string(kubeConfigContents), cluster.Server, nil
}
