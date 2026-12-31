package commit

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-cd/v3/commitserver/apiclient"
	"github.com/argoproj/argo-cd/v3/common"
	appsv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/git"
	gitmocks "github.com/argoproj/argo-cd/v3/util/git/mocks"
	"github.com/argoproj/argo-cd/v3/util/hydrator"
	"github.com/argoproj/argo-cd/v3/util/settings"
)

// tempRoot creates a temporary directory and returns an os.Root object for it.
// We use this instead of t.TempDir() because OSX does weird things with temp directories, and it triggers
// the os.Root protections.
func tempRoot(t *testing.T) *os.Root {
	t.Helper()

	dir, err := os.MkdirTemp(".", "")
	require.NoError(t, err)
	t.Cleanup(func() {
		err := os.RemoveAll(dir)
		require.NoError(t, err)
	})
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() {
		err := root.Close()
		require.NoError(t, err)
	})
	return root
}

func TestWriteForPaths_WithInvalidHydrationFormat(t *testing.T) {
	t.Parallel()
	root := tempRoot(t)

	repoURL := "https://github.com/example/repo"
	drySha := "abc123"
	targetBranch := "environment/dev-next"
	paths := []*apiclient.PathDetails{
		{
			Path: "path1",
			Manifests: []*apiclient.HydratedManifestDetails{
				{ManifestJSON: `{"kind":"Pod","apiVersion":"v1","metadata":{"name":"test-pod","namespace":"test-ns"}}`},
			},
			Commands: []string{"command1", "command2"},
		},
		{
			Path: "path2",
			Manifests: []*apiclient.HydratedManifestDetails{
				{ManifestJSON: `{"kind":"Service","apiVersion":"v1","metadata":{"name":"test-service","namespace":"test-ns"}}`},
			},
			Commands: []string{"command3"},
		},
		{
			Path: "path3/nested",
			Manifests: []*apiclient.HydratedManifestDetails{
				{ManifestJSON: `{"kind":"Deployment","apiVersion":"apps/v1","metadata":{"name":"test-deployment"}}`},
			},
			Commands: []string{"command4"},
		},
	}

	now := metav1.NewTime(time.Now())
	metadata := &appsv1.RevisionMetadata{
		Author: "test-author",
		Date:   &now,
		Message: `test-message

Signed-off-by: Test User <test@example.com>
Argocd-reference-commit-sha: abc123
`,
		References: []appsv1.RevisionReference{
			{
				Commit: &appsv1.CommitMetadata{
					Author:  "test-code-author <test-email-author@example.com>",
					Date:    now.Format(time.RFC3339),
					Subject: "test-code-subject",
					SHA:     "test-code-sha",
					RepoURL: "https://example.com/test/repo.git",
				},
			},
		},
	}
	mockGitClient := gitmocks.NewClient(t)

	shouldCommit, err := WriteForPaths(t.Context(), root, repoURL, drySha, targetBranch, metadata, paths, mockGitClient, settings.DefaultManifestHydrationReadmeTemplate, "invalid hydration format")
	require.ErrorContains(t, err, "unknown hydrationFormat")
	require.False(t, shouldCommit)
}

