package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"golang.org/x/mod/semver"
)

/**
This script is used to determine the previous version of a release based on the current version. It is used to help
generate release notes for a new release.
*/

func main() {
	if len(os.Args) < 2 {
		fmt.Println("Usage: go run get-previous-version-for-release-notes.go <version being released>")
		return
	}

	proposedTag := os.Args[1]

	tags, err := getGitTags(context.Background())
	if err != nil {
		fmt.Printf("Error getting git tags: %v\n", err)
		return
	}

	published, err := getPublishedReleaseTags(context.Background())
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error listing published GitHub releases: %v\n", err)
		os.Exit(1)
	}
	if len(published) == 0 {
		// A fork used for test releases may have tags but no published releases.
		fmt.Fprintln(os.Stderr, "No published GitHub releases found; considering every tag.")
	} else {
		tags = removeUnpublishedTags(tags, published)
	}

	previousTag, err := findPreviousTag(proposedTag, tags)
	if err != nil {
		fmt.Printf("Error finding previous tag: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("%s\n", previousTag)
}

func extractPatchAndRC(tag string) (string, string, error) {
	re := regexp.MustCompile(`^v\d+\.\d+\.(\d+)(?:-rc(\d+))?$`)
	matches := re.FindStringSubmatch(tag)
	if len(matches) < 2 {
		return "", "", fmt.Errorf("invalid tag format: %s", tag)
	}
	patch := matches[1]
	rc := "0"
	if len(matches) == 3 && matches[2] != "" {
		rc = matches[2]
	}
	return patch, rc, nil
}

func removeInvalidTags(tags []string) []string {
	var validTags []string
	for _, tag := range tags {
		if _, _, err := extractPatchAndRC(tag); err == nil {
			validTags = append(validTags, tag)
		}
	}
	return validTags
}

// removeUnpublishedTags drops tags that have no published GitHub release, such as a tag whose release
// build failed. Release notes compare against the previous tag, so an unpublished tag would hide the
// changes it contained.
func removeUnpublishedTags(tags []string, published map[string]bool) []string {
	var validTags []string
	for _, tag := range tags {
		if published[tag] {
			validTags = append(validTags, tag)
		}
	}
	return validTags
}

func removeNewerOrEqualTags(proposedTag string, tags []string) []string {
	var validTags []string
	for _, tag := range tags {
		if semver.Compare(tag, proposedTag) < 0 {
			validTags = append(validTags, tag)
		}
	}
	return validTags
}

func removeTagsFromSameMinorSeries(proposedTag string, tags []string) []string {
	var validTags []string
	proposedMinor := semver.MajorMinor(proposedTag)
	for _, tag := range tags {
		if semver.MajorMinor(tag) != proposedMinor {
			validTags = append(validTags, tag)
		}
	}
	return validTags
}

func getMostRecentTag(tags []string) string {
	var mostRecentTag string
	for _, tag := range tags {
		if mostRecentTag == "" || semver.Compare(tag, mostRecentTag) > 0 {
			mostRecentTag = tag
		}
	}
	return mostRecentTag
}

func findPreviousTag(proposedTag string, tags []string) (string, error) {
	tags = removeInvalidTags(tags)
	tags = removeNewerOrEqualTags(proposedTag, tags)

	proposedPatch, proposedRC, _ := extractPatchAndRC(proposedTag) // Ignore the error, we already filtered out invalid tags.
	if proposedRC == "0" && proposedPatch == "0" {
		// If we're cutting the first patch of a new minor release series, don't consider tags in the same minor release
		// series. We want to compare to the latest tag in the previous minor release series.
		tags = removeTagsFromSameMinorSeries(proposedTag, tags)
	}

	previousTag := getMostRecentTag(tags)
	if previousTag == "" {
		return "", fmt.Errorf("no matching tag found for tags: %s", strings.Join(tags, ", "))
	}
	return previousTag, nil
}

func getGitTags(ctx context.Context) ([]string, error) {
	cmd := exec.CommandContext(ctx, "git", "tag", "--sort=-v:refname")
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("error executing git command: %v", err)
	}

	tags := strings.Split(string(output), "\n")
	var semverTags []string
	for _, tag := range tags {
		if semver.IsValid(tag) {
			semverTags = append(semverTags, tag)
		}
	}

	return semverTags, nil
}

// getPublishedReleaseTags returns the tags of the repository's published (non-draft) GitHub releases.
// The repository is GITHUB_REPOSITORY, which GitHub Actions sets, or argoproj/argo-cd.
func getPublishedReleaseTags(ctx context.Context) (map[string]bool, error) {
	repo := os.Getenv("GITHUB_REPOSITORY")
	if repo == "" {
		repo = "argoproj/argo-cd"
	}
	cmd := exec.CommandContext(ctx, "gh", "release", "list", "--repo", repo, "--exclude-drafts", "--limit", "10000", "--json", "tagName", "--jq", ".[].tagName")
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("error executing gh command: %w", err)
	}
	published := map[string]bool{}
	for _, tag := range strings.Fields(string(output)) {
		published[tag] = true
	}
	return published, nil
}
