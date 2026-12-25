package v1alpha1

import (
	"errors"
	"fmt"
	"maps"
	"slices"
)

const (
	SourceIntegrityMethodNameGitGPG         = "GIT/GPG"
	SourceIntegrityMethodNameHelmProvenance = "HELM/PROVENANCE"
)

// +kubebuilder:validation:XValidation:rule="has(self.git) || has(self.helm)",message="sourceIntegrity must specify at least one of git or helm"
type SourceIntegrity struct {
	// Git - policies for git source verification
	Git *SourceIntegrityGit `json:"git,omitempty" protobuf:"bytes,1,name=git"`
	// Helm - policies for Helm chart provenance verification
	Helm *SourceIntegrityHelm `json:"helm,omitempty" protobuf:"bytes,2,name=helm"`
}

type SourceIntegrityGit struct {
	Policies []*SourceIntegrityGitPolicy `json:"policies" protobuf:"bytes,1,name=policies"`
}

type SourceIntegrityGitPolicy struct {
	// List of repository criteria restricting repositories the policy will apply to
	Repos []SourceIntegrityGitPolicyRepo `json:"repos" protobuf:"bytes,1,name=repos"`
	// Verify GPG commit/tag signatures
	GPG *SourceIntegrityGitPolicyGPG `json:"gpg" protobuf:"bytes,2,name=gpg"` // A mandatory field until there are alternatives
	// Only permit syncing from annotated tags and full commit SHAs.
	SignedRevisionOnly bool `json:"signedRevisionOnly,omitempty" protobuf:"varint,3,opt,name=signedRevisionOnly"`
}

type SourceIntegrityGitPolicyRepo struct {
	// URL specifier, glob.
	URL string `json:"url" protobuf:"bytes,1,name=url"`
}

type SourceIntegrityGitPolicyGPGMode string

var (
	// SourceIntegrityGitPolicyGPGModeNone performs no verification at all. This is useful for troubleshooting.
	SourceIntegrityGitPolicyGPGModeNone SourceIntegrityGitPolicyGPGMode = "none"
	// SourceIntegrityGitPolicyGPGModeHead verifies the current target revision, an annotated tag, or a commit.
	SourceIntegrityGitPolicyGPGModeHead SourceIntegrityGitPolicyGPGMode = "head"
	// SourceIntegrityGitPolicyGPGModeStrict verifies all ancestry of target revision all the way to git init or seal commits.
	// If pointing to an annotated tag, it verifies both the tag signature and the commit history.
	SourceIntegrityGitPolicyGPGModeStrict SourceIntegrityGitPolicyGPGMode = "strict"
)

// SourceIntegrityGitPolicyGPG verifies that the commit(s) are both correctly signed by a key in the repo-server keyring,
// and that they are signed by one of the key listed in Keys.
//
// This policy can be deactivated through the ARGOCD_GPG_ENABLED environment variable.
//
// Note the listing of problematic commits/signatures reported when "strict" mode validation fails may not be complete.
// This means that a user that has addressed all problems reported by source integrity check can run into
// further problematic signatures on a subsequent attempt. That happens namely when history contains seal commits signed
// with gpg keys that are in the keyring, but not listed in Keys.
type SourceIntegrityGitPolicyGPG struct {
	Mode SourceIntegrityGitPolicyGPGMode `json:"mode" protobuf:"bytes,1,name=mode"`
	// List of key IDs to trust. The keys need to be in the repository server keyring.
	Keys []string `json:"keys" protobuf:"bytes,3,name=keys"`
}

// SourceIntegrityHelm holds policies for Helm chart provenance verification.
type SourceIntegrityHelm struct {
	Policies []*SourceIntegrityHelmPolicy `json:"policies" protobuf:"bytes,1,name=policies"`
}

// SourceIntegrityHelmPolicy applies Provenance to Helm repositories matching Repos.
type SourceIntegrityHelmPolicy struct {
	Repos      []SourceIntegrityHelmPolicyRepo      `json:"repos" protobuf:"bytes,1,name=repos"`
	Provenance *SourceIntegrityHelmPolicyProvenance `json:"provenance" protobuf:"bytes,2,name=provenance"`
}

