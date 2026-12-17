package services

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	repo_mocks "github.com/argoproj/argo-cd/v3/reposerver/apiclient/mocks"
	"github.com/argoproj/argo-cd/v3/util/db"
	"github.com/argoproj/argo-cd/v3/util/settings"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

func TestGetDirectories(t *testing.T) {
	t.Parallel()
	type fields struct {
		submoduleEnabled  bool
		getRepository     func(ctx context.Context, url, project string) (*v1alpha1.Repository, error)
		getGitDirectories func(ctx context.Context, req *apiclient.GitDirectoriesRequest) (*apiclient.GitDirectoriesResponse, error)
	}
	type args struct {
		ctx             context.Context
		repoURL         string
		revision        string
		noRevisionCache bool
		sourceIntegrity *v1alpha1.SourceIntegrity
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    []string
		wantErr assert.ErrorAssertionFunc
	}{
		{name: "ErrorGettingRepos", fields: fields{
			getRepository: func(_ context.Context, _, _ string) (*v1alpha1.Repository, error) {
				return nil, errors.New("unable to get repos")
			},
		}, args: args{}, want: nil, wantErr: assert.Error},
		{name: "ErrorGettingDirs", fields: fields{
			getRepository: func(_ context.Context, _, _ string) (*v1alpha1.Repository, error) {
				return &v1alpha1.Repository{}, nil
			},
			getGitDirectories: func(_ context.Context, _ *apiclient.GitDirectoriesRequest) (*apiclient.GitDirectoriesResponse, error) {
				return nil, errors.New("unable to get dirs")
			},
		}, args: args{}, want: nil, wantErr: assert.Error},
		{name: "HappyCase", fields: fields{
			getRepository: func(_ context.Context, _, _ string) (*v1alpha1.Repository, error) {
				return &v1alpha1.Repository{
					Repo: "foo",
				}, nil
			},
			getGitDirectories: func(_ context.Context, _ *apiclient.GitDirectoriesRequest) (*apiclient.GitDirectoriesResponse, error) {
				return &apiclient.GitDirectoriesResponse{
					Paths: []string{"foo", "foo/bar", "bar/foo"},
				}, nil
			},
		}, args: args{
			repoURL: "foo",
		}, want: []string{"foo", "foo/bar", "bar/foo"}, wantErr: assert.NoError},
		{name: "ErrorVerifyingCommit", fields: fields{
			getRepository: func(_ context.Context, _, _ string) (*v1alpha1.Repository, error) {
				return &v1alpha1.Repository{}, nil
			},
			getGitDirectories: func(_ context.Context, _ *apiclient.GitDirectoriesRequest) (*apiclient.GitDirectoriesResponse, error) {
				return nil, errors.New("revision HEAD is not signed")
			},
		}, args: args{}, want: nil, wantErr: assert.Error},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			a := &argoCDService{
				getRepository:                   tt.fields.getRepository,
				submoduleEnabled:                tt.fields.submoduleEnabled,
				getGitDirectoriesFromRepoServer: tt.fields.getGitDirectories,
			}
			got, err := a.GetDirectories(tt.args.ctx, tt.args.repoURL, tt.args.revision, "", tt.args.noRevisionCache, tt.args.sourceIntegrity)
			if !tt.wantErr(t, err, fmt.Sprintf("GetDirectories(%v, %v, %v, %v)", tt.args.ctx, tt.args.repoURL, tt.args.revision, tt.args.noRevisionCache)) {
				return
			}
			assert.Equalf(t, tt.want, got, "GetDirectories(%v, %v, %v, %v)", tt.args.ctx, tt.args.repoURL, tt.args.revision, tt.args.noRevisionCache)
		})
	}
}

