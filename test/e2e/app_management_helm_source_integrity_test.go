package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	. "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
	"github.com/stretchr/testify/require"

	. "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/test/e2e/fixture"
	. "github.com/argoproj/argo-cd/v3/test/e2e/fixture/app"
)

const (
	helmProvPathSuffix     = "/provenance" // appended to RepoURLTypeHelmParent
	helmProvChart          = "helm-provenance"
	helmProvChartV         = "1.0.0"
	helmProvUnsignedChartV = "1.0.1" // index entry whose chart has no .prov
	helmProvReplayedChartV = "1.0.2" // index entry serving the signed 1.0.0 chart and .prov
	helmProvPassName       = "helm-prov-local-pass"
	helmProvMissingName    = "helm-prov-missing"
	helmProvFailName       = "helm-prov-local-fail"
	helmProvWrongKey       = "0000000000000000"

	ociChartNoProv  = "helm-values"
	ociChartNoProvV = "1.0.0"
)

func helmProvenanceLocalRepoURL() string {
	return strings.TrimSuffix(fixture.RepoURL(fixture.RepoURLTypeHelmParent), "/") + helmProvPathSuffix
}

func TestTraditionalHelmSourceIntegrityProvenancePassesWithAllowedKey(t *testing.T) {
	fixture.SkipOnEnv(t, "HELM", "GPG")
	Given(t).
		CustomCACertAdded().
		GPGPublicKeyAdded().
		Sleep(2).
		HelmProvenanceRepoAdded("helm-provenance-local").
		Name(helmProvPassName).
		Project("gpg").
		ProjectSpec(appProjectWithHelmSourceIntegrity(fixture.GpgGoodKeyID)).
		When().
		IgnoreErrors().
		CreateFromFile(func(app *Application) {
			app.Spec.Source = &ApplicationSource{
				RepoURL:        helmProvenanceLocalRepoURL(),
				Chart:          helmProvChart,
				TargetRevision: helmProvChartV,
				Helm:           &ApplicationSourceHelm{ReleaseName: helmProvPassName},
			}
		}).
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationSucceeded)).
		Expect(SyncStatusIs(SyncStatusCodeSynced)).
		Expect(HealthIs(health.HealthStatusHealthy)).
		Expect(NoConditions())
}

func TestTraditionalHelmSourceIntegrityProvenanceFailsWhenProvMissing(t *testing.T) {
	fixture.SkipOnEnv(t, "HELM", "GPG")
	source := func(app *Application) {
		app.Spec.Source = &ApplicationSource{
			RepoURL:        helmProvenanceLocalRepoURL(),
			Chart:          helmProvChart,
			TargetRevision: helmProvUnsignedChartV,
			Helm:           &ApplicationSourceHelm{ReleaseName: helmProvMissingName},
		}
	}
	Given(t).
		CustomCACertAdded().
		GPGPublicKeyAdded().
		Sleep(2).
		HelmProvenanceRepoAdded("helm-provenance-missing").
		Name(helmProvMissingName).
		Project("gpg").
		ProjectSpec(appProjectWithHelmSourceIntegrity(fixture.GpgGoodKeyID)).
		When().
		IgnoreErrors().
		// Validating the spec generates manifests, which fails without a .prov.
		CreateFromFile(source).
		Then().
		Expect(Error("", "chart has no provenance file (.prov)")).
		When().
		CreateFromFile(source, "--validate=false").
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationError)).
		Expect(SyncStatusIs(SyncStatusCodeUnknown)).
		Expect(Condition(ApplicationConditionComparisonError, "could not access chart for provenance verification")).
		Expect(Condition(ApplicationConditionComparisonError, "chart has no provenance file (.prov)"))
}