func TestWriteForPaths_WithSplitHydrationFormat(t *testing.T) {
	t.Parallel()
	root := tempRoot(t)

	repoURL := "https://github.com/example/repo"
	drySha := "abc123"
	targetBranch := "environment/dev-next"
	tests := []struct {
		pathDetails            apiclient.PathDetails
		expectedOutputFilePath string
	}{
		{
			expectedOutputFilePath: "manifests/test-ns/v1/pod_test-pod.yaml",
			pathDetails: apiclient.PathDetails{
				Path: "path1",
				Manifests: []*apiclient.HydratedManifestDetails{
					{ManifestJSON: `{"kind":"Pod","apiVersion":"v1","metadata":{"name":"test-pod","namespace":"test-ns"}}`},
				},
				Commands: []string{"command1", "command2"},
			},
		},
		{
			expectedOutputFilePath: "manifests/test-ns/v1/service_test-service.yaml",
			pathDetails: apiclient.PathDetails{
				Path: "path2",
				Manifests: []*apiclient.HydratedManifestDetails{
					{ManifestJSON: `{"kind":"Service","apiVersion":"v1","metadata":{"name":"test-service","namespace":"test-ns"}}`},
				},
				Commands: []string{"command3"},
			},
		},
		{
			expectedOutputFilePath: "manifests/_unnamespaced/apps/v1/deployment_test-deployment.yaml",
			pathDetails: apiclient.PathDetails{
				Path: "path3/nested",
				Manifests: []*apiclient.HydratedManifestDetails{
					{ManifestJSON: `{"kind":"Deployment","apiVersion":"apps/v1","metadata":{"name":"test-deployment"}}`},
				},
				Commands: []string{"command4"},
			},
		},
		{
			expectedOutputFilePath: "manifests/_unnamespaced/rbac_authorization_k8s_io/v1/rolebinding_test-rolebinding.yaml",
			pathDetails: apiclient.PathDetails{
				Path: "path4",
				Manifests: []*apiclient.HydratedManifestDetails{
					{ManifestJSON: `{"kind":"RoleBinding","apiVersion":"rbac.authorization.k8s.io/v1","metadata":{"name":"test-rolebinding"}}`},
				},
				Commands: []string{"command5"},
			},
		},
		{
			expectedOutputFilePath: "manifests/test-ns/__/abc/v1/pod_test-pod.yaml",
			pathDetails: apiclient.PathDetails{
				Path: "path5",
				Manifests: []*apiclient.HydratedManifestDetails{
					{ManifestJSON: `{"kind":"Pod","apiVersion":"v1","metadata":{"name":"test-pod","namespace":"test-ns/../abc"}}`},
				},
				Commands: []string{"command1", "command2"},
			},
		},
		{
			expectedOutputFilePath: "manifests/test-ns/my_api_version/v1/abcdef_test-pod.yaml",
			pathDetails: apiclient.PathDetails{
				Path: "path6",
				Manifests: []*apiclient.HydratedManifestDetails{
					{ManifestJSON: `{"kind":"Abcdef","apiVersion":"my.api.version/v1","metadata":{"name":"test-pod","namespace":"test-ns"}}`},
				},
				Commands: []string{"command1", "command2"},
			},
		},
		{
			expectedOutputFilePath: "manifests/test-ns/__/my_api_version/abcdef_test-pod.yaml",
			pathDetails: apiclient.PathDetails{
				Path: "path7",
				Manifests: []*apiclient.HydratedManifestDetails{
					{ManifestJSON: `{"kind":"Abcdef","apiVersion":"../my.api.version","metadata":{"name":"test-pod","namespace":"test-ns"}}`},
				},
				Commands: []string{"command1", "command2"},
			},
		},
	}

	var paths []*apiclient.PathDetails
	for _, test := range tests {
		paths = append(paths, &test.pathDetails)
	}

	now := metav1.NewTime(time.Now())
	metadata := &appsv1.RevisionMetadata{
		Author: "test-author",
		Date:   &now,
		Message: `test-message

Signed-off-by: Test User <test@example.com>
Argocd-reference-commit-sha: abc123
`,
		References: []appsv1.RevisionReference{
			{
				Commit: &appsv1.CommitMetadata{
					Author:  "test-code-author <test-email-author@example.com>",
					Date:    now.Format(time.RFC3339),
					Subject: "test-code-subject",
					SHA:     "test-code-sha",
					RepoURL: "https://example.com/test/repo.git",
				},
			},
		},
	}
	mockGitClient := gitmocks.NewClient(t)
	mockGitClient.EXPECT().HasFileChanged(mock.Anything, mock.Anything).Return(true, nil).Times(len(tests))

	shouldCommit, err := WriteForPaths(t.Context(), root, repoURL, drySha, targetBranch, metadata, paths, mockGitClient, settings.DefaultManifestHydrationReadmeTemplate, common.HydrationFormatSplit)
	require.NoError(t, err)
	require.True(t, shouldCommit)

	// Check if the top-level hydrator.metadata exists and contains the repo URL and dry SHA
	topMetadataPath := filepath.Join(root.Name(), "hydrator.metadata")
	topMetadataBytes, err := os.ReadFile(topMetadataPath)
	require.NoError(t, err)

	var topMetadata hydrator.HydratorCommitMetadata
	err = json.Unmarshal(topMetadataBytes, &topMetadata)
	require.NoError(t, err)
	assert.Equal(t, repoURL, topMetadata.RepoURL)
	assert.Equal(t, drySha, topMetadata.DrySHA)
	assert.Equal(t, metadata.Author, topMetadata.Author)
	assert.Equal(t, "test-message", topMetadata.Subject)
	// The body should exclude the Argocd- trailers.
	assert.Equal(t, "Signed-off-by: Test User <test@example.com>\n", topMetadata.Body)
	assert.Equal(t, metadata.Date.Format(time.RFC3339), topMetadata.Date)
	assert.Equal(t, metadata.References, topMetadata.References)

	for _, tc := range tests {
		fullHydratePath := filepath.Join(root.Name(), tc.pathDetails.Path)

		// Check if each path directory exists
		assert.DirExists(t, fullHydratePath)

		// Check if each path contains a hydrator.metadata file and contains the repo URL
		metadataPath := path.Join(fullHydratePath, "hydrator.metadata")
		metadataBytes, err := os.ReadFile(metadataPath)
		require.NoError(t, err)

		var readMetadata hydrator.HydratorCommitMetadata
		err = json.Unmarshal(metadataBytes, &readMetadata)
		require.NoError(t, err)
		assert.Equal(t, repoURL, readMetadata.RepoURL)
		// Check if each path contains a README.md file and contains the repo URL
		readmePath := path.Join(fullHydratePath, "README.md")
		readmeBytes, err := os.ReadFile(readmePath)
		require.NoError(t, err)
		assert.Contains(t, string(readmeBytes), repoURL)

		// Check if each path contains a manifest.yaml file and contains the word kind
		manifestsPath := path.Join(fullHydratePath, "manifests")
		assert.DirExists(t, manifestsPath)

		for _, m := range tc.pathDetails.Manifests {
			metaObj := manifestMetadata{}
			err := json.Unmarshal([]byte(m.ManifestJSON), &metaObj)
			require.NoError(t, err)
			pathToManifest := filepath.Join(fullHydratePath, tc.expectedOutputFilePath)
			assert.FileExists(t, pathToManifest)
			manifestBytes, err := os.ReadFile(pathToManifest)
			require.NoError(t, err)
			assert.Contains(t, string(manifestBytes), "kind")
		}
	}
}

