package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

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

func listAppsForSiblings() (map[string]v1alpha1.Application, error) {
	resp, err := fixture.DoHttpRequest(http.MethodGet, "/api/v1/applications?fields="+appListSiblingFields, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %s: %s", resp.Status, body)
	}

	var list v1alpha1.ApplicationList
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, err
	}
	apps := map[string]v1alpha1.Application{}
	for _, app := range list.Items {
		apps[app.Name] = app
	}
	return apps, nil
}

// TestApplicationListReturnsSiblingFields covers what the app details dropdown relies on to group sibling
// Applications: the owner reference of an ApplicationSet-generated app and the tracking-id annotation of an
// app-of-apps child must both come back from the field-masked list, also for a user that has no
// permission on ApplicationSets.
func TestApplicationListReturnsSiblingFields(t *testing.T) {
	ctx := Given(t)
	childName := "app-of-apps-child-" + ctx.ShortID()
	trackingID := "parent:argoproj.io/Application:" + fixture.TestNamespace() + "/" + childName

	// The list is served from the informer cache, so the apps show up asynchronously.
	assertSiblingFields := func() {
		t.Helper()
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			apps, err := listAppsForSiblings()
			if !assert.NoError(c, err) {
				return
			}

			generated, ok := apps["my-cluster-guestbook"]
			if !assert.True(c, ok, "the generated app is missing from the list") {
				return
			}
			if assert.Len(c, generated.OwnerReferences, 1) {
				assert.Equal(c, "ApplicationSet", generated.OwnerReferences[0].Kind)
				assert.Equal(c, ctx.GetName(), generated.OwnerReferences[0].Name)
			}

			child, ok := apps[childName]
			if assert.True(c, ok, "the app-of-apps child is missing from the list") {
				assert.Equal(c, trackingID, child.Annotations[common.AnnotationKeyAppInstance])
			}
		}, 30*time.Second, 500*time.Millisecond)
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
			assertSiblingFields()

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

			assertSiblingFields()
		})
}
