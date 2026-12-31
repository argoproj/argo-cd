package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/kballard/go-shellquote"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"

	"github.com/argoproj/argo-cd/v3/cmd/argocd/commands/headless"
	argocdclient "github.com/argoproj/argo-cd/v3/pkg/apiclient"
	applicationpkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/application"
	"github.com/argoproj/argo-cd/v3/pkg/apiclient/gpgkey"
	projectpkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/project"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/argo"
	"github.com/argoproj/argo-cd/v3/util/cli"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
	"github.com/argoproj/argo-cd/v3/util/sourceintegrity"
	"github.com/argoproj/argo-cd/v3/util/templates"
)

const (
	msgNoGitPolicies = "no source integrity git policies defined for project %q"
	msgExamples      = `
# List git policies
argocd proj source-integrity git policies list PROJECT

# Add a new git policy
argocd proj source-integrity git policies add PROJECT ...

# Update a git policy
argocd proj source-integrity git policies update PROJECT POLICY_ID ...

# Delete a git policy
argocd proj source-integrity git policies delete PROJECT POLICY_ID
`
)

var (
	// Indirections needed for a client lookup during tests. Mocks are injected here.
	newProjectClient = func(clientOpts *argocdclient.ClientOptions, c *cobra.Command) (io.Closer, projectpkg.ProjectServiceClient) {
		return headless.NewClientOrDie(clientOpts, c).NewProjectClientOrDieWithContext(c.Context())
	}
	newGpgKeyClient = func(clientOpts *argocdclient.ClientOptions, c *cobra.Command) (io.Closer, gpgkey.GPGKeyServiceClient) {
		return headless.NewClientOrDie(clientOpts, c).NewGPGKeyClientOrDieWithContext(c.Context())
	}
	newApplicationClient = func(clientOpts *argocdclient.ClientOptions, c *cobra.Command) (io.Closer, applicationpkg.ApplicationServiceClient) {
		return headless.NewClientOrDie(clientOpts, c).NewApplicationClientOrDieWithContext(c.Context())
	}
)

// NewProjectSourceIntegrityCommand returns a new instance of an `argocd proj source-integrity` command
func NewProjectSourceIntegrityCommand(clientOpts *argocdclient.ClientOptions) *cobra.Command {
	command := &cobra.Command{
		Use:     "source-integrity",
		Short:   "Manage criteria for source integrity",
		Example: templates.Examples(msgExamples),
		Run: func(c *cobra.Command, args []string) {
			c.HelpFunc()(c, args)
			os.Exit(1)
		},
	}
	command.AddCommand(NewProjectSourceIntegrityGitCommand(clientOpts))
	return command
}

// NewProjectSourceIntegrityGitCommand returns a new instance of an `argocd proj source-integrity git` command
func NewProjectSourceIntegrityGitCommand(clientOpts *argocdclient.ClientOptions) *cobra.Command {
	command := &cobra.Command{
		Use:     "git",
		Short:   "Manage policies for Git repositories",
		Example: templates.Examples(msgExamples),
		Run: func(c *cobra.Command, args []string) {
			c.HelpFunc()(c, args)
			os.Exit(1)
		},
	}
	command.AddCommand(NewProjectSourceIntegrityGitPoliciesCommand(clientOpts))
	command.AddCommand(NewProjectSourceIntegrityGitInspectRepoCommand(clientOpts))
	return command
}

// NewProjectSourceIntegrityGitPoliciesCommand returns a new instance of an `argocd proj source-integrity git policies` command
func NewProjectSourceIntegrityGitPoliciesCommand(clientOpts *argocdclient.ClientOptions) *cobra.Command {
	command := &cobra.Command{
		Use:     "policies",
		Short:   "Manage git source integrity policies",
		Example: templates.Examples(msgExamples),
		Run: func(c *cobra.Command, args []string) {
			c.HelpFunc()(c, args)
			os.Exit(1)
		},
	}
	command.AddCommand(NewProjectSourceIntegrityGitPoliciesListCommand(clientOpts))
	command.AddCommand(NewProjectSourceIntegrityGitPoliciesAddCommand(clientOpts))
	command.AddCommand(NewProjectSourceIntegrityGitPoliciesDeleteCommand(clientOpts))
	command.AddCommand(NewProjectSourceIntegrityGitPoliciesUpdateCommand(clientOpts))
	return command
}

