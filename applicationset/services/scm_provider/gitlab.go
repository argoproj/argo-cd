package scm_provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/hashicorp/go-retryablehttp"
	gitlab "gitlab.com/gitlab-org/api/client-go"

	"github.com/argoproj/argo-cd/v3/applicationset/utils"
	"github.com/argoproj/argo-cd/v3/util/proxy"
)

type GitlabProvider struct {
	client                *gitlab.Client
	organization          string
	allBranches           bool
	includeSubgroups      bool
	includeSharedProjects bool
	includeArchivedRepos  bool
	topic                 string
}

var _ SCMProviderService = &GitlabProvider{}

func NewGitlabProvider(organization string, token string, url string, allBranches, includeSubgroups, includeSharedProjects, includeArchivedRepos, insecure bool, scmRootCAPath, topic string, caCerts []byte, proxyURL, noProxy string) (*GitlabProvider, error) {
	// Undocumented environment variable to set a default token, to be used in testing to dodge anonymous rate limits.
	if token == "" {
		token = os.Getenv("GITLAB_TOKEN")
	}
	var client *gitlab.Client

	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = utils.GetTlsConfig(scmRootCAPath, insecure, caCerts)
	tr.Proxy = proxy.GetCallback(proxyURL, noProxy)

	retryClient := retryablehttp.NewClient()
	retryClient.HTTPClient.Transport = tr

	if url == "" {
		var err error
		client, err = gitlab.NewClient(token, gitlab.WithHTTPClient(retryClient.HTTPClient))
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		client, err = gitlab.NewClient(token, gitlab.WithBaseURL(url), gitlab.WithHTTPClient(retryClient.HTTPClient))
		if err != nil {
			return nil, err
		}
	}

	return &GitlabProvider{
		client:                client,
		organization:          organization,
		allBranches:           allBranches,
		includeSubgroups:      includeSubgroups,
		includeSharedProjects: includeSharedProjects,
		includeArchivedRepos:  includeArchivedRepos,
		topic:                 topic,
	}, nil
}

func (g *GitlabProvider) GetBranches(ctx context.Context, repo *Repository) ([]*Repository, error) {
	repos := []*Repository{}
	branches, err := g.listBranches(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("error listing branches for %s/%s: %w", repo.Organization, repo.Repository, err)
	}

	for _, branch := range branches {
		repos = append(repos, &Repository{
			Organization: repo.Organization,
			Repository:   repo.Repository,
			URL:          repo.URL,
			Branch:       branch.Name,
			SHA:          branch.Commit.ID,
			Labels:       repo.Labels,
			RepositoryId: repo.RepositoryId,
		})
	}
	return repos, nil
}

func (g *GitlabProvider) ListRepos(_ context.Context, cloneProtocol string) ([]*Repository, error) {
	snippetsListOptions := gitlab.ExploreSnippetsOptions{
		PerPage: 100,
	}
	opt := &gitlab.ListGroupProjectsOptions{
		ListOptions:      snippetsListOptions.ListOptions,
		IncludeSubGroups: &g.includeSubgroups,
		WithShared:       &g.includeSharedProjects,
		Topic:            &g.topic,
	}

	// In the GitLab API:
	// - ?archived=false returns only active (non-archived) projects.
	// - Omitting 'archived' returns both active and archived projects.
	// - ?archived=true returns only archived projects.
	// Therefore, when includeArchivedRepos is false (the default), explicitly request active projects.
	if !g.includeArchivedRepos {
		opt.Archived = gitlab.Ptr(false)
	}

	repos := []*Repository{}
	for {
		gitlabRepos, resp, err := g.client.Groups.ListGroupProjects(g.organization, opt)
		if err != nil {
			return nil, fmt.Errorf("error listing projects for %s: %w", g.organization, err)
		}
		for _, gitlabRepo := range gitlabRepos {
			if gitlabRepo.RepositoryAccessLevel == gitlab.DisabledAccessControl {
				continue
			}
			var url string
			switch cloneProtocol {
			// Default to SSH if unspecified (i.e. if "").
			case "", "ssh":
				url = gitlabRepo.SSHURLToRepo
			case "https":
				url = gitlabRepo.HTTPURLToRepo
			default:
				return nil, fmt.Errorf("unknown clone protocol for Gitlab %v", cloneProtocol)
			}

			var repoLabels []string
			if len(gitlabRepo.Topics) == 0 {
				// fallback to for gitlab prior to 14.5
				//nolint:staticcheck
				repoLabels = gitlabRepo.TagList
			} else {
				repoLabels = gitlabRepo.Topics
			}

			repos = append(repos, &Repository{
				Organization: gitlabRepo.Namespace.FullPath,
				Repository:   gitlabRepo.Path,
				URL:          url,
				Branch:       gitlabRepo.DefaultBranch,
				Labels:       repoLabels,
				RepositoryId: gitlabRepo.ID,
			})
		}
		if resp.CurrentPage >= resp.TotalPages {
			break
		}
		opt.Page = resp.NextPage
	}
	return repos, nil
}

