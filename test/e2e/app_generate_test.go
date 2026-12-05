package e2e

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	. "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/test/e2e/fixture"
	accountFixture "github.com/argoproj/argo-cd/v3/test/e2e/fixture/account"
	. "github.com/argoproj/argo-cd/v3/test/e2e/fixture/app"
	"github.com/argoproj/argo-cd/v3/util/grpc"
)

// writeAppFile writes an Application rendering the guestbook to a file and returns its path
func writeAppFile(t *testing.T, ctx *Context) string {
	t.Helper()
	app := &Application{
		Name:      ctx.AppName(),
		Namespace: ctx.AppNamespace(),
		Spec: ApplicationSpec{
			Project: "default",
			Source: &ApplicationSource{
				RepoURL: fixture.RepoURL(fixture.RepoURLTypeFile),
				Path:    "guestbook",
			},
			Destination: ApplicationDestination{
				Server:    KubernetesInternalAPIServerAddr,
				Namespace: ctx.DeploymentNamespace(),
			},
		},
	}
	path := filepath.Join(t.TempDir(), "application.yaml")
	require.NoError(t, os.WriteFile(path, grpc.MustMarshal(app), 0o600))
	return path
}

func TestAppGenerate(t *testing.T) {
	ctx := Given(t)
	appFile := writeAppFile(t, ctx)

	output, err := fixture.RunCli("app", "generate", appFile)
	require.NoError(t, err)
	assert.Contains(t, output, "kind: Deployment")
	assert.Contains(t, output, "kind: Service")
	assert.Contains(t, output, "name: guestbook-ui")

	_, err = fixture.AppClientset.ArgoprojV1alpha1().Applications(ctx.AppNamespace()).Get(t.Context(), ctx.AppName(), metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "app generate must not create the application")
}

func TestAppGenerateWithGeneratePermission(t *testing.T) {
	ctx := Given(t)
	appFile := writeAppFile(t, ctx)

	accountFixture.GivenWithSameState(ctx).
		Name("generate-user").
		When().
		Create().
		Login().
		SetPermissions([]fixture.ACL{
			{Resource: "applications", Action: "generate", Scope: "*"},
		}, "generate-user")

	waitForRBACPermission(t, "generate", "applications", "*", true)
	output, err := fixture.RunCli("app", "generate", appFile)
	require.NoError(t, err, "user with generate permission should be able to generate")
	assert.Contains(t, output, "name: guestbook-ui")
}

func TestAppGenerateWithoutGeneratePermission(t *testing.T) {
	ctx := Given(t)
	appFile := writeAppFile(t, ctx)

	accountFixture.GivenWithSameState(ctx).
		Name("readonly-user").
		When().
		Create().
		Login().
		SetPermissions([]fixture.ACL{
			{Resource: "applications", Action: "get", Scope: "*"},
		}, "readonly-user")

	waitForRBACPermission(t, "generate", "applications", "*", false)
	_, err := fixture.RunCli("app", "generate", appFile)
	require.Error(t, err, "user without generate permission should not be able to generate")
	assert.ErrorContains(t, err, "permission denied")
}