// NewProjectSourceIntegrityGitPoliciesListCommand returns a new instance of an `argocd proj source-integrity git policies list` command
func NewProjectSourceIntegrityGitPoliciesListCommand(clientOpts *argocdclient.ClientOptions) *cobra.Command {
	command := &cobra.Command{
		Use:   "list PROJECT",
		Short: "List git source integrity policies",
		Long:  "List git source integrity policies.\n\nThe listed policy ID is used to identify given policy in delete and update commands.",
		Example: templates.Examples(`
			# List all git policies for project PROJECT.
			argocd proj source-integrity git policies list PROJECT
		`),
		RunE: cli.WithSignalContextE(func(c *cobra.Command, args []string, _ context.CancelFunc) error {
			ctx := c.Context()

			if len(args) != 1 {
				c.HelpFunc()(c, args)
				os.Exit(1)
			}
			projName := args[0]
			cleanup, projects := newProjectClient(clientOpts, c)
			defer utilio.Close(cleanup)

			proj, err := projects.Get(ctx, &projectpkg.ProjectQuery{Name: projName})
			if err != nil {
				return fmt.Errorf("failed getting project %q: %w", projName, err)
			}

			if proj.Spec.SourceIntegrity == nil || proj.Spec.SourceIntegrity.Git == nil || len(proj.Spec.SourceIntegrity.Git.Policies) == 0 {
				return fmt.Errorf(msgNoGitPolicies, projName)
			}

			listGitGpgPolicies(c.OutOrStdout(), proj)
			return nil
		}),
	}
	return command
}

func listGitGpgPolicies(out io.Writer, proj *v1alpha1.AppProject) {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ID\tGPG-MODE\tGPG-KEYS\tREPO-URLS\tSIGNED-REVISION-ONLY")
	for i, policy := range proj.Spec.SourceIntegrity.Git.Policies {
		gpgMode := "<none>"
		gpgKeys := "<none>"
		if policy.GPG != nil {
			gpgMode = string(policy.GPG.Mode)
			if len(policy.GPG.Keys) > 0 {
				gpgKeys = strings.Join(policy.GPG.Keys, ", ")
			}
		}

		repoURLs := "<none>"
		if len(policy.Repos) > 0 {
			urls := make([]string, 0, len(policy.Repos))
			for _, repo := range policy.Repos {
				urls = append(urls, repo.URL)
			}
			repoURLs = strings.Join(urls, ", ")
		}
		signedTagOnly := policy.SignedRevisionOnly

		_, _ = fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%t\n", i, gpgMode, gpgKeys, repoURLs, signedTagOnly)
	}
	_ = w.Flush()
}