func TestWriteForPaths_WithSimpleHydrationFormat(t *testing.T) {
	t.Parallel()
	root := tempRoot(t)

	repoURL := "https://github.com/example/repo"
	drySha := "abc123"
	targetBranch := "environment/dev-next"
	paths := []*apiclient.PathDetails{
		{
			Path: "path1",
			Manifests: []*apiclient.HydratedManifestDetails{
				{ManifestJSON: `{"kind":"Pod","apiVersion":"v1"}`},
			},
			Commands: []string{"command1", "command2"},
		},
		{
			Path: "path2",
			Manifests: []*apiclient.HydratedManifestDetails{
				{ManifestJSON: `{"kind":"Service","apiVersion":"v1"}`},
			},
			Commands: []string{"command3"},
		},
		{
			Path: "path3/nested",
			Manifests: []*apiclient.HydratedManifestDetails{
				{ManifestJSON: `{"kind":"Deployment","apiVersion":"apps/v1"}`},
			},
			Commands: []string{"command4"},
		},
	}

	now := metav1.NewTime(time.Now())
	metadata := &appsv1.RevisionMetadata{
		Author: "test-author",
		Date:   &now,
		Message: `test-message

Signed-off-by: Test User <test@example.com>
Argocd-reference-commit-sha: abc123
`,
		References: []appsv1.RevisionReference{
			{
				Commit: &appsv1.CommitMetadata{
					Author:  "test-code-author <test-email-author@example.com>",
					Date:    now.Format(time.RFC3339),
					Subject: "test-code-subject",
					SHA:     "test-code-sha",
					RepoURL: "https://example.com/test/repo.git",
				},
			},
		},
	}
	mockGitClient := gitmocks.NewClient(t)
	mockGitClient.EXPECT().HasFileChanged(mock.Anything, mock.Anything).Return(true, nil).Times(len(paths))

	readmeTemplate := settings.DefaultManifestHydrationReadmeTemplate + `
DRY commit: {{ .Subject }} by {{ .Author }} at {{ .Date }}
{{ .Body }}Reference: {{ (index .References 0).Commit.SHA }}
`
	shouldCommit, err := WriteForPaths(t.Context(), root, repoURL, drySha, targetBranch, metadata, paths, mockGitClient, readmeTemplate, common.HydrationFormatSimple)
	require.NoError(t, err)
	require.True(t, shouldCommit)

	// Check if the top-level hydrator.metadata exists and contains the repo URL and dry SHA
	topMetadataPath := filepath.Join(root.Name(), "hydrator.metadata")
	topMetadataBytes, err := os.ReadFile(topMetadataPath)
	require.NoError(t, err)

	var topMetadata hydrator.HydratorCommitMetadata
	err = json.Unmarshal(topMetadataBytes, &topMetadata)
	require.NoError(t, err)
	assert.Equal(t, repoURL, topMetadata.RepoURL)
	assert.Equal(t, drySha, topMetadata.DrySHA)
	assert.Equal(t, metadata.Author, topMetadata.Author)
	assert.Equal(t, "test-message", topMetadata.Subject)
	// The body should exclude the Argocd- trailers.
	assert.Equal(t, "Signed-off-by: Test User <test@example.com>\n", topMetadata.Body)
	assert.Equal(t, metadata.Date.Format(time.RFC3339), topMetadata.Date)
	assert.Equal(t, metadata.References, topMetadata.References)
	assert.Equal(t, targetBranch, topMetadata.TargetBranch)
	wantReadmeMetadata := fmt.Sprintf("DRY commit: %s by %s at %s\n%sReference: %s\n",
		topMetadata.Subject, topMetadata.Author, topMetadata.Date, topMetadata.Body, metadata.References[0].Commit.SHA)

	for _, p := range paths {
		fullHydratePath := filepath.Join(root.Name(), p.Path)

		// Check if each path directory exists
		assert.DirExists(t, fullHydratePath)

		// Check if each path contains a hydrator.metadata file and contains the repo URL
		metadataPath := path.Join(fullHydratePath, "hydrator.metadata")
		metadataBytes, err := os.ReadFile(metadataPath)
		require.NoError(t, err)

		var readMetadata hydrator.HydratorCommitMetadata
		err = json.Unmarshal(metadataBytes, &readMetadata)
		require.NoError(t, err)
		wantMetadata := topMetadata
		wantMetadata.Commands = p.Commands
		assert.Equal(t, wantMetadata, readMetadata)
		// Check if each path's README contains the repo URL and DRY commit metadata.
		readmePath := path.Join(fullHydratePath, "README.md")
		readmeBytes, err := os.ReadFile(readmePath)
		require.NoError(t, err)
		assert.Contains(t, string(readmeBytes), repoURL)
		assert.Contains(t, string(readmeBytes), wantReadmeMetadata)

		// Check if each path contains a manifest.yaml file and contains the word kind
		manifestPath := path.Join(fullHydratePath, "manifest.yaml")
		manifestBytes, err := os.ReadFile(manifestPath)
		require.NoError(t, err)
		assert.Contains(t, string(manifestBytes), "kind")
	}
}