func TestGetFiles(t *testing.T) {
	t.Parallel()
	type fields struct {
		submoduleEnabled bool
		getRepository    func(ctx context.Context, url, project string) (*v1alpha1.Repository, error)
		getGitFiles      func(ctx context.Context, req *apiclient.GitFilesByPatternsRequest) (*apiclient.GitFilesResponse, error)
	}
	type args struct {
		ctx             context.Context
		repoURL         string
		revision        string
		pattern         string
		noRevisionCache bool
		sourceIntegrity *v1alpha1.SourceIntegrity
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    map[string][]byte
		wantErr assert.ErrorAssertionFunc
	}{
		{name: "ErrorGettingRepos", fields: fields{
			getRepository: func(_ context.Context, _, _ string) (*v1alpha1.Repository, error) {
				return nil, errors.New("unable to get repos")
			},
		}, args: args{}, want: nil, wantErr: assert.Error},
		{name: "ErrorGettingFiles", fields: fields{
			getRepository: func(_ context.Context, _, _ string) (*v1alpha1.Repository, error) {
				return &v1alpha1.Repository{}, nil
			},
			getGitFiles: func(_ context.Context, _ *apiclient.GitFilesByPatternsRequest) (*apiclient.GitFilesResponse, error) {
				return nil, errors.New("unable to get files")
			},
		}, args: args{}, want: nil, wantErr: assert.Error},
		{name: "HappyCase", fields: fields{
			getRepository: func(_ context.Context, _, _ string) (*v1alpha1.Repository, error) {
				return &v1alpha1.Repository{
					Repo: "foo",
				}, nil
			},
			getGitFiles: func(_ context.Context, _ *apiclient.GitFilesByPatternsRequest) (*apiclient.GitFilesResponse, error) {
				return &apiclient.GitFilesResponse{
					Map: map[string][]byte{
						"foo.json": []byte("hello: world!"),
						"bar.yaml": []byte("yay: appsets"),
					},
				}, nil
			},
		}, args: args{
			repoURL: "foo",
		}, want: map[string][]byte{
			"foo.json": []byte("hello: world!"),
			"bar.yaml": []byte("yay: appsets"),
		}, wantErr: assert.NoError},
		{name: "ErrorVerifyingCommit", fields: fields{
			getRepository: func(_ context.Context, _, _ string) (*v1alpha1.Repository, error) {
				return &v1alpha1.Repository{}, nil
			},
			getGitFiles: func(_ context.Context, _ *apiclient.GitFilesByPatternsRequest) (*apiclient.GitFilesResponse, error) {
				return nil, errors.New("revision HEAD is not signed")
			},
		}, args: args{}, want: nil, wantErr: assert.Error},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			a := &argoCDService{
				getRepository:             tt.fields.getRepository,
				submoduleEnabled:          tt.fields.submoduleEnabled,
				getGitFilesFromRepoServer: tt.fields.getGitFiles,
			}
			got, err := a.GetFiles(tt.args.ctx, tt.args.repoURL, tt.args.revision, "", []string{tt.args.pattern}, nil, tt.args.noRevisionCache, tt.args.sourceIntegrity)
			if !tt.wantErr(t, err, fmt.Sprintf("GetFiles(%v, %v, %v, %v, %v)", tt.args.ctx, tt.args.repoURL, tt.args.revision, tt.args.pattern, tt.args.noRevisionCache)) {
				return
			}
			assert.Equalf(t, tt.want, got, "GetFiles(%v, %v, %v, %v, %v)", tt.args.ctx, tt.args.repoURL, tt.args.revision, tt.args.pattern, tt.args.noRevisionCache)
		})
	}
}

func TestNewArgoCDService(t *testing.T) {
	t.Parallel()
	testNamespace := "test"
	clientset := fake.NewClientset()
	testDB := db.NewDB(testNamespace, settings.NewSettingsManager(t.Context(), clientset, testNamespace), clientset)
	service := NewArgoCDService(testDB, false, &repo_mocks.Clientset{}, false)
	assert.NotNil(t, service)
}

func TestGetOciDirectories(t *testing.T) {
	type fields struct {
		getRepository     func(ctx context.Context, url, project string) (*v1alpha1.Repository, error)
		getOciDirectories func(ctx context.Context, req *apiclient.OciDirectoriesRequest) (*apiclient.OciDirectoriesResponse, error)
	}
	type args struct {
		ctx             context.Context
		repoURL         string
		revision        string
		noRevisionCache bool
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    []string
		wantErr assert.ErrorAssertionFunc
	}{
		{name: "ErrorGettingRepos", fields: fields{
			getRepository: func(_ context.Context, _, _ string) (*v1alpha1.Repository, error) {
				return nil, errors.New("unable to get repos")
			},
		}, args: args{}, want: nil, wantErr: assert.Error},
		{name: "ErrorGettingDirs", fields: fields{
			getRepository: func(_ context.Context, _, _ string) (*v1alpha1.Repository, error) {
				return &v1alpha1.Repository{}, nil
			},
			getOciDirectories: func(_ context.Context, _ *apiclient.OciDirectoriesRequest) (*apiclient.OciDirectoriesResponse, error) {
				return nil, errors.New("unable to get OCI dirs")
			},
		}, args: args{}, want: nil, wantErr: assert.Error},
		{name: "HappyCase", fields: fields{
			getRepository: func(_ context.Context, _, _ string) (*v1alpha1.Repository, error) {
				return &v1alpha1.Repository{
					Repo: "oci://ghcr.io/example/manifests",
				}, nil
			},
			getOciDirectories: func(_ context.Context, _ *apiclient.OciDirectoriesRequest) (*apiclient.OciDirectoriesResponse, error) {
				return &apiclient.OciDirectoriesResponse{
					Paths: []string{"apps", "apps/prod", "apps/staging"},
				}, nil
			},
		}, args: args{
			repoURL:  "oci://ghcr.io/example/manifests",
			revision: "v1.0.0",
		}, want: []string{"apps", "apps/prod", "apps/staging"}, wantErr: assert.NoError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &argoCDService{
				getRepository:                   tt.fields.getRepository,
				getOciDirectoriesFromRepoServer: tt.fields.getOciDirectories,
			}
			got, err := a.GetOciDirectories(tt.args.ctx, tt.args.repoURL, tt.args.revision, "", tt.args.noRevisionCache)
			if !tt.wantErr(t, err, fmt.Sprintf("GetOciDirectories(%v, %v, %v, %v)", tt.args.ctx, tt.args.repoURL, tt.args.revision, tt.args.noRevisionCache)) {
				return
			}
			assert.Equalf(t, tt.want, got, "GetOciDirectories(%v, %v, %v, %v)", tt.args.ctx, tt.args.repoURL, tt.args.revision, tt.args.noRevisionCache)
		})
	}
}