// NewProjectSourceIntegrityGitPoliciesDeleteCommand returns a new instance of an `argocd proj source-integrity git policies delete` command
func NewProjectSourceIntegrityGitPoliciesDeleteCommand(clientOpts *argocdclient.ClientOptions) *cobra.Command {
	var yes bool
	command := &cobra.Command{
		Use:   "delete PROJECT POLICY_ID...",
		Short: "Delete a git source integrity policy",
		Example: templates.Examples(`
			# Delete git policy at index 1 and 3 from project named PROJECT
			argocd proj source-integrity git policies delete PROJECT 1 3
		`),
		RunE: cli.WithSignalContextE(func(c *cobra.Command, args []string, _ context.CancelFunc) error {
			ctx := c.Context()

			if len(args) < 2 {
				c.HelpFunc()(c, args)
				os.Exit(1)
			}

			projName := args[0]
			cleanup, projects := newProjectClient(clientOpts, c)
			defer utilio.Close(cleanup)

			proj, err := projects.Get(ctx, &projectpkg.ProjectQuery{Name: projName})
			if err != nil {
				return fmt.Errorf("failed getting project %q: %w", projName, err)
			}

			if proj.Spec.SourceIntegrity == nil || proj.Spec.SourceIntegrity.Git == nil || len(proj.Spec.SourceIntegrity.Git.Policies) == 0 {
				return fmt.Errorf(msgNoGitPolicies, projName)
			}

			originalPolicyCount := len(proj.Spec.SourceIntegrity.Git.Policies)
			idsToDelete := make(map[int]any)
			for _, policyId := range args[1:] {
				index, err := strconv.Atoi(policyId)
				if err != nil {
					return fmt.Errorf("invalid POLICY_ID '%s'", policyId)
				}

				if index < 0 || index >= originalPolicyCount {
					return fmt.Errorf("the POLICY_ID %d is out of range (0-%d)", index, originalPolicyCount-1)
				}

				idsToDelete[index] = nil
			}

			if !yes {
				idsStr := make([]string, 0, len(idsToDelete))
				for i := range maps.Keys(idsToDelete) {
					idsStr = append(idsStr, strconv.Itoa(i))
				}
				slices.Sort(idsStr)
				prompt := fmt.Sprintf("Are you sure you want to delete policies %s from project %q? [y/N] ", strings.Join(idsStr, ", "), projName)
				if cli.AskToProceedS(prompt) != "y" {
					fmt.Fprintln(c.OutOrStdout(), "Aborted by user.")
					return nil
				}
			}

			// Build a new slice with only policies whose indices are not in the set
			newPolicies := make([]*v1alpha1.SourceIntegrityGitPolicy, 0, originalPolicyCount-len(idsToDelete))
			for i, policy := range proj.Spec.SourceIntegrity.Git.Policies {
				if _, shouldDelete := idsToDelete[i]; !shouldDelete {
					newPolicies = append(newPolicies, policy)
				}
			}
			proj.Spec.SourceIntegrity.Git.Policies = newPolicies

			cleanupSourceIntegrityIfEmpty(proj)

			_, err = projects.Update(ctx, &projectpkg.ProjectUpdateRequest{Project: proj})
			if err != nil {
				return fmt.Errorf("failed updating project %q: %w", projName, err)
			}

			return nil
		}),
	}
	command.Flags().BoolVarP(&yes, "yes", "y", false, "Skip explicit confirmation")
	return command
}

// cleanupSourceIntegrityIfEmpty removes spec.sourceIntegrity from a project if policies are emptied
func cleanupSourceIntegrityIfEmpty(proj *v1alpha1.AppProject) {
	si := proj.Spec.SourceIntegrity
	if si == nil {
		return
	}
	if si.Git != nil && len(si.Git.Policies) == 0 {
		si.Git = nil
	}
	if si.Git == nil && si.Helm == nil {
		proj.Spec.SourceIntegrity = nil
	}
}

