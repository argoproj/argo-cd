package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	service "github.com/argoproj/argo-cd/v3/util/notification/argocd"

	"github.com/argoproj/argo-cd/v3/util/notification/expression/shared"

	"github.com/argoproj/notifications-engine/pkg/util/text"
	giturls "github.com/chainguard-dev/git-urls"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

var gitSuffix = regexp.MustCompile(`\.git$`)

func getApplication(obj *unstructured.Unstructured) (*v1alpha1.Application, error) {
	data, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	application := &v1alpha1.Application{}
	err = json.Unmarshal(data, application)
	if err != nil {
		return nil, err
	}
	return application, nil
}

func getAppDetails(un *unstructured.Unstructured, argocdService service.Service) (*shared.AppDetail, error) {
	app, err := getApplication(un)
	if err != nil {
		return nil, err
	}
	appDetail, err := argocdService.GetAppDetails(context.Background(), app)
	if err != nil {
		return nil, err
	}
	return appDetail, nil
}

func getCommitMetadata(commitSHA string, app *unstructured.Unstructured, argocdService service.Service) (*shared.CommitMetadata, error) {
	application, err := getApplication(app)
	if err != nil {
		return nil, err
	}
	// GetSource resolves the repo for single-source, multi-source and source hydrator
	// Applications. For the source hydrator it is the sync source's repo, which is the
	// dry source's repo unless syncSource.repoURL is set.
	repoURL := application.Spec.GetSource().RepoURL
	if repoURL == "" {
		return nil, errors.New("failed to get application source repo URL")
	}
	meta, err := argocdService.GetCommitMetadata(context.Background(), repoURL, commitSHA, application.Spec.GetProject())
	if err != nil {
		return nil, err
	}
	return meta, nil
}

func getOCIMetadata(revision string, sourceIndex int, app *v1alpha1.Application, argocdService service.Service) (*v1alpha1.OCIMetadata, error) {
	sources := app.Spec.GetSources()
	if len(sources) == 0 {
		return nil, errors.New("application has no sources")
	}
	if sourceIndex < 0 || sourceIndex >= len(sources) {
		return nil, fmt.Errorf("sourceIndex %d is out of range (application has %d source(s))", sourceIndex, len(sources))
	}
	src := sources[sourceIndex]
	return argocdService.GetOCIMetadata(context.Background(), src.RepoURL, revision, app.Spec.Project)
}

func FullNameByRepoURL(rawURL string) string {
	parsed, err := giturls.Parse(rawURL)
	if err != nil {
		panic(err)
	}

	path := gitSuffix.ReplaceAllString(parsed.Path, "")
	if pathParts := text.SplitRemoveEmpty(path, "/"); len(pathParts) >= 2 {
		return strings.Join(pathParts[:2], "/")
	}

	return path
}

func repoURLToHTTPS(rawURL string) string {
	parsed, err := giturls.Parse(rawURL)
	if err != nil {
		panic(err)
	}
	parsed.Scheme = "https"
	parsed.User = nil
	return parsed.String()
}

func NewExprs(argocdService service.Service, app *unstructured.Unstructured) map[string]any {
	return map[string]any{
		"RepoURLToHTTPS":    repoURLToHTTPS,
		"FullNameByRepoURL": FullNameByRepoURL,
		"QueryEscape":       url.QueryEscape,
		"GetCommitMetadata": func(commitSHA string) any {
			meta, err := getCommitMetadata(commitSHA, app, argocdService)
			if err != nil {
				panic(err)
			}

			return *meta
		},
		"GetAppDetails": func() any {
			appDetails, err := getAppDetails(app, argocdService)
			if err != nil {
				panic(err)
			}

			return *appDetails
		},
		"GetOCIMetadata": func(revision string, sourceIndexArg ...int) any {
			if revision == "" {
				panic(errors.New("revision must not be empty"))
			}
			if len(sourceIndexArg) > 1 {
				panic(fmt.Errorf("GetOCIMetadata accepts at most one optional sourceIndex argument, got %d", len(sourceIndexArg)))
			}
			sourceIndex := 0
			if len(sourceIndexArg) == 1 {
				sourceIndex = sourceIndexArg[0]
			}
			typedApp, err := getApplication(app)
			if err != nil {
				panic(err)
			}
			meta, err := getOCIMetadata(revision, sourceIndex, typedApp, argocdService)
			if err != nil {
				panic(err)
			}
			return *meta
		},
	}
}
