package hydrator

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"

	commitclient "github.com/argoproj/argo-cd/v3/commitserver/apiclient"
	commitservermocks "github.com/argoproj/argo-cd/v3/commitserver/apiclient/mocks"
	"github.com/argoproj/argo-cd/v3/controller/hydrator/mocks"
	"github.com/argoproj/argo-cd/v3/controller/hydrator/types"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	repoclient "github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	reposervermocks "github.com/argoproj/argo-cd/v3/reposerver/apiclient/mocks"
	"github.com/argoproj/argo-cd/v3/util/settings"
)

var message = `testn
Argocd-reference-commit-repourl: https://github.com/test/argocd-example-apps
Argocd-reference-commit-author: Argocd-reference-commit-author
Argocd-reference-commit-subject: testhydratormd
Signed-off-by: testUser <test@gmail.com>`

func Test_appNeedsHydration(t *testing.T) {
	t.Parallel()

	now := metav1.NewTime(time.Now())
	oneHourAgo := metav1.NewTime(now.Add(-1 * time.Hour))

	testCases := []struct {
		name                   string
		app                    *v1alpha1.Application
		setupMocks             func(*mocks.Dependencies, *v1alpha1.Application)
		expectedNeedsHydration bool
		expectedMessage        string
		expectedResolvedRev    string
	}{
		{
			name:                   "source hydrator not configured",
			app:                    &v1alpha1.Application{},
			expectedNeedsHydration: false,
			expectedMessage:        "source hydrator not configured",
			expectedResolvedRev:    "",
		},
		{
			name: "no previous hydrate operation",
			app: &v1alpha1.Application{
				Spec: v1alpha1.ApplicationSpec{SourceHydrator: &v1alpha1.SourceHydrator{}},
			},
			expectedNeedsHydration: true,
			expectedMessage:        "no previous hydrate operation",
			expectedResolvedRev:    "",
		},
		{
			name: "operation already in progress",
			app: &v1alpha1.Application{
				Spec:   v1alpha1.ApplicationSpec{SourceHydrator: &v1alpha1.SourceHydrator{}},
				Status: v1alpha1.ApplicationStatus{SourceHydrator: v1alpha1.SourceHydratorStatus{CurrentOperation: &v1alpha1.HydrateOperation{Phase: v1alpha1.HydrateOperationPhaseHydrating}}},
			},
			expectedNeedsHydration: false,
			expectedMessage:        "hydration operation already in progress",
			expectedResolvedRev:    "",
		},
		{
			name: "hard hydrate requested",
			app: &v1alpha1.Application{
				Annotations: map[string]string{v1alpha1.AnnotationKeyHydrate: "hard"},
				Spec:        v1alpha1.ApplicationSpec{SourceHydrator: &v1alpha1.SourceHydrator{}},
				Status:      v1alpha1.ApplicationStatus{SourceHydrator: v1alpha1.SourceHydratorStatus{CurrentOperation: &v1alpha1.HydrateOperation{Phase: v1alpha1.HydrateOperationPhaseHydrated}}},
			},
			expectedNeedsHydration: true,
			expectedMessage:        "hard hydrate requested",
			expectedResolvedRev:    "",
		},
		{
			name: "normal hydrate requested with changes",
			app: &v1alpha1.Application{
				Annotations: map[string]string{v1alpha1.AnnotationKeyHydrate: "normal"},
				Spec:        v1alpha1.ApplicationSpec{SourceHydrator: &v1alpha1.SourceHydrator{}},
				Status: v1alpha1.ApplicationStatus{SourceHydrator: v1alpha1.SourceHydratorStatus{
					CurrentOperation:        &v1alpha1.HydrateOperation{Phase: v1alpha1.HydrateOperationPhaseHydrated, SourceHydrator: v1alpha1.SourceHydrator{}},
					LastComparedDryRevision: "old-sha",
				}},
			},
			setupMocks: func(d *mocks.Dependencies, app *v1alpha1.Application) {
				proj := newTestProject()
				d.EXPECT().GetProcessableAppProj(app).Return(proj, nil)
				drySource := app.Spec.SourceHydrator.GetDrySource()
				d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, app, drySource, drySource.TargetRevision, proj, true).Return(true, "new-sha", nil)
			},
			expectedNeedsHydration: true,
			expectedMessage:        "new revision may have changes",
			expectedResolvedRev:    "new-sha",
		},
		{
			name: "normal hydrate requested without changes",
			app: &v1alpha1.Application{
				Annotations: map[string]string{v1alpha1.AnnotationKeyHydrate: "normal"},
				Spec:        v1alpha1.ApplicationSpec{SourceHydrator: &v1alpha1.SourceHydrator{}},
				Status: v1alpha1.ApplicationStatus{SourceHydrator: v1alpha1.SourceHydratorStatus{
					CurrentOperation:        &v1alpha1.HydrateOperation{Phase: v1alpha1.HydrateOperationPhaseHydrated, SourceHydrator: v1alpha1.SourceHydrator{}},
					LastComparedDryRevision: "same-sha",
				}},
			},
			setupMocks: func(d *mocks.Dependencies, app *v1alpha1.Application) {
				proj := newTestProject()
				d.EXPECT().GetProcessableAppProj(app).Return(proj, nil)
				drySource := app.Spec.SourceHydrator.GetDrySource()
				d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, app, drySource, drySource.TargetRevision, proj, true).Return(false, "same-sha", nil)
			},
			expectedNeedsHydration: false,
			expectedMessage:        "hydration not needed",
			expectedResolvedRev:    "same-sha",
		},
		{
			name: "spec.sourceHydrator differs",
			app: &v1alpha1.Application{
				Spec: v1alpha1.ApplicationSpec{SourceHydrator: &v1alpha1.SourceHydrator{}},
				Status: v1alpha1.ApplicationStatus{SourceHydrator: v1alpha1.SourceHydratorStatus{CurrentOperation: &v1alpha1.HydrateOperation{
					SourceHydrator: v1alpha1.SourceHydrator{DrySource: v1alpha1.DrySource{RepoURL: "something new"}},
				}}},
			},
			expectedNeedsHydration: true,
			expectedMessage:        "spec.sourceHydrator differs",
			expectedResolvedRev:    "",
		},
		{
			name: "hydration failed more than two minutes ago",
			app: &v1alpha1.Application{
				Spec:   v1alpha1.ApplicationSpec{SourceHydrator: &v1alpha1.SourceHydrator{}},
				Status: v1alpha1.ApplicationStatus{SourceHydrator: v1alpha1.SourceHydratorStatus{CurrentOperation: &v1alpha1.HydrateOperation{DrySHA: "abc123", FinishedAt: &oneHourAgo, Phase: v1alpha1.HydrateOperationPhaseFailed}}},
			},
			expectedNeedsHydration: true,
			expectedMessage:        "previous hydrate operation failed more than 2 minutes ago",
			expectedResolvedRev:    "",
		},
		{
			name: "failed within cooldown, empty baseline",
			app: &v1alpha1.Application{
				Spec: v1alpha1.ApplicationSpec{SourceHydrator: &v1alpha1.SourceHydrator{}},
				Status: v1alpha1.ApplicationStatus{SourceHydrator: v1alpha1.SourceHydratorStatus{
					CurrentOperation: &v1alpha1.HydrateOperation{
						StartedAt:      now,
						FinishedAt:     &now,
						Phase:          v1alpha1.HydrateOperationPhaseFailed,
						SourceHydrator: v1alpha1.SourceHydrator{},
					},
				}},
			},
			expectedNeedsHydration: false,
			expectedMessage:        "previous hydrate operation failed",
			expectedResolvedRev:    "",
		},
		{
			name: "failed within cooldown, nil finishedAt, empty baseline",
			app: &v1alpha1.Application{
				Spec: v1alpha1.ApplicationSpec{SourceHydrator: &v1alpha1.SourceHydrator{}},
				Status: v1alpha1.ApplicationStatus{SourceHydrator: v1alpha1.SourceHydratorStatus{
					CurrentOperation: &v1alpha1.HydrateOperation{
						StartedAt:      now,
						Phase:          v1alpha1.HydrateOperationPhaseFailed,
						SourceHydrator: v1alpha1.SourceHydrator{},
					},
				}},
			},
			expectedNeedsHydration: false,
			expectedMessage:        "previous hydrate operation failed",
			expectedResolvedRev:    "",
		},
		{
			name: "failed within cooldown, normal hydrate requested",
			app: &v1alpha1.Application{
				Annotations: map[string]string{v1alpha1.AnnotationKeyHydrate: "normal"},
				Spec:        v1alpha1.ApplicationSpec{SourceHydrator: &v1alpha1.SourceHydrator{}},
				Status: v1alpha1.ApplicationStatus{SourceHydrator: v1alpha1.SourceHydratorStatus{
					CurrentOperation: &v1alpha1.HydrateOperation{
						StartedAt:      now,
						FinishedAt:     &now,
						Phase:          v1alpha1.HydrateOperationPhaseFailed,
						SourceHydrator: v1alpha1.SourceHydrator{},
					},
				}},
			},
			expectedNeedsHydration: true,
			expectedMessage:        "retrying previous failed hydration",
			expectedResolvedRev:    "",
		},
		{
			name: "failed within cooldown, dry baseline, new commit",
			app: &v1alpha1.Application{
				Spec: v1alpha1.ApplicationSpec{SourceHydrator: &v1alpha1.SourceHydrator{}},
				Status: v1alpha1.ApplicationStatus{SourceHydrator: v1alpha1.SourceHydratorStatus{
					CurrentOperation: &v1alpha1.HydrateOperation{
						DrySHA:         "abc123",
						StartedAt:      now,
						FinishedAt:     &now,
						Phase:          v1alpha1.HydrateOperationPhaseFailed,
						SourceHydrator: v1alpha1.SourceHydrator{},
					},
					LastComparedDryRevision: "abc123",
				}},
			},
			setupMocks: func(d *mocks.Dependencies, app *v1alpha1.Application) {
				proj := newTestProject()
				d.EXPECT().GetProcessableAppProj(app).Return(proj, nil)
				drySource := app.Spec.SourceHydrator.GetDrySource()
				d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, app, drySource, drySource.TargetRevision, proj, false).Return(true, "new-sha", nil)
			},
			expectedNeedsHydration: true,
			expectedMessage:        "new revision may have changes",
			expectedResolvedRev:    "new-sha",
		},
		{
			name: "new revision detected",
			app: &v1alpha1.Application{
				Spec: v1alpha1.ApplicationSpec{SourceHydrator: &v1alpha1.SourceHydrator{}},
				Status: v1alpha1.ApplicationStatus{SourceHydrator: v1alpha1.SourceHydratorStatus{
					CurrentOperation: &v1alpha1.HydrateOperation{
						Phase:          v1alpha1.HydrateOperationPhaseHydrated,
						SourceHydrator: v1alpha1.SourceHydrator{},
					},
					LastComparedDryRevision: "old-sha",
				}},
			},
			setupMocks: func(d *mocks.Dependencies, app *v1alpha1.Application) {
				proj := newTestProject()
				d.EXPECT().GetProcessableAppProj(app).Return(proj, nil)
				drySource := app.Spec.SourceHydrator.GetDrySource()
				d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, app, drySource, drySource.TargetRevision, proj, mock.Anything).Return(true, "new-sha", nil)
			},
			expectedNeedsHydration: true,
			expectedMessage:        "new revision may have changes",
			expectedResolvedRev:    "new-sha",
		},
		{
			name: "no revision change",
			app: &v1alpha1.Application{
				Spec: v1alpha1.ApplicationSpec{SourceHydrator: &v1alpha1.SourceHydrator{}},
				Status: v1alpha1.ApplicationStatus{SourceHydrator: v1alpha1.SourceHydratorStatus{
					CurrentOperation: &v1alpha1.HydrateOperation{
						Phase:          v1alpha1.HydrateOperationPhaseHydrated,
						SourceHydrator: v1alpha1.SourceHydrator{},
					},
					LastComparedDryRevision: "same-sha",
				}},
			},
			setupMocks: func(d *mocks.Dependencies, app *v1alpha1.Application) {
				proj := newTestProject()
				d.EXPECT().GetProcessableAppProj(app).Return(proj, nil)
				drySource := app.Spec.SourceHydrator.GetDrySource()
				d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, app, drySource, drySource.TargetRevision, proj, mock.Anything).Return(false, "same-sha", nil)
			},
			expectedNeedsHydration: false,
			expectedMessage:        "hydration not needed",
			expectedResolvedRev:    "same-sha",
		},
		{
			name: "evaluate error",
			app: &v1alpha1.Application{
				Spec: v1alpha1.ApplicationSpec{SourceHydrator: &v1alpha1.SourceHydrator{}},
				Status: v1alpha1.ApplicationStatus{SourceHydrator: v1alpha1.SourceHydratorStatus{
					CurrentOperation: &v1alpha1.HydrateOperation{
						Phase:          v1alpha1.HydrateOperationPhaseHydrated,
						SourceHydrator: v1alpha1.SourceHydrator{},
					},
					LastComparedDryRevision: "old-sha",
				}},
			},
			setupMocks: func(d *mocks.Dependencies, app *v1alpha1.Application) {
				proj := newTestProject()
				d.EXPECT().GetProcessableAppProj(app).Return(proj, nil)
				drySource := app.Spec.SourceHydrator.GetDrySource()
				d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, app, drySource, drySource.TargetRevision, proj, mock.Anything).Return(false, "", errors.New("evaluate error"))
			},
			expectedNeedsHydration: false,
			expectedMessage:        "cannot determine if hydration is needed",
			expectedResolvedRev:    "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := &Hydrator{}
			if tc.setupMocks != nil {
				d := mocks.NewDependencies(t)
				tc.setupMocks(d, tc.app)
				h.dependencies = d
			}
			needsHydration, message, resolvedRev := h.appNeedsHydration(t.Context(), tc.app)
			assert.Equal(t, tc.expectedNeedsHydration, needsHydration)
			assert.Equal(t, tc.expectedMessage, message)
			assert.Equal(t, tc.expectedResolvedRev, resolvedRev)
		})
	}
}

func Test_getAppsForHydrationKey_RepoURLNormalization(t *testing.T) {
	t.Parallel()

	d := mocks.NewDependencies(t)
	d.EXPECT().GetProcessableApps().Return(&v1alpha1.ApplicationList{
		Items: []v1alpha1.Application{
			{
				Spec: v1alpha1.ApplicationSpec{
					Project: "project",
					SourceHydrator: &v1alpha1.SourceHydrator{
						DrySource: v1alpha1.DrySource{
							RepoURL:        "https://example.com/repo.git",
							TargetRevision: "main",
							Path:           "app1",
						},
						SyncSource: v1alpha1.SyncSource{
							TargetBranch: "main",
							Path:         "app1",
						},
					},
				},
			},
			{
				Spec: v1alpha1.ApplicationSpec{
					Project: "project",
					SourceHydrator: &v1alpha1.SourceHydrator{
						DrySource: v1alpha1.DrySource{
							RepoURL:        "https://example.com/repo",
							TargetRevision: "main",
							Path:           "app2",
						},
						SyncSource: v1alpha1.SyncSource{
							TargetBranch: "main",
							Path:         "app2",
						},
					},
				},
			},
		},
	}, nil)

	hydrator := &Hydrator{dependencies: d}

	hydrationKey := types.HydrationQueueKey{
		SourceRepoURL:        "https://example.com/repo",
		SourceTargetRevision: "main",
		DestinationRepoURL:   "https://example.com/repo",
		DestinationBranch:    "main",
	}

	apps, err := hydrator.getAppsForHydrationKey(hydrationKey)

	require.NoError(t, err)
	assert.Len(t, apps, 2, "Expected both apps to be considered relevant despite URL differences")
}