// TestTraditionalHelmSourceIntegrityProvenanceFailsForReplayedChart serves the validly signed 1.0.0
// chart and .prov for version 1.0.2, as a compromised repository could to roll a chart back.
func TestTraditionalHelmSourceIntegrityProvenanceFailsForReplayedChart(t *testing.T) {
	fixture.SkipOnEnv(t, "HELM", "GPG")
	Given(t).
		CustomCACertAdded().
		GPGPublicKeyAdded().
		Sleep(2).
		HelmProvenanceRepoAdded("helm-provenance-replayed").
		Name("helm-prov-replayed").
		Project("gpg").
		ProjectSpec(appProjectWithHelmSourceIntegrity(fixture.GpgGoodKeyID)).
		When().
		IgnoreErrors().
		CreateFromFile(func(app *Application) {
			app.Spec.Source = &ApplicationSource{
				RepoURL:        helmProvenanceLocalRepoURL(),
				Chart:          helmProvChart,
				TargetRevision: helmProvReplayedChartV,
				Helm:           &ApplicationSourceHelm{ReleaseName: "helm-prov-replayed"},
			}
		}).
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationError)).
		Expect(SyncStatusIs(SyncStatusCodeOutOfSync)).
		Expect(Condition(ApplicationConditionComparisonError, "HELM/PROVENANCE")).
		Expect(Condition(ApplicationConditionComparisonError, `provenance signs version "1.0.0" of the chart, not "1.0.2"`))
}

// TestHelmSourceIntegrityEmptyKeysFailsWhenProvenanceMissing verifies that provenance is enforced
// when keys is empty: a chart with no fetchable .prov fails before signer allowlist checks.
func TestHelmSourceIntegrityEmptyKeysFailsWhenProvenanceMissing(t *testing.T) {
	fixture.SkipOnEnv(t, "HELM", "GPG")
	Given(t).
		CustomCACertAdded().
		GPGPublicKeyAdded().
		Sleep(2).
		HelmProvenanceRepoAdded("helm-provenance-empty-keys-unsigned").
		Name("helm-prov-empty-keys-unsigned-fail").
		Project("default").
		ProjectSpec(appProjectWithHelmSourceIntegrity()).
		When().
		IgnoreErrors().
		CreateFromFile(func(app *Application) {
			app.Spec.Source = &ApplicationSource{
				RepoURL:        helmProvenanceLocalRepoURL(),
				Chart:          helmProvChart,
				TargetRevision: helmProvUnsignedChartV,
				Helm:           &ApplicationSourceHelm{ReleaseName: "helm-prov-empty-keys-unsigned-fail"},
			}
		}, "--validate=false").
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationError)).
		Expect(SyncStatusIs(SyncStatusCodeUnknown)).
		Expect(Condition(ApplicationConditionComparisonError, "could not access chart for provenance verification")).
		Expect(Condition(ApplicationConditionComparisonError, "chart has no provenance file (.prov)"))
}

// TestHelmSourceIntegrityEmptyKeysFailsWhenChartSigned verifies that provenance is enforced when
// keys is empty: a signed chart whose signer is in the keyring but not in the allowlist is rejected.
func TestHelmSourceIntegrityEmptyKeysFailsWhenChartSigned(t *testing.T) {
	fixture.SkipOnEnv(t, "HELM", "GPG")
	Given(t).
		CustomCACertAdded().
		GPGPublicKeyAdded().
		Sleep(2).
		HelmProvenanceRepoAdded("helm-provenance-empty-keys-signed").
		Name("helm-prov-empty-keys-signed-fail").
		Project("default").
		ProjectSpec(appProjectWithHelmSourceIntegrity()).
		When().
		IgnoreErrors().
		CreateFromFile(func(app *Application) {
			app.Spec.Source = &ApplicationSource{
				RepoURL:        helmProvenanceLocalRepoURL(),
				Chart:          helmProvChart,
				TargetRevision: helmProvChartV,
				Helm:           &ApplicationSourceHelm{ReleaseName: "helm-prov-empty-keys-signed-fail"},
			}
		}).
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationError)).
		Expect(SyncStatusIs(SyncStatusCodeOutOfSync)).
		Expect(Condition(ApplicationConditionComparisonError, "HELM/PROVENANCE")).
		Expect(Condition(ApplicationConditionComparisonError, "signed with unallowed key")).
		Expect(Condition(ApplicationConditionComparisonError, "key_id="+fixture.GpgGoodKeyID))
}