func (g *GitlabProvider) RepoHasPath(ctx context.Context, repo *Repository, repoPath string) (bool, error) {
	p, _, err := g.client.Projects.GetProject(repo.Organization+"/"+repo.Repository, nil, gitlab.WithContext(ctx))
	if err != nil {
		return false, fmt.Errorf("error getting Project Info: %w", err)
	}

	repoPath = strings.TrimPrefix(path.Clean("/"+repoPath), "/")
	ref := cmp.Or(repo.SHA, repo.Branch)
	treeOptions := gitlab.ListTreeOptions{Ref: &ref}
	if repoPath != "" {
		options := gitlab.GetFileOptions{Ref: &ref}
		_, _, err := g.client.RepositoryFiles.GetFile(p.ID, repoPath, &options, gitlab.WithContext(ctx))
		if !errors.Is(err, gitlab.ErrNotFound) {
			return err == nil, err
		}
		treeOptions.Path = &repoPath
	}

	nodes, _, err := g.client.Repositories.ListTree(p.ID, &treeOptions, gitlab.WithContext(ctx))
	if err != nil && (repoPath == "" || !errors.Is(err, gitlab.ErrNotFound)) {
		return false, fmt.Errorf("error listing tree %q at ref %q: %w", repoPath, ref, err)
	}
	if err == nil && (repoPath == "" || len(nodes) > 0) {
		return true, nil
	}

	// Older GitLab versions also return an empty list for a missing path.
	// Check the parent to distinguish absence from an unavailable repository.
	for entry := repoPath; ; {
		parent, name := path.Split(entry)
		parent = strings.TrimSuffix(parent, "/")
		options := gitlab.ListTreeOptions{
			Ref:     &ref,
			PerPage: 100,
		}
		if parent != "" {
			options.Path = &parent
		}
		var page gitlab.RequestOptionFunc
		for {
			nodes, resp, err := g.client.Repositories.ListTree(p.ID, &options, gitlab.WithContext(ctx), page)
			if err != nil {
				if parent != "" && page == nil && errors.Is(err, gitlab.ErrNotFound) {
					entry = parent
					break
				}
				return false, fmt.Errorf("error listing tree %q at ref %q: %w", parent, ref, err)
			}
			for _, node := range nodes {
				if node.Name == name {
					if entry == repoPath {
						return true, nil
					}
					if node.Type == "blob" || node.Type == "commit" {
						return false, nil // a file or submodule cannot contain this path in this repository
					}
					return false, fmt.Errorf("cannot verify path %q at ref %q: directory %q was listed but could not be read", repoPath, ref, entry)
				}
			}
			page, _ = gitlab.WithNext(resp)
			if page == nil {
				return false, nil
			}
		}
	}
}

func (g *GitlabProvider) listBranches(ctx context.Context, repo *Repository) ([]gitlab.Branch, error) {
	branches := []gitlab.Branch{}
	if !g.allBranches && repo.Branch != "" {
		branch, _, err := g.client.Branches.GetBranch(repo.RepositoryId, repo.Branch, nil, gitlab.WithContext(ctx))
		if err == nil {
			return []gitlab.Branch{*branch}, nil
		}
		if !errors.Is(err, gitlab.ErrNotFound) {
			return nil, err
		}
	}

	// Confirm that a branch is absent with a successful listing.
	snippetsListOptions := gitlab.ExploreSnippetsOptions{
		PerPage: 100,
	}
	opt := &gitlab.ListBranchesOptions{
		ListOptions: snippetsListOptions.ListOptions,
	}
	var page gitlab.RequestOptionFunc
	listedBranches := false
	for {
		gitlabBranches, resp, err := g.client.Branches.ListBranches(repo.RepositoryId, opt, gitlab.WithContext(ctx), page)
		// GitLab omits the default branch when the caller cannot read code.
		// Preserve the legacy first-page 404 behavior for these projects.
		if page == nil && repo.Branch == "" && errors.Is(err, gitlab.ErrNotFound) {
			return branches, nil
		}
		if err != nil {
			return nil, err
		}
		listedBranches = listedBranches || len(gitlabBranches) > 0
		for _, gitlabBranch := range gitlabBranches {
			if g.allBranches {
				branches = append(branches, *gitlabBranch)
			} else if gitlabBranch.Name == repo.Branch || (repo.Branch == "" && gitlabBranch.Default) {
				return []gitlab.Branch{*gitlabBranch}, nil
			}
		}

		page, _ = gitlab.WithNext(resp)
		if page == nil {
			break
		}
	}
	if !g.allBranches && repo.Branch == "" && listedBranches {
		return nil, errors.New("repository has branches but no default branch could be identified")
	}
	return branches, nil
}