func TestHydrator_getTemplatedCommitMessage(t *testing.T) {
	references := make([]v1alpha1.RevisionReference, 0)
	revReference := v1alpha1.RevisionReference{
		Commit: &v1alpha1.CommitMetadata{
			Author:  "testAuthor",
			Subject: "test",
			RepoURL: "https://github.com/test/argocd-example-apps",
			SHA:     "3ff41cc5247197a6caf50216c4c76cc29d78a97c",
		},
	}
	references = append(references, revReference)
	type args struct {
		repoURL           string
		revision          string
		targetBranch      string
		dryCommitMetadata *v1alpha1.RevisionMetadata
		template          string
	}
	tests := []struct {
		name    string
		args    args
		want    string
		wantErr bool
	}{
		{
			name: "test template",
			args: args{
				repoURL:  "https://github.com/test/argocd-example-apps",
				revision: "3ff41cc5247197a6caf50216c4c76cc29d78a97d",
				dryCommitMetadata: &v1alpha1.RevisionMetadata{
					Author: "test test@test.com",
					Date: &metav1.Time{
						Time: metav1.Now().Time,
					},
					Message:    message,
					References: references,
				},
				template: settings.CommitMessageTemplate,
			},
			want: `3ff41cc: testn
Argocd-reference-commit-repourl: https://github.com/test/argocd-example-apps
Argocd-reference-commit-author: Argocd-reference-commit-author
Argocd-reference-commit-subject: testhydratormd
Signed-off-by: testUser <test@gmail.com>

Co-authored-by: testAuthor
Co-authored-by: test test@test.com
`,
		},
		{
			name: "test empty template",
			args: args{
				repoURL:  "https://github.com/test/argocd-example-apps",
				revision: "3ff41cc5247197a6caf50216c4c76cc29d78a97d",
				dryCommitMetadata: &v1alpha1.RevisionMetadata{
					Author: "test test@test.com",
					Date: &metav1.Time{
						Time: metav1.Now().Time,
					},
					Message:    message,
					References: references,
				},
			},
			want: "",
		},
		{
			name: "test template with target branch",
			args: args{
				repoURL:      "https://github.com/test/argocd-example-apps",
				revision:     "3ff41cc5247197a6caf50216c4c76cc29d78a97d",
				targetBranch: "environment/dev-next",
				dryCommitMetadata: &v1alpha1.RevisionMetadata{
					Message: "test subject",
				},
				template: "{{ .metadata.drySha | trunc 7 }}: {{ .metadata.subject }}\n\nTarget-branch: {{ .metadata.targetBranch }}",
			},
			want: "3ff41cc: test subject\n\nTarget-branch: environment/dev-next",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := getTemplatedCommitMessage(tt.args.repoURL, tt.args.revision, tt.args.targetBranch, tt.args.template, tt.args.dryCommitMetadata)
			if (err != nil) != tt.wantErr {
				t.Errorf("Hydrator.getHydratorCommitMessage() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func Test_validateApplications_RootPathSkipped(t *testing.T) {
	t.Parallel()

	d := mocks.NewDependencies(t)
	// create an app that has a SyncSource.Path set to root
	apps := []*v1alpha1.Application{
		{
			Spec: v1alpha1.ApplicationSpec{
				Project: "project",
				SourceHydrator: &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						RepoURL:        "https://example.com/repo",
						TargetRevision: "main",
						Path:           ".", // root path
					},
					SyncSource: v1alpha1.SyncSource{
						TargetBranch: "main",
						Path:         ".", // root path
					},
				},
			},
		},
	}

	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(&v1alpha1.AppProject{
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos: []string{"https://example.com/*"},
		},
	}, nil).Maybe()

	hydrator := &Hydrator{dependencies: d}

	proj, errors := hydrator.validateApplications(apps)
	require.Len(t, errors, 1)
	require.ErrorContains(t, errors[apps[0].QualifiedName()], "app is configured to hydrate to the repository root")
	assert.Nil(t, proj)
}

func TestIsRootPath(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		expected bool
	}{
		{"empty string", "", true},
		{"dot path", ".", true},
		{"slash", string(filepath.Separator), true},
		{"nested path", "app", false},
		{"nested path with slash", "app/", false},
		{"deep path", "app/config", false},
		{"current dir with trailing slash", "./", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsRootPath(tt.path)
			require.Equal(t, tt.expected, result)
		})
	}
}

func newTestProject() *v1alpha1.AppProject {
	return &v1alpha1.AppProject{
		Name: "test-project", Namespace: "default",
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos: []string{"https://example.com/repo"},
		},
	}
}

func newTestApp(name string) *v1alpha1.Application {
	app := &v1alpha1.Application{
		Name: name, Namespace: "default",
		Spec: v1alpha1.ApplicationSpec{
			Project: "test-project",
			SourceHydrator: &v1alpha1.SourceHydrator{
				DrySource: v1alpha1.DrySource{
					RepoURL:        "https://example.com/repo",
					TargetRevision: "main",
					Path:           "base/app",
				},
				SyncSource: v1alpha1.SyncSource{
					TargetBranch: "hydrated",
					Path:         "app",
				},
				HydrateTo: &v1alpha1.HydrateTo{
					TargetBranch: "hydrated-next",
				},
			},
		},
	}
	return app
}

func setTestAppPhase(app *v1alpha1.Application, phase v1alpha1.HydrateOperationPhase) *v1alpha1.Application {
	status := v1alpha1.SourceHydratorStatus{}
	switch phase {
	case v1alpha1.HydrateOperationPhaseHydrating:
		status = v1alpha1.SourceHydratorStatus{
			CurrentOperation: &v1alpha1.HydrateOperation{
				StartedAt:      metav1.Now(),
				FinishedAt:     nil,
				Phase:          phase,
				SourceHydrator: *app.Spec.SourceHydrator,
			},
		}
	case v1alpha1.HydrateOperationPhaseFailed:
		status = v1alpha1.SourceHydratorStatus{
			CurrentOperation: &v1alpha1.HydrateOperation{
				StartedAt:      metav1.Now(),
				FinishedAt:     new(metav1.Now()),
				Phase:          phase,
				Message:        "some error",
				SourceHydrator: *app.Spec.SourceHydrator,
			},
		}

	case v1alpha1.HydrateOperationPhaseHydrated:
		status = v1alpha1.SourceHydratorStatus{
			CurrentOperation: &v1alpha1.HydrateOperation{
				StartedAt:      metav1.Now(),
				FinishedAt:     new(metav1.Now()),
				Phase:          phase,
				DrySHA:         "12345",
				HydratedSHA:    "67890",
				SourceHydrator: *app.Spec.SourceHydrator,
			},
		}
	}

	app.Status.SourceHydrator = status
	return app
}

func TestProcessAppHydrateQueueItem_HydrationNeeded_NoCurrentOperation(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	app := newTestApp("test-app")

	// appNeedsHydration returns true if no CurrentOperation
	app.Status.SourceHydrator.CurrentOperation = nil

	d.EXPECT().AddHydrationQueueItem(mock.Anything).Return().Once()
	h := &Hydrator{
		dependencies:         d,
		statusRefreshTimeout: time.Minute,
	}

	h.ProcessAppHydrateQueueItem(app)

	// It no longer persists the status (unless last compared dry revision differs
	// from resolved revision) and does not remove the annotations
	// (it moved to ProcessHydrationQueueItem)
	d.AssertNotCalled(t, "PersistHydrationStatus", mock.Anything, mock.Anything)
	d.AssertNotCalled(t, "RemoveHydrationAnnotations", mock.Anything)
	d.AssertCalled(t, "AddHydrationQueueItem", mock.Anything)

	// ProcessAppHydrateQueueItem no longer marks the app Hydrating — that work moved to
	// ProcessHydrationQueueItem so it can happen atomically across the whole app group
	// (https://github.com/argoproj/argo-cd/issues/27926).
}

func TestProcessAppHydrateQueueItem_HydrationNeeded_HydrationPassedTimeout(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	now := metav1.Now()
	// StartedAt is more than statusRefreshTimeout ago
	startedAt := metav1.NewTime(now.Add(-2 * time.Minute))
	app := newTestApp("test-app")
	app.Status = v1alpha1.ApplicationStatus{
		SourceHydrator: v1alpha1.SourceHydratorStatus{
			CurrentOperation: &v1alpha1.HydrateOperation{
				StartedAt:      startedAt,
				Phase:          v1alpha1.HydrateOperationPhaseHydrating,
				SourceHydrator: v1alpha1.SourceHydrator{},
			},
		},
	}

	d.EXPECT().AddHydrationQueueItem(mock.Anything).Return().Once()

	h := &Hydrator{
		dependencies:         d,
		statusRefreshTimeout: time.Minute,
	}

	h.ProcessAppHydrateQueueItem(app)

	d.AssertCalled(t, "AddHydrationQueueItem", mock.Anything)
	// It no longer persists the status (unless last compared dry revision differs
	// from resolved revision) and does not remove the annotations
	// (it moved to ProcessHydrationQueueItem)
	d.AssertNotCalled(t, "PersistHydrationStatus", mock.Anything, mock.Anything)
	d.AssertNotCalled(t, "RemoveHydrationAnnotations", mock.Anything)
}

func TestProcessAppHydrateQueueItem_HydrationNotNeeded_NoSourceHydrator(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	app := newTestApp("test-app")
	app.Spec.SourceHydrator = nil

	h := &Hydrator{
		dependencies:         d,
		statusRefreshTimeout: time.Minute,
	}
	h.ProcessAppHydrateQueueItem(app)
	// Should not call anything
	d.AssertNotCalled(t, "PersistHydrationStatus", mock.Anything, mock.Anything)
	d.AssertNotCalled(t, "AddHydrationQueueItem", mock.Anything)
	d.AssertNotCalled(t, "RemoveHydrationAnnotations", mock.Anything)
}

func TestProcessAppHydrateQueueItem_HydrationNotNeeded_AlreadyHydrating(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	now := metav1.Now()
	app := newTestApp("test-app")
	app.Status = v1alpha1.ApplicationStatus{
		SourceHydrator: v1alpha1.SourceHydratorStatus{
			CurrentOperation: &v1alpha1.HydrateOperation{
				StartedAt: now,
				Phase:     v1alpha1.HydrateOperationPhaseHydrating,
			},
		},
	}

	h := &Hydrator{
		dependencies:         d,
		statusRefreshTimeout: time.Minute,
	}
	h.ProcessAppHydrateQueueItem(app)

	d.AssertNotCalled(t, "PersistHydrationStatus", mock.Anything, mock.Anything)
	d.AssertNotCalled(t, "AddHydrationQueueItem", mock.Anything)
	d.AssertNotCalled(t, "RemoveHydrationAnnotations", mock.Anything)
}

func TestProcessAppHydrateQueueItem_HydrationNeeded_RevisionChanges(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	proj := newTestProject()
	app := newTestApp("test-app")
	app.Status.SourceHydrator.CurrentOperation = &v1alpha1.HydrateOperation{
		Phase:          v1alpha1.HydrateOperationPhaseHydrated,
		DrySHA:         "old-sha",
		SourceHydrator: *app.Spec.SourceHydrator,
	}
	app.Status.SourceHydrator.LastComparedDryRevision = "old-sha"

	var persistedStatus *v1alpha1.SourceHydratorStatus
	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(proj, nil).Once()
	d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, mock.Anything, mock.Anything, app.Spec.SourceHydrator.DrySource.TargetRevision, proj, mock.Anything).Return(true, "new-sha", nil).Once()
	d.EXPECT().PersistHydrationStatus(mock.Anything, mock.Anything).Run(func(_ *v1alpha1.Application, newStatus *v1alpha1.SourceHydratorStatus) {
		persistedStatus = newStatus
	}).Return().Once()
	d.EXPECT().AddHydrationQueueItem(mock.Anything).Return().Once()

	h := &Hydrator{
		dependencies:         d,
		statusRefreshTimeout: time.Minute,
	}
	h.ProcessAppHydrateQueueItem(app)

	d.AssertCalled(t, "PersistHydrationStatus", mock.Anything, mock.Anything)
	d.AssertNotCalled(t, "RemoveHydrationAnnotations", mock.Anything)
	d.AssertCalled(t, "AddHydrationQueueItem", mock.Anything)

	require.NotNil(t, persistedStatus)
	// ProcessAppHydrateQueueItem no longer overwrites CurrentOperation with a Hydrating stamp;
	// that move lives on ProcessHydrationQueueItem now (#27926). We persist the freshly resolved
	// LastComparedDryRevision and leave the prior Hydrated CurrentOperation intact until the
	// hydration worker takes the key.
	require.NotNil(t, persistedStatus.CurrentOperation)
	assert.Equal(t, v1alpha1.HydrateOperationPhaseHydrated, persistedStatus.CurrentOperation.Phase)
	assert.Equal(t, "old-sha", persistedStatus.CurrentOperation.DrySHA)
	assert.Equal(t, "new-sha", persistedStatus.LastComparedDryRevision)
}

func TestProcessAppHydrateQueueItem_HydrationNotNeeded_NoRevisionChanges(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	proj := newTestProject()
	app := newTestApp("test-app")
	app.Status.SourceHydrator.CurrentOperation = &v1alpha1.HydrateOperation{
		Phase:          v1alpha1.HydrateOperationPhaseHydrated,
		DrySHA:         "old-sha",
		SourceHydrator: *app.Spec.SourceHydrator,
	}
	app.Status.SourceHydrator.LastComparedDryRevision = "old-sha"

	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(proj, nil).Once()
	d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, mock.Anything, mock.Anything, app.Spec.SourceHydrator.DrySource.TargetRevision, proj, mock.Anything).Return(false, "old-sha", nil).Once()
	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return()
	h := &Hydrator{
		dependencies:         d,
		statusRefreshTimeout: time.Minute,
	}
	h.ProcessAppHydrateQueueItem(app)

	d.AssertNotCalled(t, "AddHydrationQueueItem", mock.Anything)
	// Status Persist is not called when there is no change in dry revision
	d.AssertNotCalled(t, "PersistHydrationStatus", mock.Anything, mock.Anything)
	d.AssertCalled(t, "RemoveHydrationAnnotations", mock.Anything)
}

func TestProcessHydrationQueueItem_ValidationFails(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	app1 := setTestAppPhase(newTestApp("test-app"), v1alpha1.HydrateOperationPhaseHydrating)
	app2 := setTestAppPhase(newTestApp("test-app-2"), v1alpha1.HydrateOperationPhaseHydrating)
	hydrationKey := getHydrationQueueKey(app1)

	// getAppsForHydrationKey returns two apps
	d.EXPECT().GetProcessableApps().Return(&v1alpha1.ApplicationList{Items: []v1alpha1.Application{*app1, *app2}}, nil)
	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(nil, errors.New("test error")).Once()
	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(newTestProject(), nil).Once()

	h := &Hydrator{dependencies: d}

	// Expect setAppHydratorError to be called
	var persistedStatus1 *v1alpha1.SourceHydratorStatus
	var persistedStatus2 *v1alpha1.SourceHydratorStatus
	d.EXPECT().PersistHydrationStatus(mock.Anything, mock.Anything).Run(func(orig *v1alpha1.Application, newStatus *v1alpha1.SourceHydratorStatus) {
		switch orig.Name {
		case app1.Name:
			persistedStatus1 = newStatus
		case app2.Name:
			persistedStatus2 = newStatus
		}
	}).Return().Twice()
	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return().Twice()

	h.ProcessHydrationQueueItem(hydrationKey)

	assert.NotNil(t, persistedStatus1)
	assert.NotNil(t, persistedStatus1.CurrentOperation.FinishedAt)
	assert.Contains(t, persistedStatus1.CurrentOperation.Message, "test error")
	assert.Equal(t, v1alpha1.HydrateOperationPhaseFailed, persistedStatus1.CurrentOperation.Phase)
	assert.NotNil(t, persistedStatus2)
	assert.NotNil(t, persistedStatus2.CurrentOperation.FinishedAt)
	assert.Contains(t, persistedStatus2.CurrentOperation.Message, "cannot hydrate because application default/test-app has an error")
	assert.Equal(t, v1alpha1.HydrateOperationPhaseFailed, persistedStatus1.CurrentOperation.Phase)

	d.AssertNumberOfCalls(t, "PersistHydrationStatus", 2)
	d.AssertNotCalled(t, "RequestAppRefresh", mock.Anything, mock.Anything)
}

func TestProcessHydrationQueueItem_HydrateFails_AppSpecificError(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	app1 := setTestAppPhase(newTestApp("test-app"), v1alpha1.HydrateOperationPhaseHydrating)
	app2 := newTestApp("test-app-2")
	app2.Spec.SourceHydrator.SyncSource.Path = "something/else"
	app2 = setTestAppPhase(app2, v1alpha1.HydrateOperationPhaseHydrating)
	hydrationKey := getHydrationQueueKey(app1)

	d.EXPECT().GetProcessableApps().Return(&v1alpha1.ApplicationList{Items: []v1alpha1.Application{*app1, *app2}}, nil)
	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(newTestProject(), nil)

	h := &Hydrator{dependencies: d}

	// Make hydrate return app-specific error
	d.EXPECT().GetRepoObjs(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil, nil, errors.New("hydrate error"))

	// Expect setAppHydratorError to be called
	var persistedStatus1 *v1alpha1.SourceHydratorStatus
	var persistedStatus2 *v1alpha1.SourceHydratorStatus
	d.EXPECT().PersistHydrationStatus(mock.Anything, mock.Anything).Run(func(orig *v1alpha1.Application, newStatus *v1alpha1.SourceHydratorStatus) {
		switch orig.Name {
		case app1.Name:
			persistedStatus1 = newStatus
		case app2.Name:
			persistedStatus2 = newStatus
		}
	}).Return().Twice()
	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return().Twice()

	h.ProcessHydrationQueueItem(hydrationKey)

	assert.NotNil(t, persistedStatus1)
	assert.NotNil(t, persistedStatus1.CurrentOperation.FinishedAt)
	assert.Contains(t, persistedStatus1.CurrentOperation.Message, "hydrate error")
	assert.Equal(t, v1alpha1.HydrateOperationPhaseFailed, persistedStatus1.CurrentOperation.Phase)
	assert.NotNil(t, persistedStatus2)
	assert.NotNil(t, persistedStatus2.CurrentOperation.FinishedAt)
	assert.Contains(t, persistedStatus2.CurrentOperation.Message, "cannot hydrate because application default/test-app has an error")
	assert.Equal(t, v1alpha1.HydrateOperationPhaseFailed, persistedStatus1.CurrentOperation.Phase)

	d.AssertNumberOfCalls(t, "PersistHydrationStatus", 2)
	d.AssertNumberOfCalls(t, "RemoveHydrationAnnotations", 2)
	d.AssertNotCalled(t, "RequestAppRefresh", mock.Anything, mock.Anything)
}

