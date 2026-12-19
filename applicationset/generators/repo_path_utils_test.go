package generators

import (
	"context"
	"fmt"
	"testing"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	argoprojiov1alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

func TestParseFileParams(t *testing.T) {
	defaultContent := []byte(`
foo:
  bar: baz
`)
	type args struct {
		filePath          string
		fileContent       []byte
		values            map[string]string
		useGoTemplate     bool
		goTemplateOptions []string
		pathParamPrefix   string
		repo              *repoMetadata
	}
	repo := &repoMetadata{RepoURL: "https://github.com/example/repo.git", Revision: "main"}
	tests := []struct {
		name    string
		args    args
		want    []map[string]any
		wantErr bool
	}{
		{
			name: "empty file returns path parameters",
			args: args{
				filePath:      "path/dir/file_name.yaml",
				fileContent:   []byte(""),
				values:        map[string]string{},
				useGoTemplate: false,
			},
			want: []map[string]any{
				{
					"path":                    "path/dir",
					"path.basename":           "dir",
					"path.filename":           "file_name.yaml",
					"path.basenameNormalized": "dir",
					"path.filenameNormalized": "file-name.yaml",
					"path[0]":                 "path",
					"path[1]":                 "dir",
				},
			},
		},
		{
			name: "invalid json/yaml file returns error",
			args: args{
				filePath:      "path/dir/file_name.yaml",
				fileContent:   []byte("this is not json or yaml"),
				values:        map[string]string{},
				useGoTemplate: false,
			},
			wantErr: true,
		},
		{
			name: "file parameters are added to params",
			args: args{
				filePath:      "path/dir/file_name.yaml",
				fileContent:   defaultContent,
				values:        map[string]string{},
				useGoTemplate: false,
			},
			want: []map[string]any{
				{
					"foo.bar":                 "baz",
					"path":                    "path/dir",
					"path.basename":           "dir",
					"path.filename":           "file_name.yaml",
					"path.basenameNormalized": "dir",
					"path.filenameNormalized": "file-name.yaml",
					"path[0]":                 "path",
					"path[1]":                 "dir",
				},
			},
		},
		{
			name: "path parameter are prefixed",
			args: args{
				filePath:        "path/dir/file_name.yaml",
				fileContent:     defaultContent,
				values:          map[string]string{},
				useGoTemplate:   false,
				pathParamPrefix: "myRepo",
			},
			want: []map[string]any{
				{
					"foo.bar":                        "baz",
					"myRepo.path":                    "path/dir",
					"myRepo.path.basename":           "dir",
					"myRepo.path.filename":           "file_name.yaml",
					"myRepo.path.basenameNormalized": "dir",
					"myRepo.path.filenameNormalized": "file-name.yaml",
					"myRepo.path[0]":                 "path",
					"myRepo.path[1]":                 "dir",
				},
			},
		},
		{
			name: "file parameters are added to params with go template",
			args: args{
				filePath:    "path/dir/file_name.yaml",
				fileContent: defaultContent,
				values: map[string]string{
					"somekey": "{{.path.basename}}",
				},
				useGoTemplate: true,
			},
			want: []map[string]any{
				{
					"values": map[string]string{
						"somekey": "dir",
					},
					"foo": map[string]any{
						"bar": "baz",
					},
					"path": map[string]any{
						"path":               "path/dir",
						"basename":           "dir",
						"filename":           "file_name.yaml",
						"basenameNormalized": "dir",
						"filenameNormalized": "file-name.yaml",
						"segments": []string{
							"path",
							"dir",
						},
					},
				},
			},
		},
		{
			name: "path parameter are prefixed with go template",
			args: args{
				filePath:        "path/dir/file_name.yaml",
				fileContent:     defaultContent,
				values:          map[string]string{},
				useGoTemplate:   true,
				pathParamPrefix: "myRepo",
			},
			want: []map[string]any{
				{
					"foo": map[string]any{
						"bar": "baz",
					},
					"myRepo": map[string]any{
						"path": map[string]any{
							"path":               "path/dir",
							"basename":           "dir",
							"filename":           "file_name.yaml",
							"basenameNormalized": "dir",
							"filenameNormalized": "file-name.yaml",
							"segments": []string{
								"path",
								"dir",
							},
						},
					},
				},
			},
		},
		{
			name: "path parameter are prefixed with go template and values",
			args: args{
				filePath:    "path/dir/file_name.yaml",
				fileContent: defaultContent,
				values: map[string]string{
					"somekey": "{{.myRepo.path.basename}}",
				},
				useGoTemplate:   true,
				pathParamPrefix: "myRepo",
			},
			want: []map[string]any{
				{
					"foo": map[string]any{
						"bar": "baz",
					},
					"myRepo": map[string]any{
						"path": map[string]any{
							"path":               "path/dir",
							"basename":           "dir",
							"filename":           "file_name.yaml",
							"basenameNormalized": "dir",
							"filenameNormalized": "file-name.yaml",
							"segments": []string{
								"path",
								"dir",
							},
						},
					},
					"values": map[string]string{
						"somekey": "dir",
					},
				},
			},
		},
		{
			name: "repository parameters are added to params",
			args: args{
				filePath:    "path/dir/file_name.yaml",
				fileContent: defaultContent,
				values:      map[string]string{},
				repo:        repo,
			},
			want: []map[string]any{
				{
					"foo.bar":                 "baz",
					"path":                    "path/dir",
					"path.basename":           "dir",
					"path.filename":           "file_name.yaml",
					"path.basenameNormalized": "dir",
					"path.filenameNormalized": "file-name.yaml",
					"path.repoURL":            "https://github.com/example/repo.git",
					"path.revision":           "main",
					"path[0]":                 "path",
					"path[1]":                 "dir",
				},
			},
		},
		{
			name: "repository parameters are prefixed",
			args: args{
				filePath:        "path/dir/file_name.yaml",
				fileContent:     defaultContent,
				values:          map[string]string{},
				pathParamPrefix: "myRepo",
				repo:            repo,
			},
			want: []map[string]any{
				{
					"foo.bar":                        "baz",
					"myRepo.path":                    "path/dir",
					"myRepo.path.basename":           "dir",
					"myRepo.path.filename":           "file_name.yaml",
					"myRepo.path.basenameNormalized": "dir",
					"myRepo.path.filenameNormalized": "file-name.yaml",
					"myRepo.path.repoURL":            "https://github.com/example/repo.git",
					"myRepo.path.revision":           "main",
					"myRepo.path[0]":                 "path",
					"myRepo.path[1]":                 "dir",
				},
			},
		},
		{
			name: "repository parameters are added to params with go template",
			args: args{
				filePath:    "path/dir/file_name.yaml",
				fileContent: defaultContent,
				values: map[string]string{
					"somekey": "{{.path.repoURL}}@{{.path.revision}}",
				},
				useGoTemplate: true,
				repo:          repo,
			},
			want: []map[string]any{
				{
					"foo": map[string]any{
						"bar": "baz",
					},
					"path": map[string]any{
						"path":               "path/dir",
						"basename":           "dir",
						"filename":           "file_name.yaml",
						"basenameNormalized": "dir",
						"filenameNormalized": "file-name.yaml",
						"repoURL":            "https://github.com/example/repo.git",
						"revision":           "main",
						"segments": []string{
							"path",
							"dir",
						},
					},
					"values": map[string]string{
						"somekey": "https://github.com/example/repo.git@main",
					},
				},
			},
		},
		{
			name: "repository parameters are prefixed with go template",
			args: args{
				filePath:        "path/dir/file_name.yaml",
				fileContent:     defaultContent,
				values:          map[string]string{},
				useGoTemplate:   true,
				pathParamPrefix: "myRepo",
				repo:            repo,
			},
			want: []map[string]any{
				{
					"foo": map[string]any{
						"bar": "baz",
					},
					"myRepo": map[string]any{
						"path": map[string]any{
							"path":               "path/dir",
							"basename":           "dir",
							"filename":           "file_name.yaml",
							"basenameNormalized": "dir",
							"filenameNormalized": "file-name.yaml",
							"repoURL":            "https://github.com/example/repo.git",
							"revision":           "main",
							"segments": []string{
								"path",
								"dir",
							},
						},
					},
				},
			},
		},
		{
			// values live under the separate "values.*" namespace, so values named
			// repoURL/revision never collide with the generator's path parameters.
			name: "values named repoURL and revision are kept alongside the repository parameters",
			args: args{
				filePath:    "path/dir/file_name.yaml",
				fileContent: defaultContent,
				values: map[string]string{
					"repoURL":  "user-supplied-repo-url",
					"revision": "user-supplied-revision",
				},
				repo: repo,
			},
			want: []map[string]any{
				{
					"foo.bar":                 "baz",
					"path":                    "path/dir",
					"path.basename":           "dir",
					"path.filename":           "file_name.yaml",
					"path.basenameNormalized": "dir",
					"path.filenameNormalized": "file-name.yaml",
					"path.repoURL":            "https://github.com/example/repo.git",
					"path.revision":           "main",
					"path[0]":                 "path",
					"path[1]":                 "dir",
					"values.repoURL":          "user-supplied-repo-url",
					"values.revision":         "user-supplied-revision",
				},
			},
		},
		{
			// Before path.repoURL and path.revision existed, a file containing them under
			// "path" was flattened to the same keys. Those values must not be overwritten.
			name: "repository parameters defined in the file content are kept",
			args: args{
				filePath: "path/dir/file_name.yaml",
				fileContent: []byte(`
path:
  repoURL: file-repo-url
  revision: file-revision
`),
				values: map[string]string{},
				repo:   repo,
			},
			want: []map[string]any{
				{
					"path":                    "path/dir",
					"path.basename":           "dir",
					"path.filename":           "file_name.yaml",
					"path.basenameNormalized": "dir",
					"path.filenameNormalized": "file-name.yaml",
					"path.repoURL":            "file-repo-url",
					"path.revision":           "file-revision",
					"path[0]":                 "path",
					"path[1]":                 "dir",
				},
			},
		},
		{
			name: "prefixed repository parameters defined in the file content are kept",
			args: args{
				filePath: "path/dir/file_name.yaml",
				fileContent: []byte(`
myRepo:
  path:
    revision: file-revision
`),
				values:          map[string]string{},
				pathParamPrefix: "myRepo",
				repo:            repo,
			},
			want: []map[string]any{
				{
					"myRepo.path":                    "path/dir",
					"myRepo.path.basename":           "dir",
					"myRepo.path.filename":           "file_name.yaml",
					"myRepo.path.basenameNormalized": "dir",
					"myRepo.path.filenameNormalized": "file-name.yaml",
					"myRepo.path.repoURL":            "https://github.com/example/repo.git",
					"myRepo.path.revision":           "file-revision",
					"myRepo.path[0]":                 "path",
					"myRepo.path[1]":                 "dir",
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params, err := parseFileParams(tt.args.filePath, tt.args.fileContent, tt.args.pathParamPrefix, tt.args.repo, tt.args.values, tt.args.useGoTemplate, tt.args.goTemplateOptions)
			if tt.wantErr {
				assert.Error(t, err, "GitGenerator.parseFileParams()")
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.want, params)
			}
		})
	}
}

func TestFilterPaths(t *testing.T) {
	tests := []struct {
		name        string
		directories []pathPattern
		allPaths    []string
		expected    []string
	}{
		{
			name:        "single wildcard matches all top-level",
			directories: []pathPattern{{Path: "*"}},
			allPaths:    []string{"app1", "app2", "p1/app3"},
			expected:    []string{"app1", "app2"},
		},
		{
			name:        "nested wildcard",
			directories: []pathPattern{{Path: "p1/*"}},
			allPaths:    []string{"app1", "p1/app2", "p1/p2/app3"},
			expected:    []string{"p1/app2"},
		},
		{
			name:        "exclude pattern",
			directories: []pathPattern{{Path: "*"}, {Path: "app1", Exclude: true}},
			allPaths:    []string{"app1", "app2", "app3"},
			expected:    []string{"app2", "app3"},
		},
		{
			name:        "exclude takes precedence",
			directories: []pathPattern{{Path: "*"}, {Path: "*/*"}, {Path: "p1/*", Exclude: true}},
			allPaths:    []string{"app1", "p1/app2", "p2/app3"},
			expected:    []string{"app1", "p2/app3"},
		},
		{
			name:        "multiple patterns with exclusions",
			directories: []pathPattern{{Path: "*/prod"}, {Path: "*/staging"}, {Path: "old/*", Exclude: true}},
			allPaths:    []string{"cluster1/prod", "cluster1/staging", "cluster2/prod", "old/prod", "old/staging"},
			expected:    []string{"cluster1/prod", "cluster1/staging", "cluster2/prod"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := filterPaths(tt.directories, tt.allPaths)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestBuildPathParameters(t *testing.T) {
	tests := []struct {
		name            string
		appPath         string
		pathParamPrefix string
		repo            *repoMetadata
		useGoTemplate   bool
		expected        map[string]any
	}{
		{
			name:            "flat parameters without prefix",
			appPath:         "p1/p2/app",
			pathParamPrefix: "",
			useGoTemplate:   false,
			expected: map[string]any{
				"path":                    "p1/p2/app",
				"path.basename":           "app",
				"path.basenameNormalized": "app",
				"path[0]":                 "p1",
				"path[1]":                 "p2",
				"path[2]":                 "app",
			},
		},
		{
			name:            "flat parameters with prefix",
			appPath:         "app1",
			pathParamPrefix: "myRepo",
			useGoTemplate:   false,
			expected: map[string]any{
				"myRepo.path":                    "app1",
				"myRepo.path.basename":           "app1",
				"myRepo.path.basenameNormalized": "app1",
				"myRepo.path[0]":                 "app1",
			},
		},
		{
			name:            "go template without prefix",
			appPath:         "p1/app",
			pathParamPrefix: "",
			useGoTemplate:   true,
			expected: map[string]any{
				"path": map[string]any{
					"path":               "p1/app",
					"basename":           "app",
					"basenameNormalized": "app",
					"segments":           []string{"p1", "app"},
				},
			},
		},
		{
			name:            "go template with prefix",
			appPath:         "app_name",
			pathParamPrefix: "myRepo",
			useGoTemplate:   true,
			expected: map[string]any{
				"myRepo": map[string]any{
					"path": map[string]any{
						"path":               "app_name",
						"basename":           "app_name",
						"basenameNormalized": "app-name",
						"segments":           []string{"app_name"},
					},
				},
			},
		},
		{
			name:    "flat parameters with repository metadata",
			appPath: "p1/app",
			repo:    &repoMetadata{RepoURL: "https://github.com/example/repo.git", Revision: "main"},
			expected: map[string]any{
				"path":                    "p1/app",
				"path.basename":           "app",
				"path.basenameNormalized": "app",
				"path.repoURL":            "https://github.com/example/repo.git",
				"path.revision":           "main",
				"path[0]":                 "p1",
				"path[1]":                 "app",
			},
		},
		{
			name:          "go template with repository metadata",
			appPath:       "p1/app",
			repo:          &repoMetadata{RepoURL: "https://github.com/example/repo.git", Revision: "main"},
			useGoTemplate: true,
			expected: map[string]any{
				"path": map[string]any{
					"path":               "p1/app",
					"basename":           "app",
					"basenameNormalized": "app",
					"repoURL":            "https://github.com/example/repo.git",
					"revision":           "main",
					"segments":           []string{"p1", "app"},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := buildPathParameters(tt.appPath, tt.pathParamPrefix, tt.repo, tt.useGoTemplate)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestGenerateParamsFromPaths(t *testing.T) {
	tests := []struct {
		name              string
		paths             []string
		pathParamPrefix   string
		values            map[string]string
		useGoTemplate     bool
		goTemplateOptions []string
		expected          []map[string]any
		wantErr           bool
	}{
		{
			name:            "multiple paths flat",
			paths:           []string{"app1", "app2"},
			pathParamPrefix: "",
			values:          nil,
			useGoTemplate:   false,
			expected: []map[string]any{
				{
					"path":                    "app1",
					"path.basename":           "app1",
					"path.basenameNormalized": "app1",
					"path[0]":                 "app1",
				},
				{
					"path":                    "app2",
					"path.basename":           "app2",
					"path.basenameNormalized": "app2",
					"path[0]":                 "app2",
				},
			},
		},
		{
			name:            "paths with values interpolation",
			paths:           []string{"env/prod", "env/staging"},
			pathParamPrefix: "",
			values: map[string]string{
				"cluster": "{{ path[1] }}",
			},
			useGoTemplate: false,
			expected: []map[string]any{
				{
					"path":                    "env/prod",
					"path.basename":           "prod",
					"path.basenameNormalized": "prod",
					"path[0]":                 "env",
					"path[1]":                 "prod",
					"values.cluster":          "prod",
				},
				{
					"path":                    "env/staging",
					"path.basename":           "staging",
					"path.basenameNormalized": "staging",
					"path[0]":                 "env",
					"path[1]":                 "staging",
					"values.cluster":          "staging",
				},
			},
		},
		{
			name:            "go template mode",
			paths:           []string{"app1"},
			pathParamPrefix: "",
			values:          nil,
			useGoTemplate:   true,
			expected: []map[string]any{
				{
					"path": map[string]any{
						"path":               "app1",
						"basename":           "app1",
						"basenameNormalized": "app1",
						"segments":           []string{"app1"},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := generateParamsFromPaths(tt.paths, tt.pathParamPrefix, nil, tt.values, tt.useGoTemplate, tt.goTemplateOptions)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.expected, result)
			}
		})
	}
}

func TestResolveProjectName(t *testing.T) {
	tests := []struct {
		name     string
		project  string
		expected string
	}{
		{
			name:     "plain project name",
			project:  "my-project",
			expected: "my-project",
		},
		{
			name:     "templated project name returns empty",
			project:  "{{ .Values.project }}",
			expected: "",
		},
		{
			name:     "partial template returns empty",
			project:  "project-{{ .Values.env }}",
			expected: "",
		},
		{
			name:     "empty project name",
			project:  "",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := resolveProjectName(tt.project)
			assert.Equal(t, tt.expected, result)
		})
	}
}

type fakeDirectoryRepoSource struct {
	directories []string
}

func (f fakeDirectoryRepoSource) resolveSourceIntegrity(_ context.Context, _ *argoprojiov1alpha1.ApplicationSet, _ client.Client) (*argoprojiov1alpha1.SourceIntegrity, error) {
	return nil, nil
}

func (f fakeDirectoryRepoSource) listDirectories(_ context.Context, _, _, _ string, _ bool, _ *argoprojiov1alpha1.SourceIntegrity) ([]string, error) {
	return f.directories, nil
}

func (f fakeDirectoryRepoSource) getFiles(_ context.Context, _, _, _, _ string, _ bool, _ *argoprojiov1alpha1.SourceIntegrity) (map[string][]byte, error) {
	return nil, nil
}

func generateDirectoryParamsWithLogLevel(t *testing.T, level log.Level, directories []string) []*log.Entry {
	t.Helper()
	hook := logtest.NewGlobal()
	origLevel := log.GetLevel()
	log.SetLevel(level)
	t.Cleanup(func() {
		log.SetLevel(origLevel)
		log.StandardLogger().ReplaceHooks(log.LevelHooks{})
	})

	_, err := generateRepoSourceDirectoryParams(t.Context(), repoSourceCallParams{
		src:  fakeDirectoryRepoSource{directories: directories},
		kind: repoSourceKindGit,
		spec: repoSourceSpec{
			URL:         "https://example.com/monorepo.git",
			Revision:    "HEAD",
			Directories: []pathPattern{{Path: "*"}},
		},
	})
	require.NoError(t, err)
	return hook.AllEntries()
}

func entriesWithMessage(entries []*log.Entry, message string) []*log.Entry {
	var matching []*log.Entry
	for _, entry := range entries {
		if entry.Message == message {
			matching = append(matching, entry)
		}
	}
	return matching
}

func TestGenerateRepoSourceDirectoryParamsInfoLogListsAllPathsOfSmallRepos(t *testing.T) {
	entries := generateDirectoryParamsWithLogLevel(t, log.InfoLevel, []string{"app-a", "app-b", "app-c"})

	summaries := entriesWithMessage(entries, "applications result from the repo service")
	require.Len(t, summaries, 1)
	assert.Equal(t, log.InfoLevel, summaries[0].Level)
	assert.Equal(t, 3, summaries[0].Data["total"])
	assert.Equal(t, "https://example.com/monorepo.git", summaries[0].Data["repoURL"])
	assert.Equal(t, []string{"app-a", "app-b", "app-c"}, summaries[0].Data["paths"])
	assert.NotContains(t, summaries[0].Data, "allPaths")
}

func TestGenerateRepoSourceDirectoryParamsInfoLogListsOnlyFirstPathsOfLargeRepos(t *testing.T) {
	directories := make([]string, 0, 25)
	for i := range 25 {
		directories = append(directories, fmt.Sprintf("app-%02d", i))
	}

	entries := generateDirectoryParamsWithLogLevel(t, log.InfoLevel, directories)

	summaries := entriesWithMessage(entries, "applications result from the repo service")
	require.Len(t, summaries, 1)
	assert.Equal(t, 25, summaries[0].Data["total"])
	assert.Equal(t, directories[:10], summaries[0].Data["paths"])
	assert.NotContains(t, summaries[0].Data, "allPaths")
}

func TestGenerateRepoSourceDirectoryParamsDebugLogIncludesDirectoryList(t *testing.T) {
	entries := generateDirectoryParamsWithLogLevel(t, log.DebugLevel, []string{"app-a", "app-b", "app-c"})

	var allPaths []any
	for _, entry := range entries {
		if paths, ok := entry.Data["allPaths"]; ok {
			assert.Equal(t, log.DebugLevel, entry.Level)
			allPaths = append(allPaths, paths)
		}
	}
	assert.Equal(t, []any{[]string{"app-a", "app-b", "app-c"}}, allPaths)
}
