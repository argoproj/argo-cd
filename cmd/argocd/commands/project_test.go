package commands

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	log "github.com/sirupsen/logrus"

	argocdclient "github.com/argoproj/argo-cd/v3/pkg/apiclient"
	projectpkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/project"
	projectmocks "github.com/argoproj/argo-cd/v3/pkg/apiclient/project/mocks"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/test"
)

func TestModifyResourceListCmd_AddClusterAllowItemWithName(t *testing.T) {
	// Create a mock project client
	mockProjClient := projectmocks.NewProjectServiceClient(t)

	// Mock project data
	projectName := "test-project"
	mockProject := &v1alpha1.AppProject{
		Spec: v1alpha1.AppProjectSpec{
			ClusterResourceWhitelist: []v1alpha1.ClusterResourceRestrictionItem{},
		},
	}

	// Mock Get and Update calls
	mockProjClient.On("Get", mock.Anything, mock.Anything).Return(mockProject, nil)
	mockProjClient.On("Update", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		req := args.Get(1).(*projectpkg.ProjectUpdateRequest)
		mockProject.Spec.ClusterResourceWhitelist = req.Project.Spec.ClusterResourceWhitelist
	}).Return(mockProject, nil)

	getProjIf := func(_ *cobra.Command) (io.Closer, projectpkg.ProjectServiceClient) {
		return io.NopCloser(bytes.NewBufferString("")), mockProjClient
	}
	// Create the command
	cmd := modifyResourceListCmd(
		getProjIf,
		"allow-cluster-resource",
		"Test command",
		"Example usage",
		true,
		false,
	)

	// Set up the command arguments
	args := []string{projectName, "apps", "Deployment", "example-deployment"}
	cmd.SetArgs(args)

	// Capture the output
	var output bytes.Buffer
	cmd.SetOut(&output)

	// Execute the command
	err := cmd.ExecuteContext(t.Context())
	require.NoError(t, err)

	// Verify the project was updated correctly
	expected := []v1alpha1.ClusterResourceRestrictionItem{
		{Group: "apps", Kind: "Deployment", Name: "example-deployment"},
	}
	assert.Equal(t, expected, mockProject.Spec.ClusterResourceWhitelist)

	// Verify the output
	assert.Contains(t, output.String(), "Group 'apps', kind 'Deployment', and name 'example-deployment' is added to allowed cluster resources")
}

func Test_modifyNamespacedResourceList(t *testing.T) {
	tests := []struct {
		name           string
		initialList    []metav1.GroupKind
		add            bool
		group          string
		kind           string
		expectedList   []metav1.GroupKind
		expectedResult bool
	}{
		{
			name:        "Add new item to empty list",
			initialList: []metav1.GroupKind{},
			add:         true,
			group:       "apps",
			kind:        "Deployment",
			expectedList: []metav1.GroupKind{
				{Group: "apps", Kind: "Deployment"},
			},
			expectedResult: true,
		},
		{
			name: "Add duplicate item",
			initialList: []metav1.GroupKind{
				{Group: "apps", Kind: "Deployment"},
			},
			add:   true,
			group: "apps",
			kind:  "Deployment",
			expectedList: []metav1.GroupKind{
				{Group: "apps", Kind: "Deployment"},
			},
			expectedResult: false,
		},
		{
			name: "Remove existing item",
			initialList: []metav1.GroupKind{
				{Group: "apps", Kind: "Deployment"},
			},
			add:            false,
			group:          "apps",
			kind:           "Deployment",
			expectedList:   []metav1.GroupKind{},
			expectedResult: true,
		},
		{
			name: "Remove non-existent item",
			initialList: []metav1.GroupKind{
				{Group: "apps", Kind: "Deployment"},
			},
			add:   false,
			group: "apps",
			kind:  "StatefulSet",
			expectedList: []metav1.GroupKind{
				{Group: "apps", Kind: "Deployment"},
			},
			expectedResult: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			list := tt.initialList
			result, _ := modifyNamespacedResourcesList(&list, tt.add, "", tt.group, tt.kind)
			assert.Equal(t, tt.expectedResult, result)
			assert.Equal(t, tt.expectedList, list)
		})
	}
}