func TestProcessHydrationQueueItem_HydrateFails_CommonError(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	r := mocks.NewRepoGetter(t)
	app1 := setTestAppPhase(newTestApp("test-app"), v1alpha1.HydrateOperationPhaseHydrating)
	app2 := newTestApp("test-app-2")
	app2.Spec.SourceHydrator.SyncSource.Path = "something/else"
	app2 = setTestAppPhase(app2, v1alpha1.HydrateOperationPhaseHydrating)
	hydrationKey := getHydrationQueueKey(app1)
	d.EXPECT().GetProcessableApps().Return(&v1alpha1.ApplicationList{Items: []v1alpha1.Application{*app1, *app2}}, nil)
	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(newTestProject(), nil)
	h := &Hydrator{dependencies: d, repoGetter: r}

	d.EXPECT().GetRepoObjs(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil, &repoclient.ManifestResponse{
		Revision: "abc123",
	}, nil)
	r.EXPECT().GetRepository(mock.Anything, mock.Anything, mock.Anything).Return(nil, errors.New("repo error"))

	// Expect setAppHydratorError to be called
	var persistedStatus1 *v1alpha1.SourceHydratorStatus
	var persistedStatus2 *v1alpha1.SourceHydratorStatus
	d.EXPECT().PersistHydrationStatus(mock.Anything, mock.Anything).Run(func(orig *v1alpha1.Application, newStatus *v1alpha1.SourceHydratorStatus) {
		switch orig.Name {
		case app1.Name:
			persistedStatus1 = newStatus
		case app2.Name:
			persistedStatus2 = newStatus
		}
	}).Return().Twice()
	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return().Twice()

	h.ProcessHydrationQueueItem(hydrationKey)

	assert.NotNil(t, persistedStatus1)
	assert.NotNil(t, persistedStatus1.CurrentOperation.FinishedAt)
	assert.Contains(t, persistedStatus1.CurrentOperation.Message, "repo error")
	assert.Equal(t, v1alpha1.HydrateOperationPhaseFailed, persistedStatus1.CurrentOperation.Phase)
	assert.Equal(t, "abc123", persistedStatus1.CurrentOperation.DrySHA)
	assert.NotNil(t, persistedStatus2)
	assert.NotNil(t, persistedStatus2.CurrentOperation.FinishedAt)
	assert.Contains(t, persistedStatus2.CurrentOperation.Message, "repo error")
	assert.Equal(t, v1alpha1.HydrateOperationPhaseFailed, persistedStatus1.CurrentOperation.Phase)
	assert.Equal(t, "abc123", persistedStatus1.CurrentOperation.DrySHA)

	d.AssertNumberOfCalls(t, "PersistHydrationStatus", 2)
	d.AssertNumberOfCalls(t, "RemoveHydrationAnnotations", 2)
	d.AssertNotCalled(t, "RequestAppRefresh", mock.Anything, mock.Anything)
}

func TestProcessHydrationQueueItem_SuccessfulHydration(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	r := mocks.NewRepoGetter(t)
	rc := reposervermocks.NewRepoServerServiceClient(t)
	cc := commitservermocks.NewCommitServiceClient(t)
	app := setTestAppPhase(newTestApp("test-app"), v1alpha1.HydrateOperationPhaseHydrating)
	hydrationKey := getHydrationQueueKey(app)
	d.EXPECT().GetProcessableApps().Return(&v1alpha1.ApplicationList{Items: []v1alpha1.Application{*app}}, nil)
	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(newTestProject(), nil)
	h := &Hydrator{dependencies: d, repoGetter: r, commitClientset: &commitservermocks.Clientset{CommitServiceClient: cc}, repoClientset: &reposervermocks.Clientset{RepoServerServiceClient: rc}}

	// Expect setAppHydratorError to be called
	var persistedStatus *v1alpha1.SourceHydratorStatus
	d.EXPECT().PersistHydrationStatus(mock.Anything, mock.Anything).Run(func(_ *v1alpha1.Application, newStatus *v1alpha1.SourceHydratorStatus) {
		persistedStatus = newStatus
	}).Return().Once()
	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return().Once()
	d.EXPECT().RequestAppRefresh(app.Name, app.Namespace).Return(nil).Once()
	d.EXPECT().GetRepoObjs(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil, &repoclient.ManifestResponse{
		Revision: "abc123",
	}, nil).Once()
	r.EXPECT().GetRepository(mock.Anything, "https://example.com/repo", "test-project").Return(nil, nil).Once()
	rc.EXPECT().GetRevisionMetadata(mock.Anything, mock.Anything).Return(nil, nil).Once()
	d.EXPECT().GetWriteCredentials(mock.Anything, "https://example.com/repo", "test-project").Return(nil, nil).Once()
	d.EXPECT().GetHydratorCommitMessageTemplate().Return("commit message", nil).Once()
	d.EXPECT().GetHydratorReadmeMessageTemplate().Return("readme message", nil).Once()
	d.EXPECT().GetCommitAuthorName().Return("", nil).Once()
	d.EXPECT().GetCommitAuthorEmail().Return("", nil).Once()
	cc.EXPECT().CommitHydratedManifests(mock.Anything, mock.Anything).Return(&commitclient.CommitHydratedManifestsResponse{HydratedSha: "def456"}, nil).Once()

	h.ProcessHydrationQueueItem(hydrationKey)

	d.AssertCalled(t, "PersistHydrationStatus", mock.Anything, mock.Anything)
	d.AssertCalled(t, "RemoveHydrationAnnotations", mock.Anything)
	d.AssertCalled(t, "RequestAppRefresh", app.Name, app.Namespace)
	assert.NotNil(t, persistedStatus)
	assert.Equal(t, app.Status.SourceHydrator.CurrentOperation.StartedAt, persistedStatus.CurrentOperation.StartedAt)
	assert.Equal(t, app.Status.SourceHydrator.CurrentOperation.SourceHydrator, persistedStatus.CurrentOperation.SourceHydrator)
	assert.NotNil(t, persistedStatus.CurrentOperation.FinishedAt)
	assert.Equal(t, v1alpha1.HydrateOperationPhaseHydrated, persistedStatus.CurrentOperation.Phase)
	assert.Empty(t, persistedStatus.CurrentOperation.Message)
	assert.Equal(t, "abc123", persistedStatus.CurrentOperation.DrySHA)
	assert.Equal(t, "def456", persistedStatus.CurrentOperation.HydratedSHA)
	assert.NotNil(t, persistedStatus.LastSuccessfulOperation)
	assert.Equal(t, "abc123", persistedStatus.LastSuccessfulOperation.DrySHA)
	assert.Equal(t, "def456", persistedStatus.LastSuccessfulOperation.HydratedSHA)
	assert.Equal(t, app.Status.SourceHydrator.CurrentOperation.SourceHydrator, persistedStatus.LastSuccessfulOperation.SourceHydrator)
}

func TestProcessHydrationQueueItem_SuccessfulHydration_DestinationRepoCredentials(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	r := mocks.NewRepoGetter(t)
	rc := reposervermocks.NewRepoServerServiceClient(t)
	cc := commitservermocks.NewCommitServiceClient(t)
	app := setTestAppPhase(newTestApp("test-app"), v1alpha1.HydrateOperationPhaseHydrating)
	app.Spec.SourceHydrator.SyncSource.RepoURL = "https://example.com/hydrated-repo"
	hydrationKey := getHydrationQueueKey(app)
	d.EXPECT().GetProcessableApps().Return(&v1alpha1.ApplicationList{Items: []v1alpha1.Application{*app}}, nil)
	proj := newTestProject()
	proj.Spec.SourceRepos = append(proj.Spec.SourceRepos, "https://example.com/hydrated-repo")
	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(proj, nil).Once()
	h := &Hydrator{dependencies: d, repoGetter: r, commitClientset: &commitservermocks.Clientset{CommitServiceClient: cc}, repoClientset: &reposervermocks.Clientset{RepoServerServiceClient: rc}}

	d.EXPECT().PersistHydrationStatus(mock.Anything, mock.Anything).Return().Once()
	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return().Once()
	d.EXPECT().RequestAppRefresh(app.Name, app.Namespace).Return(nil).Once()
	d.EXPECT().GetRepoObjs(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil, &repoclient.ManifestResponse{
		Revision: "abc123",
	}, nil).Once()
	r.EXPECT().GetRepository(mock.Anything, "https://example.com/repo", "test-project").Return(nil, nil).Once()
	rc.EXPECT().GetRevisionMetadata(mock.Anything, mock.Anything).Return(nil, nil).Once()
	d.EXPECT().GetWriteCredentials(mock.Anything, "https://example.com/hydrated-repo", "test-project").Return(nil, nil).Once()
	d.EXPECT().GetHydratorCommitMessageTemplate().Return("commit message", nil).Once()
	d.EXPECT().GetHydratorReadmeMessageTemplate().Return("readme message", nil).Once()
	d.EXPECT().GetCommitAuthorName().Return("", nil).Once()
	d.EXPECT().GetCommitAuthorEmail().Return("", nil).Once()
	cc.EXPECT().CommitHydratedManifests(mock.Anything, mock.Anything).Return(&commitclient.CommitHydratedManifestsResponse{HydratedSha: "def456"}, nil).Once()

	h.ProcessHydrationQueueItem(hydrationKey)
}

func TestValidateApplications_ProjectError(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	app := newTestApp("test-app")
	d.EXPECT().GetProcessableAppProj(app).Return(nil, errors.New("project error")).Once()
	h := &Hydrator{dependencies: d}

	projects, errs := h.validateApplications([]*v1alpha1.Application{app})
	require.Nil(t, projects)
	require.Len(t, errs, 1)
	require.ErrorContains(t, errs[app.QualifiedName()], "project error")
}

func TestValidateApplications_SourceNotPermitted(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	app := newTestApp("test-app")
	proj := newTestProject()
	proj.Spec.SourceRepos = []string{"not-allowed"}
	d.EXPECT().GetProcessableAppProj(app).Return(proj, nil).Once()
	h := &Hydrator{dependencies: d}

	projects, errs := h.validateApplications([]*v1alpha1.Application{app})
	require.Nil(t, projects)
	require.Len(t, errs, 1)
	require.ErrorContains(t, errs[app.QualifiedName()], "application repo https://example.com/repo is not permitted in project 'test-project'")
}

func TestValidateApplications_RootPath(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	app := newTestApp("test-app")
	app.Spec.SourceHydrator.SyncSource.Path = "."
	proj := newTestProject()
	d.EXPECT().GetProcessableAppProj(app).Return(proj, nil).Once()
	h := &Hydrator{dependencies: d}

	projects, errs := h.validateApplications([]*v1alpha1.Application{app})
	require.Nil(t, projects)
	require.Len(t, errs, 1)
	require.ErrorContains(t, errs[app.QualifiedName()], "app is configured to hydrate to the repository root")
}

func TestValidateApplications_DuplicateDestination(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	app1 := newTestApp("app1")
	app2 := newTestApp("app2")
	app2.Spec.SourceHydrator.SyncSource.Path = app1.Spec.SourceHydrator.SyncSource.Path // duplicate path
	proj := newTestProject()
	d.EXPECT().GetProcessableAppProj(app1).Return(proj, nil).Once()
	d.EXPECT().GetProcessableAppProj(app2).Return(proj, nil).Once()
	h := &Hydrator{dependencies: d}

	projects, errs := h.validateApplications([]*v1alpha1.Application{app1, app2})
	require.Nil(t, projects)
	require.Len(t, errs, 2)
	require.ErrorContains(t, errs[app1.QualifiedName()], "app default/app2 hydrator uses the same destination")
	require.ErrorContains(t, errs[app2.QualifiedName()], "app default/app1 hydrator uses the same destination")
}

func TestValidateApplications_DuplicateDestination_EquivalentPaths(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"app/", "./app", "other/../app", "app//"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			d := mocks.NewDependencies(t)
			app1 := newTestApp("app1")
			app2 := newTestApp("app2")
			app2.Spec.SourceHydrator.SyncSource.Path = path // same directory as app1's "app"
			proj := newTestProject()
			d.EXPECT().GetProcessableAppProj(app1).Return(proj, nil).Once()
			d.EXPECT().GetProcessableAppProj(app2).Return(proj, nil).Once()
			h := &Hydrator{dependencies: d}

			projects, errs := h.validateApplications([]*v1alpha1.Application{app1, app2})
			require.Nil(t, projects)
			require.Len(t, errs, 2)
			require.ErrorContains(t, errs[app1.QualifiedName()], "app default/app2 hydrator uses the same destination")
			require.ErrorContains(t, errs[app2.QualifiedName()], "app default/app1 hydrator uses the same destination")
		})
	}
}

func TestValidateApplications_DifferentDestinationRepo_Success(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	app1 := newTestApp("app1")
	app2 := newTestApp("app2")
	app2.Spec.SourceHydrator.SyncSource.RepoURL = "https://example.com/repo-2"
	proj := newTestProject()
	proj.Spec.SourceRepos = append(proj.Spec.SourceRepos, "https://example.com/repo-2")
	d.EXPECT().GetProcessableAppProj(app1).Return(proj, nil).Once()
	d.EXPECT().GetProcessableAppProj(app2).Return(proj, nil).Once()
	h := &Hydrator{dependencies: d}

	projects, errs := h.validateApplications([]*v1alpha1.Application{app1, app2})
	require.NotNil(t, projects)
	require.Empty(t, errs)
}

func TestValidateApplications_DestinationRepoNotPermitted(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	app := newTestApp("test-app")
	app.Spec.SourceHydrator.SyncSource.RepoURL = "https://example.com/repo-not-allowed"
	proj := newTestProject()
	d.EXPECT().GetProcessableAppProj(app).Return(proj, nil).Once()
	h := &Hydrator{dependencies: d}

	projects, errs := h.validateApplications([]*v1alpha1.Application{app})
	require.Nil(t, projects)
	require.Len(t, errs, 1)
	require.ErrorContains(t, errs[app.QualifiedName()], "destination repo https://example.com/repo-not-allowed is not permitted in project 'test-project'")
}

func TestValidateApplications_Success(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	app1 := newTestApp("app1")
	app2 := newTestApp("app2")
	app2.Spec.SourceHydrator.SyncSource.Path = "other-path"
	proj := newTestProject()
	d.EXPECT().GetProcessableAppProj(app1).Return(proj, nil).Once()
	d.EXPECT().GetProcessableAppProj(app2).Return(proj, nil).Once()
	h := &Hydrator{dependencies: d}

	projects, errs := h.validateApplications([]*v1alpha1.Application{app1, app2})
	require.NotNil(t, projects)
	require.Empty(t, errs)
	assert.Equal(t, proj, projects[app1.Spec.Project])
	assert.Equal(t, proj, projects[app2.Spec.Project])
}

func TestGenericHydrationError(t *testing.T) {
	t.Run("no errors", func(t *testing.T) {
		err := genericHydrationError(map[string]error{})
		assert.NoError(t, err)
	})

	t.Run("single error", func(t *testing.T) {
		errs := map[string]error{
			"default/app1": errors.New("error1"),
		}
		err := genericHydrationError(errs)
		require.Error(t, err)
		assert.Equal(t, "cannot hydrate because application default/app1 has an error", err.Error())
	})

	t.Run("multiple errors", func(t *testing.T) {
		errs := map[string]error{
			"default/app1": errors.New("error1"),
			"default/app2": errors.New("error2"),
			"default/app3": errors.New("error3"),
		}
		err := genericHydrationError(errs)
		require.Error(t, err)
		// Sorted keys, so default/app1 is first
		assert.Equal(t, "cannot hydrate because application default/app1 and 2 more have errors", err.Error())
	})
}

