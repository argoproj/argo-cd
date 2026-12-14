package e2e

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/test/e2e/fixture"
	accountFixture "github.com/argoproj/argo-cd/v3/test/e2e/fixture/account"
	. "github.com/argoproj/argo-cd/v3/test/e2e/fixture/applicationsets"
)

const appListSiblingFields = "items.metadata.name,items.metadata.namespace,items.metadata.ownerReferences,items.metadata.annotations,items.metadata.labels"

func listAppsForSiblings(t *testing.T) map[string]v1alpha1.Application {
	t.Helper()
	resp, err := fixture.DoHttpRequest(http.MethodGet, "/api/v1/applications?fields="+appListSiblingFields, "")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	var list v1alpha1.ApplicationList
	require.NoError(t, json.Unmarshal(body, &list))
	apps := map[string]v1alpha1.Application{}
	for _, app := range list.Items {
		apps[app.Name] = app
	}
	return apps
}

// TestApplicationListReturnsSiblingFields covers what the app details dropdown relies on to group sibling
// Applications: the owner reference of an ApplicationSet-generated app and the tracking-id annotation of an
// app-of-apps child must both come back from the field-masked list, also for a user that has no
// permission on ApplicationSets.
func TestApplicationListReturnsSiblingFields(t *testing.T) {
	ctx := Given(t)
	childName := "app-of-apps-child-" + ctx.ShortID()
	trackingID := "parent:argoproj.io/Application:" + fixture.TestNamespace() + "/" + childName

	assertSiblingFields := func(t *testing.T) {
		t.Helper()
		apps := listAppsForSiblings(t)

		generated, ok := apps["my-cluster-guestbook"]
		require.True(t, ok, "the generated app is missing from the list")
		require.Len(t, generated.OwnerReferences, 1)
		assert.Equal(t, "ApplicationSet", generated.OwnerReferences[0].Kind)
		assert.Equal(t, ctx.GetName(), generated.OwnerReferences[0].Name)

		child, ok := apps[childName]
		require.True(t, ok, "the app-of-apps child is missing from the list")
		assert.Equal(t, trackingID, child.Annotations[common.AnnotationKeyAppInstance])
	}

	ctx.
		When().
		Create(v1alpha1.ApplicationSet{
			Spec: v1alpha1.ApplicationSetSpec{
				Template: v1alpha1.ApplicationSetTemplate{
					ApplicationSetTemplateMeta: v1alpha1.ApplicationSetTemplateMeta{Name: "{{cluster}}-guestbook"},
					Spec: v1alpha1.ApplicationSpec{
						Project: "default",
						Source: &v1alpha1.ApplicationSource{
							RepoURL:        "https://github.com/argoproj/argocd-example-apps.git",
							TargetRevision: "HEAD",
							Path:           "guestbook",
						},
						Destination: v1alpha1.ApplicationDestination{
							Server:    "https://kubernetes.default.svc",
							Namespace: "guestbook",
						},
					},
				},
				Generators: []v1alpha1.ApplicationSetGenerator{{
					List: &v1alpha1.ListGenerator{
						Elements: []apiextensionsv1.JSON{{Raw: []byte(`{"cluster": "my-cluster"}`)}},
					},
				}},
			},
		}).
		Then().
		Expect(ApplicationsExistAndNotBeingDeleted([]string{"my-cluster-guestbook"})).
		And(func() {
			_, err := fixture.AppClientset.ArgoprojV1alpha1().Applications(fixture.TestNamespace()).Create(t.Context(), &v1alpha1.Application{
				Name:        childName,
				Annotations: map[string]string{common.AnnotationKeyAppInstance: trackingID},
				Spec: v1alpha1.ApplicationSpec{
					Project: "default",
					Source: &v1alpha1.ApplicationSource{
						RepoURL:        "https://github.com/argoproj/argocd-example-apps.git",
						TargetRevision: "HEAD",
						Path:           "guestbook",
					},
					Destination: v1alpha1.ApplicationDestination{
						Server:    "https://kubernetes.default.svc",
						Namespace: "guestbook",
					},
				},
			}, metav1.CreateOptions{})
			require.NoError(t, err)
		}).
		And(func() {
			assertSiblingFields(t)

			accountFixture.GivenWithSameState(ctx).
				Name("sibling-viewer").
				When().
				Create().
				Login().
				SetPermissions([]fixture.ACL{
					{Resource: "applications", Action: "get", Scope: "*"},
				}, "sibling-viewer")
			waitForRBACPermission(t, "get", "applications", "*", true)
			waitForRBACPermission(t, "get", "applicationsets", "*", false)

			assertSiblingFields(t)
		})
}