// NewProjectSourceIntegrityGitPoliciesAddCommand returns a new instance of an `argocd proj source-integrity git policies add` command
func NewProjectSourceIntegrityGitPoliciesAddCommand(clientOpts *argocdclient.ClientOptions) *cobra.Command {
	var (
		repoURLs           []string
		signedRevisionOnly bool
		gpgMode            string
		gpgKeys            []string
	)
	command := &cobra.Command{
		Use:   "add PROJECT",
		Short: "Add a git source integrity policy",
		Example: templates.Examples(`
			# Add a new git policy with repo URLs and GPG settings
			argocd proj source-integrity git policies add PROJECT \
				--repo-url 'https://github.com/foo/*' \
				--signed-revision-only \
				--gpg-mode strict \
				--gpg-key D56C4FCA57A46444
		`),
		RunE: cli.WithSignalContextE(func(c *cobra.Command, args []string, _ context.CancelFunc) error {
			ctx := c.Context()

			if len(args) != 1 {
				c.HelpFunc()(c, args)
				os.Exit(1)
			}
			cleanup, projects := newProjectClient(clientOpts, c)
			defer utilio.Close(cleanup)

			projName := args[0]
			proj, err := projects.Get(ctx, &projectpkg.ProjectQuery{Name: projName})
			if err != nil {
				return fmt.Errorf("failed getting project %q: %w", projName, err)
			}

			mode, err := validateGpgMode(gpgMode)
			if err != nil {
				return err
			}
			newPolicy := v1alpha1.SourceIntegrityGitPolicy{SignedRevisionOnly: signedRevisionOnly, GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{Mode: mode}}
			for _, url := range repoURLs {
				newPolicy.Repos = append(newPolicy.Repos, v1alpha1.SourceIntegrityGitPolicyRepo{URL: url})
			}
			for _, key := range gpgKeys {
				key, err := sourceintegrity.KeyID(key)
				if err != nil {
					return fmt.Errorf("invalid GPG key ID '%s': %w", key, err)
				}
				newPolicy.GPG.Keys = append(newPolicy.GPG.Keys, key)
			}

			closer, gpgKeyClient := newGpgKeyClient(clientOpts, c)
			defer utilio.Close(closer)
			if err := warnOnProblems(c, &newPolicy, gpgKeyClient); err != nil {
				return err
			}

			if proj.Spec.SourceIntegrity == nil {
				proj.Spec.SourceIntegrity = &v1alpha1.SourceIntegrity{}
			}
			if proj.Spec.SourceIntegrity.Git == nil {
				proj.Spec.SourceIntegrity.Git = &v1alpha1.SourceIntegrityGit{}
			}
			proj.Spec.SourceIntegrity.Git.Policies = append(proj.Spec.SourceIntegrity.Git.Policies, &newPolicy)

			_, err = projects.Update(ctx, &projectpkg.ProjectUpdateRequest{Project: proj})
			if err != nil {
				return fmt.Errorf("failed updating project %q: %w", projName, err)
			}

			// Print resulting policies out of convenience
			listGitGpgPolicies(c.OutOrStdout(), proj)
			return nil
		}),
	}
	command.Flags().StringSliceVar(&repoURLs, "repo-url", []string{}, "Repository URL pattern (can be repeated)")
	command.Flags().BoolVar(&signedRevisionOnly, "signed-revision-only", false, "Only permit syncing from annotated tags and commit SHAs")
	command.Flags().StringVar(&gpgMode, "gpg-mode", "", "GPG verification mode (strict, head, or none)")
	command.Flags().StringSliceVar(&gpgKeys, "gpg-key", []string{}, "GPG key ID (can be repeated)")
	return command
}

func validateGpgMode(gpgMode string) (v1alpha1.SourceIntegrityGitPolicyGPGMode, error) {
	out := v1alpha1.SourceIntegrityGitPolicyGPGMode(gpgMode)

	switch gpgMode {
	case "strict", "head", "none":
		return out, nil
	case "":
		return out, errors.New("gpg-mode must be set")
	default:
		return out, errors.New("gpg-mode must be one of: strict, head, none")
	}
}