func TestHydrator_hydrate_Success(t *testing.T) {
	t.Parallel()

	d := mocks.NewDependencies(t)
	r := mocks.NewRepoGetter(t)
	cc := commitservermocks.NewCommitServiceClient(t)
	rc := reposervermocks.NewRepoServerServiceClient(t)
	h := &Hydrator{
		dependencies:    d,
		repoGetter:      r,
		repoClientset:   &reposervermocks.Clientset{RepoServerServiceClient: rc},
		commitClientset: &commitservermocks.Clientset{CommitServiceClient: cc},
	}

	app1 := newTestApp("app1")
	app2 := newTestApp("app2")
	app2.Spec.SourceHydrator.SyncSource.Path = "other-path"
	// Hydrate to a different repository than the dry source, so the test tells the two apart.
	app1.Spec.SourceHydrator.SyncSource.RepoURL = "https://example.com/hydrated-repo"
	app2.Spec.SourceHydrator.SyncSource.RepoURL = "https://example.com/hydrated-repo"
	apps := []*v1alpha1.Application{app1, app2}
	proj := newTestProject()
	projects := map[string]*v1alpha1.AppProject{app1.Spec.Project: proj}
	readRepo := &v1alpha1.Repository{Repo: "https://example.com/repo"}
	writeRepo := &v1alpha1.Repository{Repo: "https://example.com/hydrated-repo"}

	d.EXPECT().GetRepoObjs(mock.Anything, app1, app1.Spec.SourceHydrator.GetDrySource(), "main", proj).Return(nil, &repoclient.ManifestResponse{Revision: "sha123"}, nil)
	d.EXPECT().GetRepoObjs(mock.Anything, app2, app2.Spec.SourceHydrator.GetDrySource(), "sha123", proj).Return(nil, &repoclient.ManifestResponse{Revision: "sha123"}, nil)
	r.EXPECT().GetRepository(mock.Anything, readRepo.Repo, proj.Name).Return(readRepo, nil)
	rc.EXPECT().GetRevisionMetadata(mock.Anything, mock.Anything).Return(&v1alpha1.RevisionMetadata{Message: "metadata"}, nil).Run(func(_ context.Context, in *repoclient.RepoServerRevisionMetadataRequest, _ ...grpc.CallOption) {
		assert.Equal(t, readRepo, in.Repo)
		assert.Equal(t, "sha123", in.Revision)
	})
	d.EXPECT().GetWriteCredentials(mock.Anything, writeRepo.Repo, proj.Name).Return(writeRepo, nil)
	d.EXPECT().GetHydratorCommitMessageTemplate().Return("commit message", nil)
	d.EXPECT().GetHydratorReadmeMessageTemplate().Return("readme message", nil)
	d.EXPECT().GetCommitAuthorName().Return("", nil)
	d.EXPECT().GetCommitAuthorEmail().Return("", nil)
	cc.EXPECT().CommitHydratedManifests(mock.Anything, mock.Anything).Return(&commitclient.CommitHydratedManifestsResponse{HydratedSha: "hydrated123"}, nil).Run(func(_ context.Context, in *commitclient.CommitHydratedManifestsRequest, _ ...grpc.CallOption) {
		assert.Equal(t, "commit message", in.CommitMessage)
		assert.Equal(t, "readme message", in.ReadmeMessage)
		assert.Equal(t, "hydrated", in.SyncBranch)
		assert.Equal(t, "hydrated-next", in.TargetBranch)
		assert.Equal(t, "sha123", in.DrySha)
		assert.Equal(t, writeRepo, in.Repo)
		assert.Equal(t, readRepo.Repo, in.DrySourceRepoURL)
		assert.Len(t, in.Paths, 2)
		assert.Equal(t, app1.Spec.SourceHydrator.SyncSource.Path, in.Paths[0].Path)
		assert.Equal(t, app2.Spec.SourceHydrator.SyncSource.Path, in.Paths[1].Path)
		assert.Equal(t, "metadata", in.DryCommitMetadata.Message)
	})
	logCtx := log.NewEntry(log.StandardLogger())

	sha, hydratedSha, errs, err := h.hydrate(t.Context(), logCtx, apps, projects)

	require.NoError(t, err)
	assert.Equal(t, "sha123", sha)
	assert.Equal(t, "hydrated123", hydratedSha)
	assert.Empty(t, errs)
}

func TestHydrator_hydrate_GetManifestsError(t *testing.T) {
	t.Parallel()

	d := mocks.NewDependencies(t)
	r := mocks.NewRepoGetter(t)
	cc := commitservermocks.NewCommitServiceClient(t)
	rc := reposervermocks.NewRepoServerServiceClient(t)
	h := &Hydrator{
		dependencies:    d,
		repoGetter:      r,
		repoClientset:   &reposervermocks.Clientset{RepoServerServiceClient: rc},
		commitClientset: &commitservermocks.Clientset{CommitServiceClient: cc},
	}

	app := newTestApp("app1")
	proj := newTestProject()
	projects := map[string]*v1alpha1.AppProject{app.Spec.Project: proj}

	d.EXPECT().GetRepoObjs(mock.Anything, app, mock.Anything, mock.Anything, proj).Return(nil, nil, errors.New("manifests error"))
	logCtx := log.NewEntry(log.StandardLogger())

	sha, hydratedSha, errs, err := h.hydrate(t.Context(), logCtx, []*v1alpha1.Application{app}, projects)

	require.NoError(t, err)
	assert.Empty(t, sha)
	assert.Empty(t, hydratedSha)
	require.Len(t, errs, 1)
	assert.ErrorContains(t, errs[app.QualifiedName()], "manifests error")
}

func TestHydrator_hydrate_RevisionMetadataError(t *testing.T) {
	t.Parallel()

	d := mocks.NewDependencies(t)
	r := mocks.NewRepoGetter(t)
	cc := commitservermocks.NewCommitServiceClient(t)
	rc := reposervermocks.NewRepoServerServiceClient(t)
	h := &Hydrator{
		dependencies:    d,
		repoGetter:      r,
		repoClientset:   &reposervermocks.Clientset{RepoServerServiceClient: rc},
		commitClientset: &commitservermocks.Clientset{CommitServiceClient: cc},
	}

	app := newTestApp("app1")
	proj := newTestProject()
	projects := map[string]*v1alpha1.AppProject{app.Spec.Project: proj}

	d.EXPECT().GetRepoObjs(mock.Anything, app, mock.Anything, mock.Anything, proj).Return(nil, &repoclient.ManifestResponse{Revision: "sha123"}, nil)
	r.EXPECT().GetRepository(mock.Anything, mock.Anything, mock.Anything).Return(&v1alpha1.Repository{Repo: "https://example.com/repo"}, nil)
	rc.EXPECT().GetRevisionMetadata(mock.Anything, mock.Anything).Return(nil, errors.New("metadata error"))
	logCtx := log.NewEntry(log.StandardLogger())

	sha, hydratedSha, errs, err := h.hydrate(t.Context(), logCtx, []*v1alpha1.Application{app}, projects)

	require.Error(t, err)
	assert.Equal(t, "sha123", sha)
	assert.Empty(t, hydratedSha)
	assert.Empty(t, errs)
	assert.ErrorContains(t, err, "metadata error")
}

func TestHydrator_hydrate_GetWriteCredentialsError(t *testing.T) {
	t.Parallel()

	d := mocks.NewDependencies(t)
	r := mocks.NewRepoGetter(t)
	cc := commitservermocks.NewCommitServiceClient(t)
	rc := reposervermocks.NewRepoServerServiceClient(t)
	h := &Hydrator{
		dependencies:    d,
		repoGetter:      r,
		repoClientset:   &reposervermocks.Clientset{RepoServerServiceClient: rc},
		commitClientset: &commitservermocks.Clientset{CommitServiceClient: cc},
	}

	app := newTestApp("app1")
	proj := newTestProject()
	projects := map[string]*v1alpha1.AppProject{app.Spec.Project: proj}

	d.EXPECT().GetRepoObjs(mock.Anything, app, mock.Anything, mock.Anything, proj).Return(nil, &repoclient.ManifestResponse{Revision: "sha123"}, nil)
	r.EXPECT().GetRepository(mock.Anything, mock.Anything, mock.Anything).Return(&v1alpha1.Repository{Repo: "https://example.com/repo"}, nil)
	rc.EXPECT().GetRevisionMetadata(mock.Anything, mock.Anything).Return(&v1alpha1.RevisionMetadata{}, nil)
	d.EXPECT().GetWriteCredentials(mock.Anything, mock.Anything, mock.Anything).Return(nil, errors.New("creds error"))
	logCtx := log.NewEntry(log.StandardLogger())

	sha, hydratedSha, errs, err := h.hydrate(t.Context(), logCtx, []*v1alpha1.Application{app}, projects)

	require.Error(t, err)
	assert.Equal(t, "sha123", sha)
	assert.Empty(t, hydratedSha)
	assert.Empty(t, errs)
	assert.ErrorContains(t, err, "creds error")
}

func TestHydrator_hydrate_CommitMessageTemplateError(t *testing.T) {
	t.Parallel()

	d := mocks.NewDependencies(t)
	r := mocks.NewRepoGetter(t)
	cc := commitservermocks.NewCommitServiceClient(t)
	rc := reposervermocks.NewRepoServerServiceClient(t)
	h := &Hydrator{
		dependencies:    d,
		repoGetter:      r,
		repoClientset:   &reposervermocks.Clientset{RepoServerServiceClient: rc},
		commitClientset: &commitservermocks.Clientset{CommitServiceClient: cc},
	}

	app := newTestApp("app1")
	proj := newTestProject()
	projects := map[string]*v1alpha1.AppProject{app.Spec.Project: proj}

	d.EXPECT().GetRepoObjs(mock.Anything, app, mock.Anything, mock.Anything, proj).Return(nil, &repoclient.ManifestResponse{Revision: "sha123"}, nil)
	r.EXPECT().GetRepository(mock.Anything, mock.Anything, mock.Anything).Return(&v1alpha1.Repository{Repo: "https://example.com/repo"}, nil)
	rc.EXPECT().GetRevisionMetadata(mock.Anything, mock.Anything).Return(&v1alpha1.RevisionMetadata{}, nil)
	d.EXPECT().GetWriteCredentials(mock.Anything, mock.Anything, mock.Anything).Return(&v1alpha1.Repository{Repo: "https://example.com/repo"}, nil)
	d.EXPECT().GetHydratorCommitMessageTemplate().Return("", errors.New("template error"))
	logCtx := log.NewEntry(log.StandardLogger())

	sha, hydratedSha, errs, err := h.hydrate(t.Context(), logCtx, []*v1alpha1.Application{app}, projects)

	require.Error(t, err)
	assert.Equal(t, "sha123", sha)
	assert.Empty(t, hydratedSha)
	assert.Empty(t, errs)
	assert.ErrorContains(t, err, "template error")
}

func TestHydrator_hydrate_TemplatedCommitMessageError(t *testing.T) {
	t.Parallel()

	d := mocks.NewDependencies(t)
	r := mocks.NewRepoGetter(t)
	cc := commitservermocks.NewCommitServiceClient(t)
	rc := reposervermocks.NewRepoServerServiceClient(t)
	h := &Hydrator{
		dependencies:    d,
		repoGetter:      r,
		repoClientset:   &reposervermocks.Clientset{RepoServerServiceClient: rc},
		commitClientset: &commitservermocks.Clientset{CommitServiceClient: cc},
	}

	app := newTestApp("app1")
	proj := newTestProject()
	projects := map[string]*v1alpha1.AppProject{app.Spec.Project: proj}

	d.EXPECT().GetRepoObjs(mock.Anything, app, mock.Anything, mock.Anything, proj).Return(nil, &repoclient.ManifestResponse{Revision: "sha123"}, nil)
	r.EXPECT().GetRepository(mock.Anything, mock.Anything, mock.Anything).Return(&v1alpha1.Repository{Repo: "https://example.com/repo"}, nil)
	rc.EXPECT().GetRevisionMetadata(mock.Anything, mock.Anything).Return(&v1alpha1.RevisionMetadata{}, nil)
	d.EXPECT().GetWriteCredentials(mock.Anything, mock.Anything, mock.Anything).Return(&v1alpha1.Repository{Repo: "https://example.com/repo"}, nil)
	d.EXPECT().GetHydratorCommitMessageTemplate().Return("{{ notAFunction }} template", nil)
	logCtx := log.NewEntry(log.StandardLogger())

	sha, hydratedSha, errs, err := h.hydrate(t.Context(), logCtx, []*v1alpha1.Application{app}, projects)

	require.Error(t, err)
	assert.Equal(t, "sha123", sha)
	assert.Empty(t, hydratedSha)
	assert.Empty(t, errs)
	assert.ErrorContains(t, err, "failed to parse template")
}

func TestHydrator_hydrate_CommitHydratedManifestsError(t *testing.T) {
	t.Parallel()

	d := mocks.NewDependencies(t)
	r := mocks.NewRepoGetter(t)
	cc := commitservermocks.NewCommitServiceClient(t)
	rc := reposervermocks.NewRepoServerServiceClient(t)
	h := &Hydrator{
		dependencies:    d,
		repoGetter:      r,
		repoClientset:   &reposervermocks.Clientset{RepoServerServiceClient: rc},
		commitClientset: &commitservermocks.Clientset{CommitServiceClient: cc},
	}

	app := newTestApp("app1")
	proj := newTestProject()
	projects := map[string]*v1alpha1.AppProject{app.Spec.Project: proj}

	d.EXPECT().GetRepoObjs(mock.Anything, app, mock.Anything, mock.Anything, proj).Return(nil, &repoclient.ManifestResponse{Revision: "sha123"}, nil)
	r.EXPECT().GetRepository(mock.Anything, mock.Anything, mock.Anything).Return(&v1alpha1.Repository{Repo: "https://example.com/repo"}, nil)
	rc.EXPECT().GetRevisionMetadata(mock.Anything, mock.Anything).Return(&v1alpha1.RevisionMetadata{}, nil)
	d.EXPECT().GetWriteCredentials(mock.Anything, mock.Anything, mock.Anything).Return(&v1alpha1.Repository{Repo: "https://example.com/repo"}, nil)
	d.EXPECT().GetHydratorCommitMessageTemplate().Return("commit message", nil)
	d.EXPECT().GetHydratorReadmeMessageTemplate().Return("readme message", nil)
	d.EXPECT().GetCommitAuthorName().Return("", nil)
	d.EXPECT().GetCommitAuthorEmail().Return("", nil)
	cc.EXPECT().CommitHydratedManifests(mock.Anything, mock.Anything).Return(nil, errors.New("commit error"))
	logCtx := log.NewEntry(log.StandardLogger())

	sha, hydratedSha, errs, err := h.hydrate(t.Context(), logCtx, []*v1alpha1.Application{app}, projects)

	require.Error(t, err)
	assert.Equal(t, "sha123", sha)
	assert.Empty(t, hydratedSha)
	assert.Empty(t, errs)
	assert.ErrorContains(t, err, "commit error")
}

func TestHydrator_hydrate_EmptyApps(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	logCtx := log.NewEntry(log.StandardLogger())
	h := &Hydrator{dependencies: d}

	sha, hydratedSha, errs, err := h.hydrate(t.Context(), logCtx, []*v1alpha1.Application{}, nil)

	require.NoError(t, err)
	assert.Empty(t, sha)
	assert.Empty(t, hydratedSha)
	assert.Empty(t, errs)
}

func TestHydrator_getManifests_Success(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	h := &Hydrator{dependencies: d}
	app := newTestApp("test-app")
	proj := newTestProject()

	cm := kube.MustToUnstructured(&corev1.ConfigMap{
		Name: "test",
	})

	d.EXPECT().GetRepoObjs(mock.Anything, app, app.Spec.SourceHydrator.GetDrySource(), "sha123", proj).Return([]*unstructured.Unstructured{cm}, &repoclient.ManifestResponse{
		Revision: "sha123",
		Commands: []string{"cmd1", "cmd2"},
	}, nil)

	rev, pathDetails, err := h.getManifests(t.Context(), app, "sha123", proj)
	require.NoError(t, err)
	assert.Equal(t, "sha123", rev)
	assert.Equal(t, app.Spec.SourceHydrator.SyncSource.Path, pathDetails.Path)
	assert.Equal(t, []string{"cmd1", "cmd2"}, pathDetails.Commands)
	assert.Len(t, pathDetails.Manifests, 1)
	assert.JSONEq(t, `{"metadata":{"name":"test"}}`, pathDetails.Manifests[0].ManifestJSON)
}

func TestHydrator_getManifests_EmptyTargetRevision(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	h := &Hydrator{dependencies: d}
	app := newTestApp("test-app")
	proj := newTestProject()

	d.EXPECT().GetRepoObjs(mock.Anything, app, mock.Anything, "main", proj).Return([]*unstructured.Unstructured{}, &repoclient.ManifestResponse{Revision: "sha123"}, nil)

	rev, pathDetails, err := h.getManifests(t.Context(), app, "", proj)
	require.NoError(t, err)
	assert.Equal(t, "sha123", rev)
	assert.NotNil(t, pathDetails)
}

func TestHydrator_getManifests_UnsignedCommit_IsRejected(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	h := &Hydrator{dependencies: d}

	app := newTestApp("test-app")
	proj := newTestProject()
	proj.Spec.SourceIntegrity = &v1alpha1.SourceIntegrity{
		Git: &v1alpha1.SourceIntegrityGit{
			Policies: []*v1alpha1.SourceIntegrityGitPolicy{{
				Repos: []v1alpha1.SourceIntegrityGitPolicyRepo{{URL: "https://example.com/repo"}},
				GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{
					Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeStrict,
					Keys: []string{"4AEE18F83AFDEB23"},
				},
			}},
		},
	}

	d.EXPECT().GetRepoObjs(mock.Anything, app, app.Spec.SourceHydrator.GetDrySource(), "sha123", proj).
		Return([]*unstructured.Unstructured{}, &repoclient.ManifestResponse{
			Revision:              "sha123",
			SourceIntegrityResult: nil,
		}, nil)

	_, _, err := h.getManifests(t.Context(), app, "sha123", proj)
	require.Error(t, err, "hydrator must reject unsigned commit when SourceIntegrity requires GPG verification")
	assert.Contains(t, err.Error(), "source integrity verification required but not performed")
}

func TestHydrator_getManifests_VerificationFailed_IsRejected(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	h := &Hydrator{dependencies: d}

	app := newTestApp("test-app")
	proj := newTestProject()
	proj.Spec.SourceIntegrity = &v1alpha1.SourceIntegrity{
		Git: &v1alpha1.SourceIntegrityGit{
			Policies: []*v1alpha1.SourceIntegrityGitPolicy{{
				Repos: []v1alpha1.SourceIntegrityGitPolicyRepo{{URL: "https://example.com/repo"}},
				GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{
					Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeStrict,
					Keys: []string{"4AEE18F83AFDEB23"},
				},
			}},
		},
	}

	d.EXPECT().GetRepoObjs(mock.Anything, app, app.Spec.SourceHydrator.GetDrySource(), "sha123", proj).
		Return([]*unstructured.Unstructured{}, &repoclient.ManifestResponse{
			Revision: "sha123",
			SourceIntegrityResult: &v1alpha1.SourceIntegrityCheckResult{
				Checks: []v1alpha1.SourceIntegrityCheckResultItem{{
					Name:     "gpg",
					Problems: []string{"signature not trusted"},
				}},
			},
		}, nil)

	_, _, err := h.getManifests(t.Context(), app, "sha123", proj)
	require.Error(t, err, "hydrator must reject commits with failed integrity checks")
	assert.Contains(t, err.Error(), "signature not trusted")
}

