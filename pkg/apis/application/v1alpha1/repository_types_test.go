package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-cd/v3/util/git"
	"github.com/argoproj/argo-cd/v3/util/helm"
)

func TestGetGitCredsShouldReturnAzureWorkloadIdentityCredsIfSpecified(t *testing.T) {
	repository := Repository{UseAzureWorkloadIdentity: true}

	creds := repository.GetGitCreds(git.NoopCredsStore{})

	_, ok := creds.(git.AzureWorkloadIdentityCreds)
	require.Truef(t, ok, "expected AzureWorkloadIdentityCreds but got %T", creds)
}

func TestGetGitCredsCodeCommitIAM(t *testing.T) {
	const codeCommitURL = "https://git-codecommit.us-east-2.amazonaws.com/v1/repos/config"

	tests := []struct {
		name           string
		linkedRole     bool
		repo           Repository
		wantCodeCommit bool
	}{
		{name: "CodeCommit URL without credentials", linkedRole: true, repo: Repository{Repo: codeCommitURL}, wantCodeCommit: true},
		{name: "no IRSA or EKS Pod Identity role", repo: Repository{Repo: codeCommitURL}},
		{name: "static credentials take precedence", linkedRole: true, repo: Repository{Repo: codeCommitURL, Username: "user", Password: "pass"}},
		{name: "SSH key takes precedence", linkedRole: true, repo: Repository{Repo: codeCommitURL, SSHPrivateKey: "ssh-key"}},
		{name: "non-CodeCommit URL", linkedRole: true, repo: Repository{Repo: "https://github.com/argoproj/argo-cd"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			roleARN, tokenFile := "", ""
			if tt.linkedRole {
				roleARN, tokenFile = "arn:aws:iam::123456789012:role/argocd-repo-server", "/var/run/secrets/eks.amazonaws.com/serviceaccount/token"
			}
			// IRSA environment variables, as injected by EKS. Pod Identity variables are cleared.
			t.Setenv("AWS_ROLE_ARN", roleARN)
			t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", tokenFile)
			t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", "")
			t.Setenv("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE", "")
			creds := tt.repo.GetGitCreds(git.NoopCredsStore{})
			_, isCodeCommit := creds.(git.CodeCommitCreds)
			assert.Equalf(t, tt.wantCodeCommit, isCodeCommit, "got %T", creds)
		})
	}
}

func TestGetHelmCredsShouldReturnAzureWorkloadIdentityCredsIfSpecified(t *testing.T) {
	repository := Repository{UseAzureWorkloadIdentity: true}

	creds := repository.GetHelmCreds()

	_, ok := creds.(helm.AzureWorkloadIdentityCreds)
	require.Truef(t, ok, "expected AzureWorkloadIdentityCreds but got %T", creds)
}

func TestGetHelmCredsShouldReturnHelmCredsIfAzureWorkloadIdentityNotSpecified(t *testing.T) {
	repository := Repository{}

	creds := repository.GetHelmCreds()

	_, ok := creds.(helm.HelmCreds)
	require.Truef(t, ok, "expected HelmCreds but got %T", creds)
}