// NewProjectSourceIntegrityGitPoliciesUpdateCommand returns a new instance of an `argocd proj source-integrity git policies update` command
func NewProjectSourceIntegrityGitPoliciesUpdateCommand(clientOpts *argocdclient.ClientOptions) *cobra.Command {
	var (
		repoURLs           []string
		deleteRepoURLs     []string
		addRepoURLs        []string
		signedRevisionOnly bool
		gpgMode            string
		gpgKeys            []string
		deleteGPGKeys      []string
		addGPGKeys         []string
		yes                bool
	)
	command := &cobra.Command{
		Use:   "update PROJECT POLICY_ID",
		Short: "Update a git source integrity policy",
		Example: templates.Examples(`
			# Update policy at index to set specific repo URLs, removing the old ones
			argocd proj source-integrity git policies update PROJECT POLICY_ID \
				--repo-url 'https://github.com/foo/*'

			# Update policy at index to add and remove repo URLs
			argocd proj source-integrity git policies update PROJECT POLICY_ID \
				--add-repo-url 'https://github.com/bar/*' \
				--delete-repo-url 'https://github.com/foo/*'

			# Update policy GPG mode and keys
			argocd proj source-integrity git policies update PROJECT POLICY_ID \
				--gpg-mode strict \
				--add-gpg-key D56C4FCA57A46444

			# Update to require annotated tags for a policy
			argocd proj source-integrity git policies update PROJECT POLICY_ID \
				--signed-revision-only=true
		`),
		RunE: cli.WithSignalContextE(func(c *cobra.Command, args []string, _ context.CancelFunc) error {
			ctx := c.Context()

			if len(args) != 2 {
				c.HelpFunc()(c, args)
				os.Exit(1)
			}

			cleanup, projects := newProjectClient(clientOpts, c)
			defer utilio.Close(cleanup)

			projName := args[0]
			proj, err := projects.Get(ctx, &projectpkg.ProjectQuery{Name: projName})
			if err != nil {
				return fmt.Errorf("failed getting project %q: %w", projName, err)
			}

			if proj.Spec.SourceIntegrity == nil || proj.Spec.SourceIntegrity.Git == nil || len(proj.Spec.SourceIntegrity.Git.Policies) == 0 {
				return fmt.Errorf(msgNoGitPolicies, projName)
			}

			index, err := strconv.Atoi(args[1])
			if err != nil {
				return fmt.Errorf("invalid POLICY_ID '%s'", args[1])
			}
			originalPolicyCount := len(proj.Spec.SourceIntegrity.Git.Policies)
			if index < 0 || index >= originalPolicyCount {
				return fmt.Errorf("the POLICY_ID %d is out of range (0-%d)", index, originalPolicyCount-1)
			}
			policy := proj.Spec.SourceIntegrity.Git.Policies[index]

			if len(gpgKeys) > 0 && (len(deleteGPGKeys) > 0 || len(addGPGKeys) > 0) {
				return errors.New("option --gpg-key, cannot be combined with --add-gpg-key or --delete-gpg-key")
			}

			if len(repoURLs) > 0 && (len(deleteRepoURLs) > 0 || len(addRepoURLs) > 0) {
				return errors.New("option --repo-url, cannot be combined with --add-repo-url or --delete-repo-url")
			}

			if len(repoURLs) > 0 {
				var repos []v1alpha1.SourceIntegrityGitPolicyRepo
				for _, url := range repoURLs {
					repos = append(repos, v1alpha1.SourceIntegrityGitPolicyRepo{URL: url})
				}
				policy.Repos = repos
			}
			for _, url := range deleteRepoURLs {
				for i := 0; i < len(policy.Repos); i++ {
					if policy.Repos[i].URL == url {
						policy.Repos = append(policy.Repos[:i], policy.Repos[i+1:]...)
						i--
					}
				}
			}
			for _, url := range addRepoURLs {
				found := false
				for _, repo := range policy.Repos {
					if repo.URL == url {
						found = true
						break
					}
				}
				if !found {
					policy.Repos = append(policy.Repos, v1alpha1.SourceIntegrityGitPolicyRepo{URL: url})
				}
			}

			if c.Flags().Changed("signed-revision-only") {
				policy.SignedRevisionOnly = signedRevisionOnly
			}

			// There are no other types for now, so turning GPG on is the only sensible thing
			if policy.GPG == nil {
				policy.GPG = &v1alpha1.SourceIntegrityGitPolicyGPG{}
			}

			// Update gpg mode
			if gpgMode != "" {
				mode, err := validateGpgMode(gpgMode)
				if err != nil {
					return err
				}
				policy.GPG.Mode = mode
			} else if policy.GPG.Mode == "" {
				// The policy is updated to a gpg one, but this mandatory field is unset
				return errors.New("gpg-mode must be set")
			}

			// Reset keys to a new set
			if len(gpgKeys) > 0 {
				policy.GPG.Keys = make([]string, len(gpgKeys))
				for i, key := range gpgKeys {
					key, err := sourceintegrity.KeyID(key)
					if err != nil {
						return fmt.Errorf("invalid GPG key ID '%s': %w", key, err)
					}
					policy.GPG.Keys[i] = key
				}
			}
			for _, key := range deleteGPGKeys {
				key, err := sourceintegrity.KeyID(key)
				if err != nil {
					return fmt.Errorf("invalid GPG key ID '%s': %w", key, err)
				}
				policy.GPG.Keys = slices.DeleteFunc(policy.GPG.Keys, func(k string) bool {
					k, err := sourceintegrity.KeyID(k)
					return err == nil && k == key
				})
			}
			for _, key := range addGPGKeys {
				key, err := sourceintegrity.KeyID(key)
				if err != nil {
					return fmt.Errorf("invalid GPG key ID '%s': %w", key, err)
				}
				found := slices.ContainsFunc(policy.GPG.Keys, func(k string) bool {
					k, err := sourceintegrity.KeyID(k)
					return err == nil && k == key
				})
				if !found {
					policy.GPG.Keys = append(policy.GPG.Keys, key)
				}
			}

			closer, gpgKeyClient := newGpgKeyClient(clientOpts, c)
			defer utilio.Close(closer)
			if err := warnOnProblems(c, policy, gpgKeyClient); err != nil {
				return err
			}

			// Print resulting policies out of convenience
			listGitGpgPolicies(c.OutOrStdout(), proj)

			if !yes {
				prompt := fmt.Sprintf("Are you sure you want to update policy %d from project %q? [y/N] ", index, projName)
				if cli.AskToProceedS(prompt) != "y" {
					fmt.Fprintln(c.OutOrStdout(), "Aborted by user.")
					return nil
				}
			}
			_, err = projects.Update(ctx, &projectpkg.ProjectUpdateRequest{Project: proj})
			if err != nil {
				return fmt.Errorf("failed updating project %q: %w", projName, err)
			}

			return nil
		}),
	}
	command.Flags().StringVar(&gpgMode, "gpg-mode", "", "Set GPG verification mode (strict, head, or none)")
	command.Flags().StringSliceVar(&repoURLs, "repo-url", []string{}, "Set repository URL pattern (replaces existing)")
	command.Flags().StringSliceVar(&addRepoURLs, "add-repo-url", []string{}, "Add repository URL pattern")
	command.Flags().StringSliceVar(&deleteRepoURLs, "delete-repo-url", []string{}, "Delete repository URL pattern")
	command.Flags().BoolVar(&signedRevisionOnly, "signed-revision-only", false, "Only permit syncing from annotated tags and commit SHAs")
	command.Flags().StringSliceVar(&gpgKeys, "gpg-key", []string{}, "Set GPG key ID (replaces existing)")
	command.Flags().StringSliceVar(&addGPGKeys, "add-gpg-key", []string{}, "Add GPG key ID")
	command.Flags().StringSliceVar(&deleteGPGKeys, "delete-gpg-key", []string{}, "Delete GPG key ID")
	command.Flags().BoolVarP(&yes, "yes", "y", false, "Skip explicit confirmation")
	return command
}