func Test_modifyAllowClusterResourceList(t *testing.T) {
	tests := []struct {
		name           string
		initialList    []v1alpha1.ClusterResourceRestrictionItem
		add            bool
		group          string
		kind           string
		resourceName   string
		expectedList   []v1alpha1.ClusterResourceRestrictionItem
		expectedResult bool
	}{
		{
			name:         "Add new item to empty list",
			initialList:  []v1alpha1.ClusterResourceRestrictionItem{},
			add:          true,
			group:        "apps",
			kind:         "Deployment",
			resourceName: "",
			expectedList: []v1alpha1.ClusterResourceRestrictionItem{
				{Group: "apps", Kind: "Deployment", Name: ""},
			},
			expectedResult: true,
		},
		{
			name: "Add duplicate item",
			initialList: []v1alpha1.ClusterResourceRestrictionItem{
				{Group: "apps", Kind: "Deployment", Name: ""},
			},
			add:          true,
			group:        "apps",
			kind:         "Deployment",
			resourceName: "",
			expectedList: []v1alpha1.ClusterResourceRestrictionItem{
				{Group: "apps", Kind: "Deployment", Name: ""},
			},
			expectedResult: false,
		},
		{
			name: "Remove existing item",
			initialList: []v1alpha1.ClusterResourceRestrictionItem{
				{Group: "apps", Kind: "Deployment", Name: ""},
			},
			add:            false,
			group:          "apps",
			kind:           "Deployment",
			resourceName:   "",
			expectedList:   []v1alpha1.ClusterResourceRestrictionItem{},
			expectedResult: true,
		},
		{
			name: "Remove non-existent item",
			initialList: []v1alpha1.ClusterResourceRestrictionItem{
				{Group: "apps", Kind: "Deployment", Name: ""},
			},
			add:          false,
			group:        "apps",
			kind:         "StatefulSet",
			resourceName: "",
			expectedList: []v1alpha1.ClusterResourceRestrictionItem{
				{Group: "apps", Kind: "Deployment", Name: ""},
			},
			expectedResult: false,
		},
		{
			name:         "Add item with name",
			initialList:  []v1alpha1.ClusterResourceRestrictionItem{},
			add:          true,
			group:        "apps",
			kind:         "Deployment",
			resourceName: "example-deployment",
			expectedList: []v1alpha1.ClusterResourceRestrictionItem{
				{Group: "apps", Kind: "Deployment", Name: "example-deployment"},
			},
			expectedResult: true,
		},
		{
			name: "Remove item with name",
			initialList: []v1alpha1.ClusterResourceRestrictionItem{
				{Group: "apps", Kind: "Deployment", Name: "example-deployment"},
			},
			add:            false,
			group:          "apps",
			kind:           "Deployment",
			resourceName:   "example-deployment",
			expectedList:   []v1alpha1.ClusterResourceRestrictionItem{},
			expectedResult: true,
		},
		{
			name: "Attempt to remove item with name but only group and kind exist",
			initialList: []v1alpha1.ClusterResourceRestrictionItem{
				{Group: "apps", Kind: "Deployment", Name: ""},
			},
			add:          false,
			group:        "apps",
			kind:         "Deployment",
			resourceName: "example-deployment",
			expectedList: []v1alpha1.ClusterResourceRestrictionItem{
				{Group: "apps", Kind: "Deployment", Name: ""},
			},
			expectedResult: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			list := tt.initialList

			result, _ := modifyClusterResourcesList(&list, tt.add, "", tt.group, tt.kind, tt.resourceName)
			assert.Equal(t, tt.expectedResult, result)
			assert.Equal(t, tt.expectedList, list)
		})
	}
}

func dummySIProject(name string, si *v1alpha1.SourceIntegrity, sk []v1alpha1.SignatureKey) v1alpha1.AppProject { // nolint:staticcheck
	return v1alpha1.AppProject{
		Name: name,
		Spec: v1alpha1.AppProjectSpec{
			Description:     "No description",
			SourceIntegrity: si,
			SignatureKeys:   sk, // nolint:staticcheck
		},
	}
}

func sampleGitGpgSourceIntegrity() *v1alpha1.SourceIntegrity {
	return &v1alpha1.SourceIntegrity{
		Git: &v1alpha1.SourceIntegrityGit{
			Policies: []*v1alpha1.SourceIntegrityGitPolicy{
				{
					Repos: []v1alpha1.SourceIntegrityGitPolicyRepo{
						{
							URL: "*",
						},
					},
					GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{
						Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeHead,
						Keys: []string{"ABCD1234ABCD1234"},
					},
				},
			},
		},
	}
}

func sampleSignatureKeys() []v1alpha1.SignatureKey { // nolint:staticcheck
	return []v1alpha1.SignatureKey{ // nolint:staticcheck
		{
			KeyID: "ABCD1234ABCD1234",
		},
	}
}