func TestGetGitCreds(t *testing.T) {
	tests := []struct {
		name     string
		repo     *Repository
		expected git.Creds
	}{
		{
			name:     "nil repository",
			repo:     nil,
			expected: git.NopCreds{},
		},
		{
			name: "HTTPS credentials",
			repo: &Repository{
				Username: "user",
				Password: "pass",
			},
			expected: git.NewHTTPSCreds("user", "pass", "", "", "", false, nil, false),
		},
		{
			name: "Bearer token credentials",
			repo: &Repository{
				BearerToken: "token",
			},
			expected: git.NewHTTPSCreds("", "", "token", "", "", false, nil, false),
		},
		{
			name: "SSH credentials",
			repo: &Repository{
				SSHPrivateKey: "ssh-key",
			},
			expected: git.NewSSHCreds("ssh-key", "", false, ""),
		},
		{
			name: "GitHub App credentials",
			repo: &Repository{
				Repo:                    "https://github.com/argoproj/argo-cd",
				GithubAppPrivateKey:     "github-key",
				GithubAppId:             123,
				GithubAppInstallationId: 456,
			},
			expected: git.NewGitHubAppCreds(123, 456, "github-key", "", "", "", false, "", "", nil, "https://github.com/argoproj/argo-cd"),
		},
		{
			name: "Google Cloud credentials",
			repo: &Repository{
				GCPServiceAccountKey: "gcp-key",
			},
			expected: git.NewGoogleCloudCreds("gcp-key", nil),
		},
		{
			name: "Azure Service Principal credentials",
			repo: &Repository{
				AzureServicePrincipalClientId:     "client-id",
				AzureServicePrincipalClientSecret: "client-secret",
				AzureServicePrincipalTenantId:     "tenant-id",
			},
			expected: git.NewAzureServicePrincipalCreds("tenant-id", "client-id", "client-secret", nil),
		},
		{
			name:     "No credentials",
			repo:     &Repository{},
			expected: git.NopCreds{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			creds := tt.repo.GetGitCreds(nil)
			assert.Equal(t, tt.expected, creds)
		})
	}
}

func TestGetGitCreds_GitHubApp_InstallationNotFound(t *testing.T) {
	// This test verifies that when GitHub App credentials are provided but the installation
	// cannot be discovered (e.g., non-existent org), the error is raised when the credentials
	// are used (lazily), providing a clear error message.
	repo := &Repository{
		Repo:                "https://github.com/nonexistent-org-12345/repo.git",
		GithubAppPrivateKey: "github-key",
		GithubAppId:         123,
		// GithubAppInstallationId is 0 (not set), triggering auto-discovery
	}

	creds := repo.GetGitCreds(nil)

	// We should get GitHubAppCreds
	ghAppCreds, isGitHubAppCreds := creds.(git.GitHubAppCreds)
	require.True(t, isGitHubAppCreds, "expected GitHubAppCreds, got %T", creds)

	// When we try to use these credentials, we should get a clear error about installation discovery failure
	_, _, err := ghAppCreds.Environ()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to discover GitHub App installation ID")
	assert.Contains(t, err.Error(), "nonexistent-org-12345")
	assert.Contains(t, err.Error(), "ID: 123")
}