func NewProjectSourceIntegrityGitInspectRepoCommand(clientOpts *argocdclient.ClientOptions) *cobra.Command {
	const shortDescription = "Inspect the Git source integrity of an application in a project"

	var appNamespace string
	command := &cobra.Command{
		Use:   "inspect-repo PROJECT APPNAME",
		Short: shortDescription,
		Long: shortDescription + `

Inspects each Git source of the application without syncing. Verification is always
evaluated as strict mode, even when the project uses head or none.

Requires 'applications, get' RBAC permission.

Exit codes:

- 0: no problems found
- 1: usage error, API/client error, or project has no git source integrity configured
- 2: problematic commits or configuration errors
- 3: no git sources to inspect (e.g. multisource app with helm only sources)
`,
		Args: func(c *cobra.Command, args []string) error {
			if len(args) != 2 {
				c.HelpFunc()(c, args)
				os.Exit(1)
			}

			return nil
		},
		RunE: cli.WithSignalContextE(func(c *cobra.Command, args []string, _ context.CancelFunc) error {
			ctx := c.Context()

			cleanup, applicationClient := newApplicationClient(clientOpts, c)
			defer utilio.Close(cleanup)

			projName := args[0]
			appName, appNs := argo.ParseFromQualifiedName(args[1], appNamespace)

			data, err := applicationClient.InspectGitSourceIntegrity(ctx, &applicationpkg.InspectGitSourceIntegrityQuery{
				Name:         &appName,
				Project:      &projName,
				AppNamespace: &appNs,
			})
			if err != nil {
				fmt.Fprintf(c.ErrOrStderr(), "Failed inspecting git source integrity for application %q: %v\n", appName, err)
				os.Exit(1)
			}

			if len(data.GetItems()) == 0 {
				fmt.Fprintf(c.ErrOrStderr(), "Git source integrity is not configured for any source of application %q, check the project and application configuration.\n", appName)
				os.Exit(3)
			}

			printGitSourceIntegrityResponse(c.OutOrStdout(), data.GetItems())

			if hasSourceIntegrityProblems(data.GetItems()) {
				os.Exit(2)
			}

			return nil
		}),
	}
	command.Flags().StringVarP(&appNamespace, "app-namespace", "N", "", "Only inspect application in namespace")
	return command
}