func TestTraditionalHelmSourceIntegrityProvenanceFailsWithWrongKey(t *testing.T) {
	fixture.SkipOnEnv(t, "HELM", "GPG")
	Given(t).
		CustomCACertAdded().
		GPGPublicKeyAdded().
		Sleep(2).
		HelmProvenanceRepoAdded("helm-provenance-local").
		Name(helmProvFailName).
		Project("default").
		ProjectSpec(appProjectWithHelmSourceIntegrity(helmProvWrongKey)).
		When().
		IgnoreErrors().
		CreateFromFile(func(app *Application) {
			app.Spec.Source = &ApplicationSource{
				RepoURL:        helmProvenanceLocalRepoURL(),
				Chart:          helmProvChart,
				TargetRevision: helmProvChartV,
				Helm:           &ApplicationSourceHelm{ReleaseName: helmProvFailName},
			}
		}).
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationError)).
		Expect(SyncStatusIs(SyncStatusCodeOutOfSync)).
		Expect(Condition(ApplicationConditionComparisonError, "HELM/PROVENANCE")).
		Expect(Condition(ApplicationConditionComparisonError, "signed with unallowed key")).
		Expect(Condition(ApplicationConditionComparisonError, "key_id="+fixture.GpgGoodKeyID))
}

func TestHelmOCISourceIntegrityProvenancePassesWithAllowedKey(t *testing.T) {
	fixture.SkipOnEnv(t, "HELM", "GPG")
	pushHelmProvenanceChartToOCIRegistry(t)

	Given(t).
		GPGPublicKeyAdded().
		Sleep(2).
		HelmOCIRepoAdded("helm-oci-prov").
		Name("helm-oci-prov-pass").
		Project("gpg").
		ProjectSpec(appProjectWithHelmSourceIntegrity(fixture.GpgGoodKeyID)).
		When().
		IgnoreErrors().
		CreateFromFile(func(app *Application) {
			app.Spec.Source = &ApplicationSource{
				RepoURL:        fixture.HelmOCIRegistryURL,
				Chart:          helmProvChart,
				TargetRevision: helmProvChartV,
				Helm:           &ApplicationSourceHelm{ReleaseName: "helm-oci-prov-pass"},
			}
		}).
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationSucceeded)).
		Expect(SyncStatusIs(SyncStatusCodeSynced)).
		Expect(HealthIs(health.HealthStatusHealthy)).
		Expect(NoConditions())
}

func TestHelmOCISourceIntegrityProvenanceFailsWhenProvMissing(t *testing.T) {
	fixture.SkipOnEnv(t, "HELM", "GPG")

	Given(t).
		GPGPublicKeyAdded().
		Sleep(2).
		PushChartToOCIRegistry("testdata/helm-values", ociChartNoProv, ociChartNoProvV).
		HelmOCIRepoAdded("helm-oci-prov-miss").
		Name("helm-oci-prov-miss").
		Project("gpg").
		ProjectSpec(appProjectWithHelmSourceIntegrity(fixture.GpgGoodKeyID)).
		When().
		IgnoreErrors().
		CreateFromFile(func(app *Application) {
			app.Spec.Source = &ApplicationSource{
				RepoURL:        fixture.HelmOCIRegistryURL,
				Chart:          ociChartNoProv,
				TargetRevision: ociChartNoProvV,
				Helm:           &ApplicationSourceHelm{ReleaseName: "helm-oci-prov-miss"},
			}
		}, "--validate=false").
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationError)).
		Expect(SyncStatusIs(SyncStatusCodeUnknown)).
		Expect(Condition(ApplicationConditionComparisonError, "could not access chart for provenance verification")).
		Expect(Condition(ApplicationConditionComparisonError, "chart has no provenance file (.prov)"))
}

func TestHelmOCISourceIntegrityProvenanceFailsWithWrongKey(t *testing.T) {
	fixture.SkipOnEnv(t, "HELM", "GPG")
	pushHelmProvenanceChartToOCIRegistry(t)

	Given(t).
		GPGPublicKeyAdded().
		Sleep(2).
		HelmOCIRepoAdded("helm-oci-prov-wrong").
		Name("helm-oci-prov-wrong").
		Project("default").
		ProjectSpec(appProjectWithHelmSourceIntegrity(helmProvWrongKey)).
		When().
		IgnoreErrors().
		CreateFromFile(func(app *Application) {
			app.Spec.Source = &ApplicationSource{
				RepoURL:        fixture.HelmOCIRegistryURL,
				Chart:          helmProvChart,
				TargetRevision: helmProvChartV,
				Helm:           &ApplicationSourceHelm{ReleaseName: "helm-oci-prov-wrong"},
			}
		}).
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationError)).
		Expect(SyncStatusIs(SyncStatusCodeOutOfSync)).
		Expect(Condition(ApplicationConditionComparisonError, "HELM/PROVENANCE")).
		Expect(Condition(ApplicationConditionComparisonError, "signed with unallowed key")).
		Expect(Condition(ApplicationConditionComparisonError, "key_id="+fixture.GpgGoodKeyID))
}

