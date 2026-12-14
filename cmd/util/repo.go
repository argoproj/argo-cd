package util

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/argoproj/argo-cd/v3/common"
	appsv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

// DepthFlagHelp is the shared --depth description for repo and repocreds commands.
const DepthFlagHelp = "git clone depth. 0 or omitted does not override a credential template (full clone when the template does not set one). A positive value is a shallow clone and overrides the template. -1 forces a full clone"

type RepoOptions struct {
	Repo                              appsv1.Repository
	Upsert                            bool
	SshPrivateKeyPath                 string //nolint:revive //FIXME(var-naming)
	InsecureOCIForceHTTP              bool
	InsecureIgnoreHostKey             bool
	InsecureSkipServerVerification    bool
	TlsClientCertPath                 string //nolint:revive //FIXME(var-naming)
	TlsClientCertKeyPath              string //nolint:revive //FIXME(var-naming)
	EnableLfs                         bool
	EnableOci                         bool
	GithubAppId                       int64
	GithubAppInstallationId           int64
	GithubAppPrivateKeyPath           string
	GitHubAppEnterpriseBaseURL        string
	Proxy                             string
	NoProxy                           string
	GCPServiceAccountKeyPath          string
	ForceHttpBasicAuth                bool //nolint:revive //FIXME(var-naming)
	UseAzureWorkloadIdentity          bool
	Depth                             *int64
	WebhookManifestCacheWarmDisabled  bool
	AzureServicePrincipalTenantId     string
	AzureServicePrincipalClientId     string
	AzureServicePrincipalClientSecret string
	AzureActiveDirectoryEndpoint      string
	SparsePaths                       []string
}

func AddRepoFlags(command *cobra.Command, opts *RepoOptions) {
	command.Flags().StringVar(&opts.Repo.Type, "type", common.DefaultRepoType, "type of the repository, \"git\", \"oci\" or \"helm\"")
	command.Flags().StringVar(&opts.Repo.Name, "name", "", "name of the repository, mandatory for repositories of type helm")
	command.Flags().StringVar(&opts.Repo.Project, "project", "", "project of the repository")
	command.Flags().StringVar(&opts.Repo.Username, "username", "", "username to the repository")
	command.Flags().StringVar(&opts.Repo.Password, "password", "", "password to the repository")
	command.Flags().StringVar(&opts.Repo.BearerToken, "bearer-token", "", "bearer token to the Git BitBucket Data Center repository")
	command.Flags().StringVar(&opts.SshPrivateKeyPath, "ssh-private-key-path", "", "path to the private ssh key (e.g. ~/.ssh/id_rsa)")
	command.Flags().StringVar(&opts.TlsClientCertPath, "tls-client-cert-path", "", "path to the TLS client cert (must be PEM format)")
	command.Flags().StringVar(&opts.TlsClientCertKeyPath, "tls-client-cert-key-path", "", "path to the TLS client cert's key (must be PEM format)")
	command.Flags().BoolVar(&opts.InsecureIgnoreHostKey, "insecure-ignore-host-key", false, "disables SSH strict host key checking (deprecated, use --insecure-skip-server-verification instead)")
	command.Flags().BoolVar(&opts.InsecureSkipServerVerification, "insecure-skip-server-verification", false, "disables server certificate and host key checks")
	command.Flags().BoolVar(&opts.EnableLfs, "enable-lfs", false, "enable git-lfs (Large File Support) on this repository")
	command.Flags().BoolVar(&opts.EnableOci, "enable-oci", false, "enable helm-oci (Helm OCI-Based Repository) (only valid for helm type repositories)")
	command.Flags().Int64Var(&opts.GithubAppId, "github-app-id", 0, "id of the GitHub Application")
	command.Flags().Int64Var(&opts.GithubAppInstallationId, "github-app-installation-id", 0, "installation id of the GitHub Application (optional, will be auto-discovered if not provided)")
	command.Flags().StringVar(&opts.GithubAppPrivateKeyPath, "github-app-private-key-path", "", "private key of the GitHub Application")
	command.Flags().StringVar(&opts.GitHubAppEnterpriseBaseURL, "github-app-enterprise-base-url", "", "base url to use when using GitHub Enterprise (e.g. https://ghe.example.com/api/v3")
	command.Flags().StringVar(&opts.Proxy, "proxy", "", "use proxy to access repository")
	command.Flags().StringVar(&opts.NoProxy, "no-proxy", "", "don't access these targets via proxy")
	command.Flags().StringVar(&opts.GCPServiceAccountKeyPath, "gcp-service-account-key-path", "", "service account key for the Google Cloud Platform")
	command.Flags().BoolVar(&opts.ForceHttpBasicAuth, "force-http-basic-auth", false, "whether to force use of basic auth when connecting repository via HTTP")
	command.Flags().BoolVar(&opts.UseAzureWorkloadIdentity, "use-azure-workload-identity", false, "whether to use azure workload identity for authentication")
	command.Flags().BoolVar(&opts.InsecureOCIForceHTTP, "insecure-oci-force-http", false, "Use http when accessing an OCI repository")
	command.Flags().Int64("depth", 0, DepthFlagHelp)
	command.Flags().BoolVar(&opts.WebhookManifestCacheWarmDisabled, "webhook-manifest-cache-warm-disabled", false, "disable manifest cache warming during webhook processing for this repository (recommended for large monorepos with plain YAML manifests)")
	command.Flags().StringVar(&opts.AzureServicePrincipalTenantId, "azure-service-principal-tenant-id", "", "tenant id of the Azure Service Principal")
	command.Flags().StringVar(&opts.AzureServicePrincipalClientId, "azure-service-principal-client-id", "", "client id of the Azure Service Principal")
	command.Flags().StringVar(&opts.AzureServicePrincipalClientSecret, "azure-service-principal-client-secret", "", "client secret of the Azure Service Principal")
	command.Flags().StringVar(&opts.AzureActiveDirectoryEndpoint, "azure-active-directory-endpoint", "", "Active Directory endpoint when not using default Azure public cloud (e.g. https://login.microsoftonline.de)")
	command.Flags().StringArrayVar(&opts.SparsePaths, "sparse-paths", []string{}, "Specify the sparse paths to checkout. Specifying sparse paths implies enabling partial clone for this repository")
}

// ApplyDepthFlag copies --depth onto dst when the flag was set.
// Leaving the flag unset does not change dst, so the request sends no depth.
// 0 does not override a credential template. DepthFullClone (-1) forces a full clone.
// Any smaller value is rejected.
func ApplyDepthFlag(cmd *cobra.Command, dst **int64) error {
	if cmd == nil || dst == nil || !cmd.Flags().Changed("depth") {
		return nil
	}
	d, err := cmd.Flags().GetInt64("depth")
	if err != nil {
		return err
	}
	if d < appsv1.DepthFullClone {
		return fmt.Errorf("--depth must be >= 0, or %d to force a full clone, got %d", appsv1.DepthFullClone, d)
	}
	*dst = &d
	return nil
}