func TestWriteForPaths_ReadmeTemplateTargetBranch(t *testing.T) {
	t.Parallel()
	root := tempRoot(t)

	paths := []*apiclient.PathDetails{
		{
			Path: "path1",
			Manifests: []*apiclient.HydratedManifestDetails{
				{ManifestJSON: `{"kind":"Pod","apiVersion":"v1"}`},
			},
		},
	}
	mockGitClient := gitmocks.NewClient(t)
	mockGitClient.EXPECT().HasFileChanged(mock.Anything, mock.Anything).Return(true, nil).Once()

	shouldCommit, err := WriteForPaths(t.Context(), root, "https://github.com/example/repo", "abc123", "environment/dev-next", nil, paths, mockGitClient, "Hydrated to {{ .TargetBranch }}", common.HydrationFormatSimple)
	require.NoError(t, err)
	require.True(t, shouldCommit)

	readmeBytes, err := os.ReadFile(filepath.Join(root.Name(), "path1", "README.md"))
	require.NoError(t, err)
	assert.Equal(t, "Hydrated to environment/dev-next", string(readmeBytes))
}

func TestWriteForPaths_WithOneManifestMatchesExisting(t *testing.T) {
	t.Parallel()
	root := tempRoot(t)

	repoURL := "https://github.com/example/repo"
	drySha := "abc123"
	paths := []*apiclient.PathDetails{
		{
			Path: "path1",
			Manifests: []*apiclient.HydratedManifestDetails{
				{ManifestJSON: `{"kind":"Pod","apiVersion":"v1"}`},
			},
			Commands: []string{"command1", "command2"},
		},
		{
			Path: "path2",
			Manifests: []*apiclient.HydratedManifestDetails{
				{ManifestJSON: `{"kind":"Service","apiVersion":"v1"}`},
			},
			Commands: []string{"command3"},
		},
		{
			Path: "path3/nested",
			Manifests: []*apiclient.HydratedManifestDetails{
				{ManifestJSON: `{"kind":"Deployment","apiVersion":"apps/v1"}`},
			},
			Commands: []string{"command4"},
		},
	}

	now := metav1.NewTime(time.Now())
	metadata := &appsv1.RevisionMetadata{
		Author: "test-author",
		Date:   &now,
		Message: `test-message

Signed-off-by: Test User <test@example.com>
Argocd-reference-commit-sha: abc123
`,
		References: []appsv1.RevisionReference{
			{
				Commit: &appsv1.CommitMetadata{
					Author:  "test-code-author <test-email-author@example.com>",
					Date:    now.Format(time.RFC3339),
					Subject: "test-code-subject",
					SHA:     "test-code-sha",
					RepoURL: "https://example.com/test/repo.git",
				},
			},
		},
	}
	mockGitClient := gitmocks.NewClient(t)
	mockGitClient.EXPECT().HasFileChanged(mock.Anything, "path1").Return(true, nil).Once()
	mockGitClient.EXPECT().HasFileChanged(mock.Anything, "path2").Return(true, nil).Once()
	mockGitClient.EXPECT().HasFileChanged(mock.Anything, "path3/nested").Return(false, nil).Once()

	shouldCommit, err := WriteForPaths(t.Context(), root, repoURL, drySha, "", metadata, paths, mockGitClient, settings.DefaultManifestHydrationReadmeTemplate, common.HydrationFormatSimple)
	require.NoError(t, err)
	require.True(t, shouldCommit)

	// Check if the top-level hydrator.metadata exists and contains the repo URL and dry SHA
	topMetadataPath := filepath.Join(root.Name(), "hydrator.metadata")
	topMetadataBytes, err := os.ReadFile(topMetadataPath)
	require.NoError(t, err)

	var topMetadata hydrator.HydratorCommitMetadata
	err = json.Unmarshal(topMetadataBytes, &topMetadata)
	require.NoError(t, err)
	assert.Equal(t, repoURL, topMetadata.RepoURL)
	assert.Equal(t, drySha, topMetadata.DrySHA)
	assert.Equal(t, metadata.Author, topMetadata.Author)
	assert.Equal(t, "test-message", topMetadata.Subject)
	// The body should exclude the Argocd- trailers.
	assert.Equal(t, "Signed-off-by: Test User <test@example.com>\n", topMetadata.Body)
	assert.Equal(t, metadata.Date.Format(time.RFC3339), topMetadata.Date)
	assert.Equal(t, metadata.References, topMetadata.References)

	for _, p := range paths {
		fullHydratePath := filepath.Join(root.Name(), p.Path)
		if p.Path == "path3/nested" {
			assert.DirExists(t, fullHydratePath)
			manifestPath := path.Join(fullHydratePath, "manifest.yaml")
			_, err := os.ReadFile(manifestPath)
			require.NoError(t, err)
			continue
		}
		// Check if each path directory exists
		assert.DirExists(t, fullHydratePath)

		// Check if each path contains a hydrator.metadata file and contains the repo URL
		metadataPath := path.Join(fullHydratePath, "hydrator.metadata")
		metadataBytes, err := os.ReadFile(metadataPath)
		require.NoError(t, err)

		var readMetadata hydrator.HydratorCommitMetadata
		err = json.Unmarshal(metadataBytes, &readMetadata)
		require.NoError(t, err)
		assert.Equal(t, repoURL, readMetadata.RepoURL)
		// Check if each path contains a README.md file and contains the repo URL
		readmePath := path.Join(fullHydratePath, "README.md")
		readmeBytes, err := os.ReadFile(readmePath)
		require.NoError(t, err)
		assert.Contains(t, string(readmeBytes), repoURL)

		// Check if each path contains a manifest.yaml file and contains the word kind
		manifestPath := path.Join(fullHydratePath, "manifest.yaml")
		manifestBytes, err := os.ReadFile(manifestPath)
		require.NoError(t, err)
		assert.Contains(t, string(manifestBytes), "kind")
	}
}