// TestHelmOCISourceIntegrityFailsWhenKeyNotInKeyring covers a misconfigured keyring:
// policy lists the signing key, but the public key was never imported into Argo CD.
func TestHelmOCISourceIntegrityFailsWhenKeyNotInKeyring(t *testing.T) {
	fixture.SkipOnEnv(t, "HELM", "GPG")
	pushHelmProvenanceChartToOCIRegistry(t)

	Given(t).
		Sleep(2).
		HelmOCIRepoAdded("helm-oci-prov-no-keyring").
		Name("helm-oci-prov-no-keyring").
		Project("default").
		ProjectSpec(appProjectWithHelmSourceIntegrity(fixture.GpgGoodKeyID)).
		When().
		IgnoreErrors().
		CreateFromFile(func(app *Application) {
			app.Spec.Source = &ApplicationSource{
				RepoURL:        fixture.HelmOCIRegistryURL,
				Chart:          helmProvChart,
				TargetRevision: helmProvChartV,
				Helm:           &ApplicationSourceHelm{ReleaseName: "helm-oci-prov-no-keyring"},
			}
		}).
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationError)).
		Expect(SyncStatusIs(SyncStatusCodeOutOfSync)).
		Expect(Condition(ApplicationConditionComparisonError, "HELM/PROVENANCE")).
		Expect(Condition(ApplicationConditionComparisonError, "provenance signature verification failed")).
		Expect(Condition(ApplicationConditionComparisonError, "signed with key not in keyring")).
		Expect(Condition(ApplicationConditionComparisonError, "key_id="+fixture.GpgGoodKeyID))
}

func TestNativeOCIHelmSourceIntegrityProvenancePassesWithAllowedKey(t *testing.T) {
	fixture.SkipOnEnv(t, "HELM", "GPG")
	pushHelmProvenanceChartToOCIRegistry(t)

	Given(t).
		GPGPublicKeyAdded().
		Sleep(2).
		OCIRepoAdded("native-oci-prov", "myrepo/"+helmProvChart).
		Name("native-oci-prov-pass").
		Project("gpg").
		ProjectSpec(appProjectWithHelmSourceIntegrity(fixture.GpgGoodKeyID)).
		When().
		IgnoreErrors().
		CreateFromFile(func(app *Application) {
			app.Spec.Source = nativeOCIHelmProvenanceSource(helmProvChart)
		}).
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationSucceeded)).
		Expect(SyncStatusIs(SyncStatusCodeSynced)).
		Expect(HealthIs(health.HealthStatusHealthy)).
		Expect(NoConditions())
}

func TestNativeOCIHelmSourceIntegrityProvenanceFailsWithWrongKey(t *testing.T) {
	fixture.SkipOnEnv(t, "HELM", "GPG")
	pushHelmProvenanceChartToOCIRegistry(t)

	Given(t).
		GPGPublicKeyAdded().
		Sleep(2).
		OCIRepoAdded("native-oci-prov-wrong", "myrepo/"+helmProvChart).
		Name("native-oci-prov-wrong").
		Project("default").
		ProjectSpec(appProjectWithHelmSourceIntegrity(helmProvWrongKey)).
		When().
		IgnoreErrors().
		CreateFromFile(func(app *Application) {
			app.Spec.Source = nativeOCIHelmProvenanceSource(helmProvChart)
		}).
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationError)).
		Expect(SyncStatusIs(SyncStatusCodeOutOfSync)).
		Expect(Condition(ApplicationConditionComparisonError, "signed with unallowed key")).
		Expect(Condition(ApplicationConditionComparisonError, "key_id="+fixture.GpgGoodKeyID))
}

