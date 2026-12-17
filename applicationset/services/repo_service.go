package services

import (
	"context"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	"github.com/argoproj/argo-cd/v3/util/db"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
)

type argoCDService struct {
	getRepository                   func(ctx context.Context, url, project string) (*v1alpha1.Repository, error)
	submoduleEnabled                bool
	newFileGlobbingEnabled          bool
	getGitFilesFromRepoServer       func(ctx context.Context, req *apiclient.GitFilesByPatternsRequest) (*apiclient.GitFilesResponse, error)
	getGitDirectoriesFromRepoServer func(ctx context.Context, req *apiclient.GitDirectoriesRequest) (*apiclient.GitDirectoriesResponse, error)
	getOciFilesFromRepoServer       func(ctx context.Context, req *apiclient.OciFilesByPatternsRequest) (*apiclient.OciFilesResponse, error)
	getOciDirectoriesFromRepoServer func(ctx context.Context, req *apiclient.OciDirectoriesRequest) (*apiclient.OciDirectoriesResponse, error)
}

type Repos interface {
	// GetFiles returns content of files (not directories) within the target repo that match
	// includePatterns and are not matched by excludePatterns.
	GetFiles(ctx context.Context, repoURL, revision, project string, includePatterns, excludePatterns []string, noRevisionCache bool, sourceIntegrity *v1alpha1.SourceIntegrity) (map[string][]byte, error)

	// GetDirectories returns a list of directories (not files) within the target repo
	GetDirectories(ctx context.Context, repoURL, revision, project string, noRevisionCache bool, sourceIntegrity *v1alpha1.SourceIntegrity) ([]string, error)

	// GetOciFiles returns content of files (not directories) within the target OCI artifact that
	// match includePatterns and are not matched by excludePatterns.
	GetOciFiles(ctx context.Context, repoURL, revision, project string, includePatterns, excludePatterns []string, noRevisionCache bool) (map[string][]byte, error)

	// GetOciDirectories returns a list of directories (not files) within the target OCI artifact
	GetOciDirectories(ctx context.Context, repoURL, revision, project string, noRevisionCache bool) ([]string, error)
}

func NewArgoCDService(db db.ArgoDB, submoduleEnabled bool, repoClientset apiclient.Clientset, newFileGlobbingEnabled bool) Repos {
	return &argoCDService{
		getRepository:          db.GetRepository,
		submoduleEnabled:       submoduleEnabled,
		newFileGlobbingEnabled: newFileGlobbingEnabled,
		getGitFilesFromRepoServer: func(ctx context.Context, fileRequest *apiclient.GitFilesByPatternsRequest) (*apiclient.GitFilesResponse, error) {
			closer, client, err := repoClientset.NewRepoServerClient()
			if err != nil {
				return nil, fmt.Errorf("error initializing new repo server client: %w", err)
			}
			defer utilio.Close(closer)
			return client.GetGitFilesByPatterns(ctx, fileRequest)
		},
		getGitDirectoriesFromRepoServer: func(ctx context.Context, dirRequest *apiclient.GitDirectoriesRequest) (*apiclient.GitDirectoriesResponse, error) {
			closer, client, err := repoClientset.NewRepoServerClient()
			if err != nil {
				return nil, fmt.Errorf("error initializing new repo server client: %w", err)
			}
			defer utilio.Close(closer)
			return client.GetGitDirectories(ctx, dirRequest)
		},
		getOciFilesFromRepoServer: func(ctx context.Context, fileRequest *apiclient.OciFilesByPatternsRequest) (*apiclient.OciFilesResponse, error) {
			closer, client, err := repoClientset.NewRepoServerClient()
			if err != nil {
				return nil, fmt.Errorf("error initializing new repo server client: %w", err)
			}
			defer utilio.Close(closer)
			return client.GetOciFilesByPatterns(ctx, fileRequest)
		},
		getOciDirectoriesFromRepoServer: func(ctx context.Context, dirRequest *apiclient.OciDirectoriesRequest) (*apiclient.OciDirectoriesResponse, error) {
			closer, client, err := repoClientset.NewRepoServerClient()
			if err != nil {
				return nil, fmt.Errorf("error initializing new repo server client: %w", err)
			}
			defer utilio.Close(closer)
			return client.GetOciDirectories(ctx, dirRequest)
		},
	}
}