func TestGetOciFiles(t *testing.T) {
	type fields struct {
		getRepository func(ctx context.Context, url, project string) (*v1alpha1.Repository, error)
		getOciFiles   func(ctx context.Context, req *apiclient.OciFilesByPatternsRequest) (*apiclient.OciFilesResponse, error)
	}
	type args struct {
		ctx             context.Context
		repoURL         string
		revision        string
		pattern         string
		noRevisionCache bool
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    map[string][]byte
		wantErr assert.ErrorAssertionFunc
	}{
		{name: "ErrorGettingRepos", fields: fields{
			getRepository: func(_ context.Context, _, _ string) (*v1alpha1.Repository, error) {
				return nil, errors.New("unable to get repos")
			},
		}, args: args{}, want: nil, wantErr: assert.Error},
		{name: "ErrorGettingFiles", fields: fields{
			getRepository: func(_ context.Context, _, _ string) (*v1alpha1.Repository, error) {
				return &v1alpha1.Repository{}, nil
			},
			getOciFiles: func(_ context.Context, _ *apiclient.OciFilesByPatternsRequest) (*apiclient.OciFilesResponse, error) {
				return nil, errors.New("unable to get OCI files")
			},
		}, args: args{}, want: nil, wantErr: assert.Error},
		{name: "HappyCase", fields: fields{
			getRepository: func(_ context.Context, _, _ string) (*v1alpha1.Repository, error) {
				return &v1alpha1.Repository{
					Repo: "oci://ghcr.io/example/manifests",
				}, nil
			},
			getOciFiles: func(_ context.Context, _ *apiclient.OciFilesByPatternsRequest) (*apiclient.OciFilesResponse, error) {
				return &apiclient.OciFilesResponse{
					Files: map[string][]byte{
						"config.json": []byte(`{"cluster": "production"}`),
						"values.yaml": []byte("replicas: 3"),
					},
				}, nil
			},
		}, args: args{
			repoURL:  "oci://ghcr.io/example/manifests",
			revision: "v1.0.0",
			pattern:  "*.json",
		}, want: map[string][]byte{
			"config.json": []byte(`{"cluster": "production"}`),
			"values.yaml": []byte("replicas: 3"),
		}, wantErr: assert.NoError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &argoCDService{
				getRepository:             tt.fields.getRepository,
				getOciFilesFromRepoServer: tt.fields.getOciFiles,
			}
			got, err := a.GetOciFiles(tt.args.ctx, tt.args.repoURL, tt.args.revision, "", []string{tt.args.pattern}, nil, tt.args.noRevisionCache)
			if !tt.wantErr(t, err, fmt.Sprintf("GetOciFiles(%v, %v, %v, %v, %v)", tt.args.ctx, tt.args.repoURL, tt.args.revision, tt.args.pattern, tt.args.noRevisionCache)) {
				return
			}
			assert.Equalf(t, tt.want, got, "GetOciFiles(%v, %v, %v, %v, %v)", tt.args.ctx, tt.args.repoURL, tt.args.revision, tt.args.pattern, tt.args.noRevisionCache)
		})
	}
}

