package generators

import (
	"context"
	"fmt"
	"maps"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/jeremywohl/flatten"
	log "github.com/sirupsen/logrus"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-cd/v3/applicationset/utils"
	argoprojiov1alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

// repoSourceKind identifies the type of repository source backing a generator.
type repoSourceKind string

const (
	repoSourceKindGit repoSourceKind = "git"
	repoSourceKindOCI repoSourceKind = "oci"
)

// pathPattern is an include/exclude path rule for directory or file matching.
type pathPattern struct {
	Path    string
	Exclude bool
}

// repoSourceSpec holds the per-call configuration shared by the Git and OCI generators.
type repoSourceSpec struct {
	URL             string
	Revision        string
	PathParamPrefix string
	Values          map[string]string
	Directories     []pathPattern
	Files           []pathPattern
}

// repoMetadata is the repository information exposed to templates as path.repoURL and
// path.revision. Only the Git generator exposes it; it is nil for the other sources.
type repoMetadata struct {
	RepoURL  string
	Revision string
}

// repoSource is implemented by GitGenerator and OciGenerator to back the shared directory/file traversal logic.
type repoSource interface {
	// resolveSourceIntegrity returns the source-integrity policy for the generator's AppProject,
	// or nil if the backend doesn't support signing.
	resolveSourceIntegrity(ctx context.Context, appSet *argoprojiov1alpha1.ApplicationSet, client client.Client) (*argoprojiov1alpha1.SourceIntegrity, error)

	listDirectories(ctx context.Context, repoURL, revision, project string, noRevisionCache bool, sourceIntegrity *argoprojiov1alpha1.SourceIntegrity) ([]string, error)
	getFiles(ctx context.Context, repoURL, revision, project, pattern string, noRevisionCache bool, sourceIntegrity *argoprojiov1alpha1.SourceIntegrity) (map[string][]byte, error)
}

// repoSourceCallParams bundles parameters for generateRepoSourceDirectoryParams and generateRepoSourceFileParams.
type repoSourceCallParams struct {
	src               repoSource
	kind              repoSourceKind
	spec              repoSourceSpec
	project           string
	noRevisionCache   bool
	sourceIntegrity   *argoprojiov1alpha1.SourceIntegrity
	useGoTemplate     bool
	goTemplateOptions []string
}

// repoMetadata returns the repository information to expose as template parameters,
// or nil when the source kind does not expose it.
func (p repoSourceCallParams) repoMetadata() *repoMetadata {
	if p.kind != repoSourceKindGit {
		return nil
	}
	return &repoMetadata{RepoURL: p.spec.URL, Revision: p.spec.Revision}
}

// filterPaths filters paths based on directory inclusion/exclusion rules.
//
// No path normalization is applied here. Path-traversal protection
// (e.g. rejecting leading `..`) is applied in the repo-server.
func filterPaths(dirs []pathPattern, allPaths []string) []string {
	var res []string
	for _, appPath := range allPaths {
		appInclude := false
		appExclude := false
		for _, dir := range dirs {
			match, err := path.Match(dir.Path, appPath)
			if err != nil {
				log.WithError(err).
					WithField("requestedPath", dir.Path).
					WithField("appPath", appPath).
					Error("error while matching appPath to requestedPath")
				continue
			}
			if match && !dir.Exclude {
				appInclude = true
			}
			if match && dir.Exclude {
				appExclude = true
			}
		}
		// Whenever there is a path with exclude: true it won't be included, even if it is included in a different path pattern
		if appInclude && !appExclude {
			res = append(res, appPath)
		}
	}
	return res
}

// generateParamsFromPaths generates parameter maps from a list of paths.
// This is common logic shared between Git and OCI generators for directory-based generation.
func generateParamsFromPaths(
	paths []string,
	pathParamPrefix string,
	repo *repoMetadata,
	values map[string]string,
	useGoTemplate bool,
	goTemplateOptions []string,
) (
	[]map[string]any, error,
) {
	res := make([]map[string]any, len(paths))
	for i, appPath := range paths {
		params := buildPathParameters(appPath, pathParamPrefix, repo, useGoTemplate)

		err := appendTemplatedValues(values, params, useGoTemplate, goTemplateOptions)
		if err != nil {
			return nil, fmt.Errorf("failed to append templated values: %w", err)
		}

		res[i] = params
	}

	return res, nil
}

// buildPathParameters creates parameter map from a single path.
// Handles both Go template and flat parameter styles.
func buildPathParameters(appPath, pathParamPrefix string, repo *repoMetadata, useGoTemplate bool) map[string]any {
	params := make(map[string]any, 5)

	if useGoTemplate {
		paramPath := map[string]any{}
		paramPath["path"] = appPath
		paramPath["basename"] = path.Base(appPath)
		paramPath["basenameNormalized"] = utils.SanitizeName(path.Base(appPath))
		paramPath["segments"] = strings.Split(paramPath["path"].(string), "/")
		if repo != nil {
			paramPath["repoURL"] = repo.RepoURL
			paramPath["revision"] = repo.Revision
		}
		if pathParamPrefix != "" {
			params[pathParamPrefix] = map[string]any{"path": paramPath}
		} else {
			params["path"] = paramPath
		}
	} else {
		pathParamName := "path"
		if pathParamPrefix != "" {
			pathParamName = pathParamPrefix + "." + pathParamName
		}
		params[pathParamName] = appPath
		params[pathParamName+".basename"] = path.Base(appPath)
		params[pathParamName+".basenameNormalized"] = utils.SanitizeName(path.Base(appPath))
		if repo != nil {
			params[pathParamName+".repoURL"] = repo.RepoURL
			params[pathParamName+".revision"] = repo.Revision
		}
		for k, v := range strings.Split(params[pathParamName].(string), "/") {
			if v != "" {
				params[pathParamName+"["+strconv.Itoa(k)+"]"] = v
			}
		}
	}

	return params
}

// parseFileParams parses a YAML/JSON file and generates parameter maps.
// This is common logic shared between Git and OCI generators for file-based generation.
func parseFileParams(
	filePath string,
	fileContent []byte,
	pathParamPrefix string,
	repo *repoMetadata,
	values map[string]string,
	useGoTemplate bool,
	goTemplateOptions []string,
) (
	[]map[string]any,
	error,
) {
	objectsFound := []map[string]any{}

	// First, we attempt to parse as a single object.
	// This will also succeed for empty files.
	singleObj := map[string]any{}
	err := yaml.Unmarshal(fileContent, &singleObj)
	if err == nil {
		objectsFound = append(objectsFound, singleObj)
	} else {
		// If unable to parse as an object, try to parse as an array
		err = yaml.Unmarshal(fileContent, &objectsFound)
		if err != nil {
			return nil, fmt.Errorf("unable to parse file: %w", err)
		}
	}

	res := []map[string]any{}

	for _, objectFound := range objectsFound {
		params := map[string]any{}

		if useGoTemplate {
			maps.Copy(params, objectFound)

			paramPath := map[string]any{}
			paramPath["path"] = path.Dir(filePath)
			paramPath["basename"] = path.Base(paramPath["path"].(string))
			paramPath["filename"] = path.Base(filePath)
			paramPath["basenameNormalized"] = utils.SanitizeName(path.Base(paramPath["path"].(string)))
			paramPath["filenameNormalized"] = utils.SanitizeName(path.Base(paramPath["filename"].(string)))
			paramPath["segments"] = strings.Split(paramPath["path"].(string), "/")
			if repo != nil {
				paramPath["repoURL"] = repo.RepoURL
				paramPath["revision"] = repo.Revision
			}

			if pathParamPrefix != "" {
				params[pathParamPrefix] = map[string]any{"path": paramPath}
			} else {
				params["path"] = paramPath
			}
		} else {
			flat, err := flatten.Flatten(objectFound, "", flatten.DotStyle)
			if err != nil {
				return nil, fmt.Errorf("error flattening object: %w", err)
			}
			for k, v := range flat {
				params[k] = fmt.Sprintf("%v", v)
			}

			pathParamName := "path"
			if pathParamPrefix != "" {
				pathParamName = pathParamPrefix + "." + pathParamName
			}
			params[pathParamName] = path.Dir(filePath)
			params[pathParamName+".basename"] = path.Base(params[pathParamName].(string))
			params[pathParamName+".filename"] = path.Base(filePath)
			params[pathParamName+".basenameNormalized"] = utils.SanitizeName(path.Base(params[pathParamName].(string)))
			params[pathParamName+".filenameNormalized"] = utils.SanitizeName(path.Base(params[pathParamName+".filename"].(string)))
			if repo != nil {
				setRepoParamUnlessDefinedInFile(params, pathParamName+".repoURL", repo.RepoURL, filePath)
				setRepoParamUnlessDefinedInFile(params, pathParamName+".revision", repo.Revision, filePath)
			}
			for k, v := range strings.Split(params[pathParamName].(string), "/") {
				if v != "" {
					params[pathParamName+"["+strconv.Itoa(k)+"]"] = v
				}
			}
		}

		err := appendTemplatedValues(values, params, useGoTemplate, goTemplateOptions)
		if err != nil {
			return nil, fmt.Errorf("failed to append templated values: %w", err)
		}

		res = append(res, params)
	}

	return res, nil
}

// setRepoParamUnlessDefinedInFile sets a repository parameter in flat (non-Go-template) mode
// without overwriting a value of the same name that came from the file content. Before
// path.repoURL and path.revision existed, a file containing `path: {repoURL: ...}` was
// flattened to the same key, and ApplicationSets referencing it must keep their value.
func setRepoParamUnlessDefinedInFile(params map[string]any, key, value, filePath string) {
	if existing, ok := params[key]; ok {
		log.WithFields(log.Fields{
			"file":      filePath,
			"parameter": key,
		}).Warnf("file defines the generator parameter %q; keeping the file's value %q instead of %q", key, existing, value)
		return
	}
	params[key] = value
}

// resolveProjectName resolves a project name whether templated or not
func resolveProjectName(project string) string {
	if strings.Contains(project, "{{") {
		return ""
	}

	return project
}

// generateRepoSourceParams resolves source integrity and dispatches to directory or file-based generation.
func generateRepoSourceParams(ctx context.Context, src repoSource, kind repoSourceKind, spec repoSourceSpec, appSet *argoprojiov1alpha1.ApplicationSet, client client.Client) ([]map[string]any, error) {
	noRevisionCache := appSet.RefreshRequired()

	sourceIntegrity, err := src.resolveSourceIntegrity(ctx, appSet, client)
	if err != nil {
		return nil, err
	}

	project := resolveProjectName(appSet.Spec.Template.Spec.Project)

	// When both directories and files are specified, directories takes precedence and
	// files is silently ignored. This matches the existing GitGenerator behavior.
	if len(spec.Directories) != 0 && len(spec.Files) != 0 {
		log.Warn("both 'directories' and 'files' are set in the generator spec; 'directories' takes precedence and 'files' will be ignored")
	}

	params := repoSourceCallParams{
		src:               src,
		kind:              kind,
		spec:              spec,
		project:           project,
		noRevisionCache:   noRevisionCache,
		sourceIntegrity:   sourceIntegrity,
		useGoTemplate:     appSet.Spec.GoTemplate,
		goTemplateOptions: appSet.Spec.GoTemplateOptions,
	}

	var res []map[string]any
	switch {
	case len(spec.Directories) != 0:
		res, err = generateRepoSourceDirectoryParams(ctx, params)
	case len(spec.Files) != 0:
		res, err = generateRepoSourceFileParams(ctx, params)
	default:
		return nil, ErrEmptyAppSetGenerator
	}
	if err != nil {
		return nil, fmt.Errorf("error generating params from %s: %w", kind, err)
	}

	return res, nil
}

// maxPathsInInfoLog caps how many directories are listed in the info level log entry, so that
// repositories with many directories do not produce huge log lines. All directories are logged at debug level.
const maxPathsInInfoLog = 10

// generateRepoSourceDirectoryParams lists directories from src, applies path filters, and returns parameter maps.
func generateRepoSourceDirectoryParams(ctx context.Context, params repoSourceCallParams) ([]map[string]any, error) {
	allPaths, err := params.src.listDirectories(ctx, params.spec.URL, params.spec.Revision, params.project, params.noRevisionCache, params.sourceIntegrity)
	if err != nil {
		return nil, fmt.Errorf("error getting directories from %s: %w", params.kind, err)
	}

	logCtx := log.WithFields(log.Fields{
		"paths":           allPaths[:min(len(allPaths), maxPathsInInfoLog)],
		"total":           len(allPaths),
		"repoURL":         params.spec.URL,
		"revision":        params.spec.Revision,
		"pathParamPrefix": params.spec.PathParamPrefix,
	})
	logCtx.Info("applications result from the repo service")
	logCtx.WithField("allPaths", allPaths).Debug("directories returned by the repo service")

	requestedApps := filterPaths(params.spec.Directories, allPaths)

	res, err := generateParamsFromPaths(requestedApps, params.spec.PathParamPrefix, params.repoMetadata(), params.spec.Values, params.useGoTemplate, params.goTemplateOptions)
	if err != nil {
		return nil, fmt.Errorf("error generating params from apps: %w", err)
	}

	return res, nil
}

// generateRepoSourceFileParams fetches files from src and parses each as YAML/JSON to produce parameter maps.
func generateRepoSourceFileParams(ctx context.Context, params repoSourceCallParams) ([]map[string]any, error) {
	fileContentMap := make(map[string][]byte)
	var includePatterns []string
	var excludePatterns []string

	for _, req := range params.spec.Files {
		if req.Exclude {
			excludePatterns = append(excludePatterns, req.Path)
		} else {
			includePatterns = append(includePatterns, req.Path)
		}
	}

	for _, includePattern := range includePatterns {
		retrievedFiles, err := params.src.getFiles(ctx, params.spec.URL, params.spec.Revision, params.project, includePattern, params.noRevisionCache, params.sourceIntegrity)
		if err != nil {
			return nil, err
		}
		maps.Copy(fileContentMap, retrievedFiles)
	}

	for _, excludePattern := range excludePatterns {
		matchingFiles, err := params.src.getFiles(ctx, params.spec.URL, params.spec.Revision, params.project, excludePattern, params.noRevisionCache, params.sourceIntegrity)
		if err != nil {
			return nil, err
		}
		for absPath := range matchingFiles {
			delete(fileContentMap, absPath)
		}
	}

	var filePaths []string
	for p := range fileContentMap {
		filePaths = append(filePaths, p)
	}
	sort.Strings(filePaths)

	var allParams []map[string]any
	for _, filePath := range filePaths {
		paramsFromFileArray, err := parseFileParams(filePath, fileContentMap[filePath], params.spec.PathParamPrefix, params.repoMetadata(), params.spec.Values, params.useGoTemplate, params.goTemplateOptions)
		if err != nil {
			return nil, fmt.Errorf("unable to process file '%s' from repository '%s': %w", filePath, params.spec.URL, err)
		}
		allParams = append(allParams, paramsFromFileArray...)
	}

	return allParams, nil
}
