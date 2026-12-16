package kube

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// EnvKubeCacheDir is the environment variable read by k8s.io/cli-runtime to locate the kubectl disk cache.
const EnvKubeCacheDir = "KUBECACHEDIR"

const (
	kubeClustersCacheSubdir  = "clusters"
	kubeDiscoveryCacheSubdir = "discovery"

	// maxClusterCacheDirNameLen caps the flattened per-cluster directory name to common filesystem NAME_MAX
	// limits (255 bytes) so long proxy URLs never fail disk cache writes with ENAMETOOLONG.
	maxClusterCacheDirNameLen = 255
	clusterCacheHashByteLen   = 16
)

var (
	// clusterCacheDirIllegalChars replaces every character outside [0-9A-Za-z_.] with '_' so each
	// cluster gets a single flat directory under <KUBECACHEDIR>/clusters/.
	clusterCacheDirIllegalChars = regexp.MustCompile(`[^\w.]`)

	// discoveryCacheDirIllegalChars mirrors k8s.io/cli-runtime/pkg/genericclioptions.overlyCautiousIllegalFileCharacters
	// so legacy <KUBECACHEDIR>/discovery/<host> directories match cli-runtime's computeDiscoverCacheDir layout.
	discoveryCacheDirIllegalChars = regexp.MustCompile(`[^(\w/.)]`)
)

// ClusterKubeCacheDir returns the per-cluster cache directory under KUBECACHEDIR (<KUBECACHEDIR>/clusters/<safe-host>)
// that isolates both the HTTP (OpenAPI) and discovery caches for a target cluster.
// It returns "" if KUBECACHEDIR is unset/empty or if host is empty or unsafe (e.g. contains path traversal segments).
func ClusterKubeCacheDir(host string) string {
	cacheDir := strings.TrimSpace(os.Getenv(EnvKubeCacheDir))
	if cacheDir == "" {
		return ""
	}
	return clusterKubeCacheDirIn(cacheDir, host)
}

// LegacyDiscoveryCacheDir returns the legacy kubectl discovery cache directory (<KUBECACHEDIR>/discovery/<safe-host>)
// computed using the same host sanitization as k8s.io/cli-runtime's computeDiscoverCacheDir.
// It returns "" if KUBECACHEDIR is unset/empty or if host is empty or unsafe (e.g. contains path traversal segments).
func LegacyDiscoveryCacheDir(host string) string {
	cacheDir := strings.TrimSpace(os.Getenv(EnvKubeCacheDir))
	if cacheDir == "" {
		return ""
	}
	return legacyDiscoveryCacheDirIn(cacheDir, host)
}

// KubeCacheDirCovers reports whether dir is identical to target or is a strict ancestor directory of target.
// Callers use this before os.RemoveAll(dir) to verify no active cluster's cache directory would be deleted.
func KubeCacheDirCovers(dir, target string) bool {
	if dir == "" || target == "" {
		return false
	}
	cleanDir := filepath.Clean(dir)
	cleanTarget := filepath.Clean(target)
	return cleanDir == cleanTarget || isStrictlySubpath(cleanDir, cleanTarget)
}

func clusterKubeCacheDirIn(cacheDir, host string) string {
	schemelessHost, ok := stripAndValidateHost(host)
	if !ok {
		return ""
	}
	schemelessHost = strings.TrimRight(schemelessHost, "/")
	safeHost := clusterCacheDirIllegalChars.ReplaceAllString(schemelessHost, "_")
	if len(safeHost) > maxClusterCacheDirNameLen {
		sum := sha256.Sum256([]byte(schemelessHost))
		digest := hex.EncodeToString(sum[:clusterCacheHashByteLen])
		prefixLen := maxClusterCacheDirNameLen - 1 - len(digest)
		safeHost = safeHost[:prefixLen] + "_" + digest
	}
	return joinStrictSubpath(filepath.Join(cacheDir, kubeClustersCacheSubdir), safeHost)
}

func legacyDiscoveryCacheDirIn(cacheDir, host string) string {
	schemelessHost, ok := stripAndValidateHost(host)
	if !ok {
		return ""
	}
	safeHost := discoveryCacheDirIllegalChars.ReplaceAllString(schemelessHost, "_")
	return joinStrictSubpath(filepath.Join(cacheDir, kubeDiscoveryCacheSubdir), filepath.FromSlash(safeHost))
}

func joinStrictSubpath(baseDir, subPath string) string {
	cleanBase := filepath.Clean(baseDir)
	cleanTarget := filepath.Clean(filepath.Join(cleanBase, subPath))
	if !isStrictlySubpath(cleanBase, cleanTarget) {
		return ""
	}
	return cleanTarget
}

// stripAndValidateHost strips an optional http(s):// scheme the same way k8s.io/cli-runtime does
// and rejects empty hosts or any path segment equal to "." or "..".
func stripAndValidateHost(host string) (string, bool) {
	trimmed := strings.TrimSpace(host)
	if trimmed == "" {
		return "", false
	}
	schemeless := strings.Replace(strings.Replace(trimmed, "https://", "", 1), "http://", "", 1)
	if strings.Trim(schemeless, "/\\") == "" {
		return "", false
	}
	for _, seg := range strings.FieldsFunc(schemeless, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == "." || seg == ".." {
			return "", false
		}
	}
	return schemeless, true
}

func isStrictlySubpath(baseDir, targetDir string) bool {
	cleanBase := filepath.Clean(baseDir)
	cleanTarget := filepath.Clean(targetDir)
	if cleanTarget == cleanBase {
		return false
	}
	rel, err := filepath.Rel(cleanBase, cleanTarget)
	if err != nil {
		return false
	}
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	prefix := cleanBase
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return strings.HasPrefix(cleanTarget, prefix)
}