func TestHydrator_getManifests_VerificationPassed_IsAllowed(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	h := &Hydrator{dependencies: d}

	app := newTestApp("test-app")
	proj := newTestProject()
	proj.Spec.SourceIntegrity = &v1alpha1.SourceIntegrity{
		Git: &v1alpha1.SourceIntegrityGit{
			Policies: []*v1alpha1.SourceIntegrityGitPolicy{{
				Repos: []v1alpha1.SourceIntegrityGitPolicyRepo{{URL: "https://example.com/repo"}},
				GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{
					Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeStrict,
					Keys: []string{"4AEE18F83AFDEB23"},
				},
			}},
		},
	}

	d.EXPECT().GetRepoObjs(mock.Anything, app, app.Spec.SourceHydrator.GetDrySource(), "sha123", proj).
		Return([]*unstructured.Unstructured{}, &repoclient.ManifestResponse{
			Revision: "sha123",
			SourceIntegrityResult: &v1alpha1.SourceIntegrityCheckResult{
				Checks: []v1alpha1.SourceIntegrityCheckResultItem{{
					Name:     "gpg",
					Problems: nil,
				}},
			},
		}, nil)

	revision, _, err := h.getManifests(t.Context(), app, "sha123", proj)
	require.NoError(t, err, "hydrator must allow commits whose integrity checks pass")
	assert.Equal(t, "sha123", revision)
}

func TestHydrator_getManifests_GetRepoObjsError(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	h := &Hydrator{dependencies: d}
	app := newTestApp("test-app")
	proj := newTestProject()

	d.EXPECT().GetRepoObjs(mock.Anything, app, mock.Anything, "main", proj).Return(nil, nil, errors.New("repo error"))

	rev, pathDetails, err := h.getManifests(t.Context(), app, "main", proj)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "repo error")
	assert.Empty(t, rev)
	assert.Nil(t, pathDetails)
}

func TestHydrator_hydrate_DeDupe_Success(t *testing.T) {
	t.Parallel()

	d := mocks.NewDependencies(t)
	h := &Hydrator{dependencies: d}

	app1 := newTestApp("app1")
	app2 := newTestApp("app2")
	lastSuccessfulOperation := &v1alpha1.SuccessfulHydrateOperation{
		DrySHA:         "sha123",
		HydratedSHA:    "hydrated123",
		SourceHydrator: *app1.Spec.SourceHydrator,
	}
	app1.Status.SourceHydrator = v1alpha1.SourceHydratorStatus{
		LastSuccessfulOperation: lastSuccessfulOperation,
	}
	app2.Status.SourceHydrator = v1alpha1.SourceHydratorStatus{
		LastSuccessfulOperation: lastSuccessfulOperation,
	}

	apps := []*v1alpha1.Application{app1, app2}
	proj := newTestProject()
	projects := map[string]*v1alpha1.AppProject{app1.Spec.Project: proj}

	// Asserting .Once() confirms that we only make one call to repo-server to get the last hydrated DRY
	// sha, and then we quit early.
	d.On("GetRepoObjs", mock.Anything, app1, app1.Spec.SourceHydrator.GetDrySource(), "main", proj).Return(nil, &repoclient.ManifestResponse{Revision: "sha123"}, nil).Once()
	logCtx := log.NewEntry(log.StandardLogger())

	sha, hydratedSha, errs, err := h.hydrate(t.Context(), logCtx, apps, projects)

	require.NoError(t, err)
	assert.Equal(t, "sha123", sha)
	assert.Equal(t, "hydrated123", hydratedSha)
	assert.Empty(t, errs)
}

// TestHydrator_hydrate_DeDupe_ConfigChanged ensures that a change in the source hydrator
// configuration triggers a re-hydration even if the dry SHA remains the same.
func TestHydrator_hydrate_DeDupe_ConfigChanged(t *testing.T) {
	t.Parallel()

	d := mocks.NewDependencies(t)
	r := mocks.NewRepoGetter(t)
	rc := reposervermocks.NewRepoServerServiceClient(t)
	cc := commitservermocks.NewCommitServiceClient(t)

	app := newTestApp("app1")
	lastConfig := *app.Spec.SourceHydrator
	lastConfig.DrySource.Helm = &v1alpha1.ApplicationSourceHelm{ReleaseName: "old-release"}
	app.Status.SourceHydrator = v1alpha1.SourceHydratorStatus{
		LastSuccessfulOperation: &v1alpha1.SuccessfulHydrateOperation{
			DrySHA:         "abc123", // matches the revision expectSuccessfulHydratePipeline's GetRepoObjs stub returns
			HydratedSHA:    "stale-hydrated-sha",
			SourceHydrator: lastConfig,
		},
	}

	apps := []*v1alpha1.Application{app}
	proj := newTestProject()
	projects := map[string]*v1alpha1.AppProject{app.Spec.Project: proj}

	h := &Hydrator{dependencies: d, repoGetter: r, commitClientset: &commitservermocks.Clientset{CommitServiceClient: cc}, repoClientset: &reposervermocks.Clientset{RepoServerServiceClient: rc}}

	d.EXPECT().GetRepoObjs(mock.Anything, app, app.Spec.SourceHydrator.GetDrySource(), "main", proj).
		Return(nil, &repoclient.ManifestResponse{Revision: "abc123"}, nil).Once()
	r.EXPECT().GetRepository(mock.Anything, "https://example.com/repo", "test-project").Return(nil, nil).Once()
	rc.EXPECT().GetRevisionMetadata(mock.Anything, mock.Anything).Return(nil, nil).Once()
	d.EXPECT().GetWriteCredentials(mock.Anything, "https://example.com/repo", "test-project").Return(nil, nil).Once()
	d.EXPECT().GetHydratorCommitMessageTemplate().Return("commit message", nil).Once()
	d.EXPECT().GetHydratorReadmeMessageTemplate().Return("readme message", nil).Once()
	d.EXPECT().GetCommitAuthorName().Return("", nil).Once()
	d.EXPECT().GetCommitAuthorEmail().Return("", nil).Once()
	cc.EXPECT().CommitHydratedManifests(mock.Anything, mock.Anything).
		Return(&commitclient.CommitHydratedManifestsResponse{HydratedSha: "def456"}, nil).Once()

	logCtx := log.NewEntry(log.StandardLogger())
	sha, hydratedSha, errs, err := h.hydrate(t.Context(), logCtx, apps, projects)

	require.NoError(t, err)
	assert.Equal(t, "abc123", sha)
	assert.Equal(t, "def456", hydratedSha, "must re-hydrate instead of reusing the stale hydratedSHA when the hydrator config changed")
	assert.Empty(t, errs)
}

// TestHydrator_hydrate_DeDupe_NewAppAddedToGroup ensures that when a new app is added to an existing hydration group,
// the entire group is re-hydrated, even if the existing apps have unchanged dry SHA and hydrator config.
func TestHydrator_hydrate_DeDupe_NewAppAddedToGroup(t *testing.T) {
	t.Parallel()

	d := mocks.NewDependencies(t)
	r := mocks.NewRepoGetter(t)
	rc := reposervermocks.NewRepoServerServiceClient(t)
	cc := commitservermocks.NewCommitServiceClient(t)

	app1 := newTestApp("app1")
	app1.Spec.SourceHydrator.SyncSource.Path = "app1"
	app1.Status.SourceHydrator = v1alpha1.SourceHydratorStatus{
		LastSuccessfulOperation: &v1alpha1.SuccessfulHydrateOperation{
			DrySHA:         "abc123",
			HydratedSHA:    "stale-hydrated-sha",
			SourceHydrator: *app1.Spec.SourceHydrator,
		},
	}
	// app2 is brand new: no prior hydration status at all.
	app2 := newTestApp("app2")
	app2.Spec.SourceHydrator.SyncSource.Path = "app2"

	apps := []*v1alpha1.Application{app1, app2}
	proj := newTestProject()
	projects := map[string]*v1alpha1.AppProject{app1.Spec.Project: proj}

	h := &Hydrator{dependencies: d, repoGetter: r, commitClientset: &commitservermocks.Clientset{CommitServiceClient: cc}, repoClientset: &reposervermocks.Clientset{RepoServerServiceClient: rc}}

	// apps[0] resolves the dry SHA using its own target revision ("main"); apps[1:] are then re-fetched
	// pinned to that already-resolved SHA so every app in the batch hydrates from the same revision.
	d.EXPECT().GetRepoObjs(mock.Anything, mock.Anything, mock.Anything, "main", proj).
		Return(nil, &repoclient.ManifestResponse{Revision: "abc123"}, nil).Once()
	d.EXPECT().GetRepoObjs(mock.Anything, mock.Anything, mock.Anything, "abc123", proj).
		Return(nil, &repoclient.ManifestResponse{Revision: "abc123"}, nil).Once()
	r.EXPECT().GetRepository(mock.Anything, "https://example.com/repo", "test-project").Return(nil, nil).Once()
	rc.EXPECT().GetRevisionMetadata(mock.Anything, mock.Anything).Return(nil, nil).Once()
	d.EXPECT().GetWriteCredentials(mock.Anything, "https://example.com/repo", "test-project").Return(nil, nil).Once()
	d.EXPECT().GetHydratorCommitMessageTemplate().Return("commit message", nil).Once()
	d.EXPECT().GetHydratorReadmeMessageTemplate().Return("readme message", nil).Once()
	d.EXPECT().GetCommitAuthorName().Return("", nil).Once()
	d.EXPECT().GetCommitAuthorEmail().Return("", nil).Once()

	var committedPaths []string
	cc.EXPECT().CommitHydratedManifests(mock.Anything, mock.Anything).
		Run(func(_ context.Context, in *commitclient.CommitHydratedManifestsRequest, _ ...grpc.CallOption) {
			for _, p := range in.Paths {
				committedPaths = append(committedPaths, p.Path)
			}
		}).
		Return(&commitclient.CommitHydratedManifestsResponse{HydratedSha: "def456"}, nil).Once()

	logCtx := log.NewEntry(log.StandardLogger())
	sha, hydratedSha, errs, err := h.hydrate(t.Context(), logCtx, apps, projects)

	require.NoError(t, err)
	assert.Equal(t, "abc123", sha)
	assert.Equal(t, "def456", hydratedSha, "must re-hydrate the whole group instead of reusing app1's stale hydratedSHA")
	assert.Empty(t, errs)
	assert.ElementsMatch(t, []string{"app1", "app2"}, committedPaths, "the new app's path must be included in the same commit")
}

func Test_newRevisionHasChanges(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                string
		app                 *v1alpha1.Application
		setupMocks          func(*mocks.Dependencies, *v1alpha1.Application)
		expectedResult      bool
		expectedResolvedRev string
		expectedError       bool
	}{
		{
			name: "empty last compared dry revision",
			app: func() *v1alpha1.Application {
				app := newTestApp("test-app")
				app.Status.SourceHydrator.LastComparedDryRevision = ""
				return app
			}(),
			expectedResult:      true,
			expectedResolvedRev: "",
			expectedError:       false,
		},
		{
			name: "get project error",
			app: func() *v1alpha1.Application {
				app := newTestApp("test-app")
				app.Status.SourceHydrator.LastComparedDryRevision = "old-sha"
				return app
			}(),
			setupMocks: func(d *mocks.Dependencies, app *v1alpha1.Application) {
				d.EXPECT().GetProcessableAppProj(app).Return(nil, errors.New("project error"))
			},
			expectedResult:      false,
			expectedResolvedRev: "",
			expectedError:       true,
		},
		{
			name: "evaluate error",
			app: func() *v1alpha1.Application {
				app := newTestApp("test-app")
				app.Status.SourceHydrator.LastComparedDryRevision = "old-sha"
				return app
			}(),
			setupMocks: func(d *mocks.Dependencies, app *v1alpha1.Application) {
				proj := newTestProject()
				d.EXPECT().GetProcessableAppProj(app).Return(proj, nil)
				drySource := app.Spec.SourceHydrator.GetDrySource()
				d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, app, drySource, drySource.TargetRevision, proj, mock.Anything).Return(false, "", errors.New("evaluate error"))
			},
			expectedResult:      false,
			expectedResolvedRev: "",
			expectedError:       true,
		},
		{
			name: "has changes",
			app: func() *v1alpha1.Application {
				app := newTestApp("test-app")
				app.Status.SourceHydrator.LastComparedDryRevision = "old-sha"
				return app
			}(),
			setupMocks: func(d *mocks.Dependencies, app *v1alpha1.Application) {
				proj := newTestProject()
				d.EXPECT().GetProcessableAppProj(app).Return(proj, nil)
				drySource := app.Spec.SourceHydrator.GetDrySource()
				d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, app, drySource, drySource.TargetRevision, proj, mock.Anything).Return(true, "new-sha", nil)
			},
			expectedResult:      true,
			expectedResolvedRev: "new-sha",
			expectedError:       false,
		},
		{
			name: "no changes",
			app: func() *v1alpha1.Application {
				app := newTestApp("test-app")
				app.Status.SourceHydrator.LastComparedDryRevision = "same-sha"
				return app
			}(),
			setupMocks: func(d *mocks.Dependencies, app *v1alpha1.Application) {
				proj := newTestProject()
				d.EXPECT().GetProcessableAppProj(app).Return(proj, nil)
				drySource := app.Spec.SourceHydrator.GetDrySource()
				d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, app, drySource, drySource.TargetRevision, proj, mock.Anything).Return(false, "same-sha", nil)
			},
			expectedResult:      false,
			expectedResolvedRev: "same-sha",
			expectedError:       false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := mocks.NewDependencies(t)
			if tc.setupMocks != nil {
				tc.setupMocks(d, tc.app)
			}
			h := &Hydrator{dependencies: d}

			hasChanges, resolvedRev, err := h.newRevisionHasChanges(t.Context(), tc.app, false)

			assert.Equal(t, tc.expectedResult, hasChanges)
			assert.Equal(t, tc.expectedResolvedRev, resolvedRev)
			if tc.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// --- Concurrency tests for the manifest hydration queue (https://github.com/argoproj/argo-cd/issues/27926) ---
//
// ProcessHydrationQueueItem owns the per-app status updates for the entire app group sharing a hydration
// key. The hydration workqueue dedups on the key, so no two workers ever process the same group at once.
// The tests below pin down that contract: every app in the group must be marked Hydrating before any work
// runs, then marked Hydrated (or Failed) as a single batch by the same worker.