func Test_projList_SourceIntegrity(t *testing.T) {
	getExpectedOutput := func(projectName string, description string, expectedSourceIntegrity string) string {
		header := "NAME\tDESCRIPTION\tDESTINATIONS\tSOURCES\tCLUSTER-RESOURCE-WHITELIST\tNAMESPACE-RESOURCE-BLACKLIST\tSOURCE-INTEGRITY\tORPHANED-RESOURCES\tDESTINATION-SERVICE-ACCOUNTS"
		content := fmt.Sprintf("%s\t%s\t<none>\t<none>\t<none>\t<none>\t%s\tdisabled\t<none>", projectName, description, expectedSourceIntegrity)
		return fmt.Sprintf("%s\n%s\n", header, content)
	}

	tests := []struct {
		name             string
		projects         []v1alpha1.AppProject
		expectedOutput   string
		expectedWarnings []string
	}{
		{
			name:             "SourceIntegrity is empty no warnings",
			projects:         []v1alpha1.AppProject{dummySIProject("empty-si", nil, []v1alpha1.SignatureKey{})}, // nolint:staticcheck
			expectedOutput:   getExpectedOutput("empty-si", "No description", "<none>"),
			expectedWarnings: []string{},
		},
		{
			name:             "Project has Git SourceIntegrity no warnings",
			projects:         []v1alpha1.AppProject{dummySIProject("git-si", sampleGitGpgSourceIntegrity(), []v1alpha1.SignatureKey{})}, // nolint:staticcheck
			expectedOutput:   getExpectedOutput("git-si", "No description", "GIT/GPG"),
			expectedWarnings: []string{},
		},
		{
			name:           "Project has SignatureKeys warning",
			projects:       []v1alpha1.AppProject{dummySIProject("signature-keys", nil, sampleSignatureKeys())},
			expectedOutput: getExpectedOutput("signature-keys", "No description", "GIT/GPG"), // SignatureKeys are effectively Git + GPG
			expectedWarnings: []string{
				"Creating project SourceIntegrity from legacy SignatureKeys specified in signature-keys AppProject. Migrate them to SourceIntegrity.",
			},
		},
		{
			name:           "Project has both Git SourceIntegrity and SignatureKeys warning",
			projects:       []v1alpha1.AppProject{dummySIProject("git-si", sampleGitGpgSourceIntegrity(), sampleSignatureKeys())},
			expectedOutput: getExpectedOutput("git-si", "No description", "GIT/GPG"),
			expectedWarnings: []string{
				"Both SourceIntegrity and SignatureKeys specified in git-si AppProject. Ignoring SignatureKeys. Migrate them to SourceIntegrity.",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hook := test.NewLogHook(log.WarnLevel)
			log.AddHook(hook)
			t.Cleanup(hook.CleanupHook)

			projects := mockProjectClient(t)
			projects.On("List", mock.Anything, mock.Anything).Return(&v1alpha1.AppProjectList{Items: tt.projects}, nil)

			cmd := NewProjectListCommand(&argocdclient.ClientOptions{})
			out, _, err := runCmd(t, cmd)
			require.NoError(t, err)

			tabbedOut := regexp.MustCompile(" {2,}").ReplaceAllString(out, "\t")

			assert.Equal(t, tt.expectedOutput, tabbedOut)
			assert.Equal(t, tt.expectedWarnings, hook.GetEntries())
		})
	}
}