// unsupportedRPCError returns an explanatory error when err is the Unimplemented status
// of a repo-server older than the pattern-set RPCs, and nil otherwise. Generation fails
// rather than working around the old repo-server, so neither the ApplicationSet
// controller nor the ApplicationSet preview in argocd-server acts on a partial file list
// (the controller would delete Applications); the error clears once the repo-server is
// upgraded.
func unsupportedRPCError(rpc string, err error) error {
	if status.Code(err) != codes.Unimplemented {
		return nil
	}
	return fmt.Errorf("the repo-server does not support %s and must be upgraded to the same Argo CD version: %w", rpc, err)
}

func (a *argoCDService) GetFiles(ctx context.Context, repoURL, revision, project string, includePatterns, excludePatterns []string, noRevisionCache bool, sourceIntegrity *v1alpha1.SourceIntegrity) (map[string][]byte, error) {
	repo, err := a.getRepository(ctx, repoURL, project)
	if err != nil {
		return nil, fmt.Errorf("error in GetRepository: %w", err)
	}

	fileRequest := &apiclient.GitFilesByPatternsRequest{
		Repo:                      repo,
		SubmoduleEnabled:          a.submoduleEnabled,
		Revision:                  revision,
		NewGitFileGlobbingEnabled: a.newFileGlobbingEnabled,
		NoRevisionCache:           noRevisionCache,
		SourceIntegrity:           sourceIntegrity,
		IncludePatterns:           includePatterns,
		ExcludePatterns:           excludePatterns,
	}

	fileResponse, err := a.getGitFilesFromRepoServer(ctx, fileRequest)
	if err != nil {
		if unsupported := unsupportedRPCError("GetGitFilesByPatterns", err); unsupported != nil {
			return nil, unsupported
		}
		return nil, fmt.Errorf("error retrieving Git files: %w", err)
	}
	return fileResponse.GetMap(), nil
}

func (a *argoCDService) GetDirectories(ctx context.Context, repoURL, revision, project string, noRevisionCache bool, sourceIntegrity *v1alpha1.SourceIntegrity) ([]string, error) {
	repo, err := a.getRepository(ctx, repoURL, project)
	if err != nil {
		return nil, fmt.Errorf("error in GetRepository: %w", err)
	}

	dirRequest := &apiclient.GitDirectoriesRequest{
		Repo:             repo,
		SubmoduleEnabled: a.submoduleEnabled,
		Revision:         revision,
		NoRevisionCache:  noRevisionCache,
		SourceIntegrity:  sourceIntegrity,
		//nolint:staticcheck // SA1019: VerifyCommit is deprecated, but we still need to support it for backward compatibility.
		VerifyCommit: sourceIntegrity != nil,
	}

	dirResponse, err := a.getGitDirectoriesFromRepoServer(ctx, dirRequest)
	if err != nil {
		return nil, fmt.Errorf("error retrieving Git Directories: %w", err)
	}
	return dirResponse.GetPaths(), nil
}

func (a *argoCDService) GetOciFiles(ctx context.Context, repoURL, revision, project string, includePatterns, excludePatterns []string, noRevisionCache bool) (map[string][]byte, error) {
	repo, err := a.getRepository(ctx, repoURL, project)
	if err != nil {
		return nil, fmt.Errorf("error in GetRepository: %w", err)
	}

	fileRequest := &apiclient.OciFilesByPatternsRequest{
		Repo:            repo,
		Revision:        revision,
		NoRevisionCache: noRevisionCache,
		IncludePatterns: includePatterns,
		ExcludePatterns: excludePatterns,
	}
	fileResponse, err := a.getOciFilesFromRepoServer(ctx, fileRequest)
	if err != nil {
		if unsupported := unsupportedRPCError("GetOciFilesByPatterns", err); unsupported != nil {
			return nil, unsupported
		}
		return nil, fmt.Errorf("error retrieving OCI files: %w", err)
	}
	return fileResponse.GetFiles(), nil
}

func (a *argoCDService) GetOciDirectories(ctx context.Context, repoURL, revision, project string, noRevisionCache bool) ([]string, error) {
	repo, err := a.getRepository(ctx, repoURL, project)
	if err != nil {
		return nil, fmt.Errorf("error in GetRepository: %w", err)
	}

	dirRequest := &apiclient.OciDirectoriesRequest{
		Repo:            repo,
		Revision:        revision,
		NoRevisionCache: noRevisionCache,
	}

	dirResponse, err := a.getOciDirectoriesFromRepoServer(ctx, dirRequest)
	if err != nil {
		return nil, fmt.Errorf("error retrieving OCI directories: %w", err)
	}
	return dirResponse.GetPaths(), nil
}