func TestFilePatternsOnRequest(t *testing.T) {
	t.Parallel()

	includePatterns := []string{"apps/*/config.json", "shared/*.json"}
	excludePatterns := []string{"apps/skip/config.json"}

	t.Run("git", func(t *testing.T) {
		t.Parallel()
		var got *apiclient.GitFilesByPatternsRequest
		sourceIntegrity := &v1alpha1.SourceIntegrity{}
		a := &argoCDService{
			getRepository: func(_ context.Context, _, _ string) (*v1alpha1.Repository, error) {
				return &v1alpha1.Repository{Repo: "foo"}, nil
			},
			submoduleEnabled:       true,
			newFileGlobbingEnabled: true,
			getGitFilesFromRepoServer: func(_ context.Context, req *apiclient.GitFilesByPatternsRequest) (*apiclient.GitFilesResponse, error) {
				got = req
				return &apiclient.GitFilesResponse{}, nil
			},
		}

		_, err := a.GetFiles(t.Context(), "foo", "HEAD", "", includePatterns, excludePatterns, true, sourceIntegrity)
		require.NoError(t, err)
		assert.Equal(t, &apiclient.GitFilesByPatternsRequest{
			Repo:                      &v1alpha1.Repository{Repo: "foo"},
			SubmoduleEnabled:          true,
			Revision:                  "HEAD",
			NewGitFileGlobbingEnabled: true,
			NoRevisionCache:           true,
			SourceIntegrity:           sourceIntegrity,
			IncludePatterns:           includePatterns,
			ExcludePatterns:           excludePatterns,
		}, got)
	})

	t.Run("oci", func(t *testing.T) {
		t.Parallel()
		var got *apiclient.OciFilesByPatternsRequest
		a := &argoCDService{
			getRepository: func(_ context.Context, _, _ string) (*v1alpha1.Repository, error) {
				return &v1alpha1.Repository{Repo: "oci://ghcr.io/example/manifests"}, nil
			},
			getOciFilesFromRepoServer: func(_ context.Context, req *apiclient.OciFilesByPatternsRequest) (*apiclient.OciFilesResponse, error) {
				got = req
				return &apiclient.OciFilesResponse{}, nil
			},
		}

		_, err := a.GetOciFiles(t.Context(), "oci://ghcr.io/example/manifests", "v1.0.0", "", includePatterns, excludePatterns, true)
		require.NoError(t, err)
		assert.Equal(t, &apiclient.OciFilesByPatternsRequest{
			Repo:            &v1alpha1.Repository{Repo: "oci://ghcr.io/example/manifests"},
			Revision:        "v1.0.0",
			NoRevisionCache: true,
			IncludePatterns: includePatterns,
			ExcludePatterns: excludePatterns,
		}, got)
	})
}

// A repo-server that predates the pattern-set RPCs must fail generation rather than
// return a partial result, which would make the controller delete Applications.
func TestFilesFromRepoServerWithoutPatternRPCs(t *testing.T) {
	t.Parallel()

	getRepository := func(_ context.Context, url, _ string) (*v1alpha1.Repository, error) {
		return &v1alpha1.Repository{Repo: url}, nil
	}
	unimplemented := status.Error(codes.Unimplemented, "unknown method")

	t.Run("git", func(t *testing.T) {
		t.Parallel()
		a := &argoCDService{
			getRepository: getRepository,
			getGitFilesFromRepoServer: func(_ context.Context, _ *apiclient.GitFilesByPatternsRequest) (*apiclient.GitFilesResponse, error) {
				return nil, unimplemented
			},
		}
		got, err := a.GetFiles(t.Context(), "foo", "HEAD", "", []string{"a/*", "b/*"}, nil, false, nil)
		require.ErrorIs(t, err, unimplemented)
		require.ErrorContains(t, err, "does not support GetGitFilesByPatterns")
		assert.Nil(t, got)
	})

	t.Run("oci", func(t *testing.T) {
		t.Parallel()
		a := &argoCDService{
			getRepository: getRepository,
			getOciFilesFromRepoServer: func(_ context.Context, _ *apiclient.OciFilesByPatternsRequest) (*apiclient.OciFilesResponse, error) {
				return nil, unimplemented
			},
		}
		got, err := a.GetOciFiles(t.Context(), "oci://ghcr.io/example/manifests", "v1.0.0", "", []string{"a/*", "b/*"}, nil, false)
		require.ErrorIs(t, err, unimplemented)
		require.ErrorContains(t, err, "does not support GetOciFilesByPatterns")
		assert.Nil(t, got)
	})

	t.Run("other errors are not reported as unsupported", func(t *testing.T) {
		t.Parallel()
		a := &argoCDService{
			getRepository: getRepository,
			getGitFilesFromRepoServer: func(_ context.Context, _ *apiclient.GitFilesByPatternsRequest) (*apiclient.GitFilesResponse, error) {
				return nil, status.Error(codes.Internal, "boom")
			},
		}
		_, err := a.GetFiles(t.Context(), "foo", "HEAD", "", []string{"a/*"}, nil, false, nil)
		require.ErrorContains(t, err, "error retrieving Git files")
		assert.NotContains(t, err.Error(), "does not support")
	})
}
