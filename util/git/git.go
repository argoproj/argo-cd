package git

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
)

// EnsurePrefix idempotently ensures that a base string has a given prefix.
func ensurePrefix(s, prefix string) string {
	if !strings.HasPrefix(s, prefix) {
		s = prefix + s
	}
	return s
}

var (
	commitSHARegex = regexp.MustCompile("^[0-9A-Fa-f]{40}$")
	sshURLRegex    = regexp.MustCompile("^(ssh://)?([^/:]*?)@[^@]+$")
	httpsURLRegex  = regexp.MustCompile("^(https://).*")
	httpURLRegex   = regexp.MustCompile("^(http://).*")
)

// IsCommitSHA returns whether or not a string is a 40 character SHA-1
func IsCommitSHA(sha string) bool {
	return commitSHARegex.MatchString(sha)
}

var truncatedCommitSHARegex = regexp.MustCompile("^[0-9A-Fa-f]{7,}$")

// IsTruncatedCommitSHA returns whether or not a string is a truncated  SHA-1
func IsTruncatedCommitSHA(sha string) bool {
	return truncatedCommitSHARegex.MatchString(sha)
}

// SanitizeRepoURL strips any embedded userinfo (e.g. https://token@host/org/repo) from a
// repository URL so credentials are not leaked when the URL is logged or exported (e.g. as a
// tracing span attribute). If the URL cannot be parsed it is returned unchanged.
func SanitizeRepoURL(repoURL string) string {
	u, err := url.Parse(repoURL)
	if err != nil || u.User == nil {
		return repoURL
	}
	u.User = nil
	return u.String()
}

func SameURL(leftRepo, rightRepo string) bool {
	normalLeft := NormalizeGitURLAllowInvalid(leftRepo)
	normalRight := NormalizeGitURLAllowInvalid(rightRepo)
	return normalLeft != "" && normalRight != "" && normalLeft == normalRight
}

// NormalizeGitURLAllowInvalid is similar to NormalizeGitURL, except returning an original url if the url is invalid.
// Needed to allow a deletion of repos with invalid urls. See https://github.com/argoproj/argo-cd/issues/20921.
func NormalizeGitURLAllowInvalid(repo string) string {
	normalized := NormalizeGitURL(repo)
	if normalized == "" {
		return repo
	}
	return normalized
}

// trimGitSuffixFromURL strips trailing ".git" suffixes from repoURL's path or opaque
// component (for SCP-style URLs without a user such as host:org/repo.git) while keeping
// RawPath aligned at the same decoded byte boundary so percent-encoded separators (such as %2f)
// and encoded ".git" suffixes (such as %2egit) are handled consistently without touching query
// or fragment components.
func trimGitSuffixFromURL(repoURL *url.URL) {
	if repoURL.Opaque != "" && repoURL.Path == "" {
		for strings.HasSuffix(repoURL.Opaque, ".git") {
			repoURL.Opaque = strings.TrimSuffix(repoURL.Opaque, ".git")
		}
		return
	}
	trimmed := false
	for strings.HasSuffix(repoURL.Path, ".git") {
		repoURL.Path = strings.TrimSuffix(repoURL.Path, ".git")
		trimmed = true
	}
	if !trimmed || repoURL.RawPath == "" {
		return
	}
	// Walk RawPath forward counting decoded bytes until we reach len(repoURL.Path).
	// Each valid %XX escape decodes to one byte; all other bytes map 1:1.
	targetLen := len(repoURL.Path)
	rawIdx := 0
	for decLen := 0; rawIdx < len(repoURL.RawPath) && decLen < targetLen; decLen++ {
		if repoURL.RawPath[rawIdx] == '%' && rawIdx+3 <= len(repoURL.RawPath) {
			rawIdx += 3
			continue
		}
		rawIdx++
	}
	repoURL.RawPath = repoURL.RawPath[:rawIdx]
}