// expectSuccessfulHydratePipeline wires up the happy-path mocks for hydrate() so the tests can focus on
// how ProcessHydrationQueueItem stamps Hydrating/Hydrated status on each app. getRepoObjsCalls is the
// number of apps whose manifests are generated (one GetRepoObjs call per app).
func expectSuccessfulHydratePipeline(d *mocks.Dependencies, r *mocks.RepoGetter, rc *reposervermocks.RepoServerServiceClient, cc *commitservermocks.CommitServiceClient, getRepoObjsCalls int) {
	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(newTestProject(), nil)
	d.EXPECT().GetRepoObjs(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(nil, &repoclient.ManifestResponse{Revision: "abc123"}, nil).Times(getRepoObjsCalls)
	r.EXPECT().GetRepository(mock.Anything, "https://example.com/repo", "test-project").Return(nil, nil).Once()
	rc.EXPECT().GetRevisionMetadata(mock.Anything, mock.Anything).Return(nil, nil).Once()
	d.EXPECT().GetWriteCredentials(mock.Anything, "https://example.com/repo", "test-project").Return(nil, nil).Once()
	d.EXPECT().GetHydratorCommitMessageTemplate().Return("commit message", nil).Once()
	d.EXPECT().GetHydratorReadmeMessageTemplate().Return("readme message", nil).Once()
	d.EXPECT().GetCommitAuthorName().Return("", nil).Once()
	d.EXPECT().GetCommitAuthorEmail().Return("", nil).Once()
	// The commit must run on a live (non-canceled) context. Regression guard for the bug where the
	// errgroup-derived context (canceled once eg.Wait() returns) clobbered the operation context used
	// for the commit step, making every hydration fail with "context canceled".
	cc.EXPECT().CommitHydratedManifests(mock.MatchedBy(func(ctx context.Context) bool { return ctx.Err() == nil }), mock.Anything).
		Return(&commitclient.CommitHydratedManifestsResponse{HydratedSha: "def456"}, nil).Once()
}

// TestProcessHydrationQueueItem_MarksAllAppsHydratingThenHydrated verifies the core contract of the new
// design (https://github.com/argoproj/argo-cd/issues/27926): when ProcessHydrationQueueItem picks up a key
// it marks every app in the group Hydrating up front, runs the single commit, then marks every app
// Hydrated. Apps without a prior CurrentOperation - the case that used to be the parallel-worker race
// window - get the same treatment as apps already Hydrating.
func TestProcessHydrationQueueItem_MarksAllAppsHydratingThenHydrated(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	r := mocks.NewRepoGetter(t)
	rc := reposervermocks.NewRepoServerServiceClient(t)
	cc := commitservermocks.NewCommitServiceClient(t)

	// One app already Hydrating from a prior pass; one app brand-new with nil CurrentOperation.
	hydrating := setTestAppPhase(newTestApp("hydrating-app"), v1alpha1.HydrateOperationPhaseHydrating)
	hydrating.Spec.SourceHydrator.SyncSource.Path = "hydrating"
	fresh := newTestApp("fresh-app")
	fresh.Spec.SourceHydrator.SyncSource.Path = "fresh"
	require.Nil(t, fresh.Status.SourceHydrator.CurrentOperation, "precondition: fresh app starts with nil CurrentOperation")

	hydrationKey := getHydrationQueueKey(hydrating)
	require.Equal(t, hydrationKey, getHydrationQueueKey(fresh), "both apps must share the hydration key")

	d.EXPECT().GetProcessableApps().Return(&v1alpha1.ApplicationList{Items: []v1alpha1.Application{*hydrating, *fresh}}, nil)
	expectSuccessfulHydratePipeline(d, r, rc, cc, 2)

	// Capture every persisted status update in order so we can verify the markAppsHydrating → Hydrated
	// sequence per app. We encode (name, phase) as "name:phase" so the linter can see the values are
	// actually consumed by the equality assertions below.
	var events []string
	d.EXPECT().PersistHydrationStatus(mock.Anything, mock.Anything).Run(func(orig *v1alpha1.Application, s *v1alpha1.SourceHydratorStatus) {
		phase := v1alpha1.HydrateOperationPhase("nil")
		if s.CurrentOperation != nil {
			phase = s.CurrentOperation.Phase
		}
		events = append(events, fmt.Sprintf("%s:%s", orig.Name, phase))
	}).Return()
	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return().Twice()
	d.EXPECT().RequestAppRefresh(mock.Anything, mock.Anything).Return(nil).Times(2)

	h := &Hydrator{dependencies: d, repoGetter: r, commitClientset: &commitservermocks.Clientset{CommitServiceClient: cc}, repoClientset: &reposervermocks.Clientset{RepoServerServiceClient: rc}}

	require.NotPanics(t, func() {
		h.ProcessHydrationQueueItem(hydrationKey)
	})

	// The hydrating-app was already Hydrating, so markAppsHydrating must skip it (no first event); only
	// the final Hydrated stamp lands. The fresh-app gets two persists: Hydrating up front, then Hydrated.
	require.Len(t, events, 3, "expected fresh-app to be persisted Hydrating then Hydrated, plus hydrating-app's Hydrated stamp")
	assert.Equal(t, "fresh-app:Hydrating", events[0])
	assert.ElementsMatch(t,
		[]string{"hydrating-app:Hydrated", "fresh-app:Hydrated"},
		events[1:],
	)
}

// TestProcessHydrationQueueItem_MarksHydratingBeforeValidation locks the ordering: markAppsHydrating runs
// before validation, so even when validation fails for every app the persisted Hydrating stamp is still
// observable (followed immediately by the Failed stamp). This is the contract that lets us stop guarding
// CurrentOperation deref in the failure paths.
func TestProcessHydrationQueueItem_MarksHydratingBeforeValidation(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)

	app := newTestApp("fresh-app")
	require.Nil(t, app.Status.SourceHydrator.CurrentOperation)
	hydrationKey := getHydrationQueueKey(app)

	d.EXPECT().GetProcessableApps().Return(&v1alpha1.ApplicationList{Items: []v1alpha1.Application{*app}}, nil)
	// Validation fails for every app in the group, so hydrate() is never called - but markAppsHydrating
	// has already persisted the Hydrating stamp before validateApplications runs.
	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(nil, errors.New("project-not-found")).Once()

	var phases []v1alpha1.HydrateOperationPhase
	d.EXPECT().PersistHydrationStatus(mock.Anything, mock.Anything).Run(func(_ *v1alpha1.Application, s *v1alpha1.SourceHydratorStatus) {
		require.NotNil(t, s.CurrentOperation, "every persist after markAppsHydrating must have a populated CurrentOperation")
		phases = append(phases, s.CurrentOperation.Phase)
	}).Return().Times(2)
	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return().Once()

	h := &Hydrator{dependencies: d}
	require.NotPanics(t, func() {
		h.ProcessHydrationQueueItem(hydrationKey)
	})

	require.Equal(t,
		[]v1alpha1.HydrateOperationPhase{v1alpha1.HydrateOperationPhaseHydrating, v1alpha1.HydrateOperationPhaseFailed},
		phases,
		"expected the Hydrating stamp to land before the Failed stamp",
	)
}

// TestProcessHydrationQueueItem_CommitsCompletePathSet keeps the regression guard for partial hydration:
// the single dry-SHA commit must contain every app's path. The commit server records a git note per dry
// SHA and short-circuits later commits for the same dry SHA before writing manifests
// (commitserver/commit/commit.go, IsHydrated), so a partial first commit would silently lose paths.
func TestProcessHydrationQueueItem_CommitsCompletePathSet(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	r := mocks.NewRepoGetter(t)
	rc := reposervermocks.NewRepoServerServiceClient(t)
	cc := commitservermocks.NewCommitServiceClient(t)

	ready := setTestAppPhase(newTestApp("ready-app"), v1alpha1.HydrateOperationPhaseHydrating)
	ready.Spec.SourceHydrator.SyncSource.Path = "ready"
	fresh := newTestApp("fresh-app")
	fresh.Spec.SourceHydrator.SyncSource.Path = "fresh"

	hydrationKey := getHydrationQueueKey(ready)
	require.Equal(t, hydrationKey, getHydrationQueueKey(fresh), "both apps must share the hydration key")

	d.EXPECT().GetProcessableApps().Return(&v1alpha1.ApplicationList{Items: []v1alpha1.Application{*ready, *fresh}}, nil)
	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(newTestProject(), nil)
	d.EXPECT().GetRepoObjs(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(nil, &repoclient.ManifestResponse{Revision: "abc123"}, nil).Times(2)
	r.EXPECT().GetRepository(mock.Anything, "https://example.com/repo", "test-project").Return(nil, nil).Once()
	rc.EXPECT().GetRevisionMetadata(mock.Anything, mock.Anything).Return(nil, nil).Once()
	d.EXPECT().GetWriteCredentials(mock.Anything, "https://example.com/repo", "test-project").Return(nil, nil).Once()
	d.EXPECT().GetHydratorCommitMessageTemplate().Return("commit message", nil).Once()
	d.EXPECT().GetHydratorReadmeMessageTemplate().Return("readme message", nil).Once()
	d.EXPECT().GetCommitAuthorName().Return("", nil).Once()
	d.EXPECT().GetCommitAuthorEmail().Return("", nil).Once()

	var committedPaths []string
	cc.EXPECT().CommitHydratedManifests(mock.Anything, mock.Anything).
		Run(func(_ context.Context, in *commitclient.CommitHydratedManifestsRequest, _ ...grpc.CallOption) {
			for _, p := range in.Paths {
				committedPaths = append(committedPaths, p.Path)
			}
		}).Return(&commitclient.CommitHydratedManifestsResponse{HydratedSha: "def456"}, nil).Once()

	// fresh-app: Hydrating then Hydrated (2). ready-app: only the final Hydrated stamp (1).
	d.EXPECT().PersistHydrationStatus(mock.Anything, mock.Anything).Return().Times(3)
	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return().Times(2)
	d.EXPECT().RequestAppRefresh(mock.Anything, mock.Anything).Return(nil).Times(2)

	h := &Hydrator{dependencies: d, repoGetter: r, commitClientset: &commitservermocks.Clientset{CommitServiceClient: cc}, repoClientset: &reposervermocks.Clientset{RepoServerServiceClient: rc}}

	h.ProcessHydrationQueueItem(hydrationKey)

	assert.ElementsMatch(t, []string{"ready", "fresh"}, committedPaths)
}

// TestProcessHydrationQueueItem_LargeGroupAllAppsPersisted exercises the new design at scale: many apps
// sharing a single key, an arbitrary mix of pre-existing phases (Hydrating, Hydrated, nil). Every app
// must end up persisted as Hydrated and every app must request a refresh. See #27926.
func TestProcessHydrationQueueItem_LargeGroupAllAppsPersisted(t *testing.T) {
	t.Parallel()

	const totalApps = 20

	d := mocks.NewDependencies(t)
	r := mocks.NewRepoGetter(t)
	rc := reposervermocks.NewRepoServerServiceClient(t)
	cc := commitservermocks.NewCommitServiceClient(t)

	items := make([]v1alpha1.Application, 0, totalApps)
	for i := range totalApps {
		app := newTestApp(fmt.Sprintf("app-%d", i))
		// Distinct destination paths so validateApplications does not flag duplicates.
		app.Spec.SourceHydrator.SyncSource.Path = fmt.Sprintf("app-%d", i)
		switch i % 3 {
		case 0:
			// Leave CurrentOperation nil - first-time hydration.
		case 1:
			app = setTestAppPhase(app, v1alpha1.HydrateOperationPhaseHydrating)
		case 2:
			app = setTestAppPhase(app, v1alpha1.HydrateOperationPhaseHydrated)
		}
		items = append(items, *app)
	}

	hydrationKey := getHydrationQueueKey(&items[0])
	d.EXPECT().GetProcessableApps().Return(&v1alpha1.ApplicationList{Items: items}, nil)
	expectSuccessfulHydratePipeline(d, r, rc, cc, totalApps)

	hydrated := map[string]bool{}
	d.EXPECT().PersistHydrationStatus(mock.Anything, mock.Anything).Run(func(orig *v1alpha1.Application, s *v1alpha1.SourceHydratorStatus) {
		if s.CurrentOperation != nil && s.CurrentOperation.Phase == v1alpha1.HydrateOperationPhaseHydrated {
			hydrated[orig.Name] = true
		}
	}).Return()
	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return().Times(totalApps)
	d.EXPECT().RequestAppRefresh(mock.Anything, mock.Anything).Return(nil).Times(totalApps)

	h := &Hydrator{dependencies: d, repoGetter: r, commitClientset: &commitservermocks.Clientset{CommitServiceClient: cc}, repoClientset: &reposervermocks.Clientset{RepoServerServiceClient: rc}}

	require.NotPanics(t, func() {
		h.ProcessHydrationQueueItem(hydrationKey)
	})

	require.Len(t, hydrated, totalApps, "every app in the group must end up persisted as Hydrated")
}

// --- Phase 1 controller-integration tests for issue #28556 ---
//
// When appNeedsHydration() returns !needsHydration but the resolvedDryRevision has moved past
// LastSuccessfulOperation.DrySHA, ProcessAppHydrateQueueItem must call AdvanceHydratorNote on the
// commit-server so the existing hydrated commit is associated with the new dry SHA without performing
// a full hydration.

// TestProcessAppHydrateQueueItem_AdvancesNote_WhenDrySHAMovedButNoManifestChange verifies the primary
// "note advanced" scenario: manifest-generate-paths reports no changes, but the dry SHA is newer than
// what was last successfully hydrated.  The controller must call AdvanceHydratorNote and persist the
// updated status without calling AddHydrationQueueItem or RequestAppRefresh.
func TestProcessAppHydrateQueueItem_AdvancesNote_WhenDrySHAMovedButNoManifestChange(t *testing.T) {
	t.Parallel()

	d := mocks.NewDependencies(t)
	cc := commitservermocks.NewCommitServiceClient(t)
	proj := newTestProject()
	app := newTestApp("test-app")

	// App has a prior successful hydration at "old-dry-sha" → "old-hydrated-sha".
	app.Status.SourceHydrator.LastSuccessfulOperation = &v1alpha1.SuccessfulHydrateOperation{
		DrySHA:         "old-dry-sha",
		HydratedSHA:    "old-hydrated-sha",
		SourceHydrator: *app.Spec.SourceHydrator,
	}
	app.Status.SourceHydrator.CurrentOperation = &v1alpha1.HydrateOperation{
		Phase:          v1alpha1.HydrateOperationPhaseHydrated,
		DrySHA:         "old-dry-sha",
		HydratedSHA:    "old-hydrated-sha",
		SourceHydrator: *app.Spec.SourceHydrator,
	}
	// LastComparedDryRevision already updated in a previous ProcessAppHydrateQueueItem pass.
	app.Status.SourceHydrator.LastComparedDryRevision = "new-dry-sha"

	// EvaluateAppRevisionsChanges says: no changes, resolved revision = "new-dry-sha".
	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(proj, nil).Times(2)
	drySource := app.Spec.SourceHydrator.GetDrySource()
	d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, app, drySource, drySource.TargetRevision, proj, mock.Anything).
		Return(false, "new-dry-sha", nil).Once()
	expectNoteAdvanceGuard(d, app, proj, "new-dry-sha", false)

	// The controller must fetch write credentials for the destination repo.
	destRepo := &v1alpha1.Repository{Repo: app.Spec.GetHydrateToSource().RepoURL}
	d.EXPECT().GetWriteCredentials(mock.Anything, app.Spec.GetHydrateToSource().RepoURL, app.Spec.Project).
		Return(destRepo, nil).Once()

	// The commit-server note advance returns the existing hydrated SHA with NoteAdvanced=true.
	cc.EXPECT().AdvanceHydratorNote(mock.Anything, mock.MatchedBy(func(req *commitclient.AdvanceHydratorNoteRequest) bool {
		return req.DrySha == "new-dry-sha" &&
			req.ExpectedHydratedSha == "old-hydrated-sha" &&
			req.SyncBranch == app.Spec.SourceHydrator.SyncSource.TargetBranch &&
			req.TargetBranch == app.Spec.GetHydrateToSource().TargetRevision
	})).Return(&commitclient.AdvanceHydratorNoteResponse{
		HydratedSha:  "old-hydrated-sha",
		NoteAdvanced: true,
	}, nil).Once()

	// PersistHydrationStatus is called twice:
	//   1. The baseline persist in ProcessAppHydrateQueueItem (consuming any annotation).
	//   2. The status update inside advanceHydratorNote.
	var persistCount int
	var finalStatus *v1alpha1.SourceHydratorStatus
	d.EXPECT().PersistHydrationStatus(mock.Anything, mock.Anything).
		Run(func(_ *v1alpha1.Application, st *v1alpha1.SourceHydratorStatus) {
			persistCount++
			finalStatus = st
		}).Return()
	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return().Once()

	h := &Hydrator{
		dependencies:         d,
		statusRefreshTimeout: time.Minute,
		commitClientset:      &commitservermocks.Clientset{CommitServiceClient: cc},
	}
	h.ProcessAppHydrateQueueItem(app)

	// Must NOT enqueue a full hydration or request an app refresh.
	d.AssertNotCalled(t, "AddHydrationQueueItem", mock.Anything)
	d.AssertNotCalled(t, "RequestAppRefresh", mock.Anything, mock.Anything)

	require.GreaterOrEqual(t, persistCount, 1, "expected PersistHydrationStatus to be called")
	require.NotNil(t, finalStatus)

	// CurrentOperation must reflect the advanced note.
	require.NotNil(t, finalStatus.CurrentOperation)
	assert.Equal(t, v1alpha1.HydrateOperationPhaseHydrated, finalStatus.CurrentOperation.Phase)
	assert.Equal(t, "new-dry-sha", finalStatus.CurrentOperation.DrySHA)
	assert.Equal(t, "old-hydrated-sha", finalStatus.CurrentOperation.HydratedSHA)
	assert.NotNil(t, finalStatus.CurrentOperation.FinishedAt)

	// LastSuccessfulOperation must be updated.
	require.NotNil(t, finalStatus.LastSuccessfulOperation)
	assert.Equal(t, "new-dry-sha", finalStatus.LastSuccessfulOperation.DrySHA)
	assert.Equal(t, "old-hydrated-sha", finalStatus.LastSuccessfulOperation.HydratedSHA)

	// LastComparedDryRevision must match the new revision.
	assert.Equal(t, "new-dry-sha", finalStatus.LastComparedDryRevision)
}

// TestProcessAppHydrateQueueItem_SkipsNoteAdvance_WhenSHAMatches verifies that AdvanceHydratorNote is
// NOT called when the resolved dry revision already matches LastSuccessfulOperation.DrySHA (i.e. the
// note is already up-to-date).
func TestProcessAppHydrateQueueItem_SkipsNoteAdvance_WhenSHAMatches(t *testing.T) {
	t.Parallel()

	d := mocks.NewDependencies(t)
	proj := newTestProject()
	app := newTestApp("test-app")

	// Same SHA everywhere – nothing has changed.
	app.Status.SourceHydrator.LastSuccessfulOperation = &v1alpha1.SuccessfulHydrateOperation{
		DrySHA:         "same-sha",
		HydratedSHA:    "hydrated-sha",
		SourceHydrator: *app.Spec.SourceHydrator,
	}
	app.Status.SourceHydrator.CurrentOperation = &v1alpha1.HydrateOperation{
		Phase:          v1alpha1.HydrateOperationPhaseHydrated,
		DrySHA:         "same-sha",
		SourceHydrator: *app.Spec.SourceHydrator,
	}
	app.Status.SourceHydrator.LastComparedDryRevision = "same-sha"

	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(proj, nil).Once()
	drySource := app.Spec.SourceHydrator.GetDrySource()
	d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, app, drySource, drySource.TargetRevision, proj, mock.Anything).
		Return(false, "same-sha", nil).Once()

	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return().Once()

	h := &Hydrator{
		dependencies:         d,
		statusRefreshTimeout: time.Minute,
		// commitClientset intentionally nil – it must not be used.
	}
	h.ProcessAppHydrateQueueItem(app)

	d.AssertNotCalled(t, "AddHydrationQueueItem", mock.Anything)
	d.AssertNotCalled(t, "GetWriteCredentials", mock.Anything, mock.Anything, mock.Anything)
	d.AssertNotCalled(t, "RequestAppRefresh", mock.Anything, mock.Anything)
	d.AssertNotCalled(t, "PersistHydrationStatus", mock.Anything, mock.Anything)
	d.AssertCalled(t, "RemoveHydrationAnnotations", mock.Anything)
}

