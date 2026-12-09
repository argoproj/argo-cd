package git

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"sort"
	"strings"
	"unicode"
)

// ComputePathHash generates a deterministic hash from a list of sparse-checkout
// paths. Inputs are normalized first (see normalizeSparsePaths) so that a
// user-supplied slice like ["app-a/"] hashes to the same value as git's
// canonical form ["app-a"] returned by `git sparse-checkout list`. Without this
// normalization, recovering an existing on-disk workdir at Init time would
// produce a different hash than the runtime lookup and orphan the directory.
// Returns the first 16 hex characters of the SHA256 hash.
func ComputePathHash(paths []string) string {
	normalized := normalizeSparsePaths(paths)
	if len(normalized) == 0 {
		return ""
	}

	combined := strings.Join(normalized, ",")
	hash := sha256.Sum256([]byte(combined))

	// 16 hex chars = 8 bytes = 2^64 distinct values, ample for this use.
	return hex.EncodeToString(hash[:])[:16]
}

// NormalizeSparsePaths validates cone-mode sparse paths and returns their
// canonical form. Entries git would reject (escaping the repo, globs, flags)
// make `git sparse-checkout set` fail, so they are rejected up front.
func NormalizeSparsePaths(paths []string) ([]string, error) {
	for _, p := range paths {
		switch {
		case strings.ContainsAny(p, "*?[\\"):
			return nil, fmt.Errorf("invalid sparse path %q: must be a directory, not a pattern", p)
		// The secret stores the list comma-joined, and `sparse-checkout list` C-quotes '"', so neither would round-trip.
		case strings.ContainsAny(p, `,"`) || strings.ContainsFunc(p, unicode.IsControl):
			return nil, fmt.Errorf(`invalid sparse path %q: must not contain ',', '"' or control characters`, p)
		}
	}
	normalized := normalizeSparsePaths(paths)
	if len(paths) > 0 && len(normalized) == 0 {
		return nil, fmt.Errorf("invalid sparse paths %q: no directory given", paths)
	}
	// Checked after normalization, which can expose them: "/-x" becomes "-x", "/ ../x" becomes "../x".
	for _, p := range normalized {
		switch {
		case strings.HasPrefix(p, "-"):
			return nil, fmt.Errorf("invalid sparse path %q: must not start with '-'", p)
		case p == ".." || strings.HasPrefix(p, "../"):
			return nil, fmt.Errorf("invalid sparse path %q: must not reference a parent directory", p)
		}
	}
	return normalized, nil
}

// normalizeSparsePaths returns a canonical, hash-stable form of the input:
//   - trims surrounding whitespace, matching how the Repository secret is read back
//   - lexically cleans each entry (path.Clean), so "./charts", "charts/./sub",
//     and "charts//sub" hash identically to git's canonical "charts" /
//     "charts/sub" as printed by `git sparse-checkout list`
//   - strips leading and trailing '/' (git cone-mode strips trailing slashes
//     and rejects leading slashes; stripping both lets a user's "/charts" or
//     "charts/" hash identically to git's stored "charts")
//   - drops empty and "." entries (post-clean)
//   - removes exact duplicates and entries under another entry ("apps/foo"
//     alongside "apps"), which git's cone mode drops from `sparse-checkout list`
//   - sorts alphabetically
func normalizeSparsePaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		// Repeat until stable: trimming can expose more slashes, spaces or "." ("/ /a", "/ ./a").
		for {
			q := strings.TrimFunc(path.Clean(p), func(r rune) bool { return r == '/' || unicode.IsSpace(r) })
			if q == p {
				break
			}
			p = q
		}
		if p != "" && p != "." {
			seen[p] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		covered := false
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			if _, ok := seen[d]; ok {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}