// shouldKeepSSHScheme reports whether stripping "ssh://" from an already-parsed SSH URL
// would cause a subsequent NormalizeGitURL call to parse the URL differently.
func shouldKeepSSHScheme(repoURL *url.URL) bool {
	if repoURL.Scheme != "ssh" {
		return false
	}
	// Keep ssh:// when Host contains ':' (explicit port such as :22, empty port ':',
	// or IPv6 literal) so the colon is not rewritten to '/' or rejected on re-entry.
	if strings.Contains(repoURL.Host, ":") {
		return true
	}
	// Keep ssh:// when userinfo carries a password (':'), otherwise stripping ssh://
	// leaves a colon before '@' that IsSSHURL and url.Parse reject on re-entry.
	if repoURL.User != nil {
		if _, hasPassword := repoURL.User.Password(); hasPassword {
			return true
		}
	}
	// Keep ssh:// for userless authority-only hosts ending in ".git" (such as ssh://alias.git),
	// otherwise stripping "ssh://" causes the next call to parse the host as a relative path
	// and trim ".git".
	if repoURL.User == nil && repoURL.Path == "" && strings.HasSuffix(repoURL.Host, ".git") {
		return true
	}
	return false
}

// NormalizeGitURL normalizes a git URL for purposes of comparison, as well as preventing redundant
// local clones (by normalizing various forms of a URL to a consistent location).
// Prefer using SameURL() over this function when possible. This algorithm may change over time
// and should not be considered stable from release to release
func NormalizeGitURL(repo string) string {
	repo = strings.ToLower(strings.TrimSpace(repo))
	if yes, _ := IsSSHURL(repo); yes {
		if !strings.HasPrefix(repo, "ssh://") {
			// Replace the host:path colon in SCP-style SSH URLs (user@host:path) with a slash,
			// otherwise net/url.Parse will interpret it incorrectly as the port. Leave a colon
			// inside an already-normalized path, fragment, or query string (such as ?x=a:b)
			// untouched while still rewriting host:path when '?' is a hostname glob wildcard.
			colonIdx := strings.IndexByte(repo, ':')
			sepIdx := strings.IndexAny(repo, "/#")
			if colonIdx != -1 && (sepIdx == -1 || colonIdx < sepIdx) {
				queryIdx := strings.IndexByte(repo, '?')
				if queryIdx == -1 || queryIdx > colonIdx || !strings.ContainsAny(repo[queryIdx:colonIdx], "=&") {
					repo = repo[:colonIdx] + "/" + repo[colonIdx+1:]
				}
			}
			repo = ensurePrefix(repo, "ssh://")
		}
	}
	repoURL, err := url.Parse(repo)
	if err != nil {
		return ""
	}
	trimGitSuffixFromURL(repoURL)
	normalized := strings.ToLower(repoURL.String())
	if shouldKeepSSHScheme(repoURL) {
		return normalized
	}
	return strings.TrimPrefix(normalized, "ssh://")
}

// NormalizeGitURLForMatching normalizes a git URL using NormalizeGitURL and strips any
// retained "ssh://" scheme prefix so glob and prefix matchers compare explicit-port, IPv6,
// or credential-bearing SSH URLs uniformly with schemeless SSH patterns and prefixes
// without conflating explicit ports (":port") with SCP path segments ("/path").
// Do not persist or re-normalize its return value as a canonical URL.
func NormalizeGitURLForMatching(repo string) string {
	return strings.TrimPrefix(NormalizeGitURL(repo), "ssh://")
}

func isQueryDelimiterAt(s string, idx, limit int) bool {
	segment := s[idx+1 : limit]
	if sep := strings.IndexAny(segment, "/?"); sep != -1 {
		segment = segment[:sep]
	}
	eqIdx := strings.IndexByte(segment, '=')
	if eqIdx <= 0 {
		return false
	}
	prefix := s[:idx]
	// Treat '?' as a query delimiter only when the path before '?' already ends in a git
	// repo suffix or the query carries ':'.
	return strings.HasSuffix(prefix, ".git") || strings.HasSuffix(prefix, "%2egit") || strings.Contains(segment[eqIdx:], ":")
}