func TestNativeOCIHelmSourceIntegrityProvenanceFailsWhenProvMissing(t *testing.T) {
	fixture.SkipOnEnv(t, "HELM", "GPG")

	Given(t).
		GPGPublicKeyAdded().
		Sleep(2).
		PushChartToOCIRegistry("testdata/helm-values", ociChartNoProv, ociChartNoProvV).
		OCIRepoAdded("native-oci-prov-miss", "myrepo/"+ociChartNoProv).
		Name("native-oci-prov-miss").
		Project("default").
		ProjectSpec(appProjectWithHelmSourceIntegrity(fixture.GpgGoodKeyID)).
		When().
		IgnoreErrors().
		CreateFromFile(func(app *Application) {
			app.Spec.Source = nativeOCIHelmProvenanceSource(ociChartNoProv)
		}).
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationError)).
		Expect(SyncStatusIs(SyncStatusCodeOutOfSync)).
		Expect(Condition(ApplicationConditionComparisonError, "HELM/PROVENANCE")).
		Expect(Condition(ApplicationConditionComparisonError, "has no provenance layer"))
}

// TestNativeOCIHelmSourceIntegrityFailsForNonHelmArtifact checks that a Helm policy matching a
// plain manifests artifact fails closed rather than skipping verification.
func TestNativeOCIHelmSourceIntegrityFailsForNonHelmArtifact(t *testing.T) {
	fixture.SkipOnEnv(t, "HELM", "GPG")

	Given(t).
		PushImageToOCIRegistry("testdata/guestbook", "1.0.0").
		OCIRepoAdded("native-oci-not-helm", "guestbook").
		Name("native-oci-not-helm").
		Project("default").
		ProjectSpec(appProjectWithHelmSourceIntegrity(fixture.GpgGoodKeyID)).
		When().
		IgnoreErrors().
		CreateFromFile(func(app *Application) {
			app.Spec.Source = &ApplicationSource{RepoURL: fixture.OCIHostURL + "/guestbook", Path: ".", TargetRevision: "1.0.0"}
		}).
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationError)).
		Expect(SyncStatusIs(SyncStatusCodeOutOfSync)).
		Expect(Condition(ApplicationConditionComparisonError, "HELM/PROVENANCE")).
		Expect(Condition(ApplicationConditionComparisonError, "is not a Helm chart"))
}

// nativeOCIHelmProvenanceSource is a repoType oci source for a chart pushed by helm push.
func nativeOCIHelmProvenanceSource(chart string) *ApplicationSource {
	return &ApplicationSource{RepoURL: fixture.OCIHostURL + "/myrepo/" + chart, Path: ".", TargetRevision: "1.0.0"}
}

// pushHelmProvenanceChartToOCIRegistry pushes the signed chart; helm push uploads the sibling .prov as a layer.
func pushHelmProvenanceChartToOCIRegistry(t *testing.T) {
	t.Helper()
	chart := filepath.Join("testdata", "helm-repo", "provenance", fmt.Sprintf("%s-%s.tgz", helmProvChart, helmProvChartV))
	_, err := fixture.Run("", "helm", "push", "--plain-http", chart, "oci://"+fixture.HelmOCIRegistryURL)
	require.NoError(t, err)
}

func TestHelmSourceIntegrityMultiplePoliciesFails(t *testing.T) {
	fixture.SkipOnEnv(t, "HELM", "GPG")
	repoURL := helmProvenanceLocalRepoURL()
	Given(t).
		CustomCACertAdded().
		GPGPublicKeyAdded().
		Sleep(2).
		HelmProvenanceRepoAdded("helm-multi-pol").
		Name("helm-multi-pol-fail").
		Project("default").
		ProjectSpec(appProjectWithMultipleHelmPolicies(repoURL)).
		When().
		IgnoreErrors().
		CreateFromFile(func(app *Application) {
			app.Spec.Source = &ApplicationSource{
				RepoURL:        repoURL,
				Chart:          helmProvChart,
				TargetRevision: helmProvChartV,
				Helm:           &ApplicationSourceHelm{ReleaseName: "helm-multi-pol-fail"},
			}
		}).
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationError)).
		Expect(SyncStatusIs(SyncStatusCodeOutOfSync)).
		Expect(Condition(ApplicationConditionComparisonError, "multiple (2) Helm source integrity policies found for repo URL"))
}

func TestHelmSourceIntegrityInvalidCRDFails(t *testing.T) {
	fixture.EnsureCleanState(t)
	projYAML := `apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: helm-invalid-crd-e2e
  namespace: ` + fixture.ArgoCDNamespace + `
spec:
  sourceRepos: ["*"]
  destinations: [{namespace: "*", server: "*"}]
  sourceIntegrity: {}
`
	tmpFile := filepath.Join(t.TempDir(), "project.yaml")
	require.NoError(t, os.WriteFile(tmpFile, []byte(projYAML), 0o600))
	out, err := fixture.Run("", "kubectl", "apply", "-f", tmpFile)
	require.Error(t, err)
	require.Contains(t, out+" "+err.Error(), "sourceIntegrity must specify at least one of git or helm")
}