// TestProcessAppHydrateQueueItem_NoteAdvance_NoCommitCreated verifies that the note-advance path does
// not call CommitHydratedManifests, does not call AddHydrationQueueItem, and does not call
// RequestAppRefresh – confirming that no new hydrated commit is created.
func TestProcessAppHydrateQueueItem_NoteAdvance_NoCommitCreated(t *testing.T) {
	t.Parallel()

	d := mocks.NewDependencies(t)
	cc := commitservermocks.NewCommitServiceClient(t)
	proj := newTestProject()
	app := newTestApp("test-app")

	app.Status.SourceHydrator.LastSuccessfulOperation = &v1alpha1.SuccessfulHydrateOperation{
		DrySHA:         "old-sha",
		HydratedSHA:    "hydrated-sha",
		SourceHydrator: *app.Spec.SourceHydrator,
	}
	app.Status.SourceHydrator.CurrentOperation = &v1alpha1.HydrateOperation{
		Phase:          v1alpha1.HydrateOperationPhaseHydrated,
		DrySHA:         "old-sha",
		SourceHydrator: *app.Spec.SourceHydrator,
	}
	app.Status.SourceHydrator.LastComparedDryRevision = "new-sha"

	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(proj, nil).Times(2)
	drySource := app.Spec.SourceHydrator.GetDrySource()
	d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, app, drySource, drySource.TargetRevision, proj, mock.Anything).
		Return(false, "new-sha", nil).Once()
	expectNoteAdvanceGuard(d, app, proj, "new-sha", false)

	destRepo := &v1alpha1.Repository{Repo: app.Spec.GetHydrateToSource().RepoURL}
	d.EXPECT().GetWriteCredentials(mock.Anything, app.Spec.GetHydrateToSource().RepoURL, app.Spec.Project).
		Return(destRepo, nil).Once()

	cc.EXPECT().AdvanceHydratorNote(mock.Anything, mock.Anything).
		Return(&commitclient.AdvanceHydratorNoteResponse{
			HydratedSha:  "hydrated-sha",
			NoteAdvanced: true,
		}, nil).Once()

	d.EXPECT().PersistHydrationStatus(mock.Anything, mock.Anything).Return()
	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return().Once()

	h := &Hydrator{
		dependencies:         d,
		statusRefreshTimeout: time.Minute,
		commitClientset:      &commitservermocks.Clientset{CommitServiceClient: cc},
	}
	h.ProcessAppHydrateQueueItem(app)

	// Must never call CommitHydratedManifests (that creates a new commit).
	cc.AssertNotCalled(t, "CommitHydratedManifests", mock.Anything, mock.Anything)
	// Must never enqueue full hydration.
	d.AssertNotCalled(t, "AddHydrationQueueItem", mock.Anything)
	// Must never trigger a refresh (no new commit).
	d.AssertNotCalled(t, "RequestAppRefresh", mock.Anything, mock.Anything)
}

// TestProcessAppHydrateQueueItem_NoteAdvance_StatusUpdatedCorrectly is a detailed field-level check that
// CurrentOperation, LastSuccessfulOperation and LastComparedDryRevision are all set correctly after a
// successful AdvanceHydratorNote call.
func TestProcessAppHydrateQueueItem_NoteAdvance_StatusUpdatedCorrectly(t *testing.T) {
	t.Parallel()

	d := mocks.NewDependencies(t)
	cc := commitservermocks.NewCommitServiceClient(t)
	proj := newTestProject()
	app := newTestApp("test-app")

	oldStartedAt := metav1.NewTime(time.Now().Add(-5 * time.Minute))
	app.Status.SourceHydrator.LastSuccessfulOperation = &v1alpha1.SuccessfulHydrateOperation{
		DrySHA:         "dry-v1",
		HydratedSHA:    "hydrated-v1",
		SourceHydrator: *app.Spec.SourceHydrator,
	}
	app.Status.SourceHydrator.CurrentOperation = &v1alpha1.HydrateOperation{
		StartedAt:      oldStartedAt,
		Phase:          v1alpha1.HydrateOperationPhaseHydrated,
		DrySHA:         "dry-v1",
		HydratedSHA:    "hydrated-v1",
		SourceHydrator: *app.Spec.SourceHydrator,
	}
	app.Status.SourceHydrator.LastComparedDryRevision = "dry-v2"

	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(proj, nil).Times(2)
	drySource := app.Spec.SourceHydrator.GetDrySource()
	d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, app, drySource, drySource.TargetRevision, proj, mock.Anything).
		Return(false, "dry-v2", nil).Once()
	expectNoteAdvanceGuard(d, app, proj, "dry-v2", false)

	destRepo := &v1alpha1.Repository{Repo: app.Spec.GetHydrateToSource().RepoURL}
	d.EXPECT().GetWriteCredentials(mock.Anything, app.Spec.GetHydrateToSource().RepoURL, app.Spec.Project).
		Return(destRepo, nil).Once()

	cc.EXPECT().AdvanceHydratorNote(mock.Anything, mock.MatchedBy(func(req *commitclient.AdvanceHydratorNoteRequest) bool {
		return req.DrySha == "dry-v2"
	})).Return(&commitclient.AdvanceHydratorNoteResponse{
		HydratedSha:  "hydrated-v1", // same hydrated commit – note is just updated
		NoteAdvanced: true,
	}, nil).Once()

	// Capture the final PersistHydrationStatus call (the one from advanceHydratorNote).
	var noteAdvanceStatus *v1alpha1.SourceHydratorStatus
	d.EXPECT().PersistHydrationStatus(mock.Anything, mock.Anything).
		Run(func(_ *v1alpha1.Application, st *v1alpha1.SourceHydratorStatus) {
			noteAdvanceStatus = st
		}).Return()
	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return().Once()

	h := &Hydrator{
		dependencies:         d,
		statusRefreshTimeout: time.Minute,
		commitClientset:      &commitservermocks.Clientset{CommitServiceClient: cc},
	}
	h.ProcessAppHydrateQueueItem(app)

	require.NotNil(t, noteAdvanceStatus, "advanceHydratorNote must call PersistHydrationStatus")

	// CurrentOperation
	require.NotNil(t, noteAdvanceStatus.CurrentOperation)
	assert.Equal(t, v1alpha1.HydrateOperationPhaseHydrated, noteAdvanceStatus.CurrentOperation.Phase)
	assert.Equal(t, "dry-v2", noteAdvanceStatus.CurrentOperation.DrySHA)
	assert.Equal(t, "hydrated-v1", noteAdvanceStatus.CurrentOperation.HydratedSHA)
	assert.Equal(t, oldStartedAt, noteAdvanceStatus.CurrentOperation.StartedAt,
		"StartedAt must be preserved from the previous CurrentOperation")
	assert.NotNil(t, noteAdvanceStatus.CurrentOperation.FinishedAt)
	assert.Empty(t, noteAdvanceStatus.CurrentOperation.Message)

	// LastSuccessfulOperation
	require.NotNil(t, noteAdvanceStatus.LastSuccessfulOperation)
	assert.Equal(t, "dry-v2", noteAdvanceStatus.LastSuccessfulOperation.DrySHA)
	assert.Equal(t, "hydrated-v1", noteAdvanceStatus.LastSuccessfulOperation.HydratedSHA)

	// LastComparedDryRevision
	assert.Equal(t, "dry-v2", noteAdvanceStatus.LastComparedDryRevision)
}

// expectNoteAdvanceGuard mocks the comparison against the last hydrated revision
// and the branch lookup when the manifests are unchanged.
func expectNoteAdvanceGuard(d *mocks.Dependencies, app *v1alpha1.Application, proj *v1alpha1.AppProject, resolved string, hasChanges bool) {
	hydrated := app.Status.SourceHydrator.LastSuccessfulOperation.DrySHA
	d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, mock.MatchedBy(func(a *v1alpha1.Application) bool {
		return a.Status.SourceHydrator.LastComparedDryRevision == hydrated
	}), app.Spec.SourceHydrator.GetDrySource(), resolved, proj, false).Return(hasChanges, resolved, nil).Once()
	if !hasChanges {
		d.EXPECT().GetAppsByHydrationDestination(HydrationDestinationKey(app)).Return([]*v1alpha1.Application{app}, nil).Once()
	}
}

func newNoteAdvanceTestApp(phase v1alpha1.HydrateOperationPhase) *v1alpha1.Application {
	app := newTestApp("test-app")
	app.Status.SourceHydrator.LastSuccessfulOperation = &v1alpha1.SuccessfulHydrateOperation{
		DrySHA:         "hydrated-dry-sha",
		HydratedSHA:    "hydrated-sha",
		SourceHydrator: *app.Spec.SourceHydrator,
	}
	finishedAt := metav1.Now()
	app.Status.SourceHydrator.CurrentOperation = &v1alpha1.HydrateOperation{
		Phase:          phase,
		FinishedAt:     &finishedAt,
		DrySHA:         "hydrated-dry-sha",
		HydratedSHA:    "hydrated-sha",
		SourceHydrator: *app.Spec.SourceHydrator,
	}
	// A previous pass already recorded the new revision, as happens when a hydration is queued.
	app.Status.SourceHydrator.LastComparedDryRevision = "new-dry-sha"
	return app
}

func expectNoChangesSinceLastCompared(d *mocks.Dependencies, app *v1alpha1.Application, proj *v1alpha1.AppProject, times int) {
	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(proj, nil).Times(times)
	drySource := app.Spec.SourceHydrator.GetDrySource()
	d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, app, drySource, drySource.TargetRevision, proj, mock.Anything).
		Return(false, "new-dry-sha", nil).Once()
	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return().Once()
}

// A restart during manifest resolution loses the in-memory key. The evaluator has
// already recorded the new revision, but the operation still describes the old one.
func TestProcessAppHydrateQueueItem_RequeuesPendingHydrationAfterRestart(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	proj := newTestProject()
	app := newNoteAdvanceTestApp(v1alpha1.HydrateOperationPhaseHydrated)
	before := app.DeepCopy()
	drySource := app.Spec.SourceHydrator.GetDrySource()
	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(proj, nil).Twice()
	d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, app, drySource, drySource.TargetRevision, proj, mock.Anything).
		Return(false, "new-dry-sha", nil).Once()
	expectNoteAdvanceGuard(d, app, proj, "new-dry-sha", true)
	d.EXPECT().AddHydrationQueueItem(getHydrationQueueKey(app)).Return().Once()

	h := &Hydrator{dependencies: d, commitClientset: &commitservermocks.Clientset{CommitServiceClient: commitservermocks.NewCommitServiceClient(t)}}
	h.ProcessAppHydrateQueueItem(app)

	assert.Equal(t, before, app)
	d.AssertNotCalled(t, "RemoveHydrationAnnotations", mock.Anything)
}

func TestProcessAppHydrateQueueItem_NoNoteAdvance_WhenLastHydrationFailed(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	proj := newTestProject()
	app := newNoteAdvanceTestApp(v1alpha1.HydrateOperationPhaseFailed)
	expectNoChangesSinceLastCompared(d, app, proj, 1)

	h := &Hydrator{dependencies: d, commitClientset: &commitservermocks.Clientset{CommitServiceClient: commitservermocks.NewCommitServiceClient(t)}}
	h.ProcessAppHydrateQueueItem(app)
}

func TestProcessAppHydrateQueueItem_NoNoteAdvance_WhenHydratedBranchShared(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	proj := newTestProject()
	app := newNoteAdvanceTestApp(v1alpha1.HydrateOperationPhaseHydrated)
	expectNoChangesSinceLastCompared(d, app, proj, 2)
	d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, mock.MatchedBy(func(a *v1alpha1.Application) bool {
		return a.Status.SourceHydrator.LastComparedDryRevision == "hydrated-dry-sha"
	}), app.Spec.SourceHydrator.GetDrySource(), "new-dry-sha", proj, false).Return(false, "new-dry-sha", nil).Once()
	sibling := newTestApp("sibling")
	d.EXPECT().GetAppsByHydrationDestination(HydrationDestinationKey(app)).Return([]*v1alpha1.Application{app, sibling}, nil).Once()

	h := &Hydrator{dependencies: d, commitClientset: &commitservermocks.Clientset{CommitServiceClient: commitservermocks.NewCommitServiceClient(t)}}
	h.ProcessAppHydrateQueueItem(app)
}

// Apps with different dry sources still share the hydrated branch when the destination matches.
func TestProcessAppHydrateQueueItem_NoNoteAdvance_WhenBranchSharedAcrossDrySources(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	proj := newTestProject()
	app := newNoteAdvanceTestApp(v1alpha1.HydrateOperationPhaseHydrated)
	expectNoChangesSinceLastCompared(d, app, proj, 2)
	d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, mock.MatchedBy(func(a *v1alpha1.Application) bool {
		return a.Status.SourceHydrator.LastComparedDryRevision == "hydrated-dry-sha"
	}), app.Spec.SourceHydrator.GetDrySource(), "new-dry-sha", proj, false).Return(false, "new-dry-sha", nil).Once()
	sibling := newTestApp("sibling")
	sibling.Spec.SourceHydrator.DrySource.RepoURL = "https://example.com/other-dry-repo"
	sibling.Spec.SourceHydrator.DrySource.TargetRevision = "release"
	sibling.Spec.SourceHydrator.SyncSource.RepoURL = app.Spec.GetHydrateToSource().RepoURL
	require.Equal(t, app.Spec.GetHydrateToSource(), sibling.Spec.GetHydrateToSource())
	require.NotEqual(t, getHydrationQueueKey(app), getHydrationQueueKey(sibling))
	require.Equal(t, HydrationDestinationKey(app), HydrationDestinationKey(sibling), "same index key despite different dry sources")
	d.EXPECT().GetAppsByHydrationDestination(HydrationDestinationKey(app)).Return([]*v1alpha1.Application{app, sibling}, nil).Once()

	h := &Hydrator{dependencies: d, commitClientset: &commitservermocks.Clientset{CommitServiceClient: commitservermocks.NewCommitServiceClient(t)}}
	h.ProcessAppHydrateQueueItem(app)
}

// Only a full hydration verifies source integrity, so an integrity-enforced dry source never takes the note-only path.
func TestProcessAppHydrateQueueItem_NoNoteAdvance_WhenSourceIntegrityRequired(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	proj := newTestProject()
	proj.Spec.SourceIntegrity = &v1alpha1.SourceIntegrity{
		Git: &v1alpha1.SourceIntegrityGit{
			Policies: []*v1alpha1.SourceIntegrityGitPolicy{{
				Repos: []v1alpha1.SourceIntegrityGitPolicyRepo{{URL: "*"}},
				GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{
					Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeStrict,
					Keys: []string{"4AEE18F83AFDEB23"},
				},
			}},
		},
	}
	app := newNoteAdvanceTestApp(v1alpha1.HydrateOperationPhaseHydrated)
	expectNoChangesSinceLastCompared(d, app, proj, 2)

	// The baseline comparison can recover pending work, but an unchanged revision
	// must not reach the branch lookup or note update without verification.
	d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, mock.MatchedBy(func(a *v1alpha1.Application) bool {
		return a.Status.SourceHydrator.LastComparedDryRevision == "hydrated-dry-sha"
	}), app.Spec.SourceHydrator.GetDrySource(), "new-dry-sha", proj, false).Return(false, "new-dry-sha", nil).Once()
	h := &Hydrator{dependencies: d, commitClientset: &commitservermocks.Clientset{CommitServiceClient: commitservermocks.NewCommitServiceClient(t)}}
	h.ProcessAppHydrateQueueItem(app)
}

// Advancing the note pushes to the destination repo, so it needs the same project permissions as a full hydration.
func TestProcessAppHydrateQueueItem_NoNoteAdvance_WhenDestinationRepoNotPermitted(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	proj := newTestProject()
	app := newNoteAdvanceTestApp(v1alpha1.HydrateOperationPhaseHydrated)
	app.Spec.SourceHydrator.SyncSource.RepoURL = "https://example.com/not-permitted"
	app.Status.SourceHydrator.CurrentOperation.SourceHydrator = *app.Spec.SourceHydrator
	require.False(t, proj.IsSourcePermitted(app.Spec.GetHydrateToSource()))
	expectNoChangesSinceLastCompared(d, app, proj, 2)

	// No baseline comparison, branch lookup, credential lookup, or AdvanceHydratorNote call is expected.
	h := &Hydrator{dependencies: d, commitClientset: &commitservermocks.Clientset{CommitServiceClient: commitservermocks.NewCommitServiceClient(t)}}
	h.ProcessAppHydrateQueueItem(app)
}