func hasSourceIntegrityProblems(items []*applicationpkg.InspectGitSourceIntegrityResponse) bool {
	for _, item := range items {
		if item.GetErrorMessage() != "" || len(item.GetCommits()) > 0 {
			return true
		}
	}
	return false
}

func printGitSourceIntegrityResponse(w io.Writer, items []*applicationpkg.InspectGitSourceIntegrityResponse) {
	showSealSignHint := false

	for i, item := range items {
		gitPolicy := item.GetGitPolicy()
		isStrictMode := gitPolicy != nil && gitPolicy.GPG != nil && gitPolicy.GPG.Mode == v1alpha1.SourceIntegrityGitPolicyGPGModeStrict
		if i > 0 {
			fmt.Fprint(w, "\n--------------------------------\n\n")
		}

		printGitSourceIntegrityItemHeader(w, item)

		if item.GetErrorMessage() != "" {
			fmt.Fprintf(w, "\nPROBLEMS: %s\n", item.GetErrorMessage())
		}

		if gitPolicy != nil && !isStrictMode {
			fmt.Fprintln(w, "\nWARNING: Project does not have strict Git/GPG mode enabled. Strict GPG verification is not actually enforced.")
		}

		if len(item.GetCommits()) > 0 {
			showSealSignHint = true

			fmt.Fprintln(w, "\nPROBLEMATIC COMMITS:")
			tabW := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
			fmt.Fprint(tabW, "  Revision\tDate\tAuthor\tSubject\tResult\n")
			for _, commit := range item.GetCommits() {
				fmt.Fprintf(tabW, "  %s\t%s\t%s\t%s\t%s\n",
					cli.StripNonPrintableRunes(commit.GetRevision()),
					cli.StripNonPrintableRunes(formatCommitDate(commit.GetDate())),
					cli.StripNonPrintableRunes(commit.GetAuthor()),
					cli.StripNonPrintableRunes(commit.GetSubject()),
					cli.StripNonPrintableRunes(commit.GetVerificationResult()),
				)
			}
			tabW.Flush()
		} else if item.GetErrorMessage() == "" {
			// if there is error message the source integrity check won't pass
			fmt.Fprintln(w, "\nSource passes strict Git/GPG source integrity checks.")
		}

		// no need to inspect repository if there are no problems or there are problems with source integrity config
		if len(item.GetCommits()) > 0 && item.GetErrorMessage() == "" {
			fmt.Fprintln(w)
			fmt.Fprintln(w, "To inspect repository:")
			fmt.Fprintln(w, "  git fetch --tags")
			resolvedRevision := cli.StripNonPrintableRunes(item.GetResolvedRevision())
			fmt.Fprintf(w, "  git checkout %s\n", shellquote.Join(resolvedRevision))
			fmt.Fprintf(w, "  git log --oneline %s\n", shellquote.Join(resolvedRevision))
			revisions := make([]string, 0, len(item.GetCommits()))
			for _, commit := range item.GetCommits() {
				revisions = append(revisions, cli.StripNonPrintableRunes(commit.GetRevision()))
			}
			if len(revisions) > 0 {
				fmt.Fprintf(w, "  git log -p --no-walk %s [--show-signature]\n", shellquote.Join(revisions...))
			}
		}
	}

	if showSealSignHint {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "To create seal commit (this will trust all problematic commits before the seal commit):")
		fmt.Fprintln(w, `  git commit --allow-empty --signoff --gpg-sign --trailer="Argocd-gpg-seal: <justification>"`)
	}
}