func TestSanitizedRepository(t *testing.T) {
	repo := &Repository{
		Repo:                              "https://github.com/argoproj/argo-cd.git",
		Type:                              "git",
		Name:                              "argo-cd",
		Username:                          "admin",
		Password:                          "super-secret-password",
		SSHPrivateKey:                     "-----BEGIN RSA PRIVATE KEY-----",
		BearerToken:                       "eyJhbGciOiJIUzI1NiJ9",
		TLSClientCertData:                 "cert-data",
		TLSClientCertKey:                  "cert-key",
		GCPServiceAccountKey:              "gcp-key",
		GithubAppPrivateKey:               "github-app-key",
		Insecure:                          true,
		EnableLFS:                         true,
		EnableOCI:                         true,
		Proxy:                             "http://proxy:8080",
		NoProxy:                           "localhost",
		Project:                           "default",
		ForceHttpBasicAuth:                true,
		InheritedCreds:                    true,
		GithubAppId:                       12345,
		GithubAppInstallationId:           67890,
		GitHubAppEnterpriseBaseURL:        "https://ghe.example.com/api/v3",
		UseAzureWorkloadIdentity:          true,
		AzureServicePrincipalClientId:     "client-id",
		AzureServicePrincipalClientSecret: "client-secret",
		AzureServicePrincipalTenantId:     "tenant-id",
		Depth:                             int64ptr(1),
	}

	sanitized := repo.Sanitized()

	// Non-sensitive fields must be preserved
	assert.Equal(t, repo.Repo, sanitized.Repo)
	assert.Equal(t, repo.Type, sanitized.Type)
	assert.Equal(t, repo.Name, sanitized.Name)
	assert.Equal(t, repo.Username, sanitized.Username)
	assert.True(t, sanitized.Insecure)
	assert.Equal(t, repo.EnableLFS, sanitized.EnableLFS)
	assert.Equal(t, repo.EnableOCI, sanitized.EnableOCI)
	assert.Equal(t, repo.Proxy, sanitized.Proxy)
	assert.Equal(t, repo.NoProxy, sanitized.NoProxy)
	assert.Equal(t, repo.Project, sanitized.Project)
	assert.Equal(t, repo.ForceHttpBasicAuth, sanitized.ForceHttpBasicAuth)
	assert.Equal(t, repo.InheritedCreds, sanitized.InheritedCreds)
	assert.Equal(t, repo.GithubAppId, sanitized.GithubAppId)
	assert.Equal(t, repo.GithubAppInstallationId, sanitized.GithubAppInstallationId)
	assert.Equal(t, repo.GitHubAppEnterpriseBaseURL, sanitized.GitHubAppEnterpriseBaseURL)
	assert.Equal(t, repo.UseAzureWorkloadIdentity, sanitized.UseAzureWorkloadIdentity)
	assert.Equal(t, repo.AzureServicePrincipalClientId, sanitized.AzureServicePrincipalClientId)
	assert.Equal(t, repo.AzureServicePrincipalTenantId, sanitized.AzureServicePrincipalTenantId)
	assert.Equal(t, repo.Depth, sanitized.Depth)

	// Sensitive fields must be stripped
	assert.Empty(t, sanitized.Password)
	assert.Empty(t, sanitized.SSHPrivateKey)
	assert.Empty(t, sanitized.BearerToken)
	assert.Empty(t, sanitized.TLSClientCertData)
	assert.Empty(t, sanitized.TLSClientCertKey)
	assert.Empty(t, sanitized.GCPServiceAccountKey)
	assert.Empty(t, sanitized.GithubAppPrivateKey)
	assert.Empty(t, sanitized.AzureServicePrincipalClientSecret)
}

func TestSanitizedRepositoryPreservesDepthZero(t *testing.T) {
	// Depth of 0 is what older clients and the UI send. Sanitized must keep that
	// zero so it is not confused with an omitted field before template precedence runs.
	repo := &Repository{
		Repo:  "https://github.com/argoproj/argo-cd.git",
		Depth: int64ptr(0),
	}

	sanitized := repo.Sanitized()
	require.NotNil(t, sanitized.Depth)
	assert.Equal(t, int64(0), *sanitized.Depth)
}

func TestGetGitCreds_GitHubApp_OrgExtractionFails(t *testing.T) {
	// This test verifies that when the organization cannot be extracted from the repo URL,
	// the credentials are still created but will provide a clear error when used.
	repo := &Repository{
		Repo:                "invalid-url-format",
		GithubAppPrivateKey: "github-key",
		GithubAppId:         123,
		// GithubAppInstallationId is 0 (not set), triggering auto-discovery
	}

	creds := repo.GetGitCreds(nil)

	// We should get GitHubAppCreds
	ghAppCreds, isGitHubAppCreds := creds.(git.GitHubAppCreds)
	require.True(t, isGitHubAppCreds, "expected GitHubAppCreds, got %T", creds)

	// When we try to use these credentials, we should get a clear error about org extraction failure
	_, _, err := ghAppCreds.Environ()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to extract organization")
	assert.Contains(t, err.Error(), "invalid-url-format")
}