// TestProcessHydrationQueueItem_AlreadyHydratedDryCommit_LeavesStatusUnchanged verifies that when
// every app in a hydration group is already Hydrated at the resolved dry commit, a duplicate
// hydration run does not mark apps Hydrating, does not rewrite their status/StartedAt, and does
// not request another refresh. See #31457.
func TestProcessHydrationQueueItem_AlreadyHydratedDryCommit_LeavesStatusUnchanged(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)

	origStartedAt := metav1.NewTime(time.Now().Add(-5 * time.Minute))
	origFinishedAt := metav1.NewTime(time.Now().Add(-4 * time.Minute))

	makeHydratedApp := func(name, path string) *v1alpha1.Application {
		app := newTestApp(name)
		app.Spec.SourceHydrator.SyncSource.Path = path
		app.Status.SourceHydrator = v1alpha1.SourceHydratorStatus{
			LastComparedDryRevision: "abc123",
			CurrentOperation: &v1alpha1.HydrateOperation{
				StartedAt:      origStartedAt,
				FinishedAt:     &origFinishedAt,
				Phase:          v1alpha1.HydrateOperationPhaseHydrated,
				DrySHA:         "abc123",
				HydratedSHA:    "hydrated123",
				SourceHydrator: *app.Spec.SourceHydrator,
			},
			LastSuccessfulOperation: &v1alpha1.SuccessfulHydrateOperation{
				DrySHA:         "abc123",
				HydratedSHA:    "hydrated123",
				SourceHydrator: *app.Spec.SourceHydrator,
			},
		}
		return app
	}

	app1 := makeHydratedApp("app-1", "app-1")
	app2 := makeHydratedApp("app-2", "app-2")
	hydrationKey := getHydrationQueueKey(app1)
	proj := newTestProject()

	d.EXPECT().GetProcessableApps().Return(&v1alpha1.ApplicationList{Items: []v1alpha1.Application{*app1, *app2}}, nil)
	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(proj, nil).Times(2)
	// The dry revision is resolved without rendering; since it matches
	// LastSuccessfulOperation.DrySHA for every app, hydration stops early.
	d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, mock.Anything, mock.Anything, "main", proj, true).Return(false, "abc123", nil).Once()
	// Annotations are still cleaned up, while PersistHydrationStatus and RequestAppRefresh must NOT be called.
	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return().Times(2)

	h := &Hydrator{dependencies: d}
	h.ProcessHydrationQueueItem(hydrationKey)
}

// TestProcessHydrationQueueItem_AlreadyHydratedDryCommit_UpdatesStaleLastComparedDryRevision verifies
// that if LastComparedDryRevision drifted to another revision before the hydration worker ran,
// skipping an already-hydrated dry commit restores LastComparedDryRevision to the resolved SHA
// while leaving CurrentOperation.Phase, StartedAt, and FinishedAt untouched.
func TestProcessHydrationQueueItem_AlreadyHydratedDryCommit_UpdatesStaleLastComparedDryRevision(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)

	origStartedAt := metav1.NewTime(time.Now().Add(-5 * time.Minute))
	origFinishedAt := metav1.NewTime(time.Now().Add(-4 * time.Minute))

	app := newTestApp("app-1")
	app.Spec.SourceHydrator.SyncSource.Path = "app-1"
	app.Status.SourceHydrator = v1alpha1.SourceHydratorStatus{
		LastComparedDryRevision: "transient-sha",
		CurrentOperation: &v1alpha1.HydrateOperation{
			StartedAt:      origStartedAt,
			FinishedAt:     &origFinishedAt,
			Phase:          v1alpha1.HydrateOperationPhaseHydrated,
			DrySHA:         "abc123",
			HydratedSHA:    "hydrated123",
			SourceHydrator: *app.Spec.SourceHydrator,
		},
		LastSuccessfulOperation: &v1alpha1.SuccessfulHydrateOperation{
			DrySHA:         "abc123",
			HydratedSHA:    "hydrated123",
			SourceHydrator: *app.Spec.SourceHydrator,
		},
	}

	hydrationKey := getHydrationQueueKey(app)
	proj := newTestProject()

	d.EXPECT().GetProcessableApps().Return(&v1alpha1.ApplicationList{Items: []v1alpha1.Application{*app}}, nil)
	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(proj, nil).Once()
	d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, mock.Anything, mock.Anything, "main", proj, true).Return(false, "abc123", nil).Once()

	before := app.DeepCopy()
	d.EXPECT().PersistHydrationBaseline(before, "abc123").Return(nil).Once()
	d.EXPECT().RemoveHydrationAnnotations(before).Return().Once()

	h := &Hydrator{dependencies: d}
	h.ProcessHydrationQueueItem(hydrationKey)
}

func TestProcessHydrationQueueItem_AlreadyHydratedDryCommit_RetriesFailedBaselineRepair(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	apps := &v1alpha1.ApplicationList{}
	for _, name := range []string{"app-1", "app-2"} {
		app := newTestApp(name)
		app.Spec.SourceHydrator.SyncSource.Path = name
		app.Annotations = map[string]string{v1alpha1.AnnotationKeyHydrate: "normal"}
		setTestAppPhase(app, v1alpha1.HydrateOperationPhaseHydrated)
		status := &app.Status.SourceHydrator
		status.LastComparedDryRevision = "transient-sha"
		status.LastSuccessfulOperation = &v1alpha1.SuccessfulHydrateOperation{
			DrySHA:         status.CurrentOperation.DrySHA,
			HydratedSHA:    status.CurrentOperation.HydratedSHA,
			SourceHydrator: *app.Spec.SourceHydrator,
		}
		apps.Items = append(apps.Items, *app)

		d.EXPECT().PersistHydrationBaseline(app, status.CurrentOperation.DrySHA).Return(errors.New("status patch failed")).Once()
		d.EXPECT().PersistHydrationBaseline(app, status.CurrentOperation.DrySHA).Return(nil).Once()
	}

	key := getHydrationQueueKey(&apps.Items[0])
	proj := newTestProject()
	d.EXPECT().GetProcessableApps().Return(apps, nil).Once()
	d.EXPECT().GetProcessableApps().Return(nil, errors.New("could not list apps")).Once()
	d.EXPECT().GetProcessableApps().Return(apps, nil).Once()
	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(proj, nil).Times(4)
	d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, mock.Anything, mock.Anything, "main", proj, true).Return(false, apps.Items[0].Status.SourceHydrator.CurrentOperation.DrySHA, nil).Twice()
	d.EXPECT().RetryHydrationQueueItem(key).Return().Twice()

	h := &Hydrator{dependencies: d}
	h.ProcessHydrationQueueItem(key)
	d.AssertNumberOfCalls(t, "RetryHydrationQueueItem", 1)

	// A failed lookup on the retry must leave the whole group pending.
	h.ProcessHydrationQueueItem(key)
	d.AssertNumberOfCalls(t, "RetryHydrationQueueItem", 2)
	d.AssertNotCalled(t, "RemoveHydrationAnnotations", mock.Anything)

	// Once the lookup recovers, repair both baselines and consume the requests.
	for i := range apps.Items {
		d.EXPECT().RemoveHydrationAnnotations(&apps.Items[i]).Return().Once()
	}
	h.ProcessHydrationQueueItem(key)
}

// TestProcessHydrationQueueItem_AlreadyHydratedDryCommit_NewCommitHydratesNormally verifies that
// when every app is already Hydrated at an older dry SHA and resolving the dry revision finds a new
// SHA, the hydrator marks all apps Hydrating, renders and commits, and updates status to Hydrated.
// See #31457.
func TestProcessHydrationQueueItem_AlreadyHydratedDryCommit_NewCommitHydratesNormally(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	r := mocks.NewRepoGetter(t)
	rc := reposervermocks.NewRepoServerServiceClient(t)
	cc := commitservermocks.NewCommitServiceClient(t)

	origStartedAt := metav1.NewTime(time.Now().Add(-5 * time.Minute))
	origFinishedAt := metav1.NewTime(time.Now().Add(-4 * time.Minute))

	makeHydratedApp := func(name, path string) *v1alpha1.Application {
		app := newTestApp(name)
		app.Spec.SourceHydrator.SyncSource.Path = path
		app.Status.SourceHydrator = v1alpha1.SourceHydratorStatus{
			LastComparedDryRevision: "old-sha",
			CurrentOperation: &v1alpha1.HydrateOperation{
				StartedAt:      origStartedAt,
				FinishedAt:     &origFinishedAt,
				Phase:          v1alpha1.HydrateOperationPhaseHydrated,
				DrySHA:         "old-sha",
				HydratedSHA:    "old-hydrated",
				SourceHydrator: *app.Spec.SourceHydrator,
			},
			LastSuccessfulOperation: &v1alpha1.SuccessfulHydrateOperation{
				DrySHA:         "old-sha",
				HydratedSHA:    "old-hydrated",
				SourceHydrator: *app.Spec.SourceHydrator,
			},
		}
		return app
	}

	app1 := makeHydratedApp("app-1", "app-1")
	app2 := makeHydratedApp("app-2", "app-2")
	hydrationKey := getHydrationQueueKey(app1)

	d.EXPECT().GetProcessableApps().Return(&v1alpha1.ApplicationList{Items: []v1alpha1.Application{*app1, *app2}}, nil)
	d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, mock.Anything, mock.Anything, "main", mock.Anything, true).Return(true, "abc123", nil).Once()
	// expectSuccessfulHydratePipeline expects GetRepoObjs exactly twice (once per app) and returns Revision "abc123" != "old-sha".
	expectSuccessfulHydratePipeline(d, r, rc, cc, 2)

	var phases []string
	d.EXPECT().PersistHydrationStatus(mock.Anything, mock.Anything).Run(func(orig *v1alpha1.Application, s *v1alpha1.SourceHydratorStatus) {
		phases = append(phases, fmt.Sprintf("%s:%s", orig.Name, s.CurrentOperation.Phase))
	}).Return().Times(4)
	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return().Times(2)
	d.EXPECT().RequestAppRefresh(mock.Anything, mock.Anything).Return(nil).Times(2)

	h := &Hydrator{dependencies: d, repoGetter: r, commitClientset: &commitservermocks.Clientset{CommitServiceClient: cc}, repoClientset: &reposervermocks.Clientset{RepoServerServiceClient: rc}}
	h.ProcessHydrationQueueItem(hydrationKey)

	require.Len(t, phases, 4)
	assert.ElementsMatch(t, []string{"app-1:Hydrating", "app-2:Hydrating"}, phases[:2])
	assert.ElementsMatch(t, []string{"app-1:Hydrated", "app-2:Hydrated"}, phases[2:])
}

// Any app update before Hydrating is written queues the key again, and the workqueue reruns a key
// added while it is processed. So the fast path must write Hydrating before rendering a new commit.
func TestProcessHydrationQueueItem_AlreadyHydratedDryCommit_MarksHydratingBeforeRender(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	proj := newTestProject()
	app := newTestApp("app-1")
	app.Status.SourceHydrator = v1alpha1.SourceHydratorStatus{
		LastComparedDryRevision: "old-sha",
		CurrentOperation: &v1alpha1.HydrateOperation{
			Phase: v1alpha1.HydrateOperationPhaseHydrated, DrySHA: "old-sha", HydratedSHA: "old-hydrated", SourceHydrator: *app.Spec.SourceHydrator,
		},
		LastSuccessfulOperation: &v1alpha1.SuccessfulHydrateOperation{DrySHA: "old-sha", HydratedSHA: "old-hydrated", SourceHydrator: *app.Spec.SourceHydrator},
	}

	var phases []v1alpha1.HydrateOperationPhase
	d.EXPECT().GetProcessableApps().Return(&v1alpha1.ApplicationList{Items: []v1alpha1.Application{*app}}, nil)
	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(proj, nil)
	d.EXPECT().EvaluateAppRevisionsChanges(mock.Anything, mock.Anything, mock.Anything, "main", proj, true).Return(true, "new-sha", nil).Once()
	d.EXPECT().PersistHydrationStatus(mock.Anything, mock.Anything).Run(func(_ *v1alpha1.Application, s *v1alpha1.SourceHydratorStatus) {
		phases = append(phases, s.CurrentOperation.Phase)
	}).Return()
	d.EXPECT().GetRepoObjs(mock.Anything, mock.Anything, mock.Anything, "main", proj).Run(func(context.Context, *v1alpha1.Application, v1alpha1.ApplicationSource, string, *v1alpha1.AppProject) {
		assert.Equal(t, []v1alpha1.HydrateOperationPhase{v1alpha1.HydrateOperationPhaseHydrating}, phases, "Hydrating must be written before the render")
	}).Return(nil, nil, errors.New("manifest generation failed")).Once()
	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return().Once()

	h := &Hydrator{dependencies: d}
	h.ProcessHydrationQueueItem(getHydrationQueueKey(app))
}

// Only a render verifies the dry revision, so a group with source integrity criteria must not take
// the skip path even when it is already hydrated at the resolved revision.
func TestProcessHydrationQueueItem_AlreadyHydratedDryCommit_SourceIntegrityRenders(t *testing.T) {
	t.Parallel()
	d := mocks.NewDependencies(t)
	proj := newTestProject()
	proj.Spec.SourceIntegrity = &v1alpha1.SourceIntegrity{
		Git: &v1alpha1.SourceIntegrityGit{
			Policies: []*v1alpha1.SourceIntegrityGitPolicy{{
				Repos: []v1alpha1.SourceIntegrityGitPolicyRepo{{URL: "https://example.com/repo"}},
				GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{
					Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeStrict,
					Keys: []string{"4AEE18F83AFDEB23"},
				},
			}},
		},
	}
	app := newTestApp("app-1")
	app.Status.SourceHydrator = v1alpha1.SourceHydratorStatus{
		LastComparedDryRevision: "abc123",
		CurrentOperation: &v1alpha1.HydrateOperation{
			Phase: v1alpha1.HydrateOperationPhaseHydrated, DrySHA: "abc123", HydratedSHA: "hydrated123", SourceHydrator: *app.Spec.SourceHydrator,
		},
		LastSuccessfulOperation: &v1alpha1.SuccessfulHydrateOperation{DrySHA: "abc123", HydratedSHA: "hydrated123", SourceHydrator: *app.Spec.SourceHydrator},
	}

	d.EXPECT().GetProcessableApps().Return(&v1alpha1.ApplicationList{Items: []v1alpha1.Application{*app}}, nil)
	d.EXPECT().GetProcessableAppProj(mock.Anything).Return(proj, nil)
	// No EvaluateAppRevisionsChanges: the strict mock fails if the skip path is taken.
	d.EXPECT().PersistHydrationStatus(mock.Anything, mock.Anything).Return()
	d.EXPECT().GetRepoObjs(mock.Anything, mock.Anything, mock.Anything, "main", proj).
		Return(nil, &repoclient.ManifestResponse{Revision: "abc123"}, nil).Once()
	d.EXPECT().RemoveHydrationAnnotations(mock.Anything).Return().Once()

	h := &Hydrator{dependencies: d}
	h.ProcessHydrationQueueItem(getHydrationQueueKey(app))
}

func Test_alreadyHydratedDrySHA(t *testing.T) {
	t.Parallel()

	makeHydrated := func(name, drySHA string) *v1alpha1.Application {
		app := newTestApp(name)
		app.Status.SourceHydrator = v1alpha1.SourceHydratorStatus{
			CurrentOperation: &v1alpha1.HydrateOperation{
				Phase:          v1alpha1.HydrateOperationPhaseHydrated,
				DrySHA:         drySHA,
				SourceHydrator: *app.Spec.SourceHydrator,
			},
			LastSuccessfulOperation: &v1alpha1.SuccessfulHydrateOperation{
				DrySHA:         drySHA,
				HydratedSHA:    "hydrated-" + drySHA,
				SourceHydrator: *app.Spec.SourceHydrator,
			},
		}
		return app
	}

	t.Run("all apps hydrated at same dry SHA", func(t *testing.T) {
		t.Parallel()
		sha, ok := alreadyHydratedDrySHA([]*v1alpha1.Application{makeHydrated("a", "sha1"), makeHydrated("b", "sha1")})
		assert.True(t, ok)
		assert.Equal(t, "sha1", sha)
	})

	t.Run("mixed group with unhydrated app", func(t *testing.T) {
		t.Parallel()
		sha, ok := alreadyHydratedDrySHA([]*v1alpha1.Application{makeHydrated("a", "sha1"), newTestApp("b")})
		assert.False(t, ok)
		assert.Empty(t, sha)
	})

	t.Run("apps at different dry SHAs", func(t *testing.T) {
		t.Parallel()
		sha, ok := alreadyHydratedDrySHA([]*v1alpha1.Application{makeHydrated("a", "sha1"), makeHydrated("b", "sha2")})
		assert.False(t, ok)
		assert.Empty(t, sha)
	})

	t.Run("hard hydrate requested", func(t *testing.T) {
		t.Parallel()
		app := makeHydrated("a", "sha1")
		app.Annotations = map[string]string{v1alpha1.AnnotationKeyHydrate: string(v1alpha1.HydrateTypeHard)}
		sha, ok := alreadyHydratedDrySHA([]*v1alpha1.Application{app})
		assert.False(t, ok)
		assert.Empty(t, sha)
	})

	t.Run("spec changed since last successful hydration", func(t *testing.T) {
		t.Parallel()
		app := makeHydrated("a", "sha1")
		app.Spec.SourceHydrator.SyncSource.Path = "different-path"
		sha, ok := alreadyHydratedDrySHA([]*v1alpha1.Application{app})
		assert.False(t, ok)
		assert.Empty(t, sha)
	})
}