func TestMultiSourceGitHelmProvenanceAllPass(t *testing.T) {
	fixture.SkipOnEnv(t, "HELM", "GPG")
	gitURL := fixture.RepoURL(fixture.RepoURLTypeFile)
	helmURL := helmProvenanceLocalRepoURL()

	sources := []ApplicationSource{{
		RepoURL:        gitURL,
		Path:           guestbookPath,
		Name:           "git",
		TargetRevision: "HEAD",
	}, {
		RepoURL:        helmURL,
		Chart:          helmProvChart,
		TargetRevision: helmProvChartV,
		Name:           "helm",
		Helm:           &ApplicationSourceHelm{ReleaseName: "multi-helm"},
	}}

	Given(t).
		CustomCACertAdded().
		GPGPublicKeyAdded().
		Sleep(2).
		HelmProvenanceRepoAdded("helm-multi").
		Sources(sources).
		Name("multi-git-helm-pass").
		Project("gpg").
		ProjectSpec(appProjectWithGitAndHelmSourceIntegrity(fixture.GpgGoodKeyID)).
		When().
		AddSignedFile("multi-source-test.yaml", "test").
		IgnoreErrors().
		CreateMultiSourceAppFromFile(func(_ *Application) { /* no app modifications */ }).
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationSucceeded)).
		Expect(SyncStatusIs(SyncStatusCodeSynced)).
		Expect(HealthIs(health.HealthStatusHealthy)).
		Expect(NoConditions())
}

func TestMultiSourceGitHelmOCIProvenanceAllPass(t *testing.T) {
	fixture.SkipOnEnv(t, "HELM", "GPG")
	pushHelmProvenanceChartToOCIRegistry(t)
	gitURL := fixture.RepoURL(fixture.RepoURLTypeFile)

	sources := []ApplicationSource{{
		RepoURL:        gitURL,
		Path:           guestbookPath,
		Name:           "git",
		TargetRevision: "HEAD",
	}, {
		RepoURL:        fixture.HelmOCIRegistryURL,
		Chart:          helmProvChart,
		TargetRevision: helmProvChartV,
		Name:           "helm-oci",
		Helm:           &ApplicationSourceHelm{ReleaseName: "multi-helm-oci"},
	}}

	Given(t).
		GPGPublicKeyAdded().
		Sleep(2).
		HelmOCIRepoAdded("helm-oci-multi").
		Sources(sources).
		Name("multi-git-helm-oci-pass").
		Project("gpg").
		ProjectSpec(appProjectWithGitAndHelmSourceIntegrity(fixture.GpgGoodKeyID)).
		When().
		AddSignedFile("multi-source-oci-test.yaml", "test").
		IgnoreErrors().
		CreateMultiSourceAppFromFile(func(_ *Application) { /* no app modifications */ }).
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationSucceeded)).
		Expect(SyncStatusIs(SyncStatusCodeSynced)).
		Expect(HealthIs(health.HealthStatusHealthy)).
		Expect(NoConditions())
}

func TestHelmSourceIntegrityRepoClash(t *testing.T) {
	fixture.SkipOnEnv(t, "HELM", "GPG")
	fixture.EnsureCleanState(t)

	workingApp := Given(t).
		CustomCACertAdded().
		HelmRepoAdded("custom-repo").
		RepoURLType(fixture.RepoURLTypeHelm).
		Chart("helm").
		Revision("1.0.0").
		Project("gpg").
		ProjectSpec(appProjectWithHelmSourceIntegrityNoVerification())

	brokenApp := GivenWithSameState(workingApp).
		Name("helm-repo-clash-broken").
		RepoURLType(fixture.RepoURLTypeHelm).
		Chart("helm").
		Revision("1.0.0").
		Project("default").
		ProjectSpec(appProjectWithHelmSourceIntegrity("D56C4FCA57A46444"))

	expectHelmRepoClashWorkingAppState(workingApp.When().
		IgnoreErrors().
		CreateApp().
		Sync().
		Then())

	expectHelmRepoClashBrokenAppState(brokenApp.When().
		IgnoreErrors().
		// Validating the spec would fail on the missing .prov.
		CreateApp("--validate=false").
		Sync().
		Then())

	// Rerun to ensure app states remain independent across repeated syncs.
	expectHelmRepoClashWorkingAppState(workingApp.When().
		Sync().
		Then())

	expectHelmRepoClashBrokenAppState(brokenApp.When().
		IgnoreErrors().
		Sync().
		Then())
}