// SourceIntegrityHelmPolicyRepo is a glob matched against the Helm repoURL; a leading ! excludes.
type SourceIntegrityHelmPolicyRepo struct {
	URL string `json:"url" protobuf:"bytes,1,name=url"`
}

// SourceIntegrityHelmPolicyProvenance requires the chart's .prov file to be signed by one of Keys
// and to carry the chart's digest. An empty Keys list rejects every chart.
type SourceIntegrityHelmPolicyProvenance struct {
	Keys []string `json:"keys" protobuf:"bytes,1,rep,name=keys"`
}

// CacheKey computes a unique string key to be used for caching.
// The key's value will change if any of the fields in SourceIntegrity change.
func (s *SourceIntegrity) CacheKey() string {
	return s.String()
}

// ConfiguredMethods returns the list of names of methods that are configured for the SourceIntegrity.
func (s *SourceIntegrity) ConfiguredMethods() []string {
	methods := make([]string, 0)
	if s == nil {
		return methods
	}
	if s.Git != nil {
		methods = append(methods, getGitSourceIntegrityMethods(s.Git.Policies)...)
	}
	if s.Helm != nil && slices.ContainsFunc(s.Helm.Policies, func(p *SourceIntegrityHelmPolicy) bool { return p != nil && p.Provenance != nil }) {
		methods = append(methods, SourceIntegrityMethodNameHelmProvenance)
	}
	return methods
}

func getGitSourceIntegrityMethods(policies []*SourceIntegrityGitPolicy) []string {
	methods := make(map[string]any, 0)
	for _, policy := range policies {
		if policy == nil {
			continue
		}

		if policy.GPG != nil {
			methods[SourceIntegrityMethodNameGitGPG] = nil
		}
	}

	return slices.Sorted(maps.Keys(methods))
}

// SourceIntegrityCheckResult represents a conclusion of the SourceIntegrity evaluation.
// Each check performed on a source(es), holds a check item representing all checks performed.
type SourceIntegrityCheckResult struct {
	// Checks holds a list of checks performed, with their eventual problems. If a check is not specified here,
	// it means it was not performed.
	Checks []SourceIntegrityCheckResultItem `protobuf:"bytes,1,opt,name=checks"`
}

type SourceIntegrityCheckResultItem struct {
	// Name of the check that is human-understandable pointing out to the kind of verification performed.
	Name string `protobuf:"bytes,1,name=name"`
	// Problems is a list of messages explaining why the check failed. Empty list means the check has succeeded.
	Problems []string `protobuf:"bytes,2,name=problems"`
}

func (r *SourceIntegrityCheckResult) PassedChecks() (names []string) {
	names = []string{}
	for _, item := range r.Checks {
		if len(item.Problems) == 0 {
			names = append(names, item.Name)
		}
	}
	return names
}

func (r *SourceIntegrityCheckResult) AsError() error {
	if r == nil {
		return nil
	}
	var errs []error
	for _, check := range r.Checks {
		for _, p := range check.Problems {
			errs = append(errs, fmt.Errorf("%s: %s", check.Name, p))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	return nil
}

// IsValid reports if some of the performed checks had any problem
func (r *SourceIntegrityCheckResult) IsValid() bool {
	for _, item := range r.Checks {
		if len(item.Problems) > 0 {
			return false
		}
	}
	return true
}

// InjectSourceName updates the names of the checks with a new prefix. This is to distinguish results reported when
// checking multiple sources.
func (r *SourceIntegrityCheckResult) InjectSourceName(sourceName string) {
	if r == nil {
		return
	}
	for chi, check := range r.Checks {
		for pi, problem := range check.Problems {
			r.Checks[chi].Problems[pi] = fmt.Sprintf("%s: %s", sourceName, problem)
		}
	}
}