func Test_projGet_SourceIntegrity(t *testing.T) {
	getExpectedOutput := func(projectName string, description string, expectedSourceIntegrity string) string {
		parts := []struct {
			key   string
			value string
		}{
			{key: "Name:", value: projectName},
			{key: "Description:", value: description},
			{key: "Destinations:", value: "<none>"},
			{key: "Repositories:", value: "<none>"},
			{key: "Source Namespaces:", value: "<none>"},
			{key: "Scoped Repositories:", value: "<none>"},
			{key: "Allowed Cluster Resources:", value: "<none>"},
			{key: "Scoped Clusters:", value: "<none>"},
			{key: "Denied Namespaced Resources:", value: "<none>"},
			{key: "Source integrity:", value: expectedSourceIntegrity},
			{key: "Orphaned Resources:", value: "disabled"},
		}

		const printProjFmtStr = "%-29s%s\n"

		output := ""
		var outputSb390 strings.Builder
		for _, part := range parts {
			fmt.Fprintf(&outputSb390, printProjFmtStr, part.key, part.value)
		}
		output += outputSb390.String()
		return output
	}

	tests := []struct {
		name             string
		project          v1alpha1.AppProject
		expectedOutput   string
		expectedWarnings []string
	}{
		{
			name:             "SourceIntegrity is empty no warnings",
			project:          dummySIProject("empty-si", nil, []v1alpha1.SignatureKey{}), // nolint:staticcheck
			expectedOutput:   getExpectedOutput("empty-si", "No description", "<none>"),
			expectedWarnings: []string{},
		},
		{
			name:             "Project has Git SourceIntegrity no warnings",
			project:          dummySIProject("git-si", sampleGitGpgSourceIntegrity(), []v1alpha1.SignatureKey{}), // nolint:staticcheck
			expectedOutput:   getExpectedOutput("git-si", "No description", "GIT/GPG"),
			expectedWarnings: []string{},
		},
		{
			name:           "Project has SignatureKeys warning",
			project:        dummySIProject("signature-keys", nil, sampleSignatureKeys()),
			expectedOutput: getExpectedOutput("signature-keys", "No description", "GIT/GPG"), // SignatureKeys are effectively Git + GPG
			expectedWarnings: []string{
				"Creating project SourceIntegrity from legacy SignatureKeys specified in signature-keys AppProject. Migrate them to SourceIntegrity.",
			},
		},
		{
			name:           "Project has both Git SourceIntegrity and SignatureKeys warning",
			project:        dummySIProject("git-si", sampleGitGpgSourceIntegrity(), sampleSignatureKeys()),
			expectedOutput: getExpectedOutput("git-si", "No description", "GIT/GPG"),
			expectedWarnings: []string{
				"Both SourceIntegrity and SignatureKeys specified in git-si AppProject. Ignoring SignatureKeys. Migrate them to SourceIntegrity.",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hook := test.NewLogHook(log.WarnLevel)
			log.AddHook(hook)
			t.Cleanup(hook.CleanupHook)

			projects := mockProjectClient(t)
			projects.EXPECT().
				GetDetailedProject(mock.Anything, &projectpkg.ProjectQuery{Name: tt.project.Name}).
				Return(&projectpkg.DetailedProjectsResponse{
					Project: &tt.project,
				}, nil)

			cmd := NewProjectGetCommand(&argocdclient.ClientOptions{})
			out, _, err := runCmd(t, cmd, tt.project.Name) // stderr checked by log hook as it does not use cmd.ErrOrStderr()
			require.NoError(t, err)

			assert.Equal(t, tt.expectedOutput, out)
			assert.Equal(t, tt.expectedWarnings, hook.GetEntries())
		})
	}
}

func Test_projRoleGet_OnlyRequestedRole(t *testing.T) {
	proj := v1alpha1.AppProject{
		Name: "user1",
		Spec: v1alpha1.AppProjectSpec{
			Roles: []v1alpha1.ProjectRole{
				{
					Name:     "admin",
					Policies: []string{"p, proj:user1:admin, applications, *, user1/*, allow"},
					Groups:   []string{"team1"},
				},
				{
					Name:     "pipeline",
					Policies: []string{"p, proj:user1:pipeline, applications, sync, user1/*, allow"},
					Groups:   []string{"user1-pipeline"},
				},
			},
		},
	}

	projects := mockProjectClient(t)
	mockProjectGet(projects, "user1", &proj, nil)

	cmd := NewProjectRoleGetCommand(&argocdclient.ClientOptions{})
	out, _, err := runCmd(t, cmd, "user1", "admin")
	require.NoError(t, err)

	assert.Contains(t, out, "proj:user1:admin")
	assert.Contains(t, out, "  - team1")
	assert.NotContains(t, out, "proj:user1:pipeline")
	assert.NotContains(t, out, "user1-pipeline")
}

func Test_projRoleGet_NoGroupsWithJWTToken(t *testing.T) {
	proj := v1alpha1.AppProject{
		Name: "user1",
		Spec: v1alpha1.AppProjectSpec{
			Roles: []v1alpha1.ProjectRole{
				{
					Name:     "pipeline",
					Policies: []string{"p, proj:user1:pipeline, applications, sync, user1/*, allow"},
				},
			},
		},
		Status: v1alpha1.AppProjectStatus{
			JWTTokensByRole: map[string]v1alpha1.JWTTokens{
				"pipeline": {Items: []v1alpha1.JWTToken{{IssuedAt: 1696774900}}},
			},
		},
	}

	projects := mockProjectClient(t)
	mockProjectGet(projects, "user1", &proj, nil)

	cmd := NewProjectRoleGetCommand(&argocdclient.ClientOptions{})
	out, _, err := runCmd(t, cmd, "user1", "pipeline")
	require.NoError(t, err)

	assert.Contains(t, out, "Groups:\n<none>\n")
	assert.Contains(t, out, "JWT Tokens:\nID          ISSUED-AT")
	assert.Contains(t, out, "1696774900")
	assert.Contains(t, out, "<none>")
}