func expectHelmRepoClashWorkingAppState(cons *Consequences) {
	cons.
		Expect(OperationPhaseIs(OperationSucceeded)).
		Expect(SyncStatusIs(SyncStatusCodeSynced)).
		Expect(HealthIs(health.HealthStatusHealthy)).
		Expect(NoConditions())
}

func expectHelmRepoClashBrokenAppState(cons *Consequences) {
	cons.
		Expect(OperationPhaseIs(OperationError)).
		Expect(SyncStatusIs(SyncStatusCodeUnknown)).
		Expect(Condition(ApplicationConditionComparisonError, "could not access chart for provenance verification")).
		Expect(Condition(ApplicationConditionComparisonError, "chart has no provenance file (.prov)"))
}

func appProjectWithHelmSourceIntegrity(keys ...string) AppProjectSpec {
	if keys == nil {
		keys = []string{}
	}
	return AppProjectSpec{
		SourceRepos:      []string{"*"},
		SourceNamespaces: []string{"*"},
		Destinations:     []ApplicationDestination{{Namespace: "*", Server: "*"}},
		SourceIntegrity: &SourceIntegrity{
			Helm: &SourceIntegrityHelm{
				Policies: []*SourceIntegrityHelmPolicy{{
					Repos:      []SourceIntegrityHelmPolicyRepo{{URL: "*"}},
					Provenance: &SourceIntegrityHelmPolicyProvenance{Keys: keys},
				}},
			},
		},
	}
}

func appProjectWithHelmSourceIntegrityNoVerification() AppProjectSpec {
	return AppProjectSpec{
		SourceRepos:      []string{"*"},
		SourceNamespaces: []string{"*"},
		Destinations:     []ApplicationDestination{{Namespace: "*", Server: "*"}},
		// No sourceIntegrity.helm: the CRD requires provenance on each Helm policy, and empty
		// keys still run HELM/PROVENANCE. Omitting helm policies is how apps skip provenance checks.
	}
}

func appProjectWithMultipleHelmPolicies(repoURL string) AppProjectSpec {
	return AppProjectSpec{
		SourceRepos:      []string{"*"},
		SourceNamespaces: []string{"*"},
		Destinations:     []ApplicationDestination{{Namespace: "*", Server: "*"}},
		SourceIntegrity: &SourceIntegrity{
			Helm: &SourceIntegrityHelm{
				Policies: []*SourceIntegrityHelmPolicy{
					{Repos: []SourceIntegrityHelmPolicyRepo{{URL: "*"}}, Provenance: &SourceIntegrityHelmPolicyProvenance{Keys: []string{fixture.GpgGoodKeyID}}},
					{Repos: []SourceIntegrityHelmPolicyRepo{{URL: repoURL}}, Provenance: &SourceIntegrityHelmPolicyProvenance{Keys: []string{fixture.GpgGoodKeyID}}},
				},
			},
		},
	}
}

func appProjectWithGitAndHelmSourceIntegrity(helmKeyID string) AppProjectSpec {
	return AppProjectSpec{
		SourceRepos:      []string{"*"},
		SourceNamespaces: []string{"*"},
		Destinations:     []ApplicationDestination{{Namespace: "*", Server: "*"}},
		SourceIntegrity: &SourceIntegrity{
			Git: &SourceIntegrityGit{
				Policies: []*SourceIntegrityGitPolicy{{
					Repos: []SourceIntegrityGitPolicyRepo{{URL: "*"}},
					GPG:   &SourceIntegrityGitPolicyGPG{Keys: []string{fixture.GpgGoodKeyID}, Mode: SourceIntegrityGitPolicyGPGModeHead},
				}},
			},
			Helm: &SourceIntegrityHelm{
				Policies: []*SourceIntegrityHelmPolicy{{
					Repos:      []SourceIntegrityHelmPolicyRepo{{URL: "*"}},
					Provenance: &SourceIntegrityHelmPolicyProvenance{Keys: []string{helmKeyID}},
				}},
			},
		},
	}
}