func printGitSourceIntegrityItemHeader(w io.Writer, item *applicationpkg.InspectGitSourceIntegrityResponse) {
	fmt.Fprintf(w, "Repo URL: %s\n", item.GetRepoUrl())
	fmt.Fprintf(w, "Target Revision: %s\n", cli.StripNonPrintableRunes(item.GetTargetRevision()))
	if item.GetErrorMessage() == "" {
		fmt.Fprintf(w, "Resolved Revision: %s\n", cli.StripNonPrintableRunes(item.GetResolvedRevision()))
	}

	gitPolicy := item.GetGitPolicy()
	isStrictMode := gitPolicy != nil && gitPolicy.GPG != nil && gitPolicy.GPG.Mode == v1alpha1.SourceIntegrityGitPolicyGPGModeStrict

	if gitPolicy != nil && gitPolicy.GPG != nil {
		fmt.Fprintf(w, "GPG Mode: %s", gitPolicy.GPG.Mode)
		if !isStrictMode {
			fmt.Fprint(w, " (SIMULATED STRICT MODE)")
		}
		fmt.Fprintln(w)

		fmt.Fprintln(w, "GPG Keys:")
		for _, key := range gitPolicy.GPG.Keys {
			fmt.Fprintf(w, "  %s\n", key)
		}
	}
}

func formatCommitDate(date string) string {
	const gitRFC2822Layout = "Mon, _2 Jan 2006 15:04:05 -0700"

	parsed, err := time.Parse(gitRFC2822Layout, date)
	if err != nil {
		log.Warnf("failed parsing commit date %s: %v", date, err)
		return date
	}
	return parsed.Format(time.RFC1123Z)
}

// warnOnProblems checks if a policy has empty repo URLs or GPG keys and prints warnings
func warnOnProblems(c *cobra.Command, policy *v1alpha1.SourceIntegrityGitPolicy, gpgKeyClient gpgkey.GPGKeyServiceClient) error {
	stderr := c.ErrOrStderr()
	if len(policy.Repos) == 0 {
		_, _ = fmt.Fprintln(stderr, "Warning: Policy has no repository URLs and will never be used")
	}
	if policy.GPG != nil {
		if len(policy.GPG.Keys) == 0 {
			_, _ = fmt.Fprintln(stderr, "Warning: Policy has no GPG keys and will never validate any revision")
		} else {
			absent := make(map[string]any)
			for _, key := range policy.GPG.Keys {
				absent[key] = nil
			}

			keyring, err := gpgKeyClient.List(c.Context(), &gpgkey.GnuPGPublicKeyQuery{})
			if err != nil {
				return fmt.Errorf("failed listing GPG keys: %w", err)
			}
			for _, keyringKey := range keyring.Items {
				delete(absent, keyringKey.KeyID)
			}

			if len(absent) != 0 {
				absentKeys := slices.Collect(maps.Keys(absent))
				slices.Sort(absentKeys)
				_, _ = fmt.Fprintf(stderr,
					"Warning: Following GPG keys are not in repo-server keyring: %s\n",
					strings.Join(absentKeys, ", "),
				)
			}
		}
	}

	return nil
}