func TestWriteMetadata(t *testing.T) {
	t.Parallel()
	root := tempRoot(t)

	metadata := hydrator.HydratorCommitMetadata{
		RepoURL: "https://github.com/example/repo",
		DrySHA:  "abc123",
	}

	err := writeMetadata(root, "", metadata)
	require.NoError(t, err)

	metadataPath := filepath.Join(root.Name(), "hydrator.metadata")
	metadataBytes, err := os.ReadFile(metadataPath)
	require.NoError(t, err)

	var readMetadata hydrator.HydratorCommitMetadata
	err = json.Unmarshal(metadataBytes, &readMetadata)
	require.NoError(t, err)
	assert.Equal(t, metadata, readMetadata)
}

func TestWriteReadme(t *testing.T) {
	t.Parallel()
	root := tempRoot(t)

	randomData := make([]byte, 32)
	_, err := rand.Read(randomData)
	require.NoError(t, err)
	hash := sha256.Sum256(randomData)
	sha := hex.EncodeToString(hash[:])

	metadata := hydrator.HydratorCommitMetadata{
		RepoURL: "https://github.com/example/repo",
		DrySHA:  "abc123",
		References: []appsv1.RevisionReference{
			{
				Commit: &appsv1.CommitMetadata{
					Author:  "test-code-author <test@example.com>",
					Date:    time.Now().Format(time.RFC3339),
					Subject: "test-code-subject",
					SHA:     sha,
					RepoURL: "https://example.com/test/repo.git",
				},
			},
		},
	}

	err = writeReadme(root, "", metadata, settings.DefaultManifestHydrationReadmeTemplate)
	require.NoError(t, err)

	readmePath := filepath.Join(root.Name(), "README.md")
	readmeBytes, err := os.ReadFile(readmePath)
	require.NoError(t, err)
	assert.Equal(t, `# Manifest Hydration

To hydrate the manifests in this repository, run the following commands:

`+"```shell"+`
git clone https://github.com/example/repo
# cd into the cloned directory
git checkout abc123
`+"```"+fmt.Sprintf(`
## References

* [%s](https://example.com/test/repo.git): test-code-subject (test-code-author <test@example.com>)
`, sha[:7]), string(readmeBytes))
}