func TestNormalizeOCIURL(t *testing.T) {
	tests := []struct {
		name     string
		url      string
		expected string
	}{
		{name: "already normalized", url: "oci://registry-1.docker.io/envoyproxy/gateway", expected: "oci://registry-1.docker.io/envoyproxy/gateway"},
		{name: "uppercase host is lowercased", url: "oci://REGISTRY-1.DOCKER.IO/envoyproxy/gateway", expected: "oci://registry-1.docker.io/envoyproxy/gateway"},
		{name: "uppercase scheme is not OCI and is unchanged", url: "OCI://registry-1.docker.io/envoyproxy/gateway", expected: "OCI://registry-1.docker.io/envoyproxy/gateway"},
		{name: "path case is preserved", url: "oci://registry.example.com/EnvoyProxy/Gateway", expected: "oci://registry.example.com/EnvoyProxy/Gateway"},
		{name: "host with port", url: "oci://Registry.Example.com:5000/chart", expected: "oci://registry.example.com:5000/chart"},
		{name: "host only", url: "oci://Registry.Example.com", expected: "oci://registry.example.com"},
		{name: "non-OCI URL is unchanged", url: "https://github.com/argoproj/argo-cd.git", expected: "https://github.com/argoproj/argo-cd.git"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, NormalizeOCIURL(tt.url))
		})
	}
}

func TestIsOCIURL(t *testing.T) {
	// Only the exact "oci://" prefix is OCI: the webhook handlers and Helm dependency credential
	// matching compare the prefix verbatim, so accepting variants here would silently miss them.
	tests := []struct {
		name     string
		url      string
		expected bool
	}{
		{name: "canonical oci url", url: "oci://registry.example.com/chart", expected: true},
		{name: "uppercase scheme", url: "OCI://registry.example.com/chart", expected: false},
		{name: "leading whitespace", url: " oci://registry.example.com/chart", expected: false},
		{name: "scheme only", url: "oci://", expected: true},
		{name: "git https url", url: "https://github.com/argoproj/argo-cd.git", expected: false},
		{name: "empty string", url: "", expected: false},
		{name: "too short", url: "oci:", expected: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, IsOCIURL(tt.url))
			// Consistency guard: whenever NormalizeOCIURL rewrites the URL (i.e. treats it
			// as OCI), IsOCIURL must agree.
			if NormalizeOCIURL(tt.url) != tt.url {
				assert.True(t, IsOCIURL(tt.url), "NormalizeOCIURL normalized %q but IsOCIURL returned false", tt.url)
			}
		})
	}
}

func TestNormalizeRepoURL(t *testing.T) {
	ociRepo := Repository{Repo: "oci://REGISTRY.EXAMPLE.COM/My-Chart.git"}
	// Host is lowercased, but the path is preserved as-is: OCI repository names are
	// case-sensitive and a trailing ".git" is a valid part of an OCI repository name.
	assert.Equal(t, "oci://registry.example.com/My-Chart.git", ociRepo.NormalizeRepoURL())

	gitRepo := Repository{Repo: "https://github.com/argoproj/argo-cd.git"}
	assert.Equal(t, git.NormalizeGitURL(gitRepo.Repo), gitRepo.NormalizeRepoURL())
}

func TestRepository_Normalize(t *testing.T) {
	tests := []struct {
		name     string
		repo     Repository
		wantType string
	}{
		{
			name:     "OCI URL with empty type defaults to oci",
			repo:     Repository{Repo: "oci://example.com/foo"},
			wantType: "oci",
		},
		{
			name:     "HTTPS URL with empty type defaults to git",
			repo:     Repository{Repo: "https://example.com/foo/bar.git"},
			wantType: "git",
		},
		{
			name:     "SSH URL with empty type defaults to git",
			repo:     Repository{Repo: "ssh://git@example.com/foo.git"},
			wantType: "git",
		},
		{
			name:     "Explicit git type is preserved on HTTPS URL",
			repo:     Repository{Repo: "https://example.com/foo/bar.git", Type: "git"},
			wantType: "git",
		},
		{
			name:     "Explicit git type is preserved on SSH URL",
			repo:     Repository{Repo: "ssh://git@example.com/foo.git", Type: "git"},
			wantType: "git",
		},
		{
			name:     "Explicit helm type is preserved on HTTPS URL",
			repo:     Repository{Repo: "https://charts.example.com", Type: "helm"},
			wantType: "helm",
		},
		{
			name:     "Explicit oci type is preserved on OCI URL",
			repo:     Repository{Repo: "oci://example.com/foo", Type: "oci"},
			wantType: "oci",
		},
		{
			name:     "Non-canonical OCI scheme with empty type defaults to git",
			repo:     Repository{Repo: "OCI://example.com/foo"},
			wantType: "git",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.repo.Normalize()
			assert.Equal(t, tt.wantType, got.Type)
		})
	}
}