func patternAuthorityEnd(lower string) int {
	if schemeIdx := strings.Index(lower, "://"); schemeIdx != -1 {
		afterScheme := schemeIdx + 3
		if slashRel := strings.IndexByte(lower[afterScheme:], '/'); slashRel != -1 {
			return afterScheme + slashRel
		}
		return len(lower)
	}
	if yes, _ := IsSSHURL(lower); yes {
		if sepRel := strings.IndexAny(lower, ":/"); sepRel != -1 {
			return sepRel
		}
		return len(lower)
	}
	if sepIdx := strings.IndexAny(lower, ":/"); sepIdx != -1 {
		return sepIdx
	}
	return 0
}

func replaceWildcardsBefore(lower, placeholder string, scanEnd int) (string, int) {
	var b strings.Builder
	b.Grow(len(lower))
	count := 0
	for i := range scanEnd {
		if lower[i] == '?' {
			b.WriteString(placeholder)
			count++
			continue
		}
		b.WriteByte(lower[i])
	}
	b.WriteString(lower[scanEnd:])
	return b.String(), count
}

func normalizePatternCandidate(lower, unescaped string, limit, splitIdx int, escapeDelimiter bool) string {
	scanEnd := limit
	if splitIdx >= 0 {
		scanEnd = splitIdx
	}
	if !strings.Contains(lower[:scanEnd], "?") {
		norm := NormalizeGitURLForMatching(lower)
		if norm != "" && splitIdx >= 0 && escapeDelimiter {
			return strings.Replace(norm, "?", `\?`, 1)
		}
		return norm
	}
	// Substitute wildcard '?' characters with a URL-safe lowercase token absent from the input
	// (raw and decoded) whose distinct endpoints ('x'...'z') cannot overlap adjacent text.
	mid := "0"
	var placeholder, replaced string
	for {
		placeholder = "xqmark" + mid + "z"
		if !strings.Contains(lower, placeholder) && !strings.Contains(unescaped, placeholder) {
			var count int
			replaced, count = replaceWildcardsBefore(lower, placeholder, scanEnd)
			if strings.Count(replaced, placeholder) == count {
				break
			}
		}
		mid += "0"
	}
	norm := NormalizeGitURLForMatching(replaced)
	if norm == "" {
		return ""
	}
	if splitIdx >= 0 && escapeDelimiter {
		norm = strings.Replace(norm, "?", `\?`, 1)
	}
	return strings.ReplaceAll(norm, placeholder, "?")
}

func preparePatternLower(pattern string) (lower, unescaped string, limit int) {
	lower = strings.ToLower(strings.TrimSpace(pattern))
	limit = len(lower)
	if fragIdx := strings.IndexByte(lower, '#'); fragIdx != -1 {
		limit = fragIdx
	}
	decoded, err := url.PathUnescape(lower)
	if err != nil {
		return lower, lower, limit
	}
	return lower, strings.ToLower(decoded), limit
}

// NormalizeGitURLPatternForMatching normalizes an AppProject SourceRepos glob pattern
// for matching without treating '?' single-character wildcards as URL query delimiters,
// while preserving explicit query boundaries so trailing ".git" suffixes and SCP
// host:path colons normalize consistently with literal repository URLs.
func NormalizeGitURLPatternForMatching(pattern string) string {
	if !strings.Contains(pattern, "?") {
		return NormalizeGitURLForMatching(pattern)
	}
	lower, unescaped, limit := preparePatternLower(pattern)
	splitIdx := -1
	for i := range limit {
		if lower[i] == '?' && isQueryDelimiterAt(lower, i, limit) {
			splitIdx = i
			break
		}
	}
	return normalizePatternCandidate(lower, unescaped, limit, splitIdx, false)
}