func TestWriteManifests(t *testing.T) {
	t.Parallel()
	root := tempRoot(t)

	manifests := []*apiclient.HydratedManifestDetails{
		{ManifestJSON: `{"kind":"Pod","apiVersion":"v1"}`},
	}

	err := writeManifests(root, "", manifests)
	require.NoError(t, err)

	manifestPath := path.Join(root.Name(), "manifest.yaml")
	manifestBytes, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	assert.Contains(t, string(manifestBytes), "kind")
}

func TestWriteGitAttributes(t *testing.T) {
	t.Parallel()
	root := tempRoot(t)

	err := writeGitAttributes(root)
	require.NoError(t, err)

	gitAttributesPath := filepath.Join(root.Name(), ".gitattributes")
	gitAttributesBytes, err := os.ReadFile(gitAttributesPath)
	require.NoError(t, err)
	assert.Contains(t, string(gitAttributesBytes), "README.md linguist-generated=true")
	assert.Contains(t, string(gitAttributesBytes), "hydrator.metadata linguist-generated=true")
}

func TestWriteGitAttributes_MatchesAllDepths(t *testing.T) {
	t.Parallel()
	root := tempRoot(t)

	err := writeGitAttributes(root)
	require.NoError(t, err)

	// The gitattributes pattern needs to match files at all depths:
	// - hydrator.metadata (root level)
	// - path1/hydrator.metadata (one level deep)
	// - path1/nested/deep/hydrator.metadata (multiple levels deep)
	// Same for README.md files
	//
	// The pattern "**/hydrator.metadata" matches at any depth including root
	// The pattern "*/hydrator.metadata" only matches exactly one directory level deep

	// Test actual Git behavior using git check-attr
	// Initialize a git repo
	ctx := t.Context()
	repoPath := root.Name()
	cmd := exec.CommandContext(ctx, "git", "init")
	cmd.Dir = repoPath
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "Failed to init git repo: %s", string(output))

	// Test files at different depths
	testCases := []struct {
		path        string
		shouldMatch bool
		description string
	}{
		{"hydrator.metadata", true, "root level hydrator.metadata"},
		{"README.md", true, "root level README.md"},
		{"path1/hydrator.metadata", true, "one level deep hydrator.metadata"},
		{"path1/README.md", true, "one level deep README.md"},
		{"path1/nested/hydrator.metadata", true, "two levels deep hydrator.metadata"},
		{"path1/nested/README.md", true, "two levels deep README.md"},
		{"path1/nested/deep/hydrator.metadata", true, "three levels deep hydrator.metadata"},
		{"path1/nested/deep/README.md", true, "three levels deep README.md"},
		{"manifest.yaml", false, "manifest.yaml should not match"},
		{"path1/manifest.yaml", false, "nested manifest.yaml should not match"},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			// Use git check-attr to verify if linguist-generated attribute is set
			t.Parallel()
			cmd := exec.CommandContext(ctx, "git", "check-attr", "linguist-generated", tc.path)
			cmd.Dir = repoPath
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "Failed to run git check-attr: %s", string(output))

			// Output format: <path>: <attribute>: <value>
			// Example: "hydrator.metadata: linguist-generated: true"
			outputStr := strings.TrimSpace(string(output))

			if tc.shouldMatch {
				expectedOutput := tc.path + ": linguist-generated: true"
				assert.Equal(t, expectedOutput, outputStr,
					"File %s should have linguist-generated=true attribute", tc.path)
			} else {
				// Attribute should be unspecified
				expectedOutput := tc.path + ": linguist-generated: unspecified"
				assert.Equal(t, expectedOutput, outputStr,
					"File %s should not have linguist-generated=true attribute", tc.path)
			}
		})
	}
}

