package cache

import (
	"net"
	"os"
	"slices"
	"strings"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	log "github.com/sirupsen/logrus"

	appv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

// cleanupClusterKubeCache removes the on-disk kubectl cache directories under KUBECACHEDIR
// associated with clusterServer once no remaining active cluster in c.clusters maps to them.
// It is a no-op when KUBECACHEDIR is unset so local ~/.kube/cache is never touched.
// Lock ordering is strictly kubeCacheCleanupLock -> lock (matching getCluster), while
// recursive disk removal runs outside c.lock to avoid blocking unrelated cache operations.
func (c *liveStateCache) cleanupClusterKubeCache(clusterServer string) {
	if strings.TrimSpace(os.Getenv(kube.EnvKubeCacheDir)) == "" {
		return
	}
	candidates := clusterKubeCacheDirs(clusterServer)
	if len(candidates) == 0 {
		return
	}

	c.kubeCacheCleanupLock.Lock()
	defer c.kubeCacheCleanupLock.Unlock()

	allCandidates := make([]string, 0, len(candidates)+len(c.deferredKubeCacheDirs))
	allCandidates = append(allCandidates, candidates...)
	for deferredDir := range c.deferredKubeCacheDirs {
		if !slices.Contains(allCandidates, deferredDir) {
			allCandidates = append(allCandidates, deferredDir)
		}
	}

	toRemove, stillInUse := c.partitionKubeCacheDirs(allCandidates)
	if len(stillInUse) == 0 {
		c.deferredKubeCacheDirs = nil
	} else {
		nextDeferred := make(map[string]struct{}, len(stillInUse))
		for _, dir := range stillInUse {
			nextDeferred[dir] = struct{}{}
		}
		c.deferredKubeCacheDirs = nextDeferred
	}

	removeDir := c.removeKubeCacheDir
	if removeDir == nil {
		removeDir = os.RemoveAll
	}
	for _, dir := range toRemove {
		if err := removeDir(dir); err != nil {
			log.Warnf("Failed to remove kube cache directory %q for cluster %s: %v", dir, clusterServer, err)
		}
	}
}

func (c *liveStateCache) partitionKubeCacheDirs(candidates []string) ([]string, []string) {
	c.lock.RLock()
	activeDirs := make([]string, 0, len(c.clusters)*2)
	for activeServer := range c.clusters {
		activeDirs = append(activeDirs, clusterKubeCacheDirs(activeServer)...)
	}
	c.lock.RUnlock()

	var toRemove []string
	var stillInUse []string
	for _, candidate := range candidates {
		inUse := false
		for _, activeDir := range activeDirs {
			if kube.KubeCacheDirCovers(candidate, activeDir) {
				inUse = true
				break
			}
		}
		if inUse {
			stillInUse = append(stillInUse, candidate)
		} else {
			toRemove = append(toRemove, candidate)
		}
	}
	return toRemove, stillInUse
}

func clusterKubeCacheDirs(server string) []string {
	hosts := []string{server}
	if server == appv1.KubernetesInternalAPIServerAddr {
		if host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT"); host != "" && port != "" {
			hosts = append(hosts, "https://"+net.JoinHostPort(host, port))
		}
	}

	var dirs []string
	for _, h := range hosts {
		if dir := kube.ClusterKubeCacheDir(h); dir != "" && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
		if dir := kube.LegacyDiscoveryCacheDir(h); dir != "" && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}