func int64ptr(v int64) *int64 { return &v }

func TestCopyCredentialsFrom_Depth(t *testing.T) {
	tests := []struct {
		name          string
		repoCreds     RepoCreds
		repo          Repository
		expectedDepth *int64
		cloneDepth    int64
	}{
		{
			name:          "inherits depth from repoCreds when repo depth is nil",
			repo:          Repository{},
			repoCreds:     RepoCreds{Depth: int64ptr(5)},
			expectedDepth: int64ptr(5),
			cloneDepth:    5,
		},
		{
			name:          "zero from older clients and the UI inherits the template depth",
			repo:          Repository{Depth: int64ptr(0)},
			repoCreds:     RepoCreds{Depth: int64ptr(5)},
			expectedDepth: int64ptr(5),
			cloneDepth:    5,
		},
		{
			name:          "positive repository depth overrides the template",
			repo:          Repository{Depth: int64ptr(3)},
			repoCreds:     RepoCreds{Depth: int64ptr(5)},
			expectedDepth: int64ptr(3),
			cloneDepth:    3,
		},
		{
			name:          "explicit full clone overrides the template",
			repo:          Repository{Depth: int64ptr(DepthFullClone)},
			repoCreds:     RepoCreds{Depth: int64ptr(5)},
			expectedDepth: int64ptr(DepthFullClone),
			cloneDepth:    0,
		},
		{
			name:          "stays nil when both repo and repoCreds depth are nil",
			repo:          Repository{},
			repoCreds:     RepoCreds{},
			expectedDepth: nil,
			cloneDepth:    0,
		},
		{
			name:          "zero template depth leaves an unset repository as a full clone",
			repo:          Repository{},
			repoCreds:     RepoCreds{Depth: int64ptr(0)},
			expectedDepth: nil,
			cloneDepth:    0,
		},
		{
			name:          "template full clone is inherited when the repository is unset",
			repo:          Repository{},
			repoCreds:     RepoCreds{Depth: int64ptr(DepthFullClone)},
			expectedDepth: int64ptr(DepthFullClone),
			cloneDepth:    0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := tt.repo
			repo.CopyCredentialsFrom(&tt.repoCreds)

			if tt.expectedDepth == nil {
				if repo.Depth != nil {
					t.Errorf("expected nil depth, got %d", *repo.Depth)
				}
			} else {
				if repo.Depth == nil {
					t.Errorf("expected depth %d, got nil", *tt.expectedDepth)
				} else if *repo.Depth != *tt.expectedDepth {
					t.Errorf("expected depth %d, got %d", *tt.expectedDepth, *repo.Depth)
				}
			}
			if got := CloneDepth(repo.Depth); got != tt.cloneDepth {
				t.Errorf("CloneDepth() = %d, want %d", got, tt.cloneDepth)
			}
		})
	}
}

func TestCloneDepth(t *testing.T) {
	tests := []struct {
		name  string
		depth *int64
		want  int64
	}{
		{name: "nil", depth: nil, want: 0},
		{name: "zero", depth: int64ptr(0), want: 0},
		{name: "full clone sentinel", depth: int64ptr(DepthFullClone), want: 0},
		{name: "shallow", depth: int64ptr(4), want: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, CloneDepth(tt.depth))
			assert.Equal(t, tt.depth != nil && *tt.depth != 0, DepthOverridesTemplate(tt.depth))
		})
	}
}