func TestIsHydrated(t *testing.T) {
	t.Parallel()
	mockGitClient := gitmocks.NewClient(t)
	drySha := "abc123"
	hydrationFormat := common.HydrationFormatSimple
	commitSha := "fff456"
	commitShaNoNoteFoundErr := "abc456"
	commitShaErr := "abc999"
	strnote := "{\"drySha\":\"abc123\",\"hydrationFormat\":\"simple\"}"
	mockGitClient.EXPECT().GetCommitNote(mock.Anything, commitSha, mock.Anything).Return(strnote, nil).Once()
	mockGitClient.EXPECT().GetCommitNote(mock.Anything, commitShaNoNoteFoundErr, mock.Anything).Return("", fmt.Errorf("wrapped error %w", git.ErrNoNoteFound)).Once()
	// an existing note
	isHydrated, err := IsHydrated(t.Context(), mockGitClient, drySha, commitSha, hydrationFormat)
	require.NoError(t, err)
	assert.True(t, isHydrated)

	// no note found treated as success.. no error returned
	isHydrated, err = IsHydrated(t.Context(), mockGitClient, drySha, commitShaNoNoteFoundErr, hydrationFormat)
	require.NoError(t, err)
	assert.False(t, isHydrated)

	// Test that non-ErrNoNoteFound errors are propagated: when GetCommitNote fails with
	// an error other than "no note found", IsHydrated should return that error to the caller
	err = errors.New("some other error")
	mockGitClient.EXPECT().GetCommitNote(mock.Anything, commitShaErr, mock.Anything).Return("", fmt.Errorf("wrapped error %w", err)).Once()
	isHydrated, err = IsHydrated(t.Context(), mockGitClient, drySha, commitShaErr, hydrationFormat)
	require.Error(t, err)
	assert.False(t, isHydrated)
}

func TestAddNote(t *testing.T) {
	t.Parallel()
	mockGitClient := gitmocks.NewClient(t)
	drySha := "abc123"
	commitSha := "fff456"
	commitShaErr := "abc456"
	err := errors.New("test error")
	mockGitClient.EXPECT().AddAndPushNote(mock.Anything, commitSha, mock.Anything, mock.Anything).Return(nil).Once()
	mockGitClient.EXPECT().AddAndPushNote(mock.Anything, commitShaErr, mock.Anything, mock.Anything).Return(err).Once()

	// success
	err = AddNote(t.Context(), mockGitClient, drySha, commitSha, common.HydrationFormatSimple)
	require.NoError(t, err)

	// failure
	err = AddNote(t.Context(), mockGitClient, drySha, commitShaErr, common.HydrationFormatSimple)
	require.Error(t, err)
}