// NormalizeGitURLPatternsForMatching returns all distinct normalized forms of an AppProject
// SourceRepos glob pattern: an all-wildcard form plus one escaped-delimiter query form per '?'
// between the authority and any '#' fragment so ambiguous patterns match both path-wildcard and
// query-bearing repository URLs without allowing escaped query delimiters to match other characters.
func NormalizeGitURLPatternsForMatching(pattern string) []string {
	if !strings.Contains(pattern, "?") {
		norm := NormalizeGitURLForMatching(pattern)
		if norm == "" {
			return nil
		}
		return []string{norm}
	}
	lower, unescaped, limit := preparePatternLower(pattern)
	var out []string
	if wildcardNorm := normalizePatternCandidate(lower, unescaped, limit, -1, false); wildcardNorm != "" {
		out = append(out, wildcardNorm)
	}
	authorityEnd := patternAuthorityEnd(lower)
	for i := authorityEnd; i < limit; i++ {
		if lower[i] != '?' {
			continue
		}
		if queryNorm := normalizePatternCandidate(lower, unescaped, limit, i, true); queryNorm != "" && !slices.Contains(out, queryNorm) {
			out = append(out, queryNorm)
		}
	}
	return out
}

// IsSSHURL returns true if supplied URL is SSH URL
func IsSSHURL(url string) (bool, string) {
	matches := sshURLRegex.FindStringSubmatch(url)
	if len(matches) > 2 {
		return true, matches[2]
	}
	return false, ""
}

// SSHHostWithPort returns host:port for the given SSH repo URL in the format
// expected by known_hosts lookups (net.JoinHostPort). Returns an empty string
// for non-SSH URLs, URLs that cannot be parsed, or URLs without a host. Port
// defaults to 22 when not present.
func SSHHostWithPort(repoURL string) string {
	if isSSH, _ := IsSSHURL(repoURL); !isSSH {
		return ""
	}
	ep, err := transport.NewEndpoint(repoURL)
	if err != nil || ep.Host == "" {
		return ""
	}
	// transport.NewEndpoint wraps IPv6 hosts in brackets; strip them so that
	// net.JoinHostPort doesn't end up double-bracketing the result.
	host := strings.TrimSuffix(strings.TrimPrefix(ep.Host, "["), "]")
	port := ep.Port
	if port <= 0 {
		port = 22
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// IsHTTPSURL returns true if supplied URL is HTTPS URL
func IsHTTPSURL(url string) bool {
	return httpsURLRegex.MatchString(url)
}

// IsHTTPURL returns true if supplied URL is HTTP URL
func IsHTTPURL(url string) bool {
	return httpURLRegex.MatchString(url)
}

// TestRepo tests if a repo exists and is accessible with the given credentials
func TestRepo(repo string, creds Creds, insecure bool, enableLfs bool, proxy string, noProxy string) error {
	if NormalizeGitURL(repo) == "" {
		return fmt.Errorf("unable to initialize git client: repository %q cannot be initialized: %w", SanitizeRepoURL(repo), ErrInvalidRepoURL)
	}
	// ls-remote doesn't need a local checkout, so the client has no root directory.
	client, err := NewClientExt(repo, "", creds, insecure, enableLfs, proxy, noProxy)
	if err != nil {
		return fmt.Errorf("unable to initialize git client: %w", err)
	}
	_, err = client.LsRemote("HEAD")
	if err != nil {
		return fmt.Errorf("unable to ls-remote HEAD on repository: %w", err)
	}
	return nil
}

// IsShortRef determines if the supplied revision is a short ref (e.g. "master" instead of "refs/heads/master").
// ref.Name().Short() is an expensive call to be performed in a loop over all refs in a repository, so we want to avoid calling it if we can determine up front that the supplied revision is not a short ref.
// The intention is to optimize for a case where the full ref string is supplied, as comparing the full ref string is cheaper than calling Short() on every ref in the loop.
// If the supplied revision is a short ref, we will compare it with the short version of each ref in the loop.
// If the supplied revision is not a short ref, we will compare it with the full ref string in the loop, which is cheaper than calling Short() on every ref.
// This performance optimization is based on the observation coming from larger repositories where the number of refs can be in the order of tens of thousands,
// and we want to avoid calling Short() on every ref if we can determine up front that the supplied revision is not a short ref.
func IsShortRef(revision string) bool {
	refTentative := plumbing.NewReferenceFromStrings(revision, "dummyHash")
	return refTentative.Name().Short() == revision
}