// TestWriteForPaths_NoOpScenario tests that when manifests don't change between two hydrations,
// shouldCommit returns false. This reproduces the bug where a new DRY commit that doesn't affect
// manifests should not create a new hydrated commit.
func TestWriteForPaths_NoOpScenario(t *testing.T) {
	t.Parallel()
	root := tempRoot(t)

	repoURL := "https://github.com/example/repo"
	drySha1 := "abc123"
	drySha2 := "def456" // Different dry SHA
	paths := []*apiclient.PathDetails{
		{
			Path: "guestbook",
			Manifests: []*apiclient.HydratedManifestDetails{
				{ManifestJSON: `{"apiVersion":"v1","kind":"Service","metadata":{"name":"guestbook-ui"}}`},
				{ManifestJSON: `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"guestbook-ui"}}`},
			},
			Commands: []string{"kustomize build ."},
		},
	}

	now1 := metav1.NewTime(time.Now())
	metadata1 := &appsv1.RevisionMetadata{
		Author:  "test-author",
		Date:    &now1,
		Message: "Initial commit",
	}

	// First hydration - manifests are new, so HasFileChanged should return true
	mockGitClient1 := gitmocks.NewClient(t)
	mockGitClient1.EXPECT().HasFileChanged(mock.Anything, "guestbook").Return(true, nil).Once()

	shouldCommit1, err := WriteForPaths(t.Context(), root, repoURL, drySha1, "", metadata1, paths, mockGitClient1, settings.DefaultManifestHydrationReadmeTemplate, common.HydrationFormatSimple)
	require.NoError(t, err)
	require.True(t, shouldCommit1, "First hydration should commit because manifests are new")

	// Second hydration - same manifest content but different dry SHA and metadata
	// Simulate adding a README.md to the dry source (which doesn't affect manifests)
	now2 := metav1.NewTime(time.Now().Add(1 * time.Hour)) // Different timestamp
	metadata2 := &appsv1.RevisionMetadata{
		Author:  "test-author",
		Date:    &now2,
		Message: "Add README.md", // Different commit message
	}

	// The manifests are identical, so HasFileChanged should return false
	mockGitClient2 := gitmocks.NewClient(t)
	mockGitClient2.EXPECT().HasFileChanged(mock.Anything, "guestbook").Return(false, nil).Once()

	shouldCommit2, err := WriteForPaths(t.Context(), root, repoURL, drySha2, "", metadata2, paths, mockGitClient2, settings.DefaultManifestHydrationReadmeTemplate, common.HydrationFormatSimple)
	require.NoError(t, err)
	require.False(t, shouldCommit2, "Second hydration should NOT commit because manifests didn't change")

	// Verify that the root-level metadata WAS updated (even though we're not committing)
	// The files get written to the working directory, but since shouldCommit is false, they won't be committed
	topMetadataPath := filepath.Join(root.Name(), "hydrator.metadata")
	topMetadataBytes, err := os.ReadFile(topMetadataPath)
	require.NoError(t, err)

	var topMetadata hydrator.HydratorCommitMetadata
	err = json.Unmarshal(topMetadataBytes, &topMetadata)
	require.NoError(t, err)
	// The top-level metadata should have the NEW dry SHA (files are written, just not committed)
	assert.Equal(t, drySha2, topMetadata.DrySHA)
	assert.Equal(t, metadata2.Date.Format(time.RFC3339), topMetadata.Date)
}

// A path whose manifests didn't change keeps the hydrator.metadata (dry SHA and target branch) of the hydration that
// last changed it, even when another path changes and the commit goes ahead.
func TestWriteForPaths_UnchangedPathKeepsMetadata(t *testing.T) {
	t.Parallel()
	root := tempRoot(t)

	repoURL := "https://github.com/example/repo"
	paths := []*apiclient.PathDetails{
		{Path: "changed", Manifests: []*apiclient.HydratedManifestDetails{{ManifestJSON: `{"kind":"Pod","apiVersion":"v1"}`}}},
		{Path: "unchanged", Manifests: []*apiclient.HydratedManifestDetails{{ManifestJSON: `{"kind":"Service","apiVersion":"v1"}`}}},
	}

	first := gitmocks.NewClient(t)
	first.EXPECT().HasFileChanged(mock.Anything, mock.Anything).Return(true, nil).Times(2)
	firstMetadata := &appsv1.RevisionMetadata{Author: "first author", Message: "first subject"}
	_, err := WriteForPaths(t.Context(), root, repoURL, "sha1", "environment/dev-next", firstMetadata, paths, first, settings.DefaultManifestHydrationReadmeTemplate, common.HydrationFormatSimple)
	require.NoError(t, err)

	second := gitmocks.NewClient(t)
	second.EXPECT().HasFileChanged(mock.Anything, "changed").Return(true, nil).Once()
	second.EXPECT().HasFileChanged(mock.Anything, "unchanged").Return(false, nil).Once()
	secondMetadata := &appsv1.RevisionMetadata{Author: "second author", Message: "second subject"}
	shouldCommit, err := WriteForPaths(t.Context(), root, repoURL, "sha2", "environment/dev", secondMetadata, paths, second, settings.DefaultManifestHydrationReadmeTemplate, common.HydrationFormatSimple)
	require.NoError(t, err)
	require.True(t, shouldCommit)

	read := func(p string) hydrator.HydratorCommitMetadata {
		b, err := os.ReadFile(filepath.Join(root.Name(), p, "hydrator.metadata"))
		require.NoError(t, err)
		var m hydrator.HydratorCommitMetadata
		require.NoError(t, json.Unmarshal(b, &m))
		return m
	}
	changed := read("changed")
	assert.Equal(t, "sha2", changed.DrySHA)
	assert.Equal(t, "environment/dev", changed.TargetBranch)
	assert.Equal(t, secondMetadata.Author, changed.Author)
	assert.Equal(t, secondMetadata.Message, changed.Subject)
	unchanged := read("unchanged")
	assert.Equal(t, "sha1", unchanged.DrySHA)
	assert.Equal(t, "environment/dev-next", unchanged.TargetBranch)
	assert.Equal(t, firstMetadata.Author, unchanged.Author)
	assert.Equal(t, firstMetadata.Message, unchanged.Subject)
}
